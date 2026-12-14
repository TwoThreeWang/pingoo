package agent

import (
	"context"
	"fmt"
	"time"

	"pingoo/internal/llm"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

type ReportRow struct {
	SiteID     int64     `json:"site_id"`
	Name       string    `json:"name"`
	Visitors   int       `json:"visitors"`
	PrevVis    int       `json:"prev_visitors"`
	Clicks     int       `json:"clicks"`
	PrevClicks int       `json:"prev_clicks"`
	HasSearch  bool      `json:"has_search"`
	Status     string    `json:"status"`
	Spark      []float64 `json:"spark"`
}

type QueryMove struct {
	Query string  `json:"query"`
	Site  string  `json:"site"`
	From  float64 `json:"from"`
	To    float64 `json:"to"`
}

type ReportSnapshot struct {
	Rows      []ReportRow `json:"rows"`
	Total     ReportRow   `json:"total"`
	Up        []QueryMove `json:"up"`
	Down      []QueryMove `json:"down"`
	GSCLatest string      `json:"gsc_latest"`
	PrevStart string      `json:"prev_start"`
	PrevEnd   string      `json:"prev_end"`
}

type Story struct {
	Severity   string `json:"severity"`
	Site       string `json:"site"`
	SiteID     int64  `json:"site_id"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Confidence string `json:"confidence"`
	Basis      string `json:"basis"`
}

type Review struct {
	TodoID  int64  `json:"todo_id"`
	Text    string `json:"text"`
	Site    string `json:"site"`
	Status  string `json:"status"`
	DoneAt  string `json:"done_at"`
	Verdict string `json:"verdict"` // effective / unclear / ineffective / pending
	Before  string `json:"before"`
	After   string `json:"after"`
	Note    string `json:"note"`
}

type NextItem struct {
	Site   string `json:"site"`
	SiteID int64  `json:"site_id"`
	Text   string `json:"text"`
	Why    string `json:"why"`
}

type SavedNote struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Source  string `json:"source"` // chat / diagnosis
	Site    string `json:"site"`
	Date    string `json:"date"`
}

type ReportContent struct {
	Title   string      `json:"title"`
	Lede    string      `json:"lede"`
	Stories []Story     `json:"stories"`
	Reviews []Review    `json:"reviews"`
	Next    []NextItem  `json:"next"`
	Notes   []SavedNote `json:"notes,omitempty"`
}

// GenerateReport 创建一份报告并生成，写完才返回。调度器用它排队，一次只生成一份：
// 同时启动十几份报告很容易撞上 AI 接口的限流。
func (a *Agent) GenerateReport(ctx context.Context, siteID *int64, kind string, start, end time.Time, detail string) (int64, error) {
	c, b, err := a.begin(ctx, "report")
	if err != nil {
		return 0, err
	}
	id, err := a.Store.CreateReport(ctx, siteID, kind, start, end)
	if err != nil {
		b.finish(llm.Usage{}, true)
		return 0, err
	}
	bctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	a.buildReport(bctx, c, b, id, siteID, kind, start, end, detail)
	return id, nil
}

// StartReport 创建一份报告并在后台生成（站长手动点“立即生成”时用）。
func (a *Agent) StartReport(ctx context.Context, siteID *int64, kind string, start, end time.Time, detail string) (int64, error) {
	c, b, err := a.begin(ctx, "report")
	if err != nil {
		return 0, err
	}
	id, err := a.Store.CreateReport(ctx, siteID, kind, start, end)
	if err != nil {
		b.finish(llm.Usage{}, true)
		return 0, err
	}
	go func() {
		ctx, cancel := bg(ctx)
		defer cancel()
		a.buildReport(ctx, c, b, id, siteID, kind, start, end, detail)
	}()
	return id, nil
}

func (a *Agent) buildReport(ctx context.Context, c *llm.Client, b *bill, id int64, siteID *int64, kind string, start, end time.Time, detail string) {
	defer b.finish(llm.Usage{}, true) // 出错、panic 时全额退回；正常结算后不会重复
	r := period.Custom(start, end)
	snap := ReportSnapshot{PrevStart: period.D(r.PrevStart), PrevEnd: period.D(r.PrevEnd)}
	// 结果用单独的 ctx 写回：ctx 超时后再用它写会失败，报告就一直显示“正在生成”
	model := c.Model
	finish := func(content any, trace string, u llm.Usage, errMsg string) error {
		fctx, cancel := finishCtx()
		defer cancel()
		return a.Store.FinishReport(fctx, id, content, snap, trace, model, u.PromptTokens, u.CompletionTokens, errMsg)
	}
	defer func() {
		if a.recovered("report", recover()) {
			finish(nil, "", llm.Usage{}, errInternal)
		}
	}()
	e, err := a.scope(ctx, siteID)
	if err != nil {
		finish(nil, "", llm.Usage{}, err.Error())
		return
	}
	for _, s := range e.sites {
		if t := a.M.GSCLatest(ctx, s.ID); !t.IsZero() && period.D(t) > snap.GSCLatest {
			snap.GSCLatest = period.D(t)
		}
		row := snapshotRow(ctx, a.M, s, r)
		snap.Rows = append(snap.Rows, row)
		snap.Total.Visitors += row.Visitors
		snap.Total.PrevVis += row.PrevVis
		if row.HasSearch {
			snap.Total.HasSearch = true
			snap.Total.Clicks += row.Clicks
			snap.Total.PrevClicks += row.PrevClicks
		}
		// 搜索排名变化
		if rows, err := a.M.Search(ctx, s, r, "top"); err == nil {
			for _, q := range rows {
				if q.PrevPos > 0 && q.Impr >= 50 {
					mv := QueryMove{Query: q.Query, Site: s.Name, From: q.PrevPos, To: q.Pos}
					if q.PrevPos-q.Pos >= 1 {
						snap.Up = append(snap.Up, mv)
					} else if q.Pos-q.PrevPos >= 1 {
						snap.Down = append(snap.Down, mv)
					}
				}
			}
		}
		if rows, err := a.M.Search(ctx, s, r, "drops"); err == nil {
			for _, q := range rows {
				snap.Down = append(snap.Down, QueryMove{Query: q.Query, Site: s.Name, From: q.PrevPos, To: q.Pos})
			}
		}
	}
	facts := e.briefFacts(ctx, r)
	snap.Up = topMoves(snap.Up, true)
	snap.Down = topMoves(snap.Down, false)
	// 上期建议
	var reviews []Review
	if prev, err := a.Store.PreviousReport(ctx, siteID, kind, start); err == nil && a.Store.SettingOr(ctx, store.KeyReportReview, "true") == "true" {
		todos, _ := a.Store.TodosCreatedBetween(ctx, siteID, prev.CreatedAt.Add(-time.Minute), time.Now())
		for _, t := range topN(todos, 8) {
			rv := Review{TodoID: t.ID, Text: t.Text, Site: t.SiteName, Status: t.Status, Verdict: "pending"}
			if t.DoneAt != nil {
				rv.DoneAt = period.D(*t.DoneAt)
				rv.Verdict = "unclear"
				rv.Note = "已完成，现有数据无法确定这项改动的效果。"
			}
			reviews = append(reviews, rv)
		}
	}

	// 站长从问答、诊断里保存的分析
	notes, _ := a.Store.PendingNotes(ctx, siteID)
	var noteIDs []int64
	var saved []SavedNote
	if len(notes) > 0 {
		for _, n := range notes {
			noteIDs = append(noteIDs, n.ID)
			saved = append(saved, SavedNote{Title: n.Title, Content: n.Content, Source: n.Source, Site: n.SiteName, Date: period.MD(n.CreatedAt)})
		}
	}

	length := map[string]string{
		"brief":    "写得简短：stories 最多 2 条，next 最多 3 条。",
		"standard": "stories 3~5 条，next 3~4 条。",
		"detailed": "写得详细：stories 最多 7 条，next 最多 6 条。",
	}[detail]
	task := fmt.Sprintf(`用中文写%s。%s 数量是上限，证据不足可少写。重点是变化的贡献、仍待验证的原因及下一步。只输出 JSON：
{"title":"本期结论","lede":"优先事项","stories":[{"severity":"critical|warn|good|chance|info","site_id":1,"title":"重要变化","body":"日期和证据","confidence":"high|medium|low","basis":"支持此结论的一条证据编号，如 E3"}],"next":[{"site_id":1,"text":"行动","why":"验证指标"}]}。site_id 使用 [[S1]] 中的数字。`, map[string]string{"weekly": "周报", "monthly": "月报"}[kind], length)
	content, usage, ok, err := brief(ctx, c, b, facts.lines, task, func(x ReportContent) bool { return x.Title != "" })
	if err != nil {
		finish(nil, "", usage, err.Error())
		return
	}
	if !ok {
		model = localModel
		content = ReportContent{Title: localSummary, Lede: facts.headline + "。" + facts.lede}
	}
	content = restore(e, content)
	stories := content.Stories[:0]
	for _, story := range content.Stories {
		if evidence := facts.lines.lookup(story.Basis); evidence != nil {
			story.Basis = evidence.detail
			if evidence.card.SignalID == 0 {
				story.Basis = e.display(story.Basis)
			}
			stories = append(stories, story)
		}
	}
	content.Stories = stories
	resolve := func(n int64) (int64, string) {
		if len(e.sites) == 1 {
			n = 1
		}
		if s, err := e.site(n); err == nil {
			return s.ID, s.Name
		}
		return 0, ""
	}
	for i := range content.Stories {
		x := &content.Stories[i]
		x.SiteID, x.Site = resolve(x.SiteID)
	}
	for i := range content.Next {
		x := &content.Next[i]
		x.SiteID, x.Site = resolve(x.SiteID)
	}
	content.Reviews = reviews
	content.Notes = saved
	if err := finish(content, "", usage, ""); err != nil {
		return
	}
	fctx, cancel := finishCtx()
	defer cancel()
	a.Store.MarkNotesUsed(fctx, noteIDs, id)
}

// RealSites 去掉演示网站：全站报告里不应该把模拟数据和真实数据加在一起。
// 只有演示网站时（还在试用）原样返回，这样手动生成报告仍然能看到效果。
func RealSites(sites []store.Site) []store.Site {
	var real []store.Site
	for _, s := range sites {
		if !s.Demo {
			real = append(real, s)
		}
	}
	if len(real) == 0 {
		return sites
	}
	return real
}

func statusOf(r ReportRow) string {
	d := 0.0
	if r.PrevVis > 0 {
		d = float64(r.Visitors)/float64(r.PrevVis) - 1
	}
	switch {
	case r.PrevVis >= 30 && d < -0.1:
		return "down"
	case r.PrevVis >= 30 && d > 0.1:
		return "up"
	}
	return "flat"
}

func topMoves(xs []QueryMove, up bool) []QueryMove {
	seen := map[string]bool{}
	var out []QueryMove
	for _, x := range xs {
		k := x.Site + "|" + x.Query
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, x)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0; j-- {
			a, b := out[j-1].From-out[j-1].To, out[j].From-out[j].To
			if (up && b > a) || (!up && b < a) {
				out[j-1], out[j] = out[j], out[j-1]
			}
		}
	}
	return topN(out, 3)
}

// WeeklyPeriod 返回 now 所在周之前一整周（周一到周日）。
func WeeklyPeriod(now time.Time) (time.Time, time.Time) {
	d := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	wd := int(d.Weekday())
	if wd == 0 {
		wd = 7
	}
	thisMonday := d.AddDate(0, 0, -(wd - 1))
	return thisMonday.AddDate(0, 0, -7), thisMonday.AddDate(0, 0, -1)
}

// MonthlyPeriod 返回上一个自然月。
func MonthlyPeriod(now time.Time) (time.Time, time.Time) {
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	return first.AddDate(0, -1, 0), first.AddDate(0, 0, -1)
}
