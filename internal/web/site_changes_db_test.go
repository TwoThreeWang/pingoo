package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"pingoo/internal/agent"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

func siteFixture(t *testing.T) (*e2e, context.Context, period.Range) {
	e := newE2E(t)
	uid := e.newUser("audit@example.test")
	ctx := store.WithUser(context.Background(), uid)
	if err := e.st.SetSetting(ctx, store.KeyDefaultTZ, "UTC"); err != nil {
		t.Fatal(err)
	}
	return e, ctx, period.Resolve("d7", time.Now(), time.UTC)
}

func createTestSite(t *testing.T, e *e2e, ctx context.Context, ga, gsc string) store.Site {
	id, err := e.st.CreateSiteWithinLimit(ctx, store.Site{Name: ga + gsc, GAProperty: ga, GSCSite: gsc, Timezone: "UTC"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	x, err := e.st.Site(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func seedVisits(e *e2e, s store.Site, from, to time.Time, n int) {
	e.exec("INSERT INTO ga_daily(site_id,date,active_users,page_views,sessions) SELECT $1,d,$4,$4,$4 FROM generate_series($2::date,$3::date,'1 day') d", s.ID, from, to, n)
}

func respondWithInsight(w http.ResponseWriter) {
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": `{"headline":"流量稳定","lede":"近期访问稳定。"}`}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 12}})
}

func TestOverviewPollSavesOnce(t *testing.T) {
	e, ctx, r := siteFixture(t)
	uid := store.UserID(ctx)
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { respondWithInsight(w) }))
	defer ai.Close()
	e.exec("UPDATE ai_models SET base_url=$1", ai.URL)
	e.exec("UPDATE users SET auto_ai=true WHERE id=$1", uid)
	for j, lag := range []int{1, 4} {
		s := createTestSite(t, e, ctx, fmt.Sprintf("properties/%d", 99+j), "")
		seedVisits(e, s, r.PrevStart.AddDate(0, 0, -12), r.End.AddDate(0, 0, -lag), 20)
	}
	for i := 1; i <= 3; i++ {
		e.do("GET", "/part/overview-insight?range=yesterday", nil)
		deadline := time.Now().Add(5 * time.Second)
		for e.srv.Agent.Busy(agent.InsightKey(uid, nil, "yesterday")) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		x, err := e.st.LatestInsight(ctx, nil, "yesterday")
		if err != nil {
			t.Fatal(err)
		}
		used := e.st.UserAIUsed(ctx, uid, e.st.MonthStart(ctx))
		t.Logf("poll=%d id=%d status=%s charged=%d", i, x.ID, x.Status, used)
		if x.Status != "done" || used != 1 || period.D(x.PeriodEnd) != period.D(r.End) || period.D(x.PeriodStart) != period.D(r.End) {
			t.Error("period or quota mismatch")
		}
	}
}

func TestStaleSiteEditKeepsCurrentSource(t *testing.T) {
	e, ctx, r := siteFixture(t)
	s := createTestSite(t, e, ctx, "properties/314", "")
	path := fmt.Sprintf("/settings/sites/%d", s.ID)
	if p := e.do("GET", path, nil); p.Code != 200 || !strings.Contains(p.Body.String(), `name="original_ga" value="properties/314"`) {
		t.Fatal("old tab")
	}
	if p := e.do("POST", path, url.Values{"name": {"new"}, "original_ga": {"properties/314"}, "original_gsc": {""}, "ga_property": {"properties/888"}, "timezone": {"UTC"}}); p.Code != 303 {
		t.Fatal(p.Code)
	}
	s, _ = e.st.Site(ctx, s.ID)
	if s.GAProperty != "properties/888" {
		t.Fatal("switch")
	}
	seedVisits(e, s, r.PrevStart, r.End, 25)
	p := e.do("POST", path, url.Values{"name": {"just-renamed"}, "original_ga": {"properties/314"}, "original_gsc": {""}, "ga_property": {"properties/314"}, "timezone": {"UTC"}})
	s, _ = e.st.Site(ctx, s.ID)
	n := e.count("SELECT count(*) FROM ga_daily WHERE site_id=$1", s.ID)
	t.Logf("old tab POST %d, property=%s rows=14 -> %d", p.Code, s.GAProperty, n)
	if p.Code != 204 || n != 14 || s.GAProperty != "properties/888" {
		t.Error("stale edit reset")
	}
}

func TestDeletedChatDoesNotConsumeQuota(t *testing.T) {
	e, ctx, r := siteFixture(t)
	s := createTestSite(t, e, ctx, "properties/42", "")
	seedVisits(e, s, r.PrevStart, r.End, 12)
	start, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		once.Do(func() { close(start) })
		<-release
		respondWithInsight(w)
	}))
	defer ai.Close()
	e.exec("UPDATE ai_models SET base_url=$1", ai.URL)
	cid, err := e.st.CreateConversation(ctx, &s.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := e.st.Conversation(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.st.AddMessage(ctx, store.Message{ConversationID: cid, Role: "user", Content: "为什么最近访问量下跌，有什么办法改善？"}); err != nil {
		t.Fatal(err)
	}
	mid, err := e.st.AddMessage(ctx, store.Message{ConversationID: cid, Role: "assistant", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Agent.Answer(ctx, conv, mid)
	select {
	case <-start:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("not started")
	}
	p := e.do("POST", fmt.Sprintf("/settings/sites/%d/delete", s.ID), url.Values{})
	close(release)
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && e.count("SELECT count(*) FROM ledger WHERE pending") > 0; {
		time.Sleep(20 * time.Millisecond)
	}
	n := e.count("SELECT count(*) FROM messages WHERE id=$1", mid)
	used := e.st.UserAIUsed(ctx, s.UserID, e.st.MonthStart(ctx))
	t.Logf("delete=%d messages=%d used=%d pending=%d", p.Code, n, used, e.count("SELECT count(*) FROM ledger WHERE pending"))
	if p.Code != 303 || n != 0 || used != 0 || e.count("SELECT count(*) FROM ledger WHERE failed AND NOT pending AND prompt_tokens=120") != 1 {
		t.Error("no answer, charged")
	}
}

func TestSearchAndPageComparisonWindows(t *testing.T) {
	e, ctx, r := siteFixture(t)
	for _, tc := range []struct {
		lag      int
		custom   bool
		wantDays int
		compare  bool
	}{{5, false, 7, false}, {1, true, 7, false}, {3, false, 4, true}} {
		t.Run(fmt.Sprintf("lag%d_custom%t", tc.lag, tc.custom), func(t *testing.T) {
			site := createTestSite(t, e, ctx, "", fmt.Sprintf("sc-domain:lag%d.test", tc.lag))
			last := r.End.AddDate(0, 0, -tc.lag)
			key := "d7"
			if tc.custom {
				key = period.CustomKey(r.Start, r.End)
			}
			e.exec(`INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr)
				SELECT $1,d,CASE WHEN d < $4 THEN 5 ELSE 10 END,100,CASE WHEN d < $4 THEN 300 ELSE 800 END
				FROM generate_series($2::date,$3::date,'1 day') d`, site.ID, r.PrevStart, last, r.Start)
			e.exec(`INSERT INTO gsc_daily_pages(site_id,date,page,path,clicks,impressions,pos_x_impr)
				SELECT site_id,date,'/p','/p',clicks,impressions,pos_x_impr FROM gsc_daily WHERE site_id=$1`, site.ID)
			e.exec(`INSERT INTO gsc_daily_queries(site_id,date,query,page,path,clicks,impressions,pos_x_impr)
				SELECT site_id,date,'testkeyword','/p','/p',clicks,impressions,pos_x_impr FROM gsc_daily WHERE site_id=$1`, site.ID)
			rg := period.Resolve(key, time.Now(), time.UTC)
			p := e.srv.M.PageAnalysis(ctx, site, rg, "/p")
			if p.SearchRange.Days != tc.wantDays || p.PrevClicks != float64(5*tc.wantDays) || !p.SearchThrough.Equal(last) {
				t.Fatalf("单页搜索窗口 %d 天，上期点击 %v，截至 %v", p.SearchRange.Days, p.PrevClicks, p.SearchThrough)
			}
			sm, _, ok := e.srv.M.SearchSmalls(ctx, site, rg)
			if !ok || len(sm) != 4 || sm[0].NoCompare == tc.compare || sm[0].Prev != p.PrevClicks {
				t.Fatalf("搜索小图与单页分析统计不一致 %+v", sm)
			}
			get := func(part string) string {
				t.Helper()
				resp := e.do("GET", fmt.Sprintf("/sites/%d/%s&range=%s", site.ID, part, key), nil)
				if resp.Code != http.StatusOK {
					t.Fatalf("%s 返回 %d", part, resp.Code)
				}
				return resp.Body.String()
			}
			for _, part := range []string{"part/search?only=tab&tab=top", "page?path=/p"} {
				body := get(part)
				if !strings.Contains(body, "testkeyword") || strings.Contains(body, `class="from"`) != tc.compare {
					t.Errorf("%s 未按覆盖范围显示搜索词和排名变化", part)
				}
				if part == "page?path=/p" && !strings.Contains(body, "截至 "+mdDate(last)) {
					t.Errorf("单页未显示实际截止日 %v", last)
				}
			}
			for _, tab := range []string{"rising", "drops"} {
				body := get("part/search?only=tab&tab=" + tab)
				if strings.Contains(body, "无法筛选搜索词") == tc.compare || strings.Contains(body, "testkeyword") != tc.compare {
					t.Errorf("%s 搜索词筛选错误 %s", tab, body)
				}
			}
		})
	}
}

func TestSourceLandingUnsetTitle(t *testing.T) {
	e, ctx, r := siteFixture(t)
	site := createTestSite(t, e, ctx, "properties/234", "")
	e.exec(`INSERT INTO ga_daily_sources(site_id,date,channel,source,medium,campaign,sessions) VALUES ($1,$2,'Referral','example.test','referral','',10)`, site.ID, r.End)
	e.exec(`INSERT INTO ga_daily_landing(site_id,date,path,channel,source,sessions) VALUES ($1,$2,'/landing','Referral','example.test',10)`, site.ID, r.End)
	e.exec(`INSERT INTO ga_daily_pages(site_id,date,path,title) VALUES ($1,$2,'/landing','(not set)')`, site.ID, r.End)
	rows, err := e.srv.M.Sources(ctx, site, r, "top")
	if err != nil || len(rows) != 1 || rows[0].Landing != "/landing" {
		t.Fatalf("落地页未回退到路径 %+v, %v", rows, err)
	}
}

func TestOverviewReportLink(t *testing.T) {
	e, ctx, r := siteFixture(t)
	site := createTestSite(t, e, ctx, "properties/123", "")
	seedVisits(e, site, r.PrevStart, r.End, 20)
	ins, err := e.st.CreateInsight(ctx, nil, r.Key, r.Start, r.End)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.FinishInsight(ctx, ins, agent.InsightContent{Headline: "访客稳定"}, "", "fake", ""); err != nil {
		t.Fatal(err)
	}
	// 其他日期、单站和失败的报告都不能替代这期全站报告。
	e.exec("INSERT INTO reports(user_id,site_id,kind,period_start,period_end,status) VALUES ($1,$2,'custom',$3,$4,'done'),($1,NULL,'weekly',$3::date-7,$4::date-7,'done'),($1,NULL,'custom',$3,$4,'error')", store.UserID(ctx), site.ID, r.Start, r.End)
	overview := func() string {
		return e.do("GET", "/part/overview-insight?range=d7", nil).Body.String()
	}
	generate := fmt.Sprintf("/reports/from-insight/%d", ins)
	if body := overview(); !strings.Contains(body, generate) || !strings.Contains(body, "生成这期报告") || e.aiCalls.Load() != 0 {
		t.Fatalf("unexpected report action: %s", body)
	}
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		e.aiCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": `{"title":"本期报告","lede":"访客稳定"}`}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 120, "completion_tokens": 12},
		})
	}))
	defer ai.Close()
	e.exec("UPDATE ai_models SET base_url=$1", ai.URL)
	rec := e.do("POST", generate, url.Values{})
	link := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(link, "/reports/") {
		t.Fatalf("generation: %d %q %s", rec.Code, link, rec.Body.String())
	}
	if again := e.do("POST", generate, url.Values{}); again.Header().Get("Location") != link {
		t.Fatal("duplicate click did not reuse the report")
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		status := e.do("GET", link+"/status", nil)
		if status.Header().Get("Location") == link {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("report timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	body := overview()
	if !strings.Contains(body, "阅读完整报告") || !strings.Contains(body, `href="`+link+`"`) || e.aiCalls.Load() != 1 {
		t.Fatalf("unexpected completed link: %s", body)
	}
	if detail := e.do("GET", link, nil).Body.String(); !strings.Contains(detail, period.MD(r.Start)+" – "+period.MD(r.End)) || !strings.Contains(detail, "name=\"report_id\"") {
		t.Fatalf("wrong report period: %s", detail)
	}
	retry := e.do("POST", "/reports", url.Values{"kind": {"custom"}, "report_id": {strings.TrimPrefix(link, "/reports/")}})
	newLink := retry.Header().Get("Location")
	if newLink == link || !strings.HasPrefix(newLink, "/reports/") {
		t.Fatalf("unexpected retry location: %s", newLink)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if e.do("GET", newLink+"/status", nil).Header().Get("Location") == newLink {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("retry timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(overview(), `href="`+newLink+`"`) {
		t.Fatal("expected the newest completed report for the same dates")
	}
	e.newUser("other@example.test")
	if rec := e.do("POST", generate, url.Values{}); rec.Code != http.StatusNotFound {
		t.Fatalf("another user accessed the insight: %d", rec.Code)
	}
}

func TestOverviewFollowUpAndSync(t *testing.T) {
	e, ctx, r := siteFixture(t)
	site := createTestSite(t, e, ctx, "properties/123", "")
	get := func(path string) string {
		t.Helper()
		rec := e.do("GET", path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	if body := get("/overview"); !strings.Contains(body, "等待首次同步完成") || strings.Contains(body, "id=\"ov-insight\"") {
		t.Fatal("first sync needs a status action before AI generation")
	}
	seedVisits(e, site, r.PrevStart, r.End, 20)
	if err := e.st.SaveSyncState(ctx, store.SyncState{SiteID: site.ID, Source: "ga", Status: "error", LastSynced: &r.End}); err != nil {
		t.Fatal(err)
	}
	id, err := e.st.AddTodo(ctx, store.Todo{SiteID: &site.ID, Source: "report", SourceID: 8, Text: "核对入口页"})
	if err != nil {
		t.Fatal(err)
	}
	body := get("/overview")
	for _, want := range []string{"GA 同步失败", "/settings#sync", "核对入口页", "/reports/8", "/sites/" + fmt.Sprint(site.ID) + "?range=yesterday", "对比上周同日"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s", want)
		}
	}
	path := fmt.Sprintf("/todos/%d?overview=1", id)
	done := e.do("POST", path, url.Values{"done": {"on"}}).Body.String()
	if !strings.Contains(done, "近 7 天已完成") || !strings.Contains(done, "checked") {
		t.Fatal("completed todo is not available for undo")
	}
	if body := e.do("POST", path, url.Values{}).Body.String(); strings.Contains(body, "checked") || !strings.Contains(body, "核对入口页") {
		t.Fatal("undo did not reopen todo")
	}
	e.newUser("other-overview@example.test")
	if strings.Contains(get("/overview"), "核对入口页") {
		t.Fatal("another user saw this todo")
	}
}

func TestDigestLinksCompareSameWeekday(t *testing.T) {
	e, ctx, r := siteFixture(t)
	site := createTestSite(t, e, ctx, "properties/123", "sc-domain:test.example")
	seedVisits(e, site, r.PrevStart, r.End, 20)
	e.exec(`INSERT INTO ga_daily_pages(site_id,date,path,page_views) VALUES ($1,$2,'/p',100),($1,$2::date-1,'/p',99),($1,$2::date-7,'/p',40)`, site.ID, r.End)
	e.exec(`INSERT INTO gsc_daily(site_id,date,clicks,impressions) VALUES ($1,$2,100,1000),($1,$2::date-1,99,1000),($1,$2::date-7,40,1000)`, site.ID, r.End)
	key := period.CustomKey(r.End, r.End)
	base := fmt.Sprintf("/sites/%d", site.ID)
	for _, part := range []string{"/page", "/part/search", ""} {
		rec := e.do("GET", base+part+"?range="+key+"&cmp=week&path=/p", nil)
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, "cmp=week") && part != "/page" {
			t.Fatalf("comparison lost: %s %d", part, rec.Code)
		}
		if part == "/page" && (!strings.Contains(body, "上周同日 40") || strings.Contains(body, "上期 99")) {
			t.Fatal("page should compare against the same weekday")
		}
		if part == "" && !strings.Contains(body, "对比上周同日 "+period.MD(r.End.AddDate(0, 0, -7))) {
			t.Fatal("site date label is incorrect")
		}
	}
	if body := e.do("GET", "/chat?range="+key, nil).Body.String(); !strings.Contains(body, period.D(r.End)+"，哪些网站") || e.aiCalls.Load() != 0 {
		t.Fatal("opening chat should offer dated questions without spending AI quota")
	}
}

func TestYesterdayDashboardAndInsight(t *testing.T) {
	e, ctx, r := siteFixture(t)
	site := createTestSite(t, e, ctx, "properties/123", "sc-domain:test.example")
	base := fmt.Sprintf("/sites/%d", site.ID)
	day, prev := r.End, r.End.AddDate(0, 0, -7)
	e.exec(`INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES
		($1,$2,100,150),($1,$2::date-1,99,149),($1,$3,40,50)`, site.ID, day, prev)
	e.exec(`INSERT INTO ga_hourly(site_id,date,hour,users) VALUES ($1,$2,8,90),($1,$3,8,30)`, site.ID, day, prev)
	e.exec(`INSERT INTO gsc_daily(site_id,date,clicks,impressions) VALUES
		($1,$2,80,1000),($1,$2::date-1,79,1000),($1,$3,30,1000)`, site.ID, day, prev)
	e.exec(`INSERT INTO ga_daily_pages(site_id,date,path,page_views) VALUES
		($1,$2,'/test',150),($1,$2::date-1,'/test',149),($1,$3,'/test',50)`, site.ID, day, prev)
	for _, path := range []string{"/overview", base} {
		body := e.do("GET", path, nil).Body.String()
		for _, want := range []string{"range=yesterday", "对比上周同日 " + period.MD(prev), "上周同日 40", "80"} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s missing %s", path, want)
			}
		}
	}
	chart := e.do("GET", base+"/part/chart?metric=v", nil).Body.String()
	if !strings.Contains(chart, "上周同日") || !strings.Contains(chart, period.MD(prev)+" 08:00") {
		t.Fatal("hourly comparison should use the same weekday")
	}
	page := e.do("GET", base+"/page?path=/test", nil).Body.String()
	if !strings.Contains(page, "上周同日 50") || strings.Contains(page, "上期 149") {
		t.Fatal("page should use the same weekday")
	}
	id, err := e.st.CreateInsight(ctx, nil, "yesterday", day, day)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.FinishInsight(ctx, id, agent.InsightContent{Headline: "访客增加", Lede: "访客比上周同日增加。\n\n先看流量来源。"}, "", "fake", ""); err != nil {
		t.Fatal(err)
	}
	body := e.do("GET", "/part/overview-insight", nil).Body.String()
	if !strings.Contains(body, "昨日摘要") || !strings.Contains(body, "访客比上周同日增加。\n\n先看流量来源。") {
		t.Fatal("default insight or paragraph breaks missing")
	}
	id, err = e.st.CreateInsight(ctx, &site.ID, "yesterday", day, day)
	if err != nil {
		t.Fatal(err)
	}
	const title = "Moovie 影牛 - 发现你的下一部电影"
	content := agent.InsightContent{
		Headline: "浏览量增长", Lede: title + "和/search贡献了六成增量。",
		Items: []agent.InsightItem{{Path: "/", Title: title}, {Path: "/search", Title: "/search"}},
	}
	if err := e.st.FinishInsight(ctx, id, content, "", "fake", ""); err != nil {
		t.Fatal(err)
	}
	body = e.do("GET", base+"/part/insight", nil).Body.String()
	for _, want := range []string{site.Name, "首页和站内搜索页贡献了六成增量。", title, "cmp=week&amp;path=%2fsearch"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s: %s", want, body)
		}
	}
}

func TestReportSingleDayComparison(t *testing.T) {
	e, ctx, r := siteFixture(t)
	site := createTestSite(t, e, ctx, "properties/123", "")
	day := r.End
	seedVisits(e, site, day.AddDate(0, 0, -7), day.AddDate(0, 0, -7), 20)
	seedVisits(e, site, day.AddDate(0, 0, -1), day.AddDate(0, 0, -1), 5)
	seedVisits(e, site, day, day, 40)
	e.aiCalls.Store(0)
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reply := `{"title":"S1 访客增长","stories":[{"site_id":1,"title":"访问增加","body":"S1 访客翻倍","basis":"E2,E3,E2"}]}`
		if e.aiCalls.Add(1) == 1 {
			reply = `{"title":"S1 访客增长","stories":[{"site_id":1,"title":"访客增长100%","body":"从20人增至40人","basis":"E2"}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": reply}, "finish_reason": "stop"}}})
	}))
	defer ai.Close()
	e.exec("UPDATE ai_models SET base_url=$1", ai.URL)
	id, err := e.srv.Agent.GenerateReport(ctx, nil, "custom", day, day, "standard")
	if err != nil {
		t.Fatal(err)
	}
	body := e.do("GET", fmt.Sprintf("/reports/%d", id), nil).Body.String()
	if e.aiCalls.Load() != 2 || strings.Contains(body, "从20人增至40人") || strings.Count(body, "上期 20") != 2 {
		t.Fatalf("应重写数字清单并保留两条不同依据，调用次数 %d，报告 %s", e.aiCalls.Load(), body)
	}
	for _, want := range []string{site.Name + " 访客增长", site.Name + " 访客翻倍", "上期 20", "上周同一天 · " + period.D(day.AddDate(0, 0, -7)), "查看数据依据", "浏览量", "range=" + period.CustomKey(day, day) + "&amp;cmp=week#metrics"} {
		if !strings.Contains(body, want) {
			t.Fatalf("缺少 %q，报告 %s", want, body)
		}
	}
}
