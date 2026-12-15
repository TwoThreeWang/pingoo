package metrics

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"pingoo/internal/period"
	"pingoo/internal/store"
)

func TestCoverageGapLabels(t *testing.T) {
	if got := CoverageGap(7, 7, 7, 7); got != "" {
		t.Fatalf("complete coverage should have empty gap, got %q", got)
	}
	if got := CoverageGap(6, 7, 7, 7); got != "本期数据不完整" {
		t.Fatalf("missing current day should report 本期数据不完整, got %q", got)
	}
	if got := CoverageGap(28, 28, 4, 28); got != "对比期数据不完整" {
		t.Fatalf("missing prev days should report 对比期数据不完整, got %q", got)
	}
	if got := CoverageGap(32, 90, 0, 90); got != "本期与对比期数据不完整" {
		t.Fatalf("both incomplete should report 本期与对比期数据不完整, got %q", got)
	}
}

func TestMergeOverviewSeriesAlignsByDateOrderIndependent(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	ptr := func(v float64) *float64 { return &v }
	makeCard := func(end int, vals []float64) SiteCard {
		r := period.Custom(day(end-len(vals)+1), day(end))
		cur := make([]*float64, len(vals))
		var labels []string
		for i, v := range vals {
			cur[i] = ptr(v)
			labels = append(labels, period.MD(r.Dates()[i]))
		}
		return SiteCard{Series: Series{Dates: r.Dates(), Labels: labels, Cur: cur}}
	}

	// 站点 A 同步到 12 月 13 日（13 日 80），站点 B 同步到 12 月 12 日（12 日 60）。
	// 12-10..12-12 两侧均已同步，合计为 [20, 20, 100]（与站点顺序无关）；
	// 12-13 仅有 A 已同步、B 尚未同步，不能把单站 80 当作两站合计（必须留作 nil 并标 partialCur=true）。
	a := makeCard(13, []float64{10, 10, 40, 80}) // 12-10..12-13
	b := makeCard(12, []float64{10, 10, 10, 60}) // 12-09..12-12
	baseRange := period.Custom(day(10), day(13))

	ab, abCurGap, _ := mergeOverviewSeries(baseRange, []SiteCard{a, b}, day(13))
	ba, baCurGap, _ := mergeOverviewSeries(baseRange, []SiteCard{b, a}, day(13))

	if len(ab.Cur) != 4 || len(ba.Cur) != 4 || !abCurGap || !baCurGap {
		t.Fatalf("unexpected series lengths or gap flag: len=(%d,%d) gap=(%v,%v)", len(ab.Cur), len(ba.Cur), abCurGap, baCurGap)
	}
	want := []float64{20, 20, 100} // 12-10..12-12 完整日期合计
	for i := range want {
		if ab.Labels[i] != ba.Labels[i] || ab.Cur[i] == nil || ba.Cur[i] == nil {
			t.Fatalf("index %d mismatch: labels=(%s,%s) vals=(%v,%v)", i, ab.Labels[i], ba.Labels[i], ab.Cur[i], ba.Cur[i])
		}
		if *ab.Cur[i] != want[i] || *ba.Cur[i] != want[i] {
			t.Fatalf("date %s expected %.0f regardless of site order, got ab=%.0f ba=%.0f", ab.Labels[i], want[i], *ab.Cur[i], *ba.Cur[i])
		}
	}
	if ab.Cur[3] != nil || ba.Cur[3] != nil {
		t.Fatalf("partial trailing day 12-13 must be nil instead of partial sum, got ab=%v ba=%v", ab.Cur[3], ba.Cur[3])
	}
}

func TestMergeOverviewSeriesMarksPartialTrailingDayMissing(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	ptr := func(v float64) *float64 { return &v }
	// 复现每日固定 20 访客、两站同步差一天时的趋势：前 6 天合计 40，第 7 天不能跌成 20，必须断线(nil)+partialCur
	r := period.Custom(day(7), day(13))
	dates := r.Dates()
	makePts := func(days int) []*float64 {
		out := make([]*float64, len(dates))
		for i := 0; i < days; i++ {
			out[i] = ptr(20)
		}
		return out
	}
	c1 := SiteCard{Series: Series{Dates: dates, Cur: makePts(7)}}
	c2 := SiteCard{Series: Series{Dates: dates, Cur: makePts(6)}}
	gscOnly := SiteCard{Series: Series{Dates: dates, Cur: make([]*float64, 7)}} // GSC-only 站点不应拉低全部均值

	s, partialCur, partialPrev := mergeOverviewSeries(r, []SiteCard{c1, c2, gscOnly}, day(13))
	if !partialCur || partialPrev {
		t.Fatalf("expected partialCur=true, partialPrev=false, got (%v, %v)", partialCur, partialPrev)
	}
	for i := 0; i < 6; i++ {
		if s.Cur[i] == nil || *s.Cur[i] != 40 {
			t.Fatalf("day %d expected 40, got %v", i, s.Cur[i])
		}
	}
	if s.Cur[6] != nil {
		t.Fatalf("trailing partial day expected nil gap (never 20 drop), got %.0f", *s.Cur[6])
	}
}

func TestCommonOverviewRangeAlignsRecentLaggingSites(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	r7 := period.Resolve("d7", now, time.UTC) // Dec 7..13
	dec13 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	dec12 := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	dec03 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC) // > MaxShiftDays

	ovRange, ovLatest := commonOverviewRange(r7, []time.Time{dec13, dec12})
	if !ovLatest.Equal(dec12) || period.D(ovRange.Start) != "2026-12-06" || period.D(ovRange.End) != "2026-12-12" {
		t.Fatalf("1-day lag should unify window to Dec 6..Dec 12, got latest=%s range=%s..%s",
			period.D(ovLatest), period.D(ovRange.Start), period.D(ovRange.End))
	}
	// 长期停更站点（超过 MaxShiftDays）或零值站点不应把整个概览拉退十天
	ovRange2, ovLatest2 := commonOverviewRange(r7, []time.Time{dec13, dec03, {}})
	if !ovLatest2.Equal(dec13) || period.D(ovRange2.End) != "2026-12-13" {
		t.Fatalf("stale/zero site should not pull window back past Dec 13, got latest=%s end=%s",
			period.D(ovLatest2), period.D(ovRange2.End))
	}

	// Dec 12 与 Dec 9 两个站点（今天=12/14）：只计算一次 OverviewRange 时截止到 12/12，不把超过 3 天窗口的 12/09 纳入
	ovRange3, ovLatest3 := commonOverviewRange(r7, []time.Time{dec12, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)})
	if !ovLatest3.Equal(dec12) || period.D(ovRange3.End) != "2026-12-12" {
		t.Fatalf("single pass should align to Dec 12 without Dec 9 shift, got latest=%s end=%s",
			period.D(ovLatest3), period.D(ovRange3.End))
	}
}

func TestTotalsCacheKeyAndMemGenInvalidation(t *testing.T) {
	r := period.Custom(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	kEmpty := totalsCacheKey(store.Site{ID: 7}, r)
	if kEmpty != "totals:7:custom:2026-12-01:2026-12-07:2026-11-24" {
		t.Fatalf("unexpected empty-GA cache key: %s", kEmpty)
	}
	k1 := totalsCacheKey(store.Site{ID: 7, GAProperty: "properties/111"}, r)
	k2 := totalsCacheKey(store.Site{ID: 7, GAProperty: "properties/222"}, r)
	if k1 == k2 || k1 == kEmpty {
		t.Fatalf("different GA properties must produce isolated cache keys: k1=%s k2=%s empty=%s", k1, k2, kEmpty)
	}

	m := New(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	site := store.Site{ID: 7, GAProperty: "properties/111"}
	gen, epoch := m.memToken(site.ID)
	m.ClearSiteCache(context.Background(), site.ID)
	if m.memSetIfSiteGA(context.Background(), "rt:7:properties/111", 777, time.Minute, site, gen, epoch) {
		t.Fatal("memSetIfSiteGA must reject write whose memGen was invalidated mid-flight")
	}
	if _, ok := m.memGet("rt:7:properties/111"); ok {
		t.Fatal("stale in-flight value must not appear in mem cache")
	}
}

func TestCardStatusGSCOnlyAndMixedOverview(t *testing.T) {
	if st := cardStatus(SiteCard{HasGA: false, HasSearch: true, Clicks: 140, ClicksPrev: 140}); st != "flat" {
		t.Fatalf("GSC-only site with 140 clicks must not be empty, got %q", st)
	}
	if st := cardStatus(SiteCard{HasGA: false, HasSearch: true, Clicks: 200, ClicksPrev: 100}); st != "up" {
		t.Fatalf("GSC-only growth expected up, got %q", st)
	}
	if st := cardStatus(SiteCard{HasGA: false, HasSearch: true, Clicks: 140, ClicksPrev: 20, ClicksNoCompare: true}); st != "flat" {
		t.Fatalf("GSC-only incomplete comparison must stay flat, got %q", st)
	}
	if st := cardStatus(SiteCard{HasGA: false, HasSearch: false}); st != "empty" {
		t.Fatalf("site without GA or search must be empty, got %q", st)
	}
	if st := cardStatus(SiteCard{HasGA: true, Visitors: 0, VisitorsPrev: 0}); st != "empty" {
		t.Fatalf("GA site with zero traffic must be empty, got %q", st)
	}
}

func TestMergeOverviewSeriesPreservesPrevOnlySite(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	ptr := func(v float64) *float64 { return &v }
	r := period.Custom(day(7), day(13))
	dates, prevDates := r.Dates(), r.PrevDates()
	pts := func(val float64) []*float64 {
		out := make([]*float64, 7)
		for i := range out {
			out[i] = ptr(val)
		}
		return out
	}

	// A 站两期均有每天 20（140 对 140），B 站上期每天 100（700）但本期无 GA 数据（全 nil）
	// 合计应为 140 对 840，绝不能把 B 站从对比期基数中漏掉导致图表显示 140 对 140
	a := SiteCard{HasGA: true, Series: Series{Dates: dates, PrevDates: prevDates, Cur: pts(20), Prev: pts(20)}}
	b := SiteCard{HasGA: true, Series: Series{Dates: dates, PrevDates: prevDates, Cur: make([]*float64, 7), Prev: pts(100)}}

	for _, cards := range [][]SiteCard{{a, b}, {b, a}} {
		s, partialCur, partialPrev := mergeOverviewSeries(r, cards, day(13))
		if !partialCur || partialPrev {
			t.Fatalf("expected partialCur=true partialPrev=false, got (%v, %v)", partialCur, partialPrev)
		}
		var curSum, prevSum float64
		for _, p := range s.Cur {
			if p == nil {
				t.Fatal("expected non-nil cur point from A")
			}
			curSum += *p
		}
		for _, p := range s.Prev {
			if p == nil {
				t.Fatal("expected non-nil prev point summing A+B")
			}
			prevSum += *p
		}
		if curSum != 140 || prevSum != 840 {
			t.Fatalf("overview series mismatch: got cur=%.0f prev=%.0f, want 140 vs 840", curSum, prevSum)
		}
	}
}

func TestTotalsFromRowShortMetricsNoPanic(t *testing.T) {
	if got := totalsFromRow([]float64{10, 5}); got != (Totals{}) {
		t.Fatalf("short metrics row should safely return zero Totals, got %+v", got)
	}
	if got := totalsFromRow(nil); got != (Totals{}) {
		t.Fatalf("nil metrics row should safely return zero Totals, got %+v", got)
	}
}
