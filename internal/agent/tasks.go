package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"pingoo/internal/llm"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

// ========== 洞察 ==========

type InsightItem struct {
	PageName string `json:"page_name,omitempty"`
	Type     string `json:"type"` // good / warn / chance
	Title    string `json:"title"`
	Evidence string `json:"evidence"`
	Guess    bool   `json:"guess"`
	SignalID int64  `json:"signal_id,omitempty"`
	Path     string `json:"path,omitempty"`
	Query    string `json:"query,omitempty"`
	Section  string `json:"section,omitempty"` // content / sources / search / audience / health
}

type InsightTodo struct {
	Text string `json:"text"`
	Why  string `json:"why"`
	ID   int64  `json:"id,omitempty"`
}

type InsightContent struct {
	Details     []string      `json:"details,omitempty"`
	Next        string        `json:"next,omitempty"`
	NextSection string        `json:"next_section,omitempty"`
	Headline    string        `json:"headline"`
	Lede        string        `json:"lede"`
	Items       []InsightItem `json:"items"`
	Todos       []InsightTodo `json:"todos"`
}

// GenerateInsight 为某个网站（site 为 nil 表示全部网站）生成洞察。同步执行，调用方自己决定是否放到后台。
// InsightTTL 是洞察的有效期：超过这个时间，默认时间范围的洞察会自动重新生成。
const InsightTTL = 20 * time.Hour

// InsightMaxFails：洞察连续失败这么多次之后不再自动重试，等站长手动点“重新生成”（成功一次就重新计数）。
// 自动重试是每次同步后都来一次：模型或接口一直有问题、或者网站的内容总被服务商的审核拦截时，
// 不设上限就会每天白跑；避免重复请求。
const InsightMaxFails = 3

// DefaultInsightRange 返回概览和网站详情默认自动生成洞察的时间范围。
// 其他时间范围只在站长点“生成洞察”时生成，避免切换范围就花 token。
func DefaultInsightRange(site *store.Site) string {
	return "yesterday"
}

// InsightKey 是“这份洞察正在生成”的标记：网站洞察按网站区分，全部网站的简报按用户区分。
// 生成时占用它、页面用 Busy 判断是不是在生成，两边必须用同一个，否则页面会把正在生成的当成“被中断了”。
func InsightKey(uid int64, site *store.Site, rangeKey string) string {
	if site != nil {
		return fmt.Sprintf("insight:%d:%s", site.ID, rangeKey)
	}
	return fmt.Sprintf("insight:all:%d:%s", uid, rangeKey)
}

// ErrInsightFallback means the AI attempt failed but the local summary is saved.
// ErrInsightFallback 在 AI 洞察没生成出来、改由本地统计兜底时返回：这次失败不计入本月次数。
var ErrInsightFallback = errors.New("AI 分析未完成，已展示本地统计，本次未计入本月次数。")

func (a *Agent) GenerateInsight(ctx context.Context, site *store.Site, r period.Range) (id int64, err error) {
	var sid *int64
	key := InsightKey(store.UserID(ctx), site, r.Key)
	if site != nil {
		if uid := store.UserID(ctx); uid == 0 {
			ctx = store.WithUser(ctx, site.UserID)
		} else if uid != site.UserID {
			return 0, errors.New("无法访问该网站")
		}
		sid = &site.ID
	}
	if !a.claim(key) {
		return 0, nil
	}
	defer a.release(key)
	c, b, err := a.begin(ctx, "insight")
	if err != nil {
		return 0, err
	}
	e, err := a.scope(ctx, sid)
	if err != nil {
		b.finish(llm.Usage{}, true)
		return 0, err
	}
	id, err = a.Store.CreateInsight(ctx, sid, r.Key, r.Start, r.End)
	if err != nil {
		b.finish(llm.Usage{}, true)
		return 0, err
	}
	model := c.Model
	var usage llm.Usage
	finish := func(content any, trace, errMsg string) error {
		fctx, cancel := finishCtx(ctx)
		defer cancel()
		return a.Store.FinishInsight(fctx, id, content, trace, model, errMsg)
	}
	defer func() {
		if a.recovered("insight", recover()) {
			_ = finish(nil, "", errInternal)
			err = errors.New(errInternal)
		}
		b.finish(usage, true) // 正常落库结算后不会重复；异常、取消或失败时退回次数并记下真实 token 成本
	}()
	data := e.briefFacts(ctx, r.Daily())
	task := siteInsightPrompt
	if site == nil {
		task = overviewInsightPrompt
	}
	draft, u, ok, callErr := brief(ctx, c, data.lines, task, data.insightRefs().validate)
	usage = u
	fctx, fcancel := finishCtx(ctx)
	defer fcancel()
	check := func() error {
		err := a.checkSources(fctx, sid, e.sites)
		if errors.Is(err, ErrSourceChanged) {
			_ = a.Store.DeleteInsight(fctx, id)
		} else if err != nil {
			_ = finish(nil, "", "暂时无法核对数据源，请重试")
		}
		return err
	}
	if err := check(); err != nil {
		return id, err
	}
	content := e.presentInsight(data, draft, site != nil)
	if !ok {
		model = localModel
		if len(data.lines) == 0 { // No model request was made.
			return id, finish(content, "", "")
		}
		if err := finish(content, "", ErrInsightFallback.Error()); err != nil {
			return id, err
		}
		if callErr != nil {
			return id, fmt.Errorf("%w %w", ErrInsightFallback, callErr)
		}
		return id, ErrInsightFallback
	}
	if err := finish(content, "", ""); err != nil {
		return id, err
	}
	if err := check(); err != nil {
		return id, err
	}
	if site != nil && len(content.Todos) > 0 {
		t := &content.Todos[0]
		t.ID, _ = a.Store.AddTodo(fctx, store.Todo{SiteID: sid, Source: "insight", SourceID: id, Text: t.Text, Why: t.Why})
		_ = finish(content, "", "")
	}
	b.finish(usage, false)
	return id, nil
}

// ========== 诊断 ==========

type DiagnosisResult struct {
	Steps       []store.Step `json:"steps"`
	Confidence  string       `json:"confidence"` // high / medium / low
	Conclusion  string       `json:"conclusion"`
	Caveat      string       `json:"caveat"`
	Suggestions []string     `json:"suggestions"`
}

// diagnosisFormat 是诊断结果的 JSON 格式（提示词里用一次，格式不对让模型整理时再用一次）。
const diagnosisFormat = `{"steps":[{"title":"这一步做了什么，6~10 个字","detail":"发现了什么，带具体数字，一两句话"}],
 "confidence":"high|medium|low",
 "conclusion":"一两句话的结论",
 "caveat":"如果结论里有推测或数据的局限，写在这里；没有就留空",
 "suggestions":["具体、可执行的建议，2~4 条"]}`

// A card's title is presentation text. Use its saved evidence and a fixed
// section mapping for older cards that have no structured object.
func (item InsightItem) topic() string {
	switch {
	case item.Path != "", strings.HasPrefix(item.Evidence, "浏览量"), strings.HasPrefix(item.Evidence, "页面明细"):
		return "pages"
	case item.Query != "", strings.HasPrefix(item.Evidence, "搜索"):
		return "search"
	case strings.HasPrefix(item.Evidence, "访客"):
		return "visitors"
	case strings.HasPrefix(item.Evidence, "广告收入"), strings.HasPrefix(item.Evidence, "每千次浏览收入"):
		return "ads"
	}
	return map[string]string{"content": "pages", "sources": "channels", "search": "search", "audience": "visitors", "ads": "ads", "health": "health"}[item.Section]
}

// StartDiagnosis 创建诊断记录并在后台执行，立刻返回 id。
func (a *Agent) StartDiagnosis(ctx context.Context, site store.Site, title, question string, target map[string]any) (int64, error) {
	if store.UserID(ctx) != site.UserID {
		return 0, errors.New("无法访问该网站")
	}
	e, err := a.scope(ctx, &site.ID)
	if err != nil {
		return 0, err
	}
	var card InsightItem
	if id, ok := target["insight_id"].(int64); ok {
		index, _ := target["item"].(int)
		data, start, end, err := a.Store.InsightCard(ctx, site.ID, id, index)
		if err != nil || len(data) == 0 || json.Unmarshal(data, &card) != nil {
			return 0, errors.New("找不到本站的洞察，请刷新后重试")
		}
		title = card.Title
		target["range"] = period.CustomKey(start, end)
		if period.D(start) == period.D(end) && period.D(end) == period.D(time.Now().In(site.Location())) {
			target["range"] = "today"
		}
	}
	var sig store.Signal
	if id, ok := target["signal_id"].(int64); ok {
		sig, err = a.Store.SignalByID(ctx, id)
		if err != nil || sig.SiteID != site.ID {
			return 0, errors.New("找不到本站的提醒")
		}
		title = "为什么：" + sig.Title
		target["date"], target["kind"] = period.D(sig.EventDate), sig.Kind
	}
	c, b, err := a.begin(ctx, "diagnose")
	if err != nil {
		return 0, err
	}
	id, err := a.Store.CreateDiagnosis(ctx, site.ID, title, target)
	if err != nil {
		b.finish(llm.Usage{}, true)
		return 0, err
	}
	// 停止函数在返回前就登记好：页面一拿到诊断 id 就可能来停它
	bctx, cancel := bg(ctx)
	ctx, stop := context.WithCancelCause(bctx)
	a.mu.Lock()
	a.stops[id] = stop
	a.mu.Unlock()
	go func() {
		defer cancel()
		defer func() {
			a.mu.Lock()
			delete(a.stops, id)
			a.mu.Unlock()
		}()
		var usage llm.Usage
		defer func() { b.finish(usage, true) }() // 出错、panic 或数据源已变更时退回次数并记真实用量
		tr := &stepTracker{save: func(s []store.Step) { a.Store.SetDiagnosisSteps(ctx, id, s) }}
		model := c.Model
		finish := func(steps []store.Step, result any, trace, errMsg string) error {
			fctx, cancel := finishCtx(ctx)
			defer cancel()
			return a.Store.FinishDiagnosis(fctx, id, steps, result, trace, model, errMsg)
		}
		defer func() {
			if a.recovered("diagnose", recover()) {
				_ = finish(tr.snapshot(), nil, "", errInternal)
			}
		}()
		plan := chatPlan{Range: "d7"}
		var signal string
		switch {
		case sig.ID != 0:
			days := 7
			switch sig.Kind {
			case "page_decline", "near_top", "low_ctr", "ad_low_page", "ai_referrer", "mobile_gap":
				days = 28
			}
			plan.Range = period.CustomKey(sig.EventDate.AddDate(0, 0, 1-days), sig.EventDate)
			for _, k := range []struct{ key, dim string }{{"path", "pages"}, {"query", "queries"}} {
				if v, _ := sig.Evidence[k.key].(string); v != "" {
					plan.Objects = append(plan.Objects, chatObject{site.ID, k.dim, v})
				}
			}
			signal = e.signalText(1, sig)
		case target["insight_id"] != nil:
			if topic := card.topic(); topic == "health" {
				plan.Goals = []string{"health"}
			} else if topic != "" {
				plan.Topics = []string{topic}
			}
			if card.Path != "" {
				plan.Objects = append(plan.Objects, chatObject{site.ID, "pages", card.Path})
			}
			if card.Query != "" {
				plan.Objects = append(plan.Objects, chatObject{site.ID, "queries", card.Query})
			}
		case target["path"] != nil:
			if p, _ := target["path"].(string); p != "" {
				plan.Objects = []chatObject{{site.ID, "pages", p}}
			}
		default:
			plan = e.plan(ctx, question, chatPlan{})
		}
		if k, _ := target["range"].(string); period.Valid(k) {
			plan.Range = k
		}
		facts := e.chatFacts(ctx, plan)
		if signal != "" {
			facts += "\n" + signal
		}
		task := "根据证据诊断变化或优化机会。需要时查渠道、页面、搜索词或逐日趋势，区分定位到的贡献与未经验证的原因；若是搜索排名、低点击率、广告低收益或页面下滑机会，给出基于已有数据的具体标题、内容或广告位优化方向（原样保留 [[P1]]、[[Q1]] 等编号）。只输出 JSON：" + diagnosisFormat
		res, err := e.runner(c, b, tr.on).Run(ctx, []llm.Message{{Role: "system", Content: systemPrompt}, {Role: "user", Content: facts + "\n" + task}})
		usage = res.Usage
		var out DiagnosisResult
		parsed := false
		if err == nil {
			out, parsed = parseOrRepairWith(ctx, c, res, diagnosisFormat, facts, func(x *DiagnosisResult) string {
				if x.Conclusion == "" {
					return "conclusion 为空"
				}
				return ""
			})
			usage = res.Usage
		}
		if errors.Is(context.Cause(ctx), errStopped) {
			// 用户关掉了诊断窗口：如果模型还没实际消耗 token，标成失败不计入本月次数；否则记录实际消耗。
			noUsage := usage.PromptTokens == 0 && usage.CompletionTokens == 0
			note := "中途停止"
			if noUsage {
				note = "中途停止，未消耗模型，未计入本月次数"
			}
			b.close(usage, noUsage, note)
			_ = finish(tr.snapshot(), nil, joinTrace(res.Trace), StoppedMsg)
			return
		}
		fctx, fcancel := finishCtx(ctx)
		defer fcancel()
		if err := a.checkSources(fctx, &site.ID, e.sites); err != nil {
			_ = finish(tr.snapshot(), nil, joinTrace(res.Trace), err.Error())
			return
		}
		if errors.Is(err, llm.ErrContentFilter) || err == nil && !parsed {
			model = localModel
			out = DiagnosisResult{Confidence: "low", Conclusion: localSummary, Caveat: "现有统计无法确认原因。", Steps: []store.Step{{Title: "已取得的证据", Detail: facts}}}
			_ = finish(out.Steps, out, joinTrace(res.Trace), "")
			return
		}
		if err != nil {
			_ = finish(tr.snapshot(), nil, joinTrace(res.Trace), err.Error())
			return
		}
		out = restore(e, out)
		for i := range out.Steps {
			out.Steps[i].Done = true
		}
		if err := finish(out.Steps, out, joinTrace(res.Trace), ""); err != nil {
			return
		}
		if err := a.checkSources(fctx, &site.ID, e.sites); err != nil {
			_ = finish(tr.snapshot(), nil, joinTrace(res.Trace), err.Error())
			return
		}
		b.finish(usage, false)
	}()
	return id, nil
}

// StoppedMsg 是用户中途停掉的诊断记下的原因。
const StoppedMsg = "诊断已停止"

// ========== 问答 ==========

// Answer 在后台回答对话里最新的问题，把结果写进 msgID 那条助手消息。ctx 里要有对话的主人。
func (a *Agent) Answer(ctx context.Context, conv store.Conversation, msgID int64) {
	go func() {
		ctx, cancel := bg(ctx)
		defer cancel()
		msg, err := a.Store.Message(ctx, msgID)
		if err != nil {
			return
		}
		// 最后的结果用单独的 ctx 写：ctx 超时后再用它写会失败，消息就一直是“回答中”，这个对话再也问不了新问题
		save := func() error {
			fctx, cancel := finishCtx(ctx)
			defer cancel()
			return a.Store.UpdateMessage(fctx, msg)
		}
		fail := func(e error) {
			msg.Status, msg.Error = "error", e.Error()
			save()
		}
		defer func() {
			if a.recovered("chat", recover()) {
				fail(errors.New(errInternal))
			}
		}()
		e, err := a.scope(ctx, conv.SiteID)
		if err != nil {
			fail(err)
			return
		}
		question, previous, err := a.Store.ChatInput(ctx, conv.ID, msgID)
		if err != nil {
			fail(err)
			return
		}
		var last chatPlan
		_ = json.Unmarshal(previous, &last)
		plan := e.plan(ctx, question, last)
		done := func(body string) error {
			msg.Content, msg.Followups = splitFollowups(body)
			if plan.pathOnly && plan.Clarify == "" && len(plan.Objects) > 0 {
				msg.Content = "页面数据按路径汇总，包含所有查询参数对应的访问。\n\n" + msg.Content
			}
			msg.Status = "done"
			msg.ChatPlan, _ = json.Marshal(plan)
			return save()
		}
		if len(e.sites) == 0 {
			done("还没有可分析的网站。连接网站并同步数据后，就可以查询访客和搜索表现。")
			return
		}
		if plan.Clarify != "" {
			done(plan.Clarify)
			return
		}
		facts := e.chatFacts(ctx, plan)
		if plan.Simple {
			done(e.display(facts))
			return
		}
		c, b, err := a.begin(ctx, "chat")
		if err != nil {
			fail(err)
			return
		}
		var usage llm.Usage
		defer func() { b.finish(usage, true) }()
		msgs := []llm.Message{{Role: "system", Content: systemPrompt}, {Role: "user", Content: facts + "\n按问题目标作答，用 Markdown，必要时补查。末行可写 追问建议：问题一|问题二。"}}
		tr := &stepTracker{save: func(s []store.Step) {
			msg.Steps = s
			_ = a.Store.UpdateMessage(ctx, msg)
		}}
		res, err := e.runner(c, b, tr.on).Run(ctx, msgs)
		usage = res.Usage
		msg.Trace = joinTrace(res.Trace)
		msg.Steps = tr.snapshot()
		if errors.Is(err, llm.ErrContentFilter) {
			done(localSummary + "\n\n" + e.display(facts))
			return
		}
		if err != nil {
			fail(err)
			return
		}
		seen := map[entity]bool{}
		for _, ref := range refPattern.FindAllString(res.Content, -1) {
			x, ok := e.values[ref]
			if !ok || seen[x] {
				continue
			}
			seen[x] = true
			switch x.kind {
			case "P":
				plan.LastMention = append(plan.LastMention, chatObject{x.site, "pages", x.value})
			case "Q":
				plan.LastMention = append(plan.LastMention, chatObject{x.site, "queries", x.value})
			}
		}
		// 站点或会话可能在模型生成期间被删除。只有答案确实写回后才计次。
		if err := done(e.display(res.Content)); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				a.Log.Error("保存问答失败", "message", msgID, "err", err)
				fail(errors.New("保存回答失败，请重试"))
			}
			return
		}
		b.finish(usage, false)
	}()
}

func splitFollowups(s string) (string, []string) {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-3; i-- {
		l := strings.TrimSpace(strings.Trim(lines[i], "*_ "))
		for _, p := range []string{"追问建议：", "追问建议:"} {
			if strings.HasPrefix(l, p) {
				var out []string
				for _, q := range strings.Split(strings.TrimPrefix(l, p), "|") {
					if q = strings.TrimSpace(q); q != "" {
						out = append(out, q)
					}
				}
				return strings.TrimSpace(strings.Join(lines[:i], "\n")), topN(out, 3)
			}
		}
	}
	return strings.TrimSpace(s), nil
}

// TitleFor 用问题本身生成对话标题。
func TitleFor(q string) string {
	q = strings.TrimSpace(strings.ReplaceAll(q, "\n", " "))
	r := []rune(q)
	if len(r) > 28 {
		return string(r[:28]) + "…"
	}
	return q
}

func topN[T any](xs []T, n int) []T {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}
