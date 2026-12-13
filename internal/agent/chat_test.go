package agent

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

func TestPrivateEvidence(t *testing.T) {
	e := &toolEnv{sites: []store.Site{{ID: 91, Name: "Private Site"}}, refs: map[entity]string{}, values: map[string]entity{}}
	path := "/private/\"foo\\bar[[S1]]"
	p := e.member(91, "pages", path)
	if again := e.member(91, "landing", path); again != p {
		t.Fatal("page identity changed")
	}
	if _, err := e.filter(90, "pages", p); err == nil {
		t.Fatal("cross-site reference accepted")
	}
	if _, err := e.site(91); err == nil {
		t.Fatal("persistent site id accepted")
	}
	if got := restore(e, InsightContent{Lede: "[[S1]] " + p}); got.Lede != "Private Site "+path {
		t.Fatalf("restore: %q", got.Lede)
	}
	sig := store.Signal{SiteID: 91, ID: 726, Kind: "rank_drop", Title: "secret title", Evidence: map[string]any{"query": "secret query", "short": "secret short", "from": 2.1, "to": 4.3}}
	line := e.signalText(1, sig)
	if strings.Contains(line, "secret") || strings.Contains(line, "726") || !strings.Contains(line, "4.3") {
		t.Fatal(line)
	}
}

func TestChatIntent(t *testing.T) {
	e := &toolEnv{sites: []store.Site{{ID: 17, Name: "private-name"}}}
	p := e.plan(context.Background(), "private-name 昨天的访客多少？ user@example.org", chatPlan{})
	if p.Simple || p.Range != "yesterday" || len(p.Topics) != 1 || p.Topics[0] != "visitors" {
		t.Fatalf("%+v", p)
	}
	p = e.plan(context.Background(), "那前天呢", p)
	if p.Range == "yesterday" || p.Topics[0] != "visitors" {
		t.Fatal(p)
	}
	if key, _ := questionRange("上周", time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), time.UTC); key != "2026-11-30_2026-12-06" {
		t.Fatal(key)
	}
}

func TestChatScopeAndObjects(t *testing.T) {
	ctx := context.Background()
	sites := []store.Site{{ID: 1, Name: "博客"}, {ID: 2, Name: "第二站"}}
	last := chatPlan{Version: 1, Scope: []int64{1, 2}, Sites: []int64{1}, Range: "d7", Topics: []string{"pages"}, Goals: []string{"down"}, Objects: []chatObject{{1, "pages", "/a"}}}
	for _, q := range []string{"昨天有多少访客？", "昨天哪个渠道最多？", "昨天哪些页面最多呢", "那上个月广告收入呢", "那手机端呢", "为什么「跳出率」变高了", "「博客」哪个渠道最多", "PV/UV 怎么看", "PC/手机端区别", "有哪些文章该更新了？", "哪些搜索词离首页只差一点？", "最近 seo 搜索排名为什么下降", "这个月和上个月比，最大的变化是什么？"} {
		e := toolEnv{sites: sites}
		p := e.plan(ctx, q, last)
		if len(p.Objects) != 0 || p.Clarify != "" && !strings.Contains(p.Clarify, "完整的一天") || p.Simple != DirectMetricQuestion(q) {
			t.Errorf("%s: %+v", q, p)
		}
		if p.Simple && (!slices.Equal(p.Sites, last.Scope) || len(p.Goals) > 0) {
			t.Errorf("direct lookup inherited prior scope: %+v", p)
		}
	}
	for _, q := range []string{"那前天呢", "这篇文章呢", "它为什么下降了"} {
		e := toolEnv{sites: sites}
		if p := e.plan(ctx, q, last); !slices.Equal(p.Objects, last.Objects) {
			t.Errorf("%s: %+v", q, p)
		}
	}
	e := toolEnv{sites: sites}
	if v := e.objectNames("对比 /a 和「/b」以及 /a"); len(v) != 2 || !slices.Contains(v, "/a") || !slices.Contains(v, "/b") {
		t.Fatal(v)
	}
	if v := e.objectNames("分析搜索词「seo」"); !slices.Equal(v, []string{"seo"}) {
		t.Fatal(v)
	}
}

func TestSiteSwitchKeepsIntentOnly(t *testing.T) {
	ctx := context.Background()
	sites := []store.Site{{ID: 1, Name: "站点A"}, {ID: 2, Name: "站点B"}}
	plan := func(q string, last chatPlan) chatPlan {
		e := toolEnv{sites: sites}
		return e.plan(ctx, q, last)
	}
	last := plan("站点A 昨天访客怎么样", chatPlan{})
	last.Objects = []chatObject{{1, "pages", "/a"}}
	last.LastMention = []chatObject{{1, "queries", "private"}}
	p := plan("站点B呢", last)
	if p.Clarify != "" || !slices.Equal(p.Sites, []int64{2}) || p.Range != "yesterday" || !slices.Equal(p.Topics, []string{"visitors"}) || len(p.Objects) != 0 {
		t.Fatal(p)
	}
	if p := plan("站点B的这个页面呢", last); p.Clarify == "" || len(p.Objects) != 0 {
		t.Fatal(p)
	}
	if p := plan("站点B今天的渠道呢", last); p.Range != "today" || !slices.Equal(p.Topics, []string{"channels"}) {
		t.Fatal(p)
	}
}

func TestMonthComparison(t *testing.T) {
	for _, tc := range []struct{ now, key, previous string }{
		{"2026-12-01", "", ""},
		{"2026-12-13", "2026-12-01_2026-12-12", "2026-11-01_2026-11-12"},
		{"2024-03-31", "2024-03-01_2024-03-29", "2024-02-01_2024-02-29"},
		{"2025-03-31", "2025-03-01_2025-03-28", "2025-02-01_2025-02-28"},
		{"2026-01-02", "2026-01-01_2026-01-01", "2025-12-01_2025-12-01"},
	} {
		now, _ := time.Parse(time.DateOnly, tc.now)
		key := monthRange(now, time.UTC)
		if key != tc.key {
			t.Fatalf("%s: %s", tc.now, key)
		}
		if key == "" {
			continue
		}
		if got, dated := questionRange("分析 "+key, now, time.UTC); !dated || got != key {
			t.Fatal(got)
		}
		r := period.Resolve(key, now, time.UTC).WithCompare(period.CompareMonth)
		if got := period.CustomKey(r.PrevStart, r.PrevEnd); got != tc.previous {
			t.Fatal(got)
		}
		if r.Days > 3 {
			env := toolEnv{sites: []store.Site{{ID: 1, Timezone: "UTC"}}, windows: map[int64]period.Range{1: r}}
			sub, subEnd := period.D(r.Start.AddDate(0, 0, 1)), period.D(r.Start.AddDate(0, 0, 2))
			_, got, err := env.siteAndRange(context.Background(), baseArgs{1, sub, subEnd})
			if err != nil || got.PrevStart.Day() != 2 || got.PrevEnd.Day() != 3 || got.PrevStart.Month() != r.PrevStart.Month() {
				t.Fatal(got, err)
			}
			if _, _, err := env.siteAndRange(context.Background(), baseArgs{1, period.D(r.PrevEnd), sub}); err == nil {
				t.Fatal("gap between comparison windows accepted")
			}
		}
		r = r.ClampEnd(r.Start)
		if r.PrevStart.Day() != 1 || r.PrevEnd.Day() != 1 || r.Days != 1 {
			t.Fatal(r)
		}
	}
}

func TestMemberFilters(t *testing.T) {
	e := toolEnv{refs: map[entity]string{}, values: map[string]entity{}}
	for _, tc := range []struct{ from, to, raw, want string }{
		{"channels", "sessionDefaultChannelGroup", "Organic Search", "Organic Search"},
		{"device", "deviceCategory", "MOBILE", "mobile"},
		{"sessionSource", "sources", "Google", "google"},
		{"page", "pagePath", "https://example.test/a.b?x=1", "/a.b"},
		{"search_pages", "landingPage", "/a.b", "/a.b"},
	} {
		ref := e.member(1, tc.from, tc.raw)
		if got, err := e.filter(1, tc.to, ref); err != nil || got != tc.want {
			t.Errorf("%s: %q, %v", ref, got, err)
		}
		if _, err := e.filter(1, "queries", ref); err == nil {
			t.Errorf("%s as query", ref)
		}
	}
	if f := gscFilter("device", "equals", "mobile"); f.Expression != "MOBILE" {
		t.Fatal(f)
	}
	f := gscFilter("page", "equals", "/a.b")
	re := regexp.MustCompile(f.Expression)
	if f.Operator != "includingRegex" || !re.MatchString("https://example.test/a.b?q=1") || re.MatchString("https://example.test/axb") || re.MatchString("https://example.test/a.b/c") {
		t.Fatal(f)
	}
}

func TestLivePartialMetrics(t *testing.T) {
	r := period.Resolve("today", time.Now(), time.UTC)
	lines := trafficLines(r, metrics.Totals{Users: 40, NewUsers: 30, Sessions: 55, PV: 67}, metrics.Totals{Users: 27, Sessions: 34, Approx: true}, 1, 1, []string{"visitors", "new", "returning", "pages", "sessions", "engagement"})
	if len(lines) != 7 {
		t.Fatal(lines)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "访客") || strings.HasPrefix(line, "访问次数") {
			if !strings.Contains(line, "上期 ") {
				t.Error(line)
			}
		} else if !strings.Contains(line, "无法比较") || strings.Contains(line, "上期 ") {
			t.Error(line)
		}
	}
}
