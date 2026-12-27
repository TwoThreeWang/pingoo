package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"pingoo/internal/llm"
	"pingoo/internal/store"
)

// fakeAI 依次返回 replies 里的回答，并记下每次请求的内容。
func fakeAI(t *testing.T, replies ...string) (*llm.Client, *atomic.Int32, *[]string) {
	t.Helper()
	var calls atomic.Int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var all []string
		for _, m := range req.Messages {
			all = append(all, m.Content)
		}
		bodies = append(bodies, strings.Join(all, "\n"))
		i := int(calls.Add(1)) - 1
		if i >= len(replies) {
			i = len(replies) - 1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": replies[i]}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
		})
	}))
	t.Cleanup(srv.Close)
	return llm.New(srv.URL, "k", "fake"), &calls, &bodies
}

func TestParseOrRepair(t *testing.T) {
	valid := func(x InsightContent) bool { return x.Headline != "" }
	const format = `{"headline":"一句话标题","lede":"两句话"}`
	ctx := context.Background()

	// 第一次就是合法的 JSON：不多调用
	c, calls, _ := fakeAI(t, "不应该被调用")
	res := &llm.RunResult{Content: "```json\n{\"headline\":\"访客涨了\",\"lede\":\"原因是搜索。\"}\n```"}
	if got, ok := parseOrRepair(ctx, c, res, format, "访客：100，上期 90", valid); !ok || got.Headline != "访客涨了" || calls.Load() != 0 {
		t.Fatalf("合法的回答应该直接解析: ok=%v got=%+v calls=%d", ok, got, calls.Load())
	}

	// 模型用文字回答：让它整理一次，只提交可信证据和格式要求，token 也要记上
	c, calls, bodies := fakeAI(t, `{"headline":"访客涨了 12%","lede":"主要来自搜索。"}`)
	res = &llm.RunResult{Content: "这段时间访客涨了 12%，主要来自搜索。", Usage: llm.Usage{PromptTokens: 1000, CompletionTokens: 50}}
	got, ok := parseOrRepair(ctx, c, res, format, "访客：100，上期 90", valid)
	if !ok || got.Headline != "访客涨了 12%" || calls.Load() != 1 {
		t.Fatalf("文字回答应该被整理成 JSON: ok=%v got=%+v calls=%d", ok, got, calls.Load())
	}
	if b := (*bodies)[0]; strings.Contains(b, "主要来自搜索。") || !strings.Contains(b, "访客：100，上期 90") || !strings.Contains(b, format) {
		t.Errorf("整理请求应只带统计证据和格式要求: %s", b)
	}
	if res.Usage.PromptTokens != 1100 || res.Usage.CompletionTokens != 70 {
		t.Errorf("整理用掉的 token 应该加进用量: %+v", res.Usage)
	}

	// JSON 合法但缺关键字段，也要整理
	c, calls, _ = fakeAI(t, `{"headline":"补上了","lede":"x"}`)
	if got, ok := parseOrRepair(ctx, c, &llm.RunResult{Content: `{"lede":"只有导语"}`}, format, "访客：100，上期 90", valid); !ok || got.Headline != "补上了" || calls.Load() != 1 {
		t.Fatalf("缺关键字段时应该整理: ok=%v got=%+v", ok, got)
	}

	// 整理之后还是不对：只试一次就放弃，返回空值
	c, calls, _ = fakeAI(t, "抱歉，我还是没法输出 JSON。")
	if got, ok := parseOrRepair(ctx, c, &llm.RunResult{Content: "文字回答"}, format, "访客：100，上期 90", valid); ok || got.Headline != "" || calls.Load() != 1 {
		t.Fatalf("整理失败应该返回 false，且只多调用一次: ok=%v got=%+v calls=%d", ok, got, calls.Load())
	}
}

func TestParseOrRepairLogs(t *testing.T) {
	var buf bytes.Buffer
	c, _, _ := fakeAI(t, `{"lede":"x"}`)
	c.Log = slog.New(slog.NewTextHandler(&buf, nil))
	refs := insightRefs{}
	res := &llm.RunResult{Content: "不是 JSON", FinishReason: "stop"}
	if _, ok := parseOrRepairWith(context.Background(), c, res, "fmt", "facts", refs.validate); ok {
		t.Fatal("expected parseOrRepairWith to fail")
	}
	logs := buf.String()
	for _, want := range []string{
		"AI 输出未通过解析或校验",
		"stage=initial",
		"reason=json",
		"stage=repair",
		"reason=valid",
		"finish_reason=stop",
		"headline 为空",
		"不是 JSON",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing %q in logs:\n%s", want, logs)
		}
	}

	buf.Reset()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": ""}, "finish_reason": "safety"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 0},
		})
	}))
	defer srv.Close()
	c2 := llm.New(srv.URL, "k", "fake")
	c2.Log = slog.New(slog.NewTextHandler(&buf, nil))
	_, _, ok, err := brief(context.Background(), c2, factLines{{prompt: "访客 10"}}, "task", refs.validate)
	if ok || err != nil {
		t.Fatalf("expected content_filter brief to return ok=false, err=nil; got ok=%v err=%v", ok, err)
	}
	if logs := buf.String(); !strings.Contains(logs, "AI 简报内容被拦截") || !strings.Contains(logs, "finish_reason=content_filter") {
		t.Fatalf("missing content_filter log:\n%s", logs)
	}
}

func TestOverviewInsightKeepsAllMetrics(t *testing.T) {
	const raw = `{"headline":"9站合计浏览量增长14.1%，[[S6]]贡献最大","lede":"9个可比网站合计浏览量增长14.1%，其中[[S6]]增长14.6%、访客增长4.0%，是主要拉动来源；[[S3]]浏览量下降56.0%，Google搜索点击下降84.1%，需重点关注。","items":[],"todos":[]}`
	e := toolEnv{sites: make([]store.Site, 9)}
	e.sites[5].Name, e.sites[2].Name = "增长站", "回落站"
	d := briefing{}
	d.add("9 个可比网站合计浏览量增长 14.1%")
	d.add("[[S6]] 浏览量增长 14.6%，访客增长 4.0%")
	d.add("[[S3]] 浏览量下降 56.0%，Google搜索点击下降 84.1%")
	c, calls, bodies := fakeAI(t, raw)
	draft, usage, ok, err := brief(context.Background(), c, d.lines, overviewInsightPrompt, d.insightRefs().validate)
	if err != nil || !ok || calls.Load() != 1 || usage.PromptTokens != 100 {
		t.Fatalf("expected one successful call, got %+v usage=%+v calls=%d err=%v", draft, usage, calls.Load(), err)
	}
	out := e.presentInsight(d, draft, false)
	if out.Headline != "9站合计浏览量增长14.1%，增长站贡献最大" || out.Lede != "9个可比网站合计浏览量增长14.1%，其中增长站增长14.6%、访客增长4.0%，是主要拉动来源；回落站浏览量下降56.0%，Google搜索点击下降84.1%，需重点关注。" || len(out.Details) != 3 {
		t.Fatalf("lost scope, reference or metrics: %+v", out)
	}
	for _, private := range []string{"增长站", "回落站", "items", "todos"} {
		if strings.Contains((*bodies)[0], private) {
			t.Errorf("overview request contained %q", private)
		}
	}
}

func TestOverviewBriefKeepsPageAndQueryInDetails(t *testing.T) {
	const summary = `{"headline":"浏览量增长，搜索点击却在下降","lede":"较上期浏览量增长 14%，主要来自[[S1]]。\n\n[[S2]]搜索点击下降 28%。先核对排名下降的搜索词，查看曝光量是否也在下降。"}`
	e := toolEnv{
		sites:  []store.Site{{Name: "甲站"}, {Name: "乙站"}},
		labels: map[string]string{"[[P1]]": "完整的页面标题", "[[Q2]]": "具体搜索词内容"},
	}
	d := briefing{}
	d.add("可比网站合计浏览量增长 14%，[[S1]] 贡献最大，[[P1]] 浏览量增长")
	d.add("[[S2]] 搜索点击下降 28%，[[Q2]] 排名下降")
	c, calls, bodies := fakeAI(t, summary)
	draft, _, ok, err := brief(context.Background(), c, d.lines, overviewInsightPrompt, d.insightRefs().validate)
	if err != nil || !ok || calls.Load() != 1 {
		t.Fatalf("overview: calls=%d, err=%v", calls.Load(), err)
	}
	req := (*bodies)[0]
	if !strings.Contains(req, "省掉日期、总量、前后数值和逐站对比") || strings.Contains(req, "4～6 个") || strings.Contains(req, "150～250") || strings.Contains(siteInsightPrompt, "首页简报") {
		t.Fatal("overview and site writing guidance should be independent")
	}
	out := e.presentInsight(d, draft, false)
	if out.Lede != "较上期浏览量增长 14%，主要来自甲站。\n\n乙站搜索点击下降 28%。先核对排名下降的搜索词，查看曝光量是否也在下降。" {
		t.Fatalf("lost overview paragraphs or site names: %q", out.Lede)
	}
	for ref, label := range e.labels {
		if !strings.Contains(req, ref) || strings.Contains(req, label) || !strings.Contains(strings.Join(out.Details, "\n"), label) {
			t.Errorf("missing evidence or unmasked model input for %s", ref)
		}
	}
}

func TestOverviewVisitorPrompt(t *testing.T) {
	var d briefing
	d.add("8 个网站合计访客 163,087，上期 233,241")
	d.add("[[S1]] 访客 156,746，上期 225,532")
	const reply = `{"headline":"[[S1]]的访客减少，带动整体流量下滑","lede":"这次下滑几乎都来自这个站。先看访客减少集中在哪几天，再查当天的流量来源。"}`
	c, calls, bodies := fakeAI(t, reply)
	draft, _, ok, err := brief(context.Background(), c, d.lines, overviewInsightPrompt, d.insightRefs().validate)
	if !ok || err != nil || calls.Load() != 1 {
		t.Fatalf("overview: calls=%d, err=%v", calls.Load(), err)
	}
	req := (*bodies)[0]
	if !strings.Contains(req, "156,746") || !strings.Contains(req, "163,087") || !strings.Contains(req, "先在心里选一件事") {
		t.Fatal("missing visitor evidence or overview instructions")
	}
	e := toolEnv{sites: []store.Site{{Name: "Moovie"}}}
	out := e.presentInsight(d, draft, false)
	if out.Headline != "Moovie的访客减少，带动整体流量下滑" || out.Lede != draft.Lede {
		t.Fatalf("unexpected summary: %+v", out)
	}
}

func TestOverviewKeepsExpandedReferencesWithoutRetry(t *testing.T) {
	const raw = `{"headline":"[[S3]]搜索流量骤降需优先核查","lede":"[[S3]]的Google搜索点击大幅下滑，且[[P10]]几乎归零、[[Q8]]点击明显减少，是本期最值得关注的变化。建议核查[[Q13]]、[[Q14]]排名下滑是否为持续现象，并确认[[P10]]是否被下线或屏蔽。"}`
	e := toolEnv{sites: make([]store.Site, 3), labels: map[string]string{
		"[[P10]]": "《从搜索曝光到点击转化的详细数据分析指南》：常见问题及案例解析",
		"[[Q8]]":  "搜索点击率分析",
		"[[Q13]]": "搜索引擎曝光下降原因与改善方法详解",
		"[[Q14]]": "网站页面收录状态检查",
	}}
	e.sites[2].Name = "example.test"
	d := briefing{}
	d.add("[[S3]] 搜索点击减少，[[P10]] 浏览量下降，[[Q8]] 点击减少，[[Q13]]、[[Q14]] 排名下滑")
	c, calls, bodies := fakeAI(t, raw)
	draft, usage, ok, err := brief(context.Background(), c, d.lines, overviewInsightPrompt, d.insightRefs().validate)
	if err != nil || !ok || calls.Load() != 1 || usage.PromptTokens != 100 {
		t.Fatalf("unexpected retry or fallback: calls=%d, usage=%+v, err=%v", calls.Load(), usage, err)
	}
	out := e.presentInsight(d, draft, false)
	if utf8.RuneCountInString(out.Lede) != 178 || !strings.HasSuffix(out.Lede, "是否被下线或屏蔽。") ||
		!strings.Contains(out.Headline, e.sites[2].Name) || strings.Contains((*bodies)[0], e.sites[2].Name) {
		t.Fatalf("lost headline, text or privacy: %+v", out)
	}
	for ref, name := range e.labels {
		if strings.Count(out.Lede, name) != strings.Count(raw, ref) || strings.Contains((*bodies)[0], name) {
			t.Errorf("reference %s was lost or sent to the model", ref)
		}
	}
}

func TestOverviewSiteReferenceVariants(t *testing.T) {
	e := toolEnv{sites: make([]store.Site, 6)}
	e.sites[2].Name, e.sites[5].Name = "回落站", "增长站"
	d := briefing{}
	d.add("9个可比网站合计浏览量增长14.1%")
	d.add("[[S6]] 浏览量增长14.6%，[[S3]] 搜索点击下降84.1%")
	const first = `{"headline":"9站合计浏览量增14.1%，但S3搜索点击骤降84.1%","lede":"[[S6]]浏览量增长14.6%。\n\n最值得关注的反差是[[S3]]：搜索点击下降84.1%。"}`
	const second = `{"headline":"9站浏览量增14.1%，[S6]贡献最大，[S3]搜索点击骤降84.1%","lede":"[[S6]]贡献最大。\n\n[S3]搜索点击下降84.1%。"}`
	for _, tc := range []struct {
		name     string
		replies  []string
		headline string
	}{
		{"bare", []string{first}, "9站合计浏览量增14.1%，但回落站搜索点击骤降84.1%"},
		{"single brackets", []string{second}, "9站浏览量增14.1%，增长站贡献最大，回落站搜索点击骤降84.1%"},
		{"unknown then repaired", []string{`{"headline":"S4增长","lede":"查看来源。"}`, second}, "9站浏览量增14.1%，增长站贡献最大，回落站搜索点击骤降84.1%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, calls, bodies := fakeAI(t, tc.replies...)
			draft, usage, ok, err := brief(context.Background(), c, d.lines, overviewInsightPrompt, d.insightRefs().validate)
			if err != nil || !ok || int(calls.Load()) != len(tc.replies) || int(usage.PromptTokens) != len(tc.replies)*100 {
				t.Fatalf("unexpected calls=%d, usage=%+v, ok=%t, err=%v", calls.Load(), usage, ok, err)
			}
			out := e.presentInsight(d, draft, false)
			if out.Headline != tc.headline || !strings.Contains(out.Lede, "回落站") || !strings.Contains(out.Lede, "增长站") {
				t.Fatalf("incorrect presentation: %+v", out)
			}
			for _, body := range *bodies {
				if strings.Contains(body, "回落站") || strings.Contains(body, "增长站") {
					t.Fatal("local site names reached provider")
				}
			}
		})
	}
}

func TestInsightRepairFeedback(t *testing.T) {
	e := toolEnv{sites: []store.Site{{Name: "私有站名"}}}
	d := briefing{}
	d.add("[[S1]] 浏览量 100，访客 20")
	const bad = `{"headline":"  ","lede":"不可回传文本：12345、67890、99999"}`
	const good = `{"headline":"浏览量增长","lede":"建议核对[[S1]]的来源变化。"}`
	c, calls, bodies := fakeAI(t, bad, good)
	out, usage, ok, err := brief(context.Background(), c, d.lines, overviewInsightPrompt, d.insightRefs().validate)
	if err != nil || !ok || calls.Load() != 2 || usage.PromptTokens != 200 || out.Headline != "浏览量增长" {
		t.Fatalf("repair failed: %+v usage=%+v calls=%d err=%v", out, usage, calls.Load(), err)
	}
	retry := (*bodies)[1]
	for _, want := range []string{"缺少 headline", d.lines[0].prompt} {
		if !strings.Contains(retry, want) {
			t.Errorf("missing repair hint or evidence: %q", want)
		}
	}
	for _, unwanted := range []string{"不可回传文本", "12345", "私有站名", "items", "todos"} {
		if strings.Contains(retry, unwanted) {
			t.Errorf("unexpected repair input: %q", unwanted)
		}
	}
	c, calls, bodies = fakeAI(t, `{"headline":"S2浏览量上升","lede":"查看流量来源。"}`, good)
	out, _, ok, err = brief(context.Background(), c, d.lines, siteInsightPrompt, d.insightRefs().validate)
	if err != nil || !ok || calls.Load() != 2 || !strings.Contains((*bodies)[1], "对象编号不合规") ||
		!strings.Contains((*bodies)[1], "items") || !strings.Contains(e.display(out.Lede), "私有站名") {
		t.Errorf("invalid site reference was not corrected: %+v err=%v", out, err)
	}
}

func TestRealSites(t *testing.T) {
	demo1, demo2 := store.Site{ID: 1, Demo: true}, store.Site{ID: 2, Demo: true}
	real1 := store.Site{ID: 3}
	if got := RealSites([]store.Site{demo1, real1, demo2}); len(got) != 1 || got[0].ID != 3 {
		t.Errorf("有真实网站时应该去掉演示网站: %+v", got)
	}
	if got := RealSites([]store.Site{demo1, demo2}); len(got) != 2 {
		t.Errorf("只有演示网站时应该原样返回: %+v", got)
	}
}
