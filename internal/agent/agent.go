// Package agent 组织 AI 的四种任务：洞察、诊断、报告、问答。
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"pingoo/internal/llm"
	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/store"
	"pingoo/internal/syncer"
)

type Agent struct {
	Store *store.Store
	M     *metrics.Svc
	Sync  *syncer.Syncer
	Log   *slog.Logger

	mu      sync.Mutex
	running map[string]bool
	stops   map[int64]context.CancelCauseFunc // 正在跑的诊断：诊断 id → 让它停下来的函数
}

// errStopped 是用户自己停掉任务（关掉了诊断窗口）时的取消原因，用来和超时、服务关闭区分开。
var errStopped = errors.New("已停止")

// StopDiagnosis 让正在跑的诊断停下来（用户关掉了诊断窗口，结果已经没人看了）。诊断不在跑时什么也不做。
// 只负责发出停止信号：把记录标成“已停止”、结束配额记录由诊断自己的后台任务收尾时做。
func (a *Agent) StopDiagnosis(id int64) bool {
	a.mu.Lock()
	stop := a.stops[id]
	a.mu.Unlock()
	if stop == nil {
		return false
	}
	stop(errStopped)
	return true
}

func New(st *store.Store, m *metrics.Svc, sy *syncer.Syncer, log *slog.Logger) *Agent {
	return &Agent{Store: st, M: m, Sync: sy, Log: log, running: map[string]bool{}, stops: map[int64]context.CancelCauseFunc{}}
}

var ErrNoAI = errors.New("平台还没有可用的 AI 模型，请联系管理员")

// ErrQuota 表示本月 AI 次数配额已用完。
var ErrQuota = store.ErrQuotaExceeded

// ErrBudget 表示全站今天的 token 用量已经到了管理员设的上限。
var ErrBudget = errors.New("今天全站的 AI 用量已经到上限了，明天会自动恢复")

// Budget 返回今天已经用掉的 token、每日上限（0 表示不限），以及是不是已经到上限。
// 上限在每个任务开始前检查：正在跑的任务不会被打断，所以实际用量可能比上限多出一个任务的量。
func (a *Agent) Budget(ctx context.Context) (used, limit int64, over bool) {
	limit = a.Store.DailyTokenCap(ctx)
	if limit <= 0 {
		return 0, 0, false
	}
	loc := time.Local // 全站每日上限按后台设置的默认时区算“今天”
	if l, err := time.LoadLocation(a.Store.DefaultTZ(ctx)); err == nil {
		loc = l
	}
	now := time.Now().In(loc)
	used = a.Store.TokensSince(ctx, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc))
	return used, limit, used >= limit
}

// claim 防止同一件事被重复触发（例如同时点了两次“重新生成”）。
func (a *Agent) claim(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running[key] {
		return false
	}
	a.running[key] = true
	return true
}

func (a *Agent) release(key string) {
	a.mu.Lock()
	delete(a.running, key)
	a.mu.Unlock()
}

func (a *Agent) Busy(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running[key]
}

type ctxKey int

const (
	keyAuto ctxKey = iota + 1
	keyReportSites
)

// WithAutoReport 固定出队时通过资格检查的站点，避免生成和写回时重新扩大范围。
func WithAutoReport(ctx context.Context, sites []store.Site) context.Context {
	ids := make([]int64, len(sites))
	for i, site := range sites {
		ids[i] = site.ID
	}
	return context.WithValue(WithAuto(ctx), keyReportSites, ids)
}

// WithAuto 标记后台自动调度任务，使 begin 在配额事务内复核用户的 auto_ai 开关。
func WithAuto(ctx context.Context) context.Context { return context.WithValue(ctx, keyAuto, true) }

func isAuto(ctx context.Context) bool {
	v, _ := ctx.Value(keyAuto).(bool)
	return v
}

// ErrSourceChanged 表示生成期间网站数据源被切换/断开或网站列表已变动。
var ErrSourceChanged = errors.New("数据源已变更，本次分析已取消，未计入本月次数")

// checkSources 区分真实换源和查询失败，避免临时数据库错误被当作换源。
func (a *Agent) checkSources(ctx context.Context, siteID *int64, orig []store.Site) error {
	e, err := a.scope(ctx, siteID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrSourceChanged
	}
	if err != nil {
		return err
	}
	if !slices.EqualFunc(orig, e.sites, func(x, y store.Site) bool {
		return x.ID == y.ID && x.GAProperty == y.GAProperty && x.GSCSite == y.GSCSite
	}) {
		return ErrSourceChanged
	}
	return nil
}

// bill 是一次 AI 任务的配额与用量记录：开始前占一次配额，结束时记录 token 与内部成本，失败时不计入本月次数。
type bill struct {
	a    *Agent
	id   int64
	m    store.AIModel
	done bool
}

// begin 为当前用户开始一次 AI 任务：选模型、检查全站每日 token 上限、占用本月次数配额。
func (a *Agent) begin(ctx context.Context, kind string) (*llm.Client, *bill, error) {
	uid := store.UserID(ctx)
	m, err := a.Store.ModelFor(ctx, uid)
	if err != nil || m.BaseURL == "" || m.Model == "" {
		return nil, nil, ErrNoAI
	}
	if _, _, over := a.Budget(ctx); over {
		return nil, nil, ErrBudget
	}
	p := a.Store.PlanOf(ctx, uid)
	reserve := a.Store.ReserveCall
	if isAuto(ctx) {
		reserve = a.Store.ReserveAutoCall
	}
	id, err := reserve(ctx, uid, kind, m.Name, p.MonthlyCalls, a.Store.MonthStart(ctx))
	if errors.Is(err, store.ErrQuotaExceeded) {
		return nil, nil, ErrQuota
	}
	if err != nil {
		return nil, nil, err
	}
	c := llm.New(m.BaseURL, m.APIKey, m.Model)
	c.Extra = m.Extra()
	c.Thinking, c.Light = m.Thinking(kind), m.Thinking("repair") // 思考强度按任务类型定
	c.KeepReasoning = m.KeepReasoning()
	c.Log = a.Log
	return c, &bill{a: a, id: id, m: m}, nil
}

// finish 结束记录。failed 为 true 时不计入本月次数；重复调用只算第一次。
func (b *bill) finish(u llm.Usage, failed bool) { b.close(u, failed, "") }

func (b *bill) close(u llm.Usage, failed bool, note string) {
	if b == nil || b.done {
		return
	}
	b.done = true
	ctx, cancel := finishCtx(context.Background())
	defer cancel()
	cost := b.m.Cost(u.PromptTokens, u.CompletionTokens, u.Cached())
	switch {
	case failed && note == "":
		note = "没有成功，未计入本月次数"
	case !failed && note == "" && u.Estimated:
		note = "接口没有返回用量，按字数估算"
	}
	if err := b.a.Store.FinishCall(ctx, b.id, u.PromptTokens, u.CompletionTokens, u.Cached(), cost, failed, note); err != nil {
		b.a.Log.Error("保存 AI 用量失败", "ledger", b.id, "err", err)
	}
}

// maxOutput 是每一次调用最多输出多少 token（思考也算在内）。正常的一次调用用不到它的三分之一，
// 只用来挡住偶尔失控的输出：出现过一份洞察“想”了 6 万多 token 的情况。
const maxOutput = 16000

func (e *toolEnv) runner(c *llm.Client, _ *bill, onTool func(string, string, bool)) *llm.Agent {
	defs := toolDefs()
	hasGA := slices.ContainsFunc(e.sites, func(s store.Site) bool { return !s.Demo && s.GAProperty != "" })
	hasGSC := slices.ContainsFunc(e.sites, func(s store.Site) bool { return !s.Demo && s.GSCSite != "" })
	hs := e.handlers()
	defs = slices.DeleteFunc(defs, func(t llm.Tool) bool {
		n := t.Function.Name
		if n == "ga_report" && !hasGA || n == "gsc_query" && !hasGSC {
			delete(hs, n)
			return true
		}
		return false
	})
	return &llm.Agent{Client: c, Tools: defs, Handlers: hs, MaxSteps: 6, MaxCalls: 5, MaxOutput: maxOutput, OnTool: onTool}
}

const basePrompt = `你帮站长解读网站统计，用中文回答。只引用本次的日期、数据和对象，原样保留 [[S1]] 等编号。先说影响最大的变化和证据，再给能验证的下一步。比较需注明对比期；缺失不能算零，近似人数不能当作去重总人数。百分点和比例直接按已给数值写（不要把小数当百分数再缩放），没有异常或证据时可以少写或不给建议；相关性不能证明原因，推测要标明。`

const systemPrompt = basePrompt + `需要补查时才调工具，只查询回答所缺的维度；工具的 site_id 填 S 后的数字；过滤值用同维度的对象编号，渠道和设备也可直接用已显示的名称。`

// finishCtx 专门用来把任务结果写回数据库。任务自己的 ctx 这时可能已经超时或被取消，
// 再用它写会立刻失败，记录就一直停在“进行中”（问答会因此拒绝后面所有的新问题）。
// 保留任务所属用户和自动报告范围，只解除原超时和取消信号。
func finishCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// recovered 在后台任务的 defer 里调用：任务里出现 panic 时记下日志并返回 true，由调用方把记录标成失败。
// 后台 goroutine 没有 HTTP 那层 recover，不接住的话一次 panic 会让整个进程退出。
func (a *Agent) recovered(task string, v any) bool {
	if v == nil {
		return false
	}
	a.Log.Error("后台任务出错", "task", task, "panic", v, "stack", string(debug.Stack()))
	return true
}

// A brief needs one model call. Evidence fields are references: the user sees
// the measured line from the application, never a model's transcription.
type briefFact struct {
	prompt   string // The only field sent to the model.
	detail   string // Local, exact evidence, including labels omitted from the prompt.
	card     InsightItem
	priority int
}

type factLines []briefFact

func (f factLines) lookup(ref string) *briefFact {
	s := strings.TrimSpace(ref)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	s = strings.TrimSpace(s)
	if len(s) > 0 && (s[0] == 'E' || s[0] == 'e') {
		s = s[1:]
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return nil
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil || n < 1 || n > len(f) {
		return nil
	}
	return &f[n-1]
}

func brief[T any](ctx context.Context, c *llm.Client, lines factLines, task string, validate func(*T) string) (T, llm.Usage, bool, error) {
	var out T
	var req strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&req, "E%d %s\n", i+1, line.prompt)
	}
	if len(lines) == 0 {
		return out, llm.Usage{}, false, nil
	}
	facts := req.String()
	resp, err := c.Chat(ctx, llm.Request{Messages: []llm.Message{{Role: "system", Content: basePrompt}, {Role: "user", Content: facts + task}}, MaxTokens: maxOutput, Temperature: 0.3})
	res := llm.RunResult{}
	ok := false
	if resp != nil {
		res.Content, res.FinishReason, res.Usage = resp.Message.Content, resp.FinishReason, resp.Usage
		if resp.FinishReason == "content_filter" {
			err = llm.ErrContentFilter
		}
	}
	if err == nil {
		out, ok = parseOrRepairWith(ctx, c, &res, task, facts, validate)
	}
	if errors.Is(err, llm.ErrContentFilter) {
		if c != nil && c.Log != nil {
			c.Log.Warn("AI 简报内容被拦截", "model", c.Model, "finish_reason", res.FinishReason, "raw", logClip(res.Content, 400))
		}
		err = nil
	}
	return out, res.Usage, ok, err
}

func logClip(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// Malformed output gets one retry using the allowlisted evidence and schema.
func parseOrRepair[T any](ctx context.Context, c *llm.Client, res *llm.RunResult, format, facts string, valid func(T) bool) (T, bool) {
	return parseOrRepairWith(ctx, c, res, format, facts, func(x *T) string {
		if valid(*x) {
			return ""
		}
		return "未通过校验"
	})
}

func parseOrRepairWith[T any](ctx context.Context, c *llm.Client, res *llm.RunResult, format, facts string, validate func(*T) string) (T, bool) {
	warn := func(stage, reason, finish, raw string, err error) {
		if c == nil || c.Log == nil {
			return
		}
		args := []any{"model", c.Model, "stage", stage, "reason", reason}
		if finish != "" {
			args = append(args, "finish_reason", finish)
		}
		if err != nil {
			args = append(args, "err", err.Error())
		}
		args = append(args, "raw", logClip(raw, 400))
		c.Log.Warn("AI 输出未通过解析或校验", args...)
	}
	// 只给出固定的纠错指令，不把原文、校验日志或本地还原的对象发回模型。
	hint := "上次回答不是可解析的 JSON。请只输出一个符合格式的 JSON 对象。"
	check := func(stage, raw, finish string) (T, bool) {
		var out T
		if err := llm.ExtractJSON(raw, &out); err != nil {
			warn(stage, "json", finish, raw, err)
			return out, false
		}
		if reason := validate(&out); reason != "" {
			warn(stage, "valid", finish, raw, errors.New(reason))
			hint = "上次回答缺少必填内容或格式不合规。请按要求重新生成。"
			if _, insight := any(out).(InsightContent); insight {
				hint = insightRepairHint(reason)
			}
			if _, report := any(out).(ReportContent); report && reason == "报告堆砌数字" {
				hint = "上次把数据逐项抄到了正文。重新写成站长能快速读完的分析。标题、导语、正文和建议全部用自然语言，省略日期、数值和百分比。说清变化意味着什么、下一步要验证什么。用 basis 列出支持判断的证据编号。"
			}
			return out, false
		}
		return out, true
	}
	if out, ok := check("initial", res.Content, res.FinishReason); ok {
		return out, true
	}
	var zero T
	if len(res.ToolResults) > 0 {
		facts += "\n补充查询：\n" + strings.Join(res.ToolResults, "\n")
	}
	resp, err := c.Chat(ctx, llm.Request{Thinking: c.Light, MaxTokens: maxOutput, Messages: []llm.Message{
		{Role: "system", Content: "把给定的统计证据整理成指定的 JSON 格式。只选择必要的指标，引用时保留原数值、单位和完整的 [[S1]]、[[P1]]、[[Q1]]、[[D1]] 等编号。不得编造数据或改写编号，区分事实和推测。只输出 JSON。"},
		{Role: "user", Content: "格式要求：\n" + format + "\n\n已核实的证据：\n" + facts + "\n" + hint},
	}})
	if resp != nil {
		res.Usage.Add(resp.Usage)
	}
	if err != nil {
		warn("repair", "chat", "", "", err)
		return zero, false
	}
	if resp == nil || resp.FinishReason == "content_filter" {
		finish, raw := "", ""
		if resp != nil {
			finish, raw = resp.FinishReason, resp.Message.Content
		}
		warn("repair", "content_filter", finish, raw, nil)
		return zero, false
	}
	if fixed, ok := check("repair", resp.Message.Content, resp.FinishReason); ok {
		return fixed, true
	}
	return zero, false
}

const errInternal = "内部出错了，请重试；如果反复出现，请查看服务日志"

// humanTrace 把工具调用变成“正在查什么”的中文短句。
func humanTrace(name, trace string) string {
	switch name {
	case "site_overview":
		return "读取核心数字"
	case "daily_metric":
		return "查看每天的变化"
	case "daily_breakdown":
		return "按维度查看每天的变化"
	case "breakdown":
		if i := strings.Index(trace, "拆分 "); i >= 0 {
			rest := trace[i+len("拆分 "):]
			dim := strings.Fields(rest)
			if len(dim) > 0 {
				return "按" + map[string]string{"pages": "页面", "landing": "入口页", "channels": "渠道", "sources": "来源网站", "countries": "国家",
					"devices": "设备", "browsers": "浏览器", "queries": "搜索词", "search_pages": "搜索页面"}[dim[0]] + "拆分"
			}
		}
		return "拆分数据"
	case "list_signals":
		return "读取需要关注的信号"
	case "ga_report":
		return "实时查询 GA"
	case "gsc_query":
		return "实时查询 Search Console"
	}
	return name
}

// stepTracker 把工具调用实时写成步骤，供页面轮询显示。
type stepTracker struct {
	mu    sync.Mutex
	steps []store.Step
	save  func([]store.Step)
}

func (t *stepTracker) on(name, trace string, done bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !done {
		t.steps = append(t.steps, store.Step{Title: humanTrace(name, trace), Detail: trace})
	} else if n := len(t.steps); n > 0 {
		t.steps[n-1].Done = true
		t.steps[n-1].Detail = trace
	}
	if t.save != nil {
		t.save(append([]store.Step(nil), t.steps...))
	}
}

func (t *stepTracker) snapshot() []store.Step {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]store.Step(nil), t.steps...)
}

func joinTrace(lines []string) string { return strings.Join(lines, "\n") }

// rangeText 给提示词用的日期描述。
func rangeText(r period.Range) string {
	if r.Compare == period.CompareWeek {
		return fmt.Sprintf("本期 %s，对比上周同一天 %s", period.D(r.Start), period.D(r.PrevStart))
	}
	return fmt.Sprintf("本期 %s ~ %s，对比上期 %s ~ %s", period.D(r.Start), period.D(r.End), period.D(r.PrevStart), period.D(r.PrevEnd))
}

// bg 给后台 goroutine 用：不跟着请求结束而取消，但带上同一个用户。
func bg(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(store.WithUser(context.Background(), store.UserID(ctx)), 6*time.Minute)
}
