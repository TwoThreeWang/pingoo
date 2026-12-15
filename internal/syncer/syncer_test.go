package syncer

import (
	"errors"
	"testing"
	"time"

	"pingoo/internal/google"
)

func TestTrimLongTail(t *testing.T) {
	d1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	var rows [][]any
	// 第一天：2,100 行有 10 次浏览、400 行只有 1 次，再加 50 行有 5 次（排在 2,000 名之后，但 ≥3 也要保留）
	for i := 0; i < 2500; i++ {
		v := 1
		if i < 2100 {
			v = 10
		}
		rows = append(rows, []any{int64(1), d1, "/p", "t", v})
	}
	for i := 0; i < 50; i++ {
		rows = append(rows, []any{int64(1), d1, "/q", "t", 5})
	}
	// 第二天：只有 10 行，全部保留
	for i := 0; i < 10; i++ {
		rows = append(rows, []any{int64(1), d2, "/r", "t", 1})
	}
	out := trimLongTail(rows, 4)
	n1, n2, fives := 0, 0, 0
	for _, r := range out {
		if r[1].(time.Time).Equal(d1) {
			n1++
			if r[4].(int) == 5 {
				fives++
			}
		} else {
			n2++
		}
	}
	if n1 != 2150 || fives != 50 || n2 != 10 {
		t.Fatalf("day1=%d (fives=%d) day2=%d", n1, fives, n2)
	}
}

// split：明细保留期以前的日子只要每日总数，每日总数保留期以前的干脆不要。
func TestWindowSplit(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC) }
	w := window{detail: d(10), total: d(5), yesterday: d(20)}
	tc, tok, fc, fok := w.split(d(1), d(20))
	if !tok || tc != (chunk{d(5), d(9)}) || !fok || fc != (chunk{d(10), d(20)}) {
		t.Fatalf("从很早开始：totals=%v %v full=%v %v", tc, tok, fc, fok)
	}
	if _, tok, fc, fok := w.split(d(18), d(20)); tok || !fok || fc != (chunk{d(18), d(20)}) {
		t.Fatalf("只同步最近几天不需要单独补总数: %v %v", tok, fc)
	}
	if tc, tok, _, fok := w.split(d(6), d(8)); !tok || fok || tc != (chunk{d(6), d(8)}) {
		t.Fatalf("整段都在明细保留期以前: %v %v %v", tc, tok, fok)
	}
}

func TestSiteLockMutualExclusion(t *testing.T) {
	s := New(nil, nil)
	unlock1, ok1 := s.TryLockSite(42)
	if !ok1 {
		t.Fatal("first TryLockSite should succeed")
	}
	if _, ok2 := s.TryLockSite(42); ok2 {
		t.Fatal("second TryLockSite for same site should fail while locked")
	}
	unlockOther, okOther := s.TryLockSite(99)
	if !okOther {
		t.Fatal("TryLockSite for different site should succeed")
	}
	unlockOther()
	unlock1()
	unlockAgain, okAgain := s.TryLockSite(42)
	if !okAgain {
		t.Fatal("TryLockSite after unlock should succeed")
	}
	unlockAgain()
}

func TestGADailyTablePreserveAdsAndShortRowGuards(t *testing.T) {
	run := func(dims, metrics []string) (*google.Report, error) {
		switch {
		case len(metrics) == 3 && metrics[0] == "totalAdRevenue":
			return nil, errors.New("ad api down")
		case len(dims) == 2 && dims[1] == "newVsReturning":
			return &google.Report{Rows: []google.Row{
				{Dims: []string{"20261201", "returning"}, Metrics: []float64{4}},
			}}, nil
		default:
			return &google.Report{Rows: []google.Row{
				{Dims: []string{"20261201"}, Metrics: []float64{10, 5, 12, 8, 20, 300}},
			}}, nil
		}
	}
	tbl, ai, err := gaDailyTable(run, 1, time.UTC)
	if err != nil {
		t.Fatalf("expected non-fatal ad error with preserveAds, got %v", err)
	}
	if ai.err == nil || !tbl.preserveAds {
		t.Fatalf("ad error must set preserveAds=true so historical ad_revenue is untouched: ai.err=%v preserveAds=%v", ai.err, tbl.preserveAds)
	}
	if len(tbl.rows) != 1 || tbl.rows[0][4].(int) != 4 {
		t.Fatalf("unexpected valid rows: %+v", tbl.rows)
	}
}

func TestGADailyTableRejectsIncompleteData(t *testing.T) {
	for _, broken := range []string{"activeUsers", "newVsReturning", "totalAdRevenue"} {
		t.Run(broken, func(t *testing.T) {
			run := func(dims, metrics []string) (*google.Report, error) {
				row := google.Row{Dims: []string{"20261201"}, Metrics: make([]float64, len(metrics))}
				if len(dims) == 2 && broken != "newVsReturning" {
					row.Dims = append(row.Dims, "returning")
				}
				if len(dims) == 1 && metrics[0] == broken {
					row.Metrics = row.Metrics[:1]
				}
				return &google.Report{Rows: []google.Row{row}}, nil
			}
			tbl, ai, err := gaDailyTable(run, 1, time.UTC)
			if broken == "totalAdRevenue" {
				if ai.err == nil || !tbl.preserveAds {
					t.Fatal("广告响应损坏时必须保留旧收入")
				}
			} else if err == nil {
				t.Fatal("不完整的数据不能用于替换历史记录")
			}
		})
	}
}
