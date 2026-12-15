package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/secret"
	"pingoo/internal/store"
	"pingoo/internal/syncer"
	"pingoo/internal/testdb"
)

func TestSnapshotRowMarksIncompletePrevNoFalseGrowth(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "report-cov@example.test")
	ctx = store.WithUser(ctx, uid)

	id, err := st.CreateSite(ctx, store.Site{Name: "RepSite", GSCSite: "sc-domain:rep.example", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := st.Site(ctx, id)

	end := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	// 本期 7 天 + 对比期 2 天，每天固定 20 访客和 20 搜索点击
	for i := 0; i < 9; i++ {
		d := end.AddDate(0, 0, -i)
		if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
			VALUES($1,$2,20,10,10,20,15,20,100)`, id, d); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr)
			VALUES($1,$2,20,200,1000)`, id, d); err != nil {
			t.Fatal(err)
		}
	}

	r := period.Custom(end.AddDate(0, 0, -6), end)
	row := snapshotRow(ctx, m, site, r)
	if !row.VisitorsNoCompare || row.VisitorsGap != "对比期数据不完整" {
		t.Fatalf("expected VisitorsNoCompare=true & 对比期数据不完整, got (%v, %q)", row.VisitorsNoCompare, row.VisitorsGap)
	}
	if !row.ClicksNoCompare || row.ClicksGap != "对比期数据不完整" {
		t.Fatalf("expected ClicksNoCompare=true & 对比期数据不完整, got (%v, %q)", row.ClicksNoCompare, row.ClicksGap)
	}
	if row.Status == "up" || row.Status == "down" {
		t.Fatalf("incomplete comparison report row must not be marked %q", row.Status)
	}
}

func TestSnapshotRowMarksGSCDelayIncomplete(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "report-gsc-delay@example.test")
	ctx = store.WithUser(ctx, uid)

	id, err := st.CreateSite(ctx, store.Site{Name: "DelaySite", GSCSite: "sc-domain:delay.example", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := st.Site(ctx, id)

	end := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	// 本期 12/07..12/13 的 GA 完整，GSC 晚同步两天（只同步到 12/11）：12/07..12/11 共 100 点击，12/02..12/06 共 60 点击
	for i := 0; i < 14; i++ {
		d := end.AddDate(0, 0, -i)
		if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
			VALUES($1,$2,20,10,10,20,15,20,100)`, id, d); err != nil {
			t.Fatal(err)
		}
	}
	for i := 2; i < 14; i++ {
		d := end.AddDate(0, 0, -i)
		clicks := 12
		if i < 7 {
			clicks = 20
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr)
			VALUES($1,$2,$3,200,1000)`, id, d, clicks); err != nil {
			t.Fatal(err)
		}
	}

	r := period.Custom(end.AddDate(0, 0, -6), end) // 12/07..12/13，对比 11/30..12/06
	row := snapshotRow(ctx, m, site, r)
	if !row.HasSearch || row.Clicks != 100 || !row.ClicksNoCompare || row.ClicksGap != "本期数据不完整" {
		t.Fatalf("GSC delay within report week must mark ClicksNoCompare & 本期数据不完整, got clicks=%d noCmp=%v gap=%q",
			row.Clicks, row.ClicksNoCompare, row.ClicksGap)
	}
	if !strings.Contains(row.ClicksNote, "12月11日") {
		t.Fatalf("expected ClicksNote to mention actual GSC end 12月11日, got %q", row.ClicksNote)
	}
}

func TestOverviewBriefFactsMatchesOverviewWindowAndPeriodCache(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	a := New(st, m, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "insight-sync@example.test")
	ctx = store.WithUser(ctx, uid)

	idA, _ := st.CreateSite(ctx, store.Site{Name: "A", Timezone: "UTC"})
	idB, _ := st.CreateSite(ctx, store.Site{Name: "B", Timezone: "UTC"})
	end := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 14; i++ {
		dA := end.AddDate(0, 0, -i)
		pvA := 20
		if i == 0 {
			pvA = 1020 // 12/13 峰值日 +1000 浏览，仅 A 已同步到 12/13，B 停在 12/12
		}
		if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
			VALUES($1,$2,20,10,10,20,15,$3,100)`, idA, dA, pvA); err != nil {
			t.Fatal(err)
		}
		dB := end.AddDate(0, 0, -1-i)
		if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
			VALUES($1,$2,20,10,10,20,15,20,100)`, idB, dB); err != nil {
			t.Fatal(err)
		}
	}

	// 统一窗口前移一天后，A 的对比期也需要覆盖 11 月 29 日。
	if _, err := pool.Exec(ctx, "INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES ($1,$2,20,20)", idA, end.AddDate(0, 0, -14)); err != nil {
		t.Fatal(err)
	}
	sites, _ := st.Sites(ctx)
	r7 := period.Resolve("d7", end.AddDate(0, 0, 1), time.UTC)
	ovRange, _ := m.OverviewRange(ctx, sites, r7)
	ov := m.Overview(ctx, sites, r7, time.UTC)
	e, err := a.scope(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := e.briefFacts(ctx, ovRange)
	if ov.Visitors != 280 {
		t.Fatalf("overview visitors expected 280, got %d", ov.Visitors)
	}
	if !strings.Contains(b.lede, "280 次浏览") || strings.Contains(b.lede, "1,280") || strings.Contains(b.lede, "1,000") {
		t.Fatalf("briefFacts must share common window 12/06..12/12 (280 views), got lede=%q", b.lede)
	}

	// 验证 OverviewRange 单次计算后写入的洞察起止日期与查询缓存完全一致（包括 Dec 12 与 Dec 9 站点）
	dec12, dec9 := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	uid2 := testdb.User(t, pool, "insight-noloop@example.test")
	ctx2 := store.WithUser(context.Background(), uid2)
	s1, _ := st.CreateSite(ctx2, store.Site{Name: "S1", Timezone: "UTC"})
	s2, _ := st.CreateSite(ctx2, store.Site{Name: "S2", Timezone: "UTC"})
	for i := 0; i < 14; i++ {
		_, _ = pool.Exec(ctx2, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, s1, dec12.AddDate(0, 0, -i))
		_, _ = pool.Exec(ctx2, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, s2, dec9.AddDate(0, 0, -i))
	}
	sites2, _ := st.Sites(ctx2)
	rDec13 := period.Resolve("d7", time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), time.UTC)
	ovRange2, _ := m.OverviewRange(ctx2, sites2, rDec13)
	if period.D(ovRange2.End) != "2026-12-12" {
		t.Fatalf("expected single OverviewRange end 2026-12-12, got %s", period.D(ovRange2.End))
	}
	idCreated, err := st.CreateInsight(ctx2, nil, ovRange2.Key, ovRange2.Start, ovRange2.End)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.FinishInsight(ctx2, idCreated, InsightContent{Headline: "12日止"}, "", "test", "")
	ovRange2Again, _ := m.OverviewRange(ctx2, sites2, rDec13)
	if got, err := st.LatestInsightForPeriod(ctx2, nil, ovRange2Again.Key, ovRange2Again.Start, ovRange2Again.End); err != nil || got.ID != idCreated {
		t.Fatalf("polling must hit exact cached insight without infinite regeneration: err=%v got=%+v", err, got)
	}

	// 验证固定周期周报的 briefFacts 不会把窗口擅自前移（12/06 的 2000 浏览不能混入 12/07..12/13 周报）
	uid3 := testdb.User(t, pool, "report-fixed-win@example.test")
	ctx3 := store.WithUser(context.Background(), uid3)
	rA, _ := st.CreateSite(ctx3, store.Site{Name: "RA", Timezone: "UTC"})
	rB, _ := st.CreateSite(ctx3, store.Site{Name: "RB", Timezone: "UTC"})
	dec13 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	dec6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		pv := 20
		if d.Equal(dec6) {
			pv = 2020 // 报告期之前的 12/06 峰值
		}
		_, _ = pool.Exec(ctx3, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,$3)`, rA, d, pv)
		if !d.Equal(dec13) { // RB 晚同步一天，缺少 12/13
			_, _ = pool.Exec(ctx3, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, rB, d)
		}
	}
	e3, err := a.scope(ctx3, nil)
	if err != nil {
		t.Fatal(err)
	}
	rb := e3.briefFacts(ctx3, period.Custom(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), dec13))
	if !strings.Contains(rb.lede, "少了 2,000") || strings.Contains(rb.lede, "2 个网站两期数据完整") {
		t.Fatalf("fixed report briefFacts must not shift to include Dec 6 spike: %q", rb.lede)
	}

	// 验证 GSC-only 站点不污染全站报告 HasGA / VisitorsNoCompare / Status
	uid4 := testdb.User(t, pool, "report-gsc-only@example.test")
	ctx4 := store.WithUser(context.Background(), uid4)
	g1, _ := st.CreateSite(ctx4, store.Site{Name: "GA1", GAProperty: "properties/501", Timezone: "UTC"})
	g2, _ := st.CreateSite(ctx4, store.Site{Name: "GA2", GAProperty: "properties/502", Timezone: "UTC"})
	g3, _ := st.CreateSite(ctx4, store.Site{Name: "GSCOnly", GSCSite: "sc-domain:only.example", Timezone: "UTC"})
	for i := 0; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		_, _ = pool.Exec(ctx4, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, g1, d)
		_, _ = pool.Exec(ctx4, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, g2, d)
		_, _ = pool.Exec(ctx4, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,20,200,1000)`, g3, d)
	}
	sites4, _ := st.Sites(ctx4)
	repRange := period.Custom(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), dec13)
	var tot ReportRow
	for _, s := range sites4 {
		row := snapshotRow(ctx4, m, s, repRange)
		addReportRow(&tot, row)
		if s.ID == g3 && (row.HasGA || row.VisitorsNoCompare || row.Status != "flat" || row.Clicks != 140) {
			t.Fatalf("GSC-only report row mismatch: %+v", row)
		}
	}
	if !tot.HasGA || tot.Visitors != 280 || tot.VisitorsNoCompare || tot.VisitorsGap != "" {
		t.Fatalf("GSC-only site must not make multi-site report GA incomplete: %+v", tot)
	}

	// P2：多站报告中 B 站上周 700 点击、本周尚未同步 GSC -> 禁止展示 +100%
	uid5 := testdb.User(t, pool, "report-gsc-lag@example.test")
	ctx5 := store.WithUser(context.Background(), uid5)
	sA, _ := st.CreateSite(ctx5, store.Site{Name: "A", GSCSite: "sc-domain:a5.example", Timezone: "UTC"})
	sB, _ := st.CreateSite(ctx5, store.Site{Name: "B", GSCSite: "sc-domain:b5.example", Timezone: "UTC"})
	for i := 0; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		ca := 20
		if i >= 7 {
			ca = 10
		}
		_, _ = pool.Exec(ctx5, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,$3,200,1000)`, sA, d, ca)
	}
	for i := 7; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		_, _ = pool.Exec(ctx5, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,100,1000,5000)`, sB, d)
	}
	sites5, _ := st.Sites(ctx5)
	var rows5 []ReportRow
	var tot5 ReportRow
	for _, s := range sites5 {
		row := snapshotRow(ctx5, m, s, repRange)
		rows5 = append(rows5, row)
		addReportRow(&tot5, row)
	}
	finalizeReportTotal(&tot5, rows5)
	if !tot5.HasSearch || tot5.Clicks != 140 || !tot5.ClicksNoCompare || tot5.ClicksNote != "部分站点 GSC 尚未同步完整" {
		t.Fatalf("report total must flag unsynced GSC site without false +100%%: %+v", tot5)
	}

	// B 站仅同步 12/07 一天（100 vs 100）：合计截止标注必须指出进度不一致，而不是误标为仅统计至 12/07
	_, _ = pool.Exec(ctx5, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,100,1000,5000)`,
		sB, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	var rows5b []ReportRow
	var tot5b ReportRow
	for _, s := range sites5 {
		row := snapshotRow(ctx5, m, s, repRange)
		rows5b = append(rows5b, row)
		addReportRow(&tot5b, row)
	}
	finalizeReportTotal(&tot5b, rows5b)
	if !tot5b.ClicksNoCompare || tot5b.ClicksNote != "部分站点 GSC 尚未同步完整" || tot5b.PrevClicks != 770 {
		t.Fatalf("report total with 1-day lagging B site must preserve exact PrevClicks=770 and mark inconsistent sync, got %+v", tot5b)
	}
	e5, err := New(st, m, syncer.New(st, log), log).scope(ctx5, nil)
	if err != nil {
		t.Fatal(err)
	}
	b5 := e5.briefFacts(ctx5, repRange)
	if strings.Contains(b5.lede, "41.2") {
		t.Fatalf("fixed report briefFacts must not emit +41.2%% in lede: %+v", b5)
	}
	for _, ln := range b5.lines {
		if strings.Contains(ln.prompt, "41.2") || strings.Contains(ln.detail, "41.2") {
			t.Fatalf("fixed report briefFacts must not emit +41.2%% in evidence line: %+v", ln)
		}
	}
}

func TestSourceChangeMidFlightRefundsAIQuota(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	ag := New(st, m, syncer.New(st, log), log)

	uid := testdb.User(t, pool, "source-race-ai@example.test")
	ctx = store.WithUser(ctx, uid)
	id, err := st.CreateSite(ctx, store.Site{Name: "RaceAI", GAProperty: "properties/1", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 14; i++ {
		_, _ = pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,current_date-$2::int,30,50)`, id, i)
	}
	site, _ := st.Site(ctx, id)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "fake",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": `{"headline":"h","lede":"l","items":[],"todos":[]}`}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 120, "completion_tokens": 40},
		})
	}))
	defer ai.Close()
	if _, err := st.SaveModel(ctx, store.AIModel{Name: "fake", Model: "fake", BaseURL: ai.URL, APIKey: "k", PriceIn: 1, PriceOut: 1, Enabled: true, IsDefault: true}); err != nil {
		t.Fatal(err)
	}

	r := period.Resolve("d7", time.Now(), time.UTC)
	errCh := make(chan error, 1)
	go func() {
		_, gerr := ag.GenerateInsight(ctx, &site, r)
		errCh <- gerr
	}()
	<-started
	// AI 生成期间切换 GA 媒体资源（清掉洞察并更换数据源）
	if _, err := st.UpdateSite(ctx, store.Site{ID: id, Name: "RaceAI", GAProperty: "properties/2", Timezone: "UTC"}); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)

	if gerr := <-errCh; !errors.Is(gerr, ErrSourceChanged) && !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("expected source change cancellation error, got %v", gerr)
	}
	if used := st.UserAIUsed(ctx, uid, st.MonthStart(ctx)); used != 0 {
		t.Fatalf("source change mid-flight must refund monthly AI quota, got used=%d", used)
	}
	var pending, promptTok int
	var failed bool
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE pending), coalesce(max(prompt_tokens),0), bool_and(failed) FROM ledger WHERE user_id=$1`, uid).Scan(&pending, &promptTok, &failed); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || !failed || promptTok != 120 {
		t.Fatalf("ledger must settle as failed with recorded usage (no quota consumed), got pending=%d failed=%v tokens=%d", pending, failed, promptTok)
	}
	var insCnt int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM insights WHERE site_id=$1`, id).Scan(&insCnt)
	if insCnt != 0 {
		t.Fatalf("cancelled insight must not remain in insights table, got %d", insCnt)
	}
}

func TestGSCSharedResourcesAndEmptyDays(t *testing.T) {
	pool := testdb.Open(t)
	ctx := store.WithUser(context.Background(), testdb.User(t, pool, "shared-search@example.test"))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New(st, syncer.New(st, log), log)
	r := period.Custom(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	create := func(resource string) store.Site {
		t.Helper()
		id, err := st.CreateSite(ctx, store.Site{Name: resource, GSCSite: resource, Timezone: "UTC"})
		if err != nil {
			t.Fatal(err)
		}
		site, err := st.Site(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return site
	}
	add := func(site store.Site, start, end time.Time, n int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions)
		SELECT $1,d,$4::int,$4::int*10 FROM generate_series($2::date,$3::date,'1 day') d`, site.ID, start, end, n); err != nil {
			t.Fatal(err)
		}
	}
	a, b, c := create("https://example.test/Blog/"), create("https://EXAMPLE.test/Blog/"), create("https://example.test/blog/")
	// 同一个资源的两份数据在中间一天重叠，其余日期互补。不同大小写的路径是独立资源。
	add(a, r.PrevStart, r.Start.AddDate(0, 0, 3), 20)
	add(b, r.Start.AddDate(0, 0, 3), r.End, 20)
	add(c, r.PrevStart, r.End, 20)
	report := func(sites []store.Site) ReportRow {
		var snap ReportSnapshot
		for _, site := range sites {
			row := snapshotRow(ctx, m, site, r)
			addReportRow(&snap.Total, row)
			snap.Rows = append(snap.Rows, row)
		}
		finalizeSnapshot(ctx, m, sites, r, &snap)
		return snap.Total
	}
	for _, sites := range [][]store.Site{{a, b, c}, {c, b, a}} {
		ov := m.Overview(ctx, sites, r, time.UTC)
		if ov.Clicks != 280 || ov.ClicksPrev != 280 || ov.ClicksNoCompare {
			t.Fatalf("概览点击 %d/%d，缺口 %q", ov.Clicks, ov.ClicksPrev, ov.ClicksGap)
		}
		if total := report(sites); total.Clicks != 280 || total.PrevClicks != 280 || total.ClicksNoCompare || total.ClicksNote != "" {
			t.Fatalf("报告汇总 %+v", total)
		}
	}
	// 两站共享的资源只剩上期数据，单独统计和与其他资源混合时均应保留一次上期基数。
	if _, err := pool.Exec(ctx, "DELETE FROM gsc_daily WHERE site_id IN ($1,$2) AND date >= $3", a.ID, b.ID, r.Start); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sites []store.Site
		want  int
	}{{[]store.Site{a, b}, 0}, {[]store.Site{b, c, a}, 140}} {
		sites, want := tc.sites, tc.want
		ov := m.Overview(ctx, sites, r, time.UTC)
		if ov.HasSearch != (want > 0) || ov.Clicks != want || ov.ClicksPrev != want+140 || !ov.ClicksNoCompare || ov.ClicksGap != "本期数据不完整" {
			t.Fatalf("概览点击 %d/%d，缺口 %q", ov.Clicks, ov.ClicksPrev, ov.ClicksGap)
		}
		if total := report(sites); total.HasSearch != (want > 0) || total.Clicks != want || total.PrevClicks != want+140 || !total.ClicksNoCompare || total.ClicksGap != "本期数据不完整" {
			t.Fatalf("报告丢失上期点击或误判为可比较 %+v", total)
		}
	}
	zero := create("sc-domain:zero.test")
	add(zero, r.PrevStart, r.PrevEnd, 10)
	check := func(want bool) {
		t.Helper()
		for _, tile := range m.Tiles(ctx, zero, r) {
			if tile.Key == "sc" {
				if tile.HasVal != want || tile.Cur != 0 {
					t.Fatalf("want value=%v, got %+v", want, tile)
				}
				return
			}
		}
		t.Fatal("缺少搜索点击卡")
	}
	check(false)
	add(zero, r.Start, r.End, 0)
	check(true)
	if row := snapshotRow(ctx, m, zero, r); !row.HasSearch || row.Clicks != 0 || row.ClicksNoCompare || row.ClicksNote != "" {
		t.Fatalf("有效零值被误认为缺失 %+v", row)
	}
}
