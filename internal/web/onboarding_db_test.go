package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"pingoo/internal/demo"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

func TestOnboardingAndDemoSwitch(t *testing.T) {
	e := newE2E(t)
	ctx := context.Background()
	get := func(path string) string {
		t.Helper()
		r := e.do("GET", path, nil)
		if r.Code != 200 {
			t.Fatalf("%s returned %d: %.120s", path, r.Code, r.Body.String())
		}
		return r.Body.String()
	}
	for _, p := range []string{"/", "/guide", "/tour", "/demo", "/help", "/terms", "/privacy", "/about"} {
		get(p)
	}
	if rec := e.do("GET", "/setup", nil); rec.Code != http.StatusSeeOther {
		t.Fatal("setup must require an account")
	}
	if err := demo.Seed(ctx, e.st, e.srv.Detector); err != nil {
		t.Fatal(err)
	}
	enter := func() {
		t.Helper()
		rec := e.do("POST", "/demo", url.Values{"scene": {"search"}})
		if rec.Header().Get("Location") != "/demo/brief#search" {
			t.Fatal("wrong scene")
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == cookieName {
				e.cookie = c
				return
			}
		}
		t.Fatal("missing demo session")
	}
	enter()
	before, calls := e.count("SELECT count(*) FROM users"), e.aiCalls.Load()
	for _, p := range []string{"/demo/brief", "/chat", "/demo/mail", "/overview", "/reports", "/tour", "/register"} {
		get(p)
	}
	if !strings.Contains(get("/chat"), "阅读完整周报") || !strings.Contains(get("/demo/mail"), "各站一览") || e.aiCalls.Load() != calls || len(e.mails) != 0 {
		t.Fatal("demo should only preview local examples")
	}
	if strings.Contains(get("/overview"), "/dismiss") || strings.Contains(get("/reports"), "立即生成") {
		t.Fatal("demo should not offer edits")
	}
	t.Run("before nightly refresh", func(t *testing.T) {
		// 模拟上海跨日后实例的凌晨任务还没刷新。GA 少一天，搜索仍能回溯到更早的日期。
		uid, err := e.st.DemoUserID(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		dctx := store.WithUser(ctx, uid)
		latest, err := e.st.LatestDemoDay(dctx)
		if err != nil || latest.IsZero() {
			t.Fatalf("latest demo date: %v %v", latest, err)
		}
		e.exec("DELETE FROM ga_daily WHERE date=$1 AND site_id IN (SELECT id FROM sites WHERE user_id=$2)", latest, uid)
		e.exec("DELETE FROM ga_daily_pages WHERE date=$1 AND site_id IN (SELECT id FROM sites WHERE user_id=$2)", latest, uid)
		last := latest.AddDate(0, 0, -1)
		brief := get("/demo/brief")
		for _, want := range []string{`id="leader"`, `id="traffic"`, `data-diagnose=`, period.MD(last)} {
			if !strings.Contains(brief, want) {
				t.Errorf("before refresh: missing %s", want)
			}
		}
		u, err := e.st.User(dctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		for _, offset := range []int{-8, 8, 14} {
			now := latest.AddDate(0, 0, 2).In(time.FixedZone("instance", offset*3600))
			msg, ok := e.srv.Sched.DemoDigest(dctx, u, now)
			if !ok || !strings.Contains(msg.Title, period.MD(last)) || !strings.Contains(msg.Digest.Intro, "6 个有当天的访客与浏览量") || len(msg.Digest.Sites) != 6 {
				t.Fatalf("wrong demo day for UTC%+d: %+v", offset, msg.Digest)
			}
			for _, row := range msg.Digest.Sites {
				if row.Visitors == "—" || row.Views == "—" || row.Date != "" {
					t.Errorf("incomplete preview row: %+v", row)
				}
			}
		}
		e.exec("DELETE FROM ga_daily WHERE site_id IN (SELECT id FROM sites WHERE user_id=$1)", uid)
		if _, ok := e.srv.Sched.DemoDigest(dctx, u, time.Now()); ok {
			t.Fatal("demo should not render a search-only digest when GA is missing")
		}
	})
	if e.do("POST", "/settings/google", url.Values{}).Code != http.StatusForbidden {
		t.Fatal("demo may not save credentials")
	}
	if e.do("GET", "/setup", nil).Header().Get("Location") != "/tour" {
		t.Fatal("demo should practice without access to settings")
	}
	if r := e.do("POST", "/register", e.withPow("register", url.Values{"email": {"demo-switch@example.test"}})); r.Code != 200 || e.count("SELECT count(*) FROM users") != before+1 {
		t.Fatalf("demo registration failed %d", r.Code)
	}
	if e.do("GET", "/overview", nil).Code != http.StatusSeeOther {
		t.Fatal("demo session not revoked")
	}
	enter()
	rec := e.do("POST", "/login", e.withPow("login", url.Values{"email": {adminEmail}, "password": {adminPass}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login from demo: %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName && c.Value != "" {
			e.cookie = c
		}
	}
	get("/admin")
	if e.do("POST", "/demo", url.Values{"scene": {"mail"}}).Header().Get("Location") != homeApp {
		t.Fatal("demo must not overwrite a personal session")
	}
	if e.do("GET", "/demo/mail", nil).Code != 404 {
		t.Fatal("demo mail requires a demo session")
	}
	get("/setup")
}

func TestSelfHostedPublicAndSetup(t *testing.T) {
	e := newE2E(t)
	e.srv.Cfg.SelfHosted = true
	e.st.SelfHosted = true
	for _, path := range []string{"/", "/help", "/guide", "/login", "/demo", "/privacy", "/terms", "/sitemap.xml"} {
		r := e.do("GET", path, nil)
		if r.Code != 200 {
			t.Fatalf("GET %s %d", path, r.Code)
		}
		for _, bad := range []string{`href="/register"`, "注册后升级", "price-card", "/#pricing", "gtm.js", "/register</loc>", "免费注册"} {
			if strings.Contains(r.Body.String(), bad) {
				t.Errorf("%s unexpectedly advertises %s", path, bad)
			}
		}
	}
	if r := e.do("POST", "/register", url.Values{}); r.Code != 403 {
		t.Fatalf("registration status %d", r.Code)
	}
	e.login()
	if out := e.do("GET", "/setup", nil).Body.String(); !strings.Contains(out, "连接你的网站") || !strings.Contains(out, "pingoo.setup.") {
		t.Fatal("missing setup progress")
	}
}

func TestImportUsesAccountRetention(t *testing.T) {
	e, ctx, _ := siteFixture(t)
	e.st.CacheSet(ctx, listsKey(ctx), map[string]any{"P": []map[string]string{{"Property": "properties/123", "DisplayName": "测试"}}}, time.Hour)
	p := e.st.PlanOf(ctx, store.UserID(ctx))
	r := e.do("GET", "/settings/import?setup=1", nil)
	for _, want := range []string{fmt.Sprintf("明细最多 %d 天，每日总数最多 %d 天", p.DetailDays, p.TotalDays), `name="setup" value="1"`} {
		if !strings.Contains(r.Body.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestSetupSingleSourceAndSyncRedirect(t *testing.T) {
	e, ctx, _ := siteFixture(t)
	e.st.CacheSet(ctx, listsKey(ctx)+"gsc", map[string]any{"G": []map[string]string{{"SiteURL": "sc-domain:example.test"}}}, time.Hour)
	e.st.CacheSet(ctx, listsKey(ctx)+"ga", map[string]any{"P": []map[string]string{{"Property": "properties/123", "DisplayName": "示例"}}}, time.Hour)
	body := e.do("GET", "/settings/sites/0?setup=1&source=gsc", nil).Body.String()
	if !strings.Contains(body, "sc-domain:example.test") || strings.Contains(body, `name="ga_property"`) {
		t.Fatal("Search Console manual setup should list only its own resources")
	}
	body = e.do("GET", "/settings/import?setup=1&source=ga", nil).Body.String()
	if !strings.Contains(body, "properties/123") || strings.Contains(body, "sc-domain:example.test") {
		t.Fatal("Analytics setup should not auto-connect search resources")
	}
	for path, values := range map[string]url.Values{
		"/settings/sites/0": {"setup": {"1"}, "name": {"搜索"}, "gsc_site": {"sc-domain:example.test"}},
		"/settings/import":  {"setup": {"1"}, "source": {"ga"}, "ga": {"properties/123"}},
	} {
		r := e.do("POST", path, values)
		if r.Code != http.StatusSeeOther || r.Header().Get("Location") != "/setup?added=1#sync" {
			t.Fatalf("%s should reload the setup page at sync: %d %q", path, r.Code, r.Header().Get("Location"))
		}
	}
	for _, path := range []string{"/settings/sites/0", "/settings/import"} {
		r := e.do("POST", path, url.Values{"setup": {"1"}, "source": {"ga"}, "name": {"未选择"}})
		if r.Code != http.StatusNoContent || r.Header().Get("Location") != "" {
			t.Fatalf("empty setup must not indicate success: %s %d", path, r.Code)
		}
	}
	if e.st.SiteCount(ctx) != 2 {
		t.Fatal("wrong number of sites after setup")
	}
}
