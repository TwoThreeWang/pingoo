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
		e.do("GET", "/part/overview-insight?range=d7", nil)
		deadline := time.Now().Add(5 * time.Second)
		for e.srv.Agent.Busy(agent.InsightKey(uid, nil, "d7")) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		x, err := e.st.LatestInsight(ctx, nil, "d7")
		if err != nil {
			t.Fatal(err)
		}
		used := e.st.UserAIUsed(ctx, uid, e.st.MonthStart(ctx))
		t.Logf("poll=%d id=%d status=%s charged=%d", i, x.ID, x.Status, used)
		if x.Status != "done" || used != 1 || period.D(x.PeriodEnd) != period.D(r.End.AddDate(0, 0, -1)) {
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
