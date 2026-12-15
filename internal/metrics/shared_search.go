package metrics

import (
	"context"
	"time"

	"pingoo/internal/period"
	"pingoo/internal/store"
)

// SearchSummary 只用于跨站汇总，单站仍展示自己的同步进度。
type SearchSummary struct {
	Cur, Prev int
	HasData   bool
	Window    period.Range
	Gap       string
}

// SharedSearch 只为重复绑定的资源查一次明细。报告使用固定窗口，概览允许常规 GSC 延迟。
func (m *Svc) SharedSearch(ctx context.Context, sites []store.Site, r period.Range, fixed bool) map[string]SearchSummary {
	if r.Hourly {
		return nil
	}
	groups := make(map[string][]int64)
	for _, site := range sites {
		if key := NormGSCSite(site.GSCSite); key != "" {
			groups[key] = append(groups[key], site.ID)
		}
	}
	out := make(map[string]SearchSummary)
	for key, ids := range groups {
		if len(ids) > 1 {
			out[key] = m.sharedSearch(ctx, ids, r, fixed)
		}
	}
	return out
}

func (m *Svc) sharedSearch(ctx context.Context, ids []int64, r period.Range, fixed bool) SearchSummary {
	// 同一天优先采用最近一次成功同步的数据。没有同步记录时按站点 ID 稳定地选取。
	missing := SearchSummary{Window: r, Gap: "本期数据不完整"}
	rows, err := m.Store.Pool.Query(ctx, `SELECT DISTINCT ON (d.date) d.date,d.clicks
		FROM gsc_daily d LEFT JOIN sync_state s ON s.site_id=d.site_id AND s.source='gsc' AND s.status='ok'
		WHERE d.site_id=ANY($1) AND (d.date BETWEEN $2 AND $3 OR d.date BETWEEN $4 AND $5)
		ORDER BY d.date,s.updated_at DESC NULLS LAST,d.site_id`, ids, r.Start, r.End, r.PrevStart, r.PrevEnd)
	if err != nil {
		return missing
	}
	defer rows.Close()
	days := map[string]int{}
	var last time.Time
	for rows.Next() {
		var date time.Time
		var clicks int
		if err := rows.Scan(&date, &clicks); err != nil {
			return missing
		}
		days[period.D(date)] = clicks
		last = date
	}
	if rows.Err() != nil || last.IsZero() {
		return missing
	}
	sum := func(dates []time.Time) (total, covered int) {
		for _, d := range dates {
			if clicks, ok := days[period.D(d)]; ok {
				total += clicks
				covered++
			}
		}
		return
	}
	w := r.ClampEnd(last)
	if w.Days == 0 {
		missing.Prev, _ = sum(r.PrevDates())
		return missing
	}
	eval := r
	if !fixed {
		eval = SearchWindow(r, w)
	}
	cur, n := sum(eval.Dates())
	prev, p := sum(eval.PrevDates())
	return SearchSummary{Cur: cur, Prev: prev, HasData: n > 0, Window: w, Gap: CoverageGap(n, eval.Days, p, period.DaysBetween(eval.PrevStart, eval.PrevEnd)+1)}
}
