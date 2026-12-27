package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pingoo/internal/llm"
	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/secret"
	"pingoo/internal/store"
	"pingoo/internal/syncer"
	"pingoo/internal/testdb"
)

// Inspect the actual provider requests, including a tool round and a format
// retry. Use a second site under the same owner to exercise task-level scope.
func TestPrivateModelRequests(t *testing.T) {
	pool := testdb.Open(t)
	uid := testdb.User(t, pool, "owner@example.test")
	ctx := store.WithUser(context.Background(), uid)
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sy := syncer.New(st, log)
	a := New(st, metrics.New(st, sy, log), sy, log)
	const secretText = "DO_NOT_SEND_"
	id, err := st.CreateSite(ctx, store.Site{Name: secretText + "site", Domain: secretText + "domain", Description: secretText + "background", Timezone: "UTC"})
	must(err)
	other, err := st.CreateSite(ctx, store.Site{Name: secretText + "other", Timezone: "UTC"})
	must(err)
	s, err := st.Site(ctx, id)
	must(err)
	r := period.Resolve("d7", time.Now(), time.UTC)
	exec := func(sql string, args ...any) { _, err := pool.Exec(ctx, sql, args...); must(err) }
	exec(`INSERT INTO ga_daily(site_id,date,active_users,page_views) SELECT $1,d,10,50 FROM generate_series($2::date,$3::date,'1 day') d`, id, r.PrevStart, r.End)
	exec(`INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES ($1,$2,9876543,9876543)`, other, r.End)
	path := "/" + secretText + "page"
	exec(`INSERT INTO ga_daily_pages(site_id,date,path,title,page_views) VALUES ($1,$2,$3,$4,170)`, id, r.End, path, secretText+"title")
	exec(`INSERT INTO gsc_daily(site_id,date,clicks,impressions) VALUES ($1,$2,13,91)`, id, r.End)
	exec(`INSERT INTO gsc_daily_queries(site_id,date,query,page,path,clicks,impressions) VALUES ($1,$2,$3,$4,$4,13,91)`, id, r.End, secretText+"query", path)
	exec(`INSERT INTO ga_daily_sources(site_id,date,channel,source,medium,campaign,sessions) VALUES ($1,$2,'Organic Search',$3,'organic','',37)`, id, r.End, secretText+"source")
	exec(`INSERT INTO ga_daily_landing(site_id,date,path,channel,source,sessions) VALUES ($1,$2,$3,'Organic Search',$4,37)`, id, r.End, path, secretText+"source")
	exec(`INSERT INTO ga_daily_pages(site_id,date,path,title,page_views) VALUES ($1,$2,'/a','首页',1),($3,$2,'/a','更新',1)`, id, r.End, other)
	env, err := a.scope(ctx, nil)
	must(err)
	if plan := env.plan(ctx, "对比「/a」和「/b」", chatPlan{}); plan.Clarify == "" {
		t.Fatalf("missing /b: %+v", plan)
	}
	env, err = a.scope(ctx, &id)
	must(err)
	for _, q := range []string{"分析 /a?q=go&date=2020-01-01", "分析页面「/a?q=go&date=2020-01-01」", "分析页面「/a?q=昨天&sort=ads」", "分析 /a?q=昨天&sort=ads，看看趋势"} {
		p := env.plan(ctx, q, chatPlan{})
		if !p.pathOnly || p.Clarify != "" || p.Range != "d7" || slices.Contains(p.Topics, "ads") || len(p.Objects) != 1 || p.Objects[0].Value != "/a" {
			t.Fatalf("%s: %+v", q, p)
		}
	}
	for _, q := range []string{"有哪些文章该更新了？", "哪些搜索词离首页只差一点？"} {
		if plan := env.plan(ctx, q, chatPlan{}); plan.Clarify != "" || len(plan.Objects) > 0 {
			t.Fatal(plan)
		}
	}
	source := env.member(id, "sources", strings.ToLower(secretText+"source"))
	if data := env.pageFacts(ctx, s, r, path); !strings.Contains(data, source+" 入口访问 37") {
		t.Fatal(data)
	}
	for _, name := range []string{"breakdown", "daily_breakdown"} {
		args := map[string]any{"site_id": 1, "dimension": "sources", "start_date": period.D(r.Start), "end_date": period.D(r.End), "filter": source}
		data, trace, err := env.handlers()[name](ctx, []byte(js(args)))
		must(err)
		if !strings.Contains(data, source) || !strings.Contains(data, ",37") || strings.Contains(trace, source) || !strings.Contains(trace, strings.ToLower(secretText+"source")) {
			t.Fatalf("%s: %s %s", name, data, trace)
		}
		args["dimension"] = "channels"
		args["filter"] = env.member(id, "pages", path)
		if _, _, err := env.handlers()[name](ctx, []byte(js(args))); err == nil {
			t.Error("wrong dimension accepted", name)
		}
		args["filter"] = "自然搜索"
		data, _, err = env.handlers()[name](ctx, []byte(js(args)))
		must(err)
		if !strings.Contains(data, ",37") {
			t.Fatal(data)
		}
	}
	exec(`INSERT INTO gsc_daily(site_id,date,clicks,impressions) VALUES ($1,$2,131,910)`, other, r.End.AddDate(0, 0, -3))
	exec(`INSERT INTO gsc_daily_queries(site_id,date,query,page,path,clicks,impressions) VALUES ($1,$2,'seo',$3,$3,131,910)`, other, r.End.AddDate(0, 0, -3), path)
	env, err = a.scope(ctx, &other)
	must(err)
	plan := env.plan(ctx, "昨天搜索词「seo」为什么没流量", chatPlan{})
	if plan.Clarify != "" || len(plan.Objects) != 1 {
		t.Fatal(plan)
	}
	if data := env.chatFacts(ctx, plan); !strings.Contains(data, "暂无搜索数据") || strings.Contains(data, "131") {
		t.Fatal(data)
	}
	exec(`UPDATE ga_daily SET ad_impressions=3,ad_revenue=10 WHERE site_id=$1`, other)
	key := fmt.Sprintf("totals:%d:%s:%s:%s:%s", other, r.Key, period.D(r.Start), period.D(r.End), period.D(r.PrevStart))
	st.CacheSet(ctx, key, map[string]metrics.Totals{"Cur": {PV: 200}, "Prev": {PV: 100}}, time.Minute)
	if data := env.overview(ctx, 1, r, "ads"); !strings.Contains(data, "浏览量：200，上期 100") || !strings.Contains(data, "对比期覆盖 0/7 天") {
		t.Fatal(data)
	}
	must(st.UpsertSignal(ctx, store.Signal{SiteID: id, Kind: "rank_drop", Severity: "warn", Title: secretText + "alert", Evidence: map[string]any{"query": secretText + "query", "short": secretText + "short", "from": 3, "to": 7}, EventDate: r.End}, "signal"))
	must(st.UpsertSignal(ctx, store.Signal{SiteID: id, Kind: "low_ctr", Severity: "chance", Title: secretText + "ctr", Evidence: map[string]any{"query": secretText + "word", "path": "/a"}, EventDate: r.End}, "ctr"))
	exec(`UPDATE ga_daily_pages SET title=' (not set) ' WHERE site_id=$1 AND path='/a' `, id)
	must(st.AddNote(ctx, store.Note{SiteID: &id, Source: "chat", SourceID: 1, Title: secretText + "note", Content: secretText + "body"}))
	var mode atomic.Value
	mode.Store("insight")
	exec("INSERT INTO ga_daily_pages(site_id,date,path,title,page_views) SELECT $1,d,'/other','Other',2 FROM generate_series($2::date,$3::date,'1 day') d", id, r.PrevStart, r.End)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, h *http.Request) {
		body, err := io.ReadAll(h.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(strings.ToUpper(string(body)), secretText) || strings.Contains(string(body), "9876543") {
			t.Error("private input or second site data reached provider")
		}
		n := calls.Add(1)
		var req struct {
			MaxTokens int `json:"max_tokens"`
			Messages  []llm.Message
			Tools     []llm.Tool
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
			return
		}
		if req.MaxTokens != maxOutput {
			t.Errorf("output budget %d", req.MaxTokens)
		}
		reason := "stop"
		msg := llm.Message{Role: "assistant"}
		switch mode.Load().(string) {
		case "insight":
			if len(req.Tools) > 0 {
				t.Error("insight advertised tools")
			}
			if n == 1 {
				msg.Content = secretText + "untrusted_provider_output"
			} else {
				if !strings.Contains(string(body), "[[P") {
					t.Error("repair lost page evidence")
				}
				for _, line := range strings.Split(req.Messages[1].Content, "\n") {
					if strings.Contains(line, "[[P") && strings.Contains(line, "170") {
						msg.Content = fmt.Sprintf(`{"headline":"[[S1]]","lede":"本期有页面开始获得浏览。","items":[{"title":"整体走势平稳 / 昨天","evidence":"%s","query":"untrusted"}]}`, strings.Fields(line)[0])
						break
					}
				}
			}
		case "invalid-lede":
			msg.Content = `{"headline":"访客增长","lede":" "}`
		case "valid-insight":
			msg.Content = `{"headline":"S1近 7 天访客增长 20%，搜索点击量下降 10%","lede":"[S1]近 7 天有 20 位访客、100 次浏览和 10 次搜索点击。\n检查主要页面和搜索词的变化。"}`
		case "card":
			switch n {
			case 1:
				if !strings.Contains(string(body), "页面浏览量：170") || !strings.Contains(string(body), period.D(r.Start)) {
					t.Error("card lost page or dates")
				}
				reason = "tool_calls"
				call := llm.ToolCall{ID: "metric", Type: "function"}
				call.Function.Name = "daily_metric"
				call.Function.Arguments = fmt.Sprintf(`{"site_id":1,"metric":"page_views","start_date":"%s","end_date":"%s"}`, period.D(r.Start), period.D(r.End))
				msg.ToolCalls = []llm.ToolCall{call}
			case 2:
				msg.Content = secretText + "bad_json"
			case 3:
				if !strings.Contains(string(body), period.D(r.End)+",50") || !strings.Contains(string(body), "date,page_views") || len(req.Tools) > 0 {
					t.Error("repair lost tool results")
				}
				msg.Content = `{"conclusion":"完成"}`
			}
		case "single-report":
			msg.Content = `{"title":"周报","stories":[{"basis":"E2","title":"变化"}],"next":[{"text":"检查"}]}`
		case "report", "diagnose", "blocked-insight":
			reason = "content_filter"
		case "chat":
			if n == 1 {
				if !strings.Contains(string(body), "[[P") || !strings.Contains(string(body), "170") {
					t.Error("missing selected page evidence")
				}
				reason = "tool_calls"
				args := fmt.Sprintf(`{"site_id":2,"dimension":"pages","start_date":"%s","end_date":"%s"}`, period.D(r.Start), period.D(r.End))
				call := llm.ToolCall{ID: "c", Type: "function"}
				call.Function.Name = "breakdown"
				call.Function.Arguments = args
				pages := call
				pages.ID = "pages"
				pages.Function.Arguments = strings.Replace(args, `"site_id":2`, `"site_id":1`, 1)
				queries := pages
				queries.ID = "queries"
				queries.Function.Arguments = strings.Replace(pages.Function.Arguments, `"pages"`, `"queries"`, 1)
				msg.ToolCalls = []llm.ToolCall{pages, queries, call}
			} else {
				if len(req.Messages) < 3 || !strings.Contains(req.Messages[len(req.Messages)-3].Content, "[[P") || !strings.Contains(req.Messages[len(req.Messages)-2].Content, "[[Q") {
					t.Error("allowed tools did not return anonymous page and query evidence")
				}
				if req.Messages[len(req.Messages)-1].Role != "tool" || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "无法取得") {
					t.Error("out-of-scope tool did not fail closed")
				}
				msg.Content = "[[S1]] 的 [[P1]]"
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": reason}}, "usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 12}})
	}))
	defer provider.Close()
	_, err = st.SaveModel(ctx, store.AIModel{Name: "fixture", Model: "fixture", BaseURL: provider.URL, Enabled: true, IsDefault: true, PriceIn: 1, PriceOut: 2, Multiplier: 1})
	must(err)
	_, err = a.GenerateInsight(ctx, &s, r)
	must(err)
	ins, err := st.LatestInsight(ctx, &id, r.Key)
	must(err)
	if calls.Load() != 2 || !strings.Contains(string(ins.Content), s.Name) {
		t.Fatalf("expected one repair and local site name: %s", ins.Content)
	}
	var rendered InsightContent
	must(json.Unmarshal(ins.Content, &rendered))
	if len(rendered.Items) != 1 || rendered.Items[0].Path != path || rendered.Items[0].Title != secretText+"title" || rendered.Items[0].Query != "" {
		t.Fatal(rendered)
	}
	mode.Store("blocked-insight")
	calls.Store(0)
	_, err = a.GenerateInsight(ctx, &s, r)
	if !errors.Is(err, ErrInsightFallback) {
		t.Fatalf("filtered model: %v", err)
	}
	local, err := st.LatestInsight(ctx, &id, r.Key)
	must(err)
	var summary InsightContent
	must(json.Unmarshal(local.Content, &summary))
	if calls.Load() != 1 || local.Model != localModel || summary.Headline == localSummary || len(summary.Details) == 0 || strings.Contains(summary.Lede, "上期 0") || strings.Contains(string(local.Content), `\"from\"`) || len(summary.Items) > 2 {
		t.Fatalf("local fallback: %+v", summary)
	}
	var refunded int
	must(pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE kind='insight' AND failed AND prompt_tokens=120 AND NOT pending`).Scan(&refunded))
	if refunded != 1 {
		t.Fatal("insight fallback did not refund reservation")
	}
	if local.Status != "error" || !local.HasSummary() || st.InsightFailStreak(ctx, &id, r.Key) != 1 {
		t.Fatalf("filtered result did not count toward retry limit: %s", local.Status)
	}
	env, err = a.scope(ctx, &id)
	must(err)
	facts := env.briefFacts(ctx, r)
	var ref string
	for i, line := range facts.lines {
		if line.card.Query == secretText+"word" {
			ref = fmt.Sprintf("E%d", i+1)
		}
	}
	ctr := env.presentInsight(facts, InsightContent{Items: []InsightItem{{Evidence: ref}}}, true)
	if len(ctr.Items) != 1 || ctr.Items[0].Title != "/a" || !strings.Contains(ctr.Items[0].Evidence, secretText+"word") || strings.Contains(js(ctr), "(not set)") {
		t.Fatalf("query and page should be restored locally: %+v", ctr)
	}
	mode.Store("invalid-lede")
	calls.Store(0)
	_, err = a.GenerateInsight(ctx, &s, r)
	if !errors.Is(err, ErrInsightFallback) || calls.Load() != 2 || st.InsightFailStreak(ctx, &id, r.Key) != 2 {
		t.Fatalf("invalid introduction: %v, attempts=%d", err, calls.Load())
	}
	must(pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE kind='insight' AND failed AND prompt_tokens=240 AND NOT pending`).Scan(&refunded))
	if refunded != 1 {
		t.Fatal("failed introduction repair should be free")
	}
	mode.Store("valid-insight")
	used := st.UserAIUsed(ctx, uid, st.MonthStart(ctx))
	calls.Store(0)
	_, err = a.GenerateInsight(ctx, &s, r)
	must(err)
	saved, err := st.LatestInsight(ctx, &id, r.Key)
	must(err)
	must(json.Unmarshal(saved.Content, &rendered))
	if calls.Load() != 1 || st.InsightFailStreak(ctx, &id, r.Key) != 0 || st.UserAIUsed(ctx, uid, st.MonthStart(ctx)) != used+1 ||
		!strings.HasPrefix(rendered.Headline, s.Name+"近") || !strings.HasPrefix(rendered.Lede, s.Name+"近") ||
		!strings.Contains(rendered.Lede, "100 次浏览和 10 次搜索点击。\n检查") {
		t.Fatal("detailed insight should be saved in full, billed once and reset the failure streak")
	}
	mode.Store("report")
	calls.Store(0)
	rid, err := a.GenerateReport(ctx, &id, "weekly", r.Start, r.End, "brief")
	must(err)
	rep, err := st.Report(ctx, rid)
	must(err)
	if rep.Status != "done" || calls.Load() != 1 || !strings.Contains(string(rep.Content), localSummary) || !strings.Contains(string(rep.Content), secretText+"body") {
		t.Fatalf("report fallback: %s", rep.Content)
	}
	mode.Store("diagnose")
	calls.Store(0)
	did, err := a.StartDiagnosis(ctx, s, secretText+"title", secretText+"question", map[string]any{"path": path, "range": period.CustomKey(r.Start, r.End)})
	must(err)
	wait := func(check func() bool) {
		t.Helper()
		for until := time.Now().Add(10 * time.Second); time.Now().Before(until); {
			if check() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("task timed out")
	}
	wait(func() bool { d, err := st.Diagnosis(ctx, did); return err == nil && d.Status != "running" })
	d, err := st.Diagnosis(ctx, did)
	must(err)
	if d.Status != "done" || !strings.Contains(string(d.Result), "170") || calls.Load() != 1 {
		t.Fatalf("diagnosis fallback: %+v", d)
	}
	var refunds int
	must(pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE kind IN ('diagnose','report') AND failed AND prompt_tokens=120 AND NOT pending`).Scan(&refunds))
	if refunds != 2 {
		t.Fatal("filtered calls should record usage and refund both holds")
	}
	mode.Store("card")
	calls.Store(0)
	if _, err := a.StartDiagnosis(ctx, s, "", "", map[string]any{"insight_id": ins.ID, "item": 1}); err == nil {
		t.Fatal("missing card accepted")
	}
	did2, err := a.StartDiagnosis(ctx, s, "", "", map[string]any{"insight_id": ins.ID, "item": 0})
	must(err)
	wait(func() bool { d, err := st.Diagnosis(ctx, did2); return err == nil && d.Status != "running" })
	d, err = st.Diagnosis(ctx, did2)
	must(err)
	if calls.Load() != 3 || !strings.Contains(string(d.Result), "完成") {
		t.Fatalf("card diagnosis %+v", d)
	}
	mode.Store("single-report")
	rid, err = a.GenerateReport(ctx, &id, "weekly", r.Start.AddDate(0, 0, -7), r.End.AddDate(0, 0, -7), "detailed")
	must(err)
	rep, err = st.Report(ctx, rid)
	must(err)
	var content ReportContent
	must(json.Unmarshal(rep.Content, &content))
	if len(content.Next) != 1 || len(content.Stories) != 1 || content.Next[0].SiteID != id || content.Stories[0].SiteID != id {
		t.Fatal(content)
	}
	mode.Store("chat")
	calls.Store(0)
	cid, err := st.CreateConversation(ctx, &id, "test")
	must(err)
	conv, err := st.Conversation(ctx, cid)
	must(err)
	mid, err := st.AddMessage(ctx, store.Message{ConversationID: cid, Role: "assistant", Content: secretText + "history"})
	must(err)
	exec(`UPDATE messages SET tool_log='[{"role":"tool","content":"DO_NOT_SEND_legacy"}]' WHERE id=$1`, mid)
	_, err = st.AddMessage(ctx, store.Message{ConversationID: cid, Role: "user", Content: "分析页面「" + path + "?q=go」的变化，" + secretText + "email@example.test"})
	must(err)
	mid, err = st.AddMessage(ctx, store.Message{ConversationID: cid, Role: "assistant", Status: "running"})
	must(err)
	a.Answer(ctx, conv, mid)
	wait(func() bool { m, err := st.Message(ctx, mid); return err == nil && m.Status != "running" })
	m, err := st.Message(ctx, mid)
	must(err)
	if calls.Load() != 2 || !strings.Contains(m.Content, path) || !strings.Contains(m.Content, s.Name) || !strings.Contains(m.Content, "按路径汇总") {
		t.Fatalf("chat references: %+v", m)
	}
}

func TestDemoInsightSiteTimezones(t *testing.T) {
	pool := testdb.Open(t)
	ctx := store.WithUser(context.Background(), testdb.User(t, pool, "demo@example.test"))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New(st, syncer.New(st, log), log)
	// Same local time, exactly one calendar day apart year-round.
	sites := []store.Site{{Name: "West", Timezone: "Pacific/Honolulu", Demo: true}, {Name: "East", Timezone: "Pacific/Kiritimati", Demo: true}}
	for i := range sites {
		id, err := st.CreateSite(ctx, sites[i])
		if err != nil {
			t.Fatal(err)
		}
		sites[i].ID = id
	}
	if err := DemoExamples(ctx, st, m, sites); err != nil {
		t.Fatal(err)
	}
	west, err := st.LatestInsight(ctx, &sites[0].ID, "yesterday")
	if err != nil {
		t.Fatal(err)
	}
	east, err := st.LatestInsight(ctx, &sites[1].ID, "yesterday")
	if err != nil {
		t.Fatal(err)
	}
	if !east.PeriodStart.Equal(west.PeriodStart.AddDate(0, 0, 1)) || !east.PeriodEnd.Equal(west.PeriodEnd.AddDate(0, 0, 1)) {
		t.Fatalf("expected site-local example windows, got %v and %v", west.PeriodEnd, east.PeriodEnd)
	}
}

func TestDetailCoverageGuardsEvidenceAndHighlights(t *testing.T) {
	pool := testdb.Open(t)
	ctx := store.WithUser(context.Background(), testdb.User(t, pool, "detail-cov@example.test"))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New(st, syncer.New(st, log), log)
	a := &Agent{Store: st, M: m, Log: log}
	id, err := st.CreateSite(ctx, store.Site{Name: "明细裁剪站", Timezone: "UTC"})
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(err)
	end := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	r := period.Custom(end.AddDate(0, 0, -27), end)
	// ga_daily 有完整 56 天（本期 28 + 对比期 28），但 ga_daily_pages / ga_daily_landing 只有 32 天（本期 28 + 对比期 4）。
	for i := 0; i < 56; i++ {
		d := end.AddDate(0, 0, -i)
		_, err = pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
			VALUES($1,$2,20,10,10,20,15,12,100)`, id, d)
		must(err)
	}
	for i := 0; i < 32; i++ {
		d := end.AddDate(0, 0, -i)
		_, err = pool.Exec(ctx, `INSERT INTO ga_daily_pages(site_id,date,path,title,page_views,users,engagement_seconds)
			VALUES($1,$2,'/stable','文章',12,10,100)`, id, d)
		must(err)
		_, err = pool.Exec(ctx, `INSERT INTO ga_daily_landing(site_id,date,path,channel,source,sessions,engaged_sessions,page_views)
			VALUES($1,$2,'/stable','Organic Search','google',8,6,80)`, id, d)
		must(err)
	}
	env, err := a.scope(ctx, &id)
	must(err)
	site := env.sites[0]

	facts := env.pageFacts(ctx, site, r, "/stable")
	if strings.Contains(facts, "+600") || !strings.Contains(facts, "对比期覆盖 4/28 天") {
		t.Fatalf("pageFacts should detect truncated detail baseline instead of fake growth: %s", facts)
	}

	bdOut, _, err := env.breakdown(ctx, []byte(fmt.Sprintf(`{"site_id":1,"dimension":"pages","start_date":%q,"end_date":%q}`, period.D(r.Start), period.D(r.End))))
	must(err)
	if strings.Contains(bdOut, "prev_page_views") || !strings.Contains(bdOut, "对比期明细 4/28 天") {
		t.Fatalf("breakdown should hide prev_page_views on incomplete detail baseline: %s", bdOut)
	}

	var d briefing
	cur, prev := m.Totals(ctx, site, r)
	env.highlights(ctx, &d, siteStats{n: 1, r: r, cur: cur, prev: prev, c: 28, p: 28})
	for _, ln := range d.lines {
		if strings.Contains(ln.prompt, "336") || strings.Contains(ln.prompt, "+600") {
			t.Fatalf("highlights should not compute fake page growth on incomplete detail baseline: %+v", ln)
		}
	}
}

func TestSearchEvidenceWindowAndNearTopCard(t *testing.T) {
	pool := testdb.Open(t)
	ctx := store.WithUser(context.Background(), testdb.User(t, pool, "gsc-evidence@example.test"))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &Agent{Store: st, M: metrics.New(st, syncer.New(st, log), log), Log: log}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	id, err := st.CreateSite(ctx, store.Site{Name: "搜索测试", GSCSite: "sc-domain:example.test", Timezone: "UTC"})
	must(err)
	env, err := a.scope(ctx, &id)
	must(err)
	site := env.sites[0]
	r := period.Resolve("d7", time.Now(), time.UTC)
	last := r.End.AddDate(0, 0, -1)
	const query = "private-keyword"
	_, err = pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr)
		SELECT $1,d,10,100,900 FROM generate_series($2::date,$3::date,'1 day') d`, id, r.PrevStart, last)
	must(err)
	_, err = pool.Exec(ctx, `INSERT INTO gsc_daily_pages(site_id,date,page,path,clicks,impressions,pos_x_impr)
		SELECT site_id,date,'/p','/p',clicks,impressions,pos_x_impr FROM gsc_daily WHERE site_id=$1`, id)
	must(err)
	_, err = pool.Exec(ctx, `INSERT INTO gsc_daily_queries(site_id,date,query,page,path,clicks,impressions,pos_x_impr)
		SELECT site_id,date,$2,page,path,clicks,impressions,pos_x_impr FROM gsc_daily_pages WHERE site_id=$1`, id, query)
	must(err)
	must(st.UpsertSignal(ctx, store.Signal{SiteID: id, Kind: "near_top", Severity: "chance", Title: "差一点上首页", EventDate: last, Evidence: map[string]any{"query": query, "path": "/p"}}, "near"))
	fixed := period.Resolve(period.CustomKey(r.Start, r.End), time.Now(), time.UTC)
	for name, facts := range map[string]string{
		"overview": env.overview(ctx, 1, fixed, "search"),
		"page":     env.pageFacts(ctx, site, fixed, "/p"),
		"queries":  env.searchFacts(ctx, site, fixed, "top"),
	} {
		if !strings.Contains(facts, "6/7 天") || strings.Contains(facts, "上期 60") || strings.Contains(facts, query) {
			t.Errorf("%s 错误比较或泄露原词 %s", name, facts)
		}
	}
	for _, dim := range []string{"queries", "search_pages"} {
		raw := []byte(fmt.Sprintf(`{"site_id":1,"dimension":%q,"start_date":%q,"end_date":%q}`, dim, period.D(r.Start), period.D(r.End)))
		out, _, err := env.breakdown(ctx, raw)
		must(err)
		daily, _, err := env.dailyBreakdown(ctx, raw)
		must(err)
		if strings.Contains(out, "prev_clicks") || !strings.Contains(out, "本期明细 6/7 天") || !strings.Contains(daily, "本期明细 6/7 天") {
			t.Errorf("%s 未按固定窗口标记覆盖缺口 %s %s", dim, out, daily)
		}
	}
	d := env.briefFacts(ctx, fixed)
	var foundCard, foundGap bool
	for _, line := range d.lines {
		if strings.Contains(line.prompt, query) {
			t.Fatal("发送给模型的证据含原始搜索词")
		}
		if strings.Contains(line.prompt, "Google 搜索点击") && strings.Contains(line.prompt, "覆盖 6/7 天") {
			foundGap = true
		}
		if line.card.SignalID != 0 && line.card.Path == "/p" && strings.Contains(line.card.Evidence, "搜索词「"+query+"」") {
			foundCard = true
		}
	}
	if !foundCard || !foundGap {
		t.Fatalf("缺少搜索词卡片或同步缺口 %+v", d.lines)
	}
	if facts := env.searchFacts(ctx, site, r, "top"); !strings.Contains(facts, "上期 60") {
		t.Fatalf("正常延迟下的预设范围应可比较 %s", facts)
	}
	// 网页可对小时范围回退到最近 7 天，AI 工具必须遵守对话选定的日期。
	today := period.Resolve("today", time.Now(), time.UTC)
	env.windows[id] = today
	raw := []byte(fmt.Sprintf(`{"site_id":1,"dimension":"queries","start_date":%q,"end_date":%q}`, period.D(today.Start), period.D(today.End)))
	out, _, err := env.breakdown(ctx, raw)
	must(err)
	daily, _, err := env.dailyBreakdown(ctx, raw)
	must(err)
	if !strings.Contains(out, "所选时段暂无搜索数据") || !strings.Contains(daily, "所选时段暂无搜索数据") {
		t.Errorf("小时范围不应回退到过去一周 %s %s", out, daily)
	}
}
