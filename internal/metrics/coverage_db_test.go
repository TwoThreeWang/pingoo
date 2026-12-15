package metrics_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pingoo/internal/google"
	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/secret"
	"pingoo/internal/store"
	"pingoo/internal/syncer"
	"pingoo/internal/testdb"
)

func TestCoverageGuardsCoreTilesOverviewAndSeries(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "core-cov@example.test")
	ctx = store.WithUser(ctx, uid)
	id, err := st.CreateSite(ctx, store.Site{Name: "覆盖测试站", GSCSite: "sc-domain:cov.example", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := st.Site(ctx, id)

	end := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	// ga_daily 只有 92 天（d90 本期 90 天 + 对比期 2 天），每天 12 访客 / 12 浏览
	for i := 0; i < 92; i++ {
		d := end.AddDate(0, 0, -i)
		if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
			VALUES($1,$2,12,6,6,12,10,12,100)`, id, d); err != nil {
			t.Fatal(err)
		}
	}
	// gsc_daily 与 ga_daily_pages 只保留近 32 天（d28 本期 28 天 + 对比期 4 天），每天 12 点击 / 12 浏览
	for i := 0; i < 32; i++ {
		d := end.AddDate(0, 0, -i)
		if _, err := pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,12,100,500)`, id, d); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO ga_daily_pages(site_id,date,path,title,page_views,users,engagement_seconds)
			VALUES($1,$2,'/p','文',12,10,100)`, id, d); err != nil {
			t.Fatal(err)
		}
	}

	r28 := period.Custom(end.AddDate(0, 0, -27), end)
	tiles28 := m.Tiles(ctx, site, r28)
	for _, tl := range tiles28 {
		if (tl.Key == "sc" || tl.Key == "pos") && (!tl.NoCompare || tl.GapNote != "对比期数据不完整") {
			t.Errorf("28d %s should mark NoCompare=true & GapNote=对比期数据不完整, got (%v, %q)", tl.Key, tl.NoCompare, tl.GapNote)
		}
		if tl.Key == "v" && tl.NoCompare {
			t.Errorf("28d visitors has full 56-day ga_daily baseline, should be comparable")
		}
	}

	r90 := period.Custom(end.AddDate(0, 0, -89), end)
	tiles90 := m.Tiles(ctx, site, r90)
	for _, tl := range tiles90 {
		if !tl.NoCompare {
			t.Errorf("90d %s should mark NoCompare=true on 92-day local ga_daily", tl.Key)
		}
	}

	ov28 := m.Overview(ctx, []store.Site{site}, period.Resolve("d28", end.AddDate(0, 0, 1), time.UTC), time.UTC)
	if !ov28.ClicksNoCompare || ov28.ClicksGap != "对比期数据不完整" || len(ov28.Cards) != 1 || !ov28.Cards[0].ClicksNoCompare {
		t.Fatalf("28d overview should mark ClicksNoCompare on 32-day GSC: ov=%v gap=%q card=%v", ov28.ClicksNoCompare, ov28.ClicksGap, ov28.Cards[0].ClicksNoCompare)
	}

	ov90 := m.Overview(ctx, []store.Site{site}, period.Resolve("d90", end.AddDate(0, 0, 1), time.UTC), time.UTC)
	if !ov90.VisitorsNoCompare || !ov90.Cards[0].VisitorsNoCompare || ov90.Cards[0].Delta != 0 || len(ov90.Series.Prev) != 0 {
		t.Fatalf("90d overview should mark VisitorsNoCompare and hide incomplete prev series: ov=%v delta=%v prevLen=%d",
			ov90.VisitorsNoCompare, ov90.Cards[0].Delta, len(ov90.Series.Prev))
	}

	pa := m.PageAnalysis(ctx, site, r28, "/p")
	if len(pa.Series.Prev) != 0 {
		t.Fatalf("PageAnalysis should hide prev series when ga_daily_pages has only 4/28 prior days, got len=%d", len(pa.Series.Prev))
	}
	pa90 := m.PageAnalysis(ctx, site, r90, "/p")
	for i := 0; i < 58; i++ {
		if pa90.Series.Cur[i] != nil {
			t.Fatalf("PageAnalysis d90 out-of-retention day %d should be nil instead of 0: %v", i, *pa90.Series.Cur[i])
		}
	}
	for i := 58; i < 90; i++ {
		if pa90.Series.Cur[i] == nil || *pa90.Series.Cur[i] != 12 {
			t.Fatalf("PageAnalysis d90 retained day %d expected 12, got %v", i, pa90.Series.Cur[i])
		}
	}

	// 删除近 7 天中某一天的全站页面明细：图表应为 nil 断线（而非 0），且提示「本期数据不完整」
	missDay := end.AddDate(0, 0, -2) // 7 天区间里的第 5 天 (index 4)
	if _, err := pool.Exec(ctx, `DELETE FROM ga_daily_pages WHERE site_id=$1 AND date=$2`, id, missDay); err != nil {
		t.Fatal(err)
	}
	r7 := period.Custom(end.AddDate(0, 0, -6), end)
	if got := m.TableGap(ctx, id, "ga_daily_pages", r7); got != "本期数据不完整" {
		t.Fatalf("missing current day should report 本期数据不完整, got %q", got)
	}
	pa7 := m.PageAnalysis(ctx, site, r7, "/p")
	if len(pa7.Series.Cur) != 7 || pa7.Series.Cur[4] != nil {
		t.Fatalf("deleted site page day should render as nil gap, got %+v", pa7.Series.Cur)
	}
	pd7 := m.PageDetail(ctx, site, r7, "/p")
	if len(pd7.Series.Cur) != 7 || pd7.Series.Cur[4] != nil {
		t.Fatalf("PageDetail deleted day should render as nil gap, got %+v", pd7.Series.Cur)
	}

	// 若当天全站其他页面有明细但 /other-zero 没有浏览量，应返回真实 0（非 nil）
	pz := m.PageAnalysis(ctx, site, r7, "/other-zero")
	if pz.Series.Cur[0] == nil || *pz.Series.Cur[0] != 0 || pz.Series.Cur[4] != nil {
		t.Fatalf("synced day zero-view page should be 0 while deleted site day is nil, got day0=%v day4=%v", pz.Series.Cur[0], pz.Series.Cur[4])
	}
}

func TestLiveCacheRejectsStaleGAPropertyAfterDisconnectAndSwitch(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)

	uid := testdb.User(t, pool, "cache-race@example.test")
	ctx = store.WithUser(ctx, uid)
	id, err := st.CreateSite(ctx, store.Site{Name: "RaceSite", GAProperty: "properties/111", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := st.Site(ctx, id)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":runRealtimeReport") {
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rows": []map[string]any{{"metricValues": []map[string]string{{"value": "777"}}}},
			})
			return
		}
		if strings.Contains(r.URL.Path, "properties/111") {
			once.Do(func() { close(started) })
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rows": []map[string]any{{
				"dimensionValues": []map[string]string{{"value": "cur"}},
				"metricValues":    []map[string]string{{"value": "777"}, {"value": "100"}, {"value": "777"}, {"value": "500"}, {"value": "777"}, {"value": "1000"}},
			}},
		})
	}))
	defer srv.Close()
	m.Google = google.NewWithHTTP(srv.Client(), google.Endpoints{Data: srv.URL})

	r7 := period.Resolve("d7", time.Now().UTC(), time.UTC)
	var wg sync.WaitGroup
	var staleCur metrics.Totals
	var staleRT int
	wg.Add(2)
	go func() {
		defer wg.Done()
		staleCur, _ = m.Totals(ctx, site, r7)
	}()
	<-started
	go func() {
		defer wg.Done()
		staleRT = m.Realtime(ctx, site)
	}()

	// 发起慢 GA 查询后立即断开 GA 连接并清空站点缓存
	if _, err := st.UpdateSite(ctx, store.Site{ID: id, Name: "RaceSite", GAProperty: "", Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	m.ClearSiteCache(ctx, id)
	close(release)
	wg.Wait()

	if staleCur.Users != 0 || staleRT != -1 {
		t.Fatalf("in-flight old GA response must be discarded after disconnect, got users=%d rt=%d", staleCur.Users, staleRT)
	}
	var cached int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM api_cache WHERE starts_with(key, $1)`, "totals:").Scan(&cached)
	if cached != 0 {
		t.Fatalf("stale in-flight GA response must not pollute api_cache, got count=%d", cached)
	}

	// 再次查询已断开的站点，绝不能返回 777
	disconnected, _ := st.Site(ctx, id)
	afterCur, _ := m.Totals(ctx, disconnected, r7)
	if afterCur.Users != 0 || m.Realtime(ctx, disconnected) != -1 {
		t.Fatalf("disconnected site must stay 0/-1, got users=%d rt=%d", afterCur.Users, m.Realtime(ctx, disconnected))
	}
}

func TestOverviewUnevenSyncNoFalseDrop(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "ov-lag@example.test")
	ctx = store.WithUser(ctx, uid)

	idA, _ := st.CreateSite(ctx, store.Site{Name: "SiteA", Timezone: "UTC"})
	idB, _ := st.CreateSite(ctx, store.Site{Name: "SiteB", Timezone: "UTC"})
	siteA, _ := st.Site(ctx, idA)
	siteB, _ := st.Site(ctx, idB)

	end := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	insert := func(sid int64, last time.Time, days int) {
		for i := 0; i < days; i++ {
			d := last.AddDate(0, 0, -i)
			if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
				VALUES($1,$2,20,10,10,20,15,20,100)`, sid, d); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A 同步到 12/13（14 天），B 晚一天只同步到 12/12（14 天），每天固定 20 访客
	insert(idA, end, 14)
	insert(idB, end.AddDate(0, 0, -1), 14)

	ov7 := m.Overview(ctx, []store.Site{siteA, siteB}, period.Resolve("d7", end.AddDate(0, 0, 1), time.UTC), time.UTC)
	if ov7.Visitors != 280 || len(ov7.Series.Cur) != 7 {
		t.Fatalf("aligned d7 window expected 280 visitors & 7 pts, got visitors=%d len=%d", ov7.Visitors, len(ov7.Series.Cur))
	}
	for i, p := range ov7.Series.Cur {
		if p == nil || *p != 40 {
			t.Fatalf("aligned day %d expected 40 (no trailing 20 cliff), got %v", i, p)
		}
	}

	// 自选范围明确包含 12/13 时不能迁移截止日：12/13 仅 B 缺数据，末尾点必须为 nil 并标 VisitorsNoCompare
	ovCustom := m.Overview(ctx, []store.Site{siteA, siteB}, period.Resolve(period.CustomKey(end.AddDate(0, 0, -6), end), end.AddDate(0, 0, 1), time.UTC), time.UTC)
	if !ovCustom.VisitorsNoCompare || ovCustom.VisitorsGap == "" || ovCustom.Series.Cur[6] != nil {
		t.Fatalf("custom range with lagging site must mark gap & nil on trailing day: noCmp=%v gap=%q last=%v",
			ovCustom.VisitorsNoCompare, ovCustom.VisitorsGap, ovCustom.Series.Cur[6])
	}
}

func TestOverviewGSCOnlySiteDoesNotBreakGAComparison(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "gsc-only-ov@example.test")
	ctx = store.WithUser(ctx, uid)

	idA, _ := st.CreateSite(ctx, store.Site{Name: "GA1", GAProperty: "properties/101", Timezone: "UTC"})
	idB, _ := st.CreateSite(ctx, store.Site{Name: "GA2", GAProperty: "properties/102", Timezone: "UTC"})
	idG, _ := st.CreateSite(ctx, store.Site{Name: "GSCOnly", GSCSite: "sc-domain:gsconly.example", Timezone: "UTC"})
	end := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 14; i++ {
		d := end.AddDate(0, 0, -i)
		for _, sid := range []int64{idA, idB} {
			if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
				VALUES($1,$2,20,10,10,20,15,20,100)`, sid, d); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr)
			VALUES($1,$2,20,200,1000)`, idG, d); err != nil {
			t.Fatal(err)
		}
	}
	sites, _ := st.Sites(ctx)
	ov := m.Overview(ctx, sites, period.Resolve("d7", end.AddDate(0, 0, 1), time.UTC), time.UTC)
	if !ov.HasGA || ov.GASites != 2 || ov.Visitors != 280 || ov.VisitorsPrev != 280 || ov.VisitorsNoCompare || ov.VisitorsGap != "" {
		t.Fatalf("GSC-only site must not pollute GA count or comparison: hasGA=%v gaSites=%d vis=%d prev=%d noCmp=%v gap=%q",
			ov.HasGA, ov.GASites, ov.Visitors, ov.VisitorsPrev, ov.VisitorsNoCompare, ov.VisitorsGap)
	}
	gscCard := ov.Cards[2]
	if gscCard.HasGA || gscCard.VisitorsNoCompare || !gscCard.HasSearch || gscCard.Clicks != 140 || gscCard.Status != "flat" {
		t.Fatalf("unexpected GSC-only card state: %+v", gscCard)
	}

	// 纯 GSC-only 站点（无 GA）：概览 ov.HasGA=false, GASites=0；单站 Tiles 中 GA 指标均为 HasVal=false（显示 —），搜索点击正常
	siteG, _ := st.Site(ctx, idG)
	ovOnlyGSC := m.Overview(ctx, []store.Site{siteG}, period.Resolve("d7", end.AddDate(0, 0, 1), time.UTC), time.UTC)
	if ovOnlyGSC.HasGA || ovOnlyGSC.GASites != 0 || ovOnlyGSC.Clicks != 140 {
		t.Fatalf("pure GSC-only overview expected HasGA=false GASites=0 Clicks=140, got %+v", ovOnlyGSC)
	}
	tiles := m.Tiles(ctx, siteG, period.Custom(end.AddDate(0, 0, -6), end))
	for _, tl := range tiles {
		if tl.Key != "sc" && tl.Key != "pos" && tl.HasVal {
			t.Errorf("GSC-only site GA tile %s should have HasVal=false (render —), got %+v", tl.Key, tl)
		}
		if tl.Key == "sc" && (!tl.HasVal || tl.Cur != 140) {
			t.Errorf("GSC-only site sc tile expected 140, got %+v", tl)
		}
	}
}

func TestOverviewMultiSiteSearchLagNoFalseGrowth(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "gsc-lag-ov@example.test")
	ctx = store.WithUser(ctx, uid)

	idA, _ := st.CreateSite(ctx, store.Site{Name: "A", GSCSite: "sc-domain:a.example", Timezone: "UTC"})
	idB, _ := st.CreateSite(ctx, store.Site{Name: "B", GSCSite: "sc-domain:b.example", Timezone: "UTC"})
	dec13 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		_, _ = pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, idA, d)
		_, _ = pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES($1,$2,20,20)`, idB, d)
		clicksA := 20
		if i >= 7 {
			clicksA = 10
		}
		_, _ = pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,$3,200,1000)`, idA, d, clicksA)
	}
	// B 站上周 700 点击，本周尚未同步
	for i := 7; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		_, _ = pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,100,1000,5000)`, idB, d)
	}
	sites, _ := st.Sites(ctx)
	r7 := period.Resolve("d7", dec13.AddDate(0, 0, 1), time.UTC)
	ov1 := m.Overview(ctx, sites, r7, time.UTC)
	if !ov1.HasSearch || ov1.Clicks != 140 || ov1.ClicksPrev != 770 || !ov1.ClicksNoCompare || ov1.ClicksGap != "本期数据不完整" {
		t.Fatalf("unsynced GSC site must mark ClicksNoCompare (no +100%% false growth): %+v", ov1)
	}

	// B 站仅同步本周第 1 天（12/07 = 100 点击 vs 12/06 = 100 点击）：不能显示 +41.2% 涨幅，且单站卡片本身也要标为不完整
	_, _ = pool.Exec(ctx, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,100,1000,5000)`,
		idB, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	ov2 := m.Overview(ctx, sites, r7, time.UTC)
	if !ov2.HasSearch || ov2.Clicks != 240 || ov2.ClicksPrev != 770 || !ov2.ClicksNoCompare || ov2.ClicksGap != "本期数据不完整" {
		t.Fatalf("1-day lagged GSC site must mark ClicksNoCompare (no +41.2%% false growth): %+v", ov2)
	}
	if !ov2.Cards[1].ClicksNoCompare || ov2.Cards[1].ClicksGap != "本期数据不完整" {
		t.Fatalf("lagging B card (>MaxShiftDays) must also mark ClicksNoCompare: %+v", ov2.Cards[1])
	}

	// P2：绑定同一 GSC 资源（如 sc-domain）的两个站，概览总点击不能翻倍累计
	uidDup := testdb.User(t, pool, "gsc-dup-ov@example.test")
	ctxDup := store.WithUser(context.Background(), uidDup)
	d1, _ := st.CreateSite(ctxDup, store.Site{Name: "Dup1", GSCSite: "sc-domain:dup.example", Timezone: "UTC"})
	d2, _ := st.CreateSite(ctxDup, store.Site{Name: "Dup2", GSCSite: "SC-Domain:dup.example ", Timezone: "UTC"})
	for i := 0; i < 14; i++ {
		d := dec13.AddDate(0, 0, -i)
		_, _ = pool.Exec(ctxDup, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,20,200,1000)`, d1, d)
		_, _ = pool.Exec(ctxDup, `INSERT INTO gsc_daily(site_id,date,clicks,impressions,pos_x_impr) VALUES($1,$2,20,200,1000)`, d2, d)
	}
	dupSites, _ := st.Sites(ctxDup)
	ovDup := m.Overview(ctxDup, dupSites, r7, time.UTC)
	if ovDup.Clicks != 140 || ovDup.ClicksPrev != 140 {
		t.Fatalf("same GSCSite bound on two sites must count 140 once instead of 280: cur=%d prev=%d", ovDup.Clicks, ovDup.ClicksPrev)
	}
}

func TestLiveTilesWithoutHourlyBaselineDisableComparison(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Open(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	m := metrics.New(st, syncer.New(st, log), log)
	uid := testdb.User(t, pool, "live-tiles@example.test")
	ctx = store.WithUser(ctx, uid)
	id, err := st.CreateSite(ctx, store.Site{Name: "LiveSite", GAProperty: "properties/301", Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := st.Site(ctx, id)
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	yesterday := now.AddDate(0, 0, -1).Truncate(24 * time.Hour)
	_, _ = pool.Exec(ctx, `INSERT INTO ga_hourly(site_id,date,hour,sessions,users) VALUES($1,$2,10,50,40)`, id, yesterday)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rows": []map[string]any{{
				"dimensionValues": []map[string]string{{"value": "cur"}},
				"metricValues":    []map[string]string{{"value": "60"}, {"value": "20"}, {"value": "80"}, {"value": "40"}, {"value": "120"}, {"value": "600"}},
			}},
		})
	}))
	defer srv.Close()
	m.Google = google.NewWithHTTP(srv.Client(), google.Endpoints{Data: srv.URL})

	tiles := m.Tiles(ctx, site, period.Resolve("today", now, time.UTC))
	byKey := map[string]metrics.Tile{}
	for _, tl := range tiles {
		byKey[tl.Key] = tl
	}
	if byKey["v"].NoCompare || byKey["v"].Prev != 40 {
		t.Fatalf("live visitors has hourly baseline and should compare against 40: %+v", byKey["v"])
	}
	for _, k := range []string{"pv", "newShare", "ret", "ppv", "dur", "eng"} {
		if !byKey[k].NoCompare || byKey[k].Prev != 0 {
			t.Fatalf("live metric %s lacks hourly baseline and must mark NoCompare with Prev=0: %+v", k, byKey[k])
		}
	}
}
