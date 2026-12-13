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
// 只负责发出停止信号：把记录标成“已停止”、结算积分由诊断自己的后台任务收尾时做。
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

// ErrNoCredits 表示积分不够这一次任务的预扣额。
var ErrNoCredits = errors.New("积分不足，充值后才能使用 AI 功能（设置 → AI 与积分）")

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

// bill 是一次 AI 任务的计费：开始时按这类任务的上限预扣积分，结束时按实际用量结算、退回多余，失败全额退回。
type bill struct {
	a      *Agent
	id     int64
	m      store.AIModel
	budget int64 // 这次任务最多付得起多少积分：预扣的 + 预扣后还剩的余额
	done   bool
}

// near 表示用量快到用户付得起的上限了（八成）：该收尾了——不再查数据，用已经查到的直接给结论，
// 剩下两成留给最后一轮回答。余额充足的用户基本碰不到（任务本身最多 10 轮），分析不会被提前打断；
// 只有余额不够继续查的时候才会提前收尾，免得余额被扣成很大的负数。免费模型（价格是 0）永远不会提前收尾。
func (b *bill) near(u llm.Usage) bool {
	if b == nil {
		return false
	}
	used := b.m.RawCost(u.PromptTokens, u.CompletionTokens, u.Cached())
	return used > 0 && used >= 0.8*float64(b.budget)
}

// begin 为当前用户（context 里的用户）开始一次 AI 任务：选模型、检查全站上限、预扣积分。
func (a *Agent) begin(ctx context.Context, kind string) (*llm.Client, *bill, error) {
	uid := store.UserID(ctx)
	m, err := a.Store.ModelFor(ctx, uid)
	if err != nil || m.BaseURL == "" || m.Model == "" {
		return nil, nil, ErrNoAI
	}
	if _, _, over := a.Budget(ctx); over {
		return nil, nil, ErrBudget
	}
	hold := m.Hold(kind)
	id, err := a.Store.Reserve(ctx, uid, kind, m.Name, hold)
	budget := hold
	if u, uerr := a.Store.User(ctx, uid); err == nil && uerr == nil && u.Credits > 0 {
		budget += u.Credits // 预扣之后还剩的余额也付得起
	}
	if errors.Is(err, store.ErrNoCredits) {
		return nil, nil, ErrNoCredits
	}
	if err != nil {
		return nil, nil, err
	}
	c := llm.New(m.BaseURL, m.APIKey, m.Model)
	c.Extra = m.Extra()
	c.Thinking, c.Light = m.Thinking(kind), m.Thinking("repair") // 思考强度按任务类型定
	c.KeepReasoning = m.KeepReasoning()
	c.Log = a.Log
	return c, &bill{a: a, id: id, m: m, budget: budget}, nil
}

// settle 按任务的结果结算：成功照常扣，失败全额退回。ok 表示拿到了能用的结果（例如回答解析成功）。
func (b *bill) settle(u llm.Usage, err error, ok bool) {
	b.finish(u, err != nil || !ok)
}

// finish 结算。failed 为 true 时全额退回（用户不为失败的任务付费）；重复调用只算第一次。
func (b *bill) finish(u llm.Usage, failed bool) { b.close(u, failed, "") }

func (b *bill) close(u llm.Usage, failed bool, note string) {
	if b == nil || b.done {
		return
	}
	b.done = true
	ctx, cancel := finishCtx()
	defer cancel()
	charge := b.m.Cost(u.PromptTokens, u.CompletionTokens, u.Cached())
	switch {
	case failed:
		charge, note = 0, "没有成功，已全额退回"
	case note == "" && u.Estimated:
		note = "接口没有返回用量，按字数估算"
	}
	if err := b.a.Store.Settle(ctx, b.id, u.PromptTokens, u.CompletionTokens, u.Cached(), charge, note); err != nil {
		b.a.Log.Error("结算积分失败", "ledger", b.id, "err", err)
	}
}

// maxOutput 是每一次调用最多输出多少 token（思考也算在内）。正常的一次调用用不到它的三分之一，
// 只用来挡住偶尔失控的输出：出现过一份洞察“想”了 6 万多 token 的情况。
const maxOutput = 16000

func (e *toolEnv) runner(c *llm.Client, b *bill, onTool func(string, string, bool)) *llm.Agent {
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
	return &llm.Agent{Client: c, Tools: defs, Handlers: hs, MaxSteps: 6, MaxCalls: 5, MaxOutput: maxOutput, OnTool: onTool, Budget: b.near}
}

const systemPrompt = `你帮站长解读网站统计，用中文回答。只引用本次的日期、数据和对象，原样保留 [[S1]] 等编号；工具的 site_id 是 S 后的数字。先说影响最大的变化和证据，再给能验证的下一步。比较需注明对比期；缺失不能算零，近似人数不能当作去重总人数。相关性不能证明原因，有推测要标明；没有异常或证据时可以少写或不给建议。只查询回答所缺的维度；过滤值用同维度的对象编号，渠道和设备也可直接用已显示的名称。`

// finishCtx 专门用来把任务结果写回数据库。任务自己的 ctx 这时可能已经超时或被取消，
// 再用它写会立刻失败，记录就一直停在“进行中”（问答会因此拒绝后面所有的新问题）。
func finishCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 15*time.Second)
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
type factLines []string

func (f factLines) text() string { return strings.Join(f, "\n") }
func (f factLines) lookup(ref string) string {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(ref), "E"))
	if err != nil || n < 1 || n > len(f) {
		return ""
	}
	return f[n-1]
}

func brief[T any](ctx context.Context, c *llm.Client, b *bill, factGroups []string, task string, valid func(T) bool) (T, factLines, llm.Usage, bool, error) {
	var out T
	var lines factLines
	var req strings.Builder
	for _, group := range factGroups {
		for _, line := range strings.Split(group, "\n") {
			if line != "" {
				lines = append(lines, line)
				fmt.Fprintf(&req, "E%d %s\n", len(lines), line)
			}
		}
	}
	if len(lines) == 0 {
		b.finish(llm.Usage{}, true)
		return out, factLines{"没有可分析的网站"}, llm.Usage{}, false, nil
	}
	facts := req.String()
	resp, err := c.Chat(ctx, llm.Request{Messages: []llm.Message{{Role: "system", Content: systemPrompt}, {Role: "user", Content: facts + task}}, MaxTokens: maxOutput, Temperature: 0.3})
	res := llm.RunResult{}
	ok := false
	if resp != nil {
		res.Content, res.Usage = resp.Message.Content, resp.Usage
		if resp.FinishReason == "content_filter" {
			err = llm.ErrContentFilter
		}
	}
	if err == nil {
		out, ok = parseOrRepair(ctx, c, &res, task, facts, valid)
	}
	b.settle(res.Usage, err, ok)
	if errors.Is(err, llm.ErrContentFilter) {
		err = nil
	}
	return out, lines, res.Usage, ok, err
}

// Malformed output gets one retry using the allowlisted evidence and schema.
func parseOrRepair[T any](ctx context.Context, c *llm.Client, res *llm.RunResult, format, facts string, valid func(T) bool) (T, bool) {
	var out T
	if llm.ExtractJSON(res.Content, &out) == nil && valid(out) {
		return out, true
	}
	var zero T
	if len(res.ToolResults) > 0 {
		facts += "\n补充查询：\n" + strings.Join(res.ToolResults, "\n")
	}
	resp, err := c.Chat(ctx, llm.Request{Thinking: c.Light, MaxTokens: maxOutput, Messages: []llm.Message{
		{Role: "system", Content: "把给定的统计证据整理成指定的 JSON 格式。只能引用这些证据及编号，区分事实和推测。只输出 JSON。"},
		{Role: "user", Content: "格式要求：\n" + format + "\n\n已核实的证据：\n" + facts},
	}})
	if resp != nil {
		res.Usage.Add(resp.Usage)
	}
	if err != nil || resp.FinishReason == "content_filter" {
		return zero, false
	}
	var fixed T
	if llm.ExtractJSON(resp.Message.Content, &fixed) == nil && valid(fixed) {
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
	return fmt.Sprintf("本期 %s ~ %s，对比上期 %s ~ %s", period.D(r.Start), period.D(r.End), period.D(r.PrevStart), period.D(r.PrevEnd))
}

// bg 给后台 goroutine 用：不跟着请求结束而取消，但带上同一个用户。
func bg(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(store.WithUser(context.Background(), store.UserID(ctx)), 6*time.Minute)
}
