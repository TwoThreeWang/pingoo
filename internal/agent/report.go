package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"pingoo/internal/llm"
	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

type ReportRow struct {
	SiteID            int64      `json:"site_id"`
	Name              string     `json:"name"`
	GSCSite           string     `json:"gsc_site,omitempty"`
	HasGA             bool       `json:"has_ga,omitempty"`
	HasGSC            bool       `json:"has_gsc,omitempty"`
	Visitors          int        `json:"visitors"`
	Views             int        `json:"views,omitempty"`
	PrevViews         int        `json:"prev_views,omitempty"`
	PrevVis           int        `json:"prev_visitors"`
	VisitorsNoCompare bool       `json:"visitors_no_compare,omitempty"`
	VisitorsGap       string     `json:"visitors_gap,omitempty"`
	Clicks            int        `json:"clicks"`
	PrevClicks        int        `json:"prev_clicks"`
	ClicksNoCompare   bool       `json:"clicks_no_compare,omitempty"`
	ClicksGap         string     `json:"clicks_gap,omitempty"`
	ClicksNote        string     `json:"clicks_note,omitempty"`
	HasSearch         bool       `json:"has_search"`
	Status            string     `json:"status"`
	Spark             []*float64 `json:"spark"`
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
	Section    string `json:"section,omitempty"`
	Path       string `json:"path,omitempty"`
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
	Resolved bool        `json:"resolved,omitempty"`
	Title    string      `json:"title"`
	Lede     string      `json:"lede"`
	Stories  []Story     `json:"stories"`
	Reviews  []Review    `json:"reviews"`
	Next     []NextItem  `json:"next"`
	Notes    []SavedNote `json:"notes,omitempty"`
}

// 证据编号只用于定位原始数据，正文中偶尔出现的引用标记单独清理。
var reportPagePath = regexp.MustCompile(`/(?:search|discover)(?:/)?(?:$|[，。、；：） ]|和|与|及|的|增|降|浏|访)`)
var reportEpisode = regexp.MustCompile(`(《[^》]+》)\s*\(S[0-9]+E[0-9]+\) - [^，。、；（）\n]+`)

var reportCitation = regexp.MustCompile(`[（(]\s*E[0-9]+(?:[、,，/ ]+E[0-9]+)*\s*[）)]|\bE[0-9]+(?:[、,，/ ]+E[0-9]+)*\b`)

func (c *ReportContent) prose() []*string {
	fields := []*string{&c.Title, &c.Lede}
	for i := range c.Stories {
		x := &c.Stories[i]
		fields = append(fields, &x.Title, &x.Body)
	}
	for i := range c.Next {
		x := &c.Next[i]
		fields = append(fields, &x.Text, &x.Why)
	}
	return fields
}

func (c *ReportContent) normalize(refs insightRefs) string {
	for _, field := range c.prose() {
		text, problem := refs.normalize(reportCitation.ReplaceAllString(*field, ""))
		if problem != "" {
			return problem
		}
		*field = strings.TrimSpace(text)
	}
	return ""
}

// 检查只用于触发模型重写。站点、页面、搜索词的编号不属于统计数字。
var reportNumber = regexp.MustCompile(`[0-9]+(?:[,.][0-9]+)*`)
var reportEvidenceRef = regexp.MustCompile(`(?i)\bE[0-9]+\b`)

func (c *ReportContent) hasMetricList() bool {
	dense := func(text string) bool {
		text = refPattern.ReplaceAllString(text, "")
		return len(reportNumber.FindAllString(text, 2)) == 2
	}
	if dense(c.Title + " " + c.Lede) {
		return true
	}
	for _, story := range c.Stories {
		if dense(story.Title + " " + story.Body) {
			return true
		}
	}
	for _, next := range c.Next {
		if dense(next.Text + " " + next.Why) {
			return true
		}
	}
	return false
}

// 只展示本次实际取到的原始依据。第一条有效依据决定跳转目标。
func (e *toolEnv) attachReportEvidence(story *Story, lines factLines) bool {
	refs := reportEvidenceRef.FindAllString(story.Basis, -1)
	if len(refs) == 0 {
		refs = []string{story.Basis}
	}
	var details []string
	for _, ref := range refs {
		evidence := lines.lookup(ref)
		if evidence == nil {
			continue
		}
		detail := evidence.detail
		if evidence.card.SignalID == 0 {
			detail = e.display(detail)
		}
		if slices.Contains(details, detail) {
			continue
		}
		if len(details) == 0 {
			story.Section, story.Path = evidence.card.Section, evidence.card.Path
			if story.Path != "" {
				n := story.SiteID
				if len(e.sites) == 1 {
					n = 1
				}
				site, err := e.site(n)
				if err != nil || site.ID != e.values[evidence.card.Title].site {
					story.Path = ""
				}
			}
		}
		details = append(details, detail)
	}
	story.Basis = strings.Join(details, "\n")
	return len(details) > 0
}

// 历史报告的站点编号与生成时的快照顺序一致，不能按当前站点列表查找。
func (c *ReportContent) FormatLegacy(rows []ReportRow) {
	if c.Resolved {
		return
	}
	for _, field := range c.prose() {
		text := strings.ReplaceAll(*field, "（（未知对象））", "")
		text = reportCitation.ReplaceAllString(text, "")
		text = reportEpisode.ReplaceAllString(text, "$1")
		text = reportPagePath.ReplaceAllStringFunc(text, func(match string) string {
			for _, path := range []string{"/search", "/discover"} {
				if suffix, ok := strings.CutPrefix(match, path); ok {
					return InsightPageName(path, "") + strings.TrimPrefix(suffix, "/")
				}
			}
			return match
		})
		*field = insightToken.ReplaceAllStringFunc(text, func(token string) string {
			id := strings.Trim(token, "[]")
			if !strings.HasPrefix(id, "S") {
				return token
			}
			n, err := strconv.Atoi(id[1:])
			if err != nil || n < 1 || n > len(rows) {
				return token
			}
			return rows[n-1].Name
		})
	}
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

// StartOverviewReport 在占用 AI 次数前再次查找报告，避免重复点击重复生成。
func (a *Agent) StartOverviewReport(ctx context.Context, start, end time.Time, detail string) (int64, error) {
	key := fmt.Sprintf("overview-report:%d:%s", store.UserID(ctx), period.CustomKey(start, end))
	claimed := a.claim(key)
	if claimed {
		defer a.release(key)
	}
	id, _, err := a.Store.OverviewReportID(ctx, start, end)
	if err != nil || id != 0 {
		return id, err
	}
	if !claimed {
		return 0, fmt.Errorf("正在创建这期报告，请稍后再试")
	}
	return a.StartReport(ctx, nil, "custom", start, end, detail)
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
	var usage llm.Usage
	defer func() { b.finish(usage, true) }() // 出错、panic 或数据源变更时全额退回并保留真实 token 成本；正常结算后不重复
	r := period.Custom(start, end)
	if kind == "custom" && r.Days == 1 {
		r.IsCustom = true
		r = r.WithCompare(period.CompareWeek)
	}
	snap := ReportSnapshot{PrevStart: period.D(r.PrevStart), PrevEnd: period.D(r.PrevEnd)}
	// 结果用单独的 ctx 写回：ctx 超时后再用它写会失败，报告就一直显示“正在生成”
	model := c.Model
	finish := func(content any, trace string, u llm.Usage, errMsg string) error {
		fctx, cancel := finishCtx(ctx)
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
		gscLatest := a.M.GSCLatest(ctx, s.ID)
		if !gscLatest.IsZero() && period.D(gscLatest) > snap.GSCLatest {
			snap.GSCLatest = period.D(gscLatest)
		}
		row := snapshotRow(ctx, a.M, s, r)
		snap.Rows = append(snap.Rows, row)
		addReportRow(&snap.Total, row)
		// 报告使用固定日期，排名变化也要求两期总计和明细都有完整覆盖。
		if row.HasSearch && !row.ClicksNoCompare && a.M.Comparable(ctx, s.ID, "gsc_daily_queries", r) {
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
	}
	finalizeSnapshot(ctx, a.M, e.sites, r, &snap)
	facts := e.collectFacts(ctx, r, true)
	snap.Up = topMoves(snap.Up, true)
	snap.Down = topMoves(snap.Down, false)
	allowed, _ := ctx.Value(keyReportSites).([]int64)
	// 上期建议
	var reviews []Review
	if prev, err := a.Store.PreviousReport(ctx, siteID, kind, start); err == nil && a.Store.SettingOr(ctx, store.KeyReportReview, "true") == "true" {
		todos, _ := a.Store.TodosCreatedBetween(ctx, siteID, prev.CreatedAt.Add(-time.Minute), time.Now())
		if allowed != nil {
			todos = slices.DeleteFunc(todos, func(t store.Todo) bool {
				return t.SiteID != nil && !slices.Contains(allowed, *t.SiteID)
			})
		}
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
	notes, _ := a.Store.PendingNotes(ctx, siteID, allowed)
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
	task := fmt.Sprintf(`用中文写%s。%s 数量是上限，证据不足可少写。读者是忙碌的站长，想知道哪里值得花时间，为什么。
页面已经列明日期、对比期、网站名称和统计表。所有数值都能在展开的依据里查到。可见文字用自然语言表达，请按下面的方式写。
标题和导语只说最重要的变化和优先级。每个事件只写一次。故事标题用一句话说出有用的发现，省略站名。
正文围绕一个问题写两段。第一段说观察到的变化及意义。第二段说明还缺什么证据，或指出值得核实的具体问题。无需写“事实”“待核实”等标签。
在分析时比较各项指标，只讲能改变判断的发现。比如访问增加时，看看读者是否也多看了几页。搜索点击减少时，看看曝光和点击率哪个在下降。渠道和页面不能相加，提醒的检测周期不能当成本期变化。区分观察和推断，证据不足时直接说明。
标题、导语、正文和建议默认不写数字。仅当一个量级能改变判断时，保留一个直观的量级，例如“超过一半”。不要列日期、原值、对比值、百分比或指标清单。基于证据写出具体对象和行为，避免空泛的“关注变化”。
写法示例（仅示范语气，不能当作证据）：
标题：更多人来了，也看了更多页面
正文：社交渠道带来的访问明显增加。全站访客平均多看了几页，但停留时间反而缩短了。\n\n这些访客是在快速找到内容，还是在反复搜索？目前的全站数据还不能回答。
下一步建议写明在哪查什么，why 写出什么结果支持判断。不要重复正文。所有对象编号逐字复制双层方括号，E 编号只放在 basis。每条故事选出直接支持判断的证据编号，按重要性排序，第一项决定详情入口。只输出 JSON：
{"title":"本期结论","lede":"优先事项","stories":[{"severity":"critical|warn|good|chance|info","site_id":1,"title":"发现","body":"变化及影响\n\n待核实的问题","confidence":"high|medium|low","basis":"E3,E5,E7"}],"next":[{"site_id":1,"text":"行动","why":"验证条件"}]}。site_id 使用 [[S1]] 中的数字。`, map[string]string{"weekly": "周报", "monthly": "月报", "custom": "指定时段的报告"}[kind], length)
	refs := facts.insightRefs()
	var tooDense bool
	content, u, ok, err := brief(ctx, c, facts.lines, task, func(x *ReportContent) string {
		if x.Title == "" {
			return "title 为空"
		}
		if problem := x.normalize(refs); problem != "" {
			return problem
		}
		tooDense = x.hasMetricList()
		if tooDense {
			return "报告堆砌数字"
		}
		return ""
	})
	usage = u
	fctx, cancel := finishCtx(ctx)
	defer cancel()
	if err != nil {
		finish(nil, "", usage, err.Error())
		return
	}
	if err := a.checkSources(fctx, siteID, e.sites); err != nil {
		finish(nil, "", usage, err.Error())
		return
	}
	if !ok && tooDense {
		finish(nil, "", usage, "报告仍包含过多数字，请重新生成。")
		return
	}
	if !ok {
		model = localModel
		content = ReportContent{Title: localSummary, Lede: facts.headline + "。" + facts.lede}
	}
	for _, field := range content.prose() {
		*field = e.insightCopy(*field)
	}
	content.Resolved = true
	stories := content.Stories[:0]
	for _, story := range content.Stories {
		if e.attachReportEvidence(&story, facts.lines) {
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
	if err := a.checkSources(fctx, siteID, e.sites); err != nil {
		_ = finish(nil, "", usage, err.Error())
		return
	}
	if ok {
		b.finish(usage, false)
	}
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

func addReportRow(total *ReportRow, row ReportRow) {
	if row.HasGA || row.Visitors > 0 || row.PrevVis > 0 || row.VisitorsNoCompare || len(row.Spark) > 0 {
		total.HasGA = true
		total.Views += row.Views
		total.PrevViews += row.PrevViews
		total.Visitors += row.Visitors
		total.PrevVis += row.PrevVis
		if row.VisitorsNoCompare {
			total.VisitorsNoCompare = true
			total.VisitorsGap = metrics.MergeGap(total.VisitorsGap, row.VisitorsGap)
		}
	}
	if row.HasGSC || row.HasSearch || row.ClicksNoCompare || row.ClicksNote != "" {
		total.HasGSC = true
		total.PrevClicks += row.PrevClicks
		if row.HasSearch {
			total.HasSearch = true
			total.Clicks += row.Clicks
		}
		if row.ClicksNoCompare {
			total.ClicksNoCompare = true
			total.ClicksGap = metrics.MergeGap(total.ClicksGap, row.ClicksGap)
		}
	}
}

// finalizeSnapshot 仅合并总计用的行，保留每个站点自己的数据与覆盖提示。
func finalizeSnapshot(ctx context.Context, m *metrics.Svc, sites []store.Site, r period.Range, snap *ReportSnapshot) {
	shared := m.SharedSearch(ctx, sites, r, true)
	rows := snap.Rows
	if len(shared) > 0 {
		rows = slices.Clone(rows)
		for i := range rows {
			row := &rows[i]
			group, ok := shared[metrics.NormGSCSite(row.GSCSite)]
			if !ok {
				continue
			}
			row.HasSearch, row.Clicks, row.PrevClicks = group.HasData, group.Cur, group.Prev
			row.ClicksGap, row.ClicksNoCompare = group.Gap, group.Gap != ""
			row.ClicksNote = ""
			if !group.HasData {
				row.ClicksNote = "本期尚未同步 GSC"
			} else if group.Window.Days < r.Days {
				row.ClicksNote = fmt.Sprintf("仅统计至 %s（GSC 延迟）", period.MD(group.Window.End))
			}
		}
	}
	finalizeReportTotal(&snap.Total, rows)
}

func finalizeReportTotal(total *ReportRow, rows []ReportRow) {
	// 从去重后的数据重新计算点击、缺口和状态，保留各站 GA 汇总。
	total.Clicks, total.PrevClicks = 0, 0
	total.HasSearch, total.ClicksNoCompare = false, false
	total.ClicksNote, total.ClicksGap = "", ""
	defer func() { total.Status = statusOf(*total) }()
	var gscRows []ReportRow
	seen := map[string]bool{}
	for _, row := range rows {
		if !row.HasGSC && !row.HasSearch && !row.ClicksNoCompare && row.ClicksNote == "" {
			continue
		}
		if key := metrics.NormGSCSite(row.GSCSite); key != "" {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		gscRows = append(gscRows, row)
		total.PrevClicks += row.PrevClicks
		if row.HasSearch {
			total.Clicks += row.Clicks
		}
	}
	if len(gscRows) == 0 {
		return
	}
	first := gscRows[0]
	allSameDelayNote := first.ClicksNote != ""
	anyNoCompare, anyDelay := false, false
	for _, row := range gscRows {
		if row.ClicksNote != first.ClicksNote || row.ClicksNote == "" {
			allSameDelayNote = false
		}
		if !row.HasSearch || row.ClicksNoCompare {
			anyNoCompare = true
		}
		if !row.HasSearch || row.ClicksNote != "" {
			anyDelay = true
		}
		if row.HasSearch {
			total.HasSearch = true
			total.HasGSC = true
		}
		if row.ClicksNoCompare {
			total.ClicksNoCompare = true
			total.ClicksGap = metrics.MergeGap(total.ClicksGap, row.ClicksGap)
		}
	}
	if anyNoCompare && total.HasSearch {
		total.ClicksNoCompare = true
		if total.ClicksGap == "" {
			total.ClicksGap = "本期数据不完整"
		}
	}
	switch {
	case allSameDelayNote:
		total.ClicksNote = first.ClicksNote
	case anyDelay:
		total.ClicksNote = "部分站点 GSC 尚未同步完整"
	default:
		total.ClicksNote = ""
	}
}

func statusOf(r ReportRow) string {
	hasGA := r.HasGA || r.Visitors > 0 || r.PrevVis > 0 || r.VisitorsNoCompare || len(r.Spark) > 0
	if !hasGA {
		if !r.HasSearch || (r.Clicks == 0 && (r.ClicksNoCompare || r.PrevClicks == 0)) {
			return "empty"
		}
		if !r.ClicksNoCompare && r.PrevClicks >= 30 {
			sd := float64(r.Clicks)/float64(r.PrevClicks) - 1
			switch {
			case sd < -0.1:
				return "down"
			case sd > 0.1:
				return "up"
			}
		}
		return "flat"
	}
	if r.Visitors == 0 && (r.VisitorsNoCompare || r.PrevVis == 0) {
		return "empty"
	}
	if r.VisitorsNoCompare {
		return "flat"
	}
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
