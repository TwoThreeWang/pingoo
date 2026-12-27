package metrics

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"pingoo/internal/period"
	"pingoo/internal/store"
)

type SiteCard struct {
	Site              store.Site
	HasGA             bool
	HasGSC            bool
	Visitors          int
	VisitorsPrev      int
	VisitorsNoCompare bool
	VisitorsGap       string
	Approx            bool
	PV, PVPrev        int
	Clicks            int
	ClicksPrev        int
	HasSearch         bool
	ClicksNoCompare   bool
	ClicksGap         string
	clicksWindow      period.Range
	Live              int // -1 表示未知
	Series            Series
	Status            string // anomaly / down / up / flat / empty
	Highlight         *store.Signal
	Annotation        *Annotation
	Delta             float64
	// 网站上的广告收入（GA4 关联了 AdSense 才有；各网站货币可能不同，所以不做合计）
	HasAds               bool
	AdsNoCompare         bool
	AdsGap               string
	AdRevenue, AdRevPrev float64
}

type Annotation struct {
	I    int    `json:"i"`
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

type Overview struct {
	Range             period.Range
	Cards             []SiteCard
	Signals           []store.Signal
	HasGA             bool
	GASites           int
	Visitors          int
	VisitorsPrev      int
	VisitorsNoCompare bool
	VisitorsGap       string
	Clicks            int
	ClicksPrev        int
	HasSearch         bool
	ClicksNoCompare   bool
	ClicksGap         string
	Live              int
	LiveSites         int
	LiveKnown         bool
	Series            Series
	GSCLatest         time.Time
	GALatest          time.Time
	LastSync          time.Time
	Approx            bool // 有网站的访客数是近似值
}

// SyncedRange 解析日期范围；如果最近几天的数据还没同步进来，就让范围以最后一个有数据的日子结束。
func (m *Svc) SyncedRange(ctx context.Context, site store.Site, key string) period.Range {
	r := period.Resolve(key, time.Now(), site.Location())
	if r.Hourly {
		return r
	}
	return r.EndAt(m.GALatest(ctx, site.ID))
}

// SearchTotals 返回某段时间的搜索点击；即使本期尚未同步，也保留对比期点击。
func (m *Svc) SearchTotals(ctx context.Context, siteID int64, r period.Range, latest time.Time) (cur, prev int, ok bool) {
	if r.Hourly || latest.IsZero() {
		return 0, 0, false
	}
	cr := SearchWindow(r, r.ClampEnd(latest))
	err := m.Store.Pool.QueryRow(ctx, `SELECT coalesce(sum(clicks) FILTER (WHERE date BETWEEN $2 AND $3),0),
		coalesce(sum(clicks) FILTER (WHERE date BETWEEN $4 AND $5),0), count(*) FILTER (WHERE date BETWEEN $2 AND $3)>0
		FROM gsc_daily WHERE site_id=$1 AND date BETWEEN $4 AND $3`,
		siteID, cr.Start, cr.End, cr.PrevStart, cr.PrevEnd).Scan(&cur, &prev, &ok)
	return cur, prev, err == nil && ok
}

// NormGSCSite 规范化 Search Console 资源标识，用于去重同一资产下的重复站点统计。
func NormGSCSite(s string) string {
	s = strings.TrimSpace(s)
	if scheme, rest, ok := strings.Cut(s, "://"); ok {
		// 只有协议和主机名不区分大小写，URL 前缀的路径需要原样保留。
		i := strings.IndexAny(rest, "/?#")
		if i < 0 {
			i = len(rest)
		}
		return strings.ToLower(scheme+"://"+rest[:i]) + rest[i:]
	}
	return strings.ToLower(s)
}

// ExactSearchTotals 返回严格按 r.Start..r.End 与 r.PrevStart..r.PrevEnd 汇总的搜索点击，不截断对比期窗口。
func (m *Svc) ExactSearchTotals(ctx context.Context, siteID int64, r period.Range) (cur, prev int) {
	cur, prev, _, _ = m.ExactSearchCounts(ctx, siteID, r)
	return
}

// ExactSearchCounts 使用同一组固定日期，避免搜索延迟导致点击和曝光的统计窗口不一致。
func (m *Svc) ExactSearchCounts(ctx context.Context, siteID int64, r period.Range) (cur, prev, impressions, prevImpressions int) {
	if r.Hourly {
		return
	}
	_ = m.Store.Pool.QueryRow(ctx, `SELECT coalesce(sum(clicks) FILTER (WHERE date BETWEEN $2 AND $3),0),
		coalesce(sum(clicks) FILTER (WHERE date BETWEEN $4 AND $5),0),
		coalesce(sum(impressions) FILTER (WHERE date BETWEEN $2 AND $3),0),
		coalesce(sum(impressions) FILTER (WHERE date BETWEEN $4 AND $5),0)
		FROM gsc_daily WHERE site_id=$1 AND date BETWEEN $4 AND $3`,
		siteID, r.Start, r.End, r.PrevStart, r.PrevEnd).Scan(&cur, &prev, &impressions, &prevImpressions)
	return
}

// SearchWindowGap 按与搜索汇总一致的窗口校验覆盖。
func (m *Svc) SearchWindowGap(ctx context.Context, siteID int64, r, cr period.Range) string {
	return m.TableGap(ctx, siteID, "gsc_daily", SearchWindow(r, cr))
}

// commonOverviewRange 为多网站概览挑选统一、稳定的截止日：当非自选、非按小时范围中存在多个同步进度略差 1~3 天的站点时，
// 统一对齐到所有近期已同步站点共同达到的最新一天，避免聚合总访客把不同日期拼在一起、或在最后一天出现虚假暴跌。
func commonOverviewRange(r period.Range, gaLatests []time.Time) (period.Range, time.Time) {
	var maxGA, minShiftGA, minShiftDate time.Time
	for _, t := range gaLatests {
		if t.IsZero() {
			continue
		}
		if t.After(maxGA) {
			maxGA = t
		}
		if !r.Hourly && !r.IsCustom {
			d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, r.End.Location())
			if d.After(r.End) {
				d = r.End
			}
			if period.DaysBetween(d, r.End) <= period.MaxShiftDays {
				if minShiftDate.IsZero() || d.Before(minShiftDate) {
					minShiftDate = d
					minShiftGA = t
				}
			}
		}
	}
	if r.Hourly || r.IsCustom {
		return r, maxGA
	}
	ovLatest := maxGA
	if !minShiftGA.IsZero() {
		ovLatest = minShiftGA
	}
	return r.EndAt(ovLatest).WithCompare(r.Compare), ovLatest
}

// OverviewRange 返回多网站概览当前统一的统计窗口与已同步最新 GA 日期；供概览页与全部网站 AI 摘要共用同一口径。
func (m *Svc) OverviewRange(ctx context.Context, sites []store.Site, r period.Range) (period.Range, time.Time) {
	if len(sites) == 0 || r.Hourly || r.IsCustom {
		return r, time.Time{}
	}
	gaLatests := make([]time.Time, len(sites))
	var wg sync.WaitGroup
	for i, site := range sites {
		wg.Add(1)
		go func(i int, site store.Site) {
			defer wg.Done()
			gaLatests[i] = m.GALatest(ctx, site.ID)
		}(i, site)
	}
	wg.Wait()
	return commonOverviewRange(r, gaLatests)
}

func (m *Svc) Overview(ctx context.Context, sites []store.Site, r period.Range, loc *time.Location) Overview {
	ov := Overview{Range: r, Live: 0}
	ov.Signals, _ = m.Store.OpenSignals(ctx, 0, 14)
	// 卡片上的亮点优先挑突发的事件（统计中断、暴涨暴跌、飙升、排名下滑），其次才是长期问题
	topSignal := map[int64]*store.Signal{}
	for i := range ov.Signals {
		s := &ov.Signals[i]
		cur := topSignal[s.SiteID]
		if cur == nil || kindPriority(s.Kind) < kindPriority(cur.Kind) ||
			(kindPriority(s.Kind) == kindPriority(cur.Kind) && s.EventDate.After(cur.EventDate)) {
			topSignal[s.SiteID] = s
		}
	}
	ov.LastSync = m.LastSyncAt(ctx)

	gaLatests := make([]time.Time, len(sites))
	gscLatests := make([]time.Time, len(sites))
	var latestWG sync.WaitGroup
	for i, site := range sites {
		latestWG.Add(1)
		go func(i int, site store.Site) {
			defer latestWG.Done()
			gaLatests[i] = m.GALatest(ctx, site.ID)
			gscLatests[i] = m.GSCLatest(ctx, site.ID)
		}(i, site)
	}
	latestWG.Wait()
	for _, t := range gscLatests {
		if t.After(ov.GSCLatest) {
			ov.GSCLatest = t
		}
	}
	ovRange, ovLatest := commonOverviewRange(r, gaLatests)
	ov.GALatest = ovLatest

	cards := make([]SiteCard, len(sites))
	var wg sync.WaitGroup
	for i, site := range sites {
		wg.Add(1)
		go func(i int, site store.Site) {
			defer wg.Done()
			sr := ovRange
			if r.Hourly {
				sr = period.Resolve(r.Key, time.Now(), site.Location()).WithCompare(r.Compare)
			}
			c := SiteCard{Site: site}
			c.HasGA = site.Demo || site.GAProperty != "" || !gaLatests[i].IsZero()
			if c.HasGA {
				cur, prev := m.Totals(ctx, site, sr)
				c.Visitors, c.VisitorsPrev, c.Approx = cur.Users, prev.Users, cur.Approx
				c.VisitorsGap = m.TotalsGap(ctx, site.ID, sr, cur, prev)
				c.VisitorsNoCompare = c.VisitorsGap != ""
				c.PV, c.PVPrev = cur.PV, prev.PV
				c.Series = m.VisitorSeries(ctx, site, sr)
				if !sr.Live && m.HasAds(ctx, site.ID) {
					c.HasAds = true
					c.AdRevenue = m.AdTotals(ctx, site.ID, sr.Start, sr.End).Revenue
					c.AdRevPrev = m.AdTotals(ctx, site.ID, sr.PrevStart, sr.PrevEnd).Revenue
					c.AdsGap = m.TableGap(ctx, site.ID, "ga_daily", sr.Daily())
					c.AdsNoCompare = c.AdsGap != ""
				}
			}
			sr = sr.Daily()
			gscLatest := gscLatests[i]
			c.HasGSC = site.Demo || site.GSCSite != "" || !gscLatest.IsZero()
			c.Clicks, c.ClicksPrev, c.HasSearch = m.SearchTotals(ctx, site.ID, sr, gscLatest)
			if c.HasSearch {
				cr := sr.ClampEnd(gscLatest)
				c.clicksWindow = cr
				c.ClicksGap = m.SearchWindowGap(ctx, site.ID, sr, cr)
				c.ClicksNoCompare = c.ClicksGap != ""
			} else if !sr.Hourly && c.HasGSC {
				c.ClicksGap = m.TableGap(ctx, site.ID, "gsc_daily", sr)
				if c.ClicksGap == "" {
					c.ClicksGap = "本期数据不完整"
				}
				c.ClicksNoCompare = true
			}
			c.Live = -1 // “此刻在线”改成页面加载后异步取（见 LiveCounts），不在首屏阻塞等 GA 实时接口
			c.Highlight = topSignal[site.ID]
			if c.HasGA && !c.VisitorsNoCompare {
				c.Delta = pct(float64(c.Visitors), float64(c.VisitorsPrev))
				if math.IsInf(c.Delta, 0) || math.IsNaN(c.Delta) {
					c.Delta = 0
				}
			} else if !c.HasGA && c.HasSearch && !c.ClicksNoCompare {
				c.Delta = pct(float64(c.Clicks), float64(c.ClicksPrev))
				if math.IsInf(c.Delta, 0) || math.IsNaN(c.Delta) {
					c.Delta = 0
				}
			}
			c.Status = cardStatus(c)
			if !r.Hourly {
				// 图上标注：这段时间里最重要、且带短标签的信号
				var best *store.Signal
				for i := range ov.Signals {
					s := &ov.Signals[i]
					if s.SiteID != site.ID {
						continue
					}
					if short, _ := s.Evidence["short"].(string); short == "" {
						continue
					}
					if best == nil || kindPriority(s.Kind) < kindPriority(best.Kind) {
						best = s
					}
				}
				if best != nil {
					for j, d := range c.Series.Dates {
						if period.D(d) == period.D(best.EventDate) {
							c.Annotation = &Annotation{I: j, Text: best.Evidence["short"].(string)}
						}
					}
				}
			}
			cards[i] = c
		}(i, site)
	}
	wg.Wait()
	ov.Cards = cards
	for _, c := range cards {
		if c.Approx && c.Visitors > 0 {
			ov.Approx = true
		}
	}

	known := false
	var searchRef *period.Range
	shared := m.SharedSearch(ctx, sites, ovRange.Daily(), false)
	seenGSC := map[string]bool{}
	for _, c := range cards {
		if c.HasGA {
			ov.HasGA = true
			ov.GASites++
			ov.Visitors += c.Visitors
			ov.VisitorsPrev += c.VisitorsPrev
			if c.VisitorsNoCompare {
				ov.VisitorsNoCompare = true
				ov.VisitorsGap = MergeGap(ov.VisitorsGap, c.VisitorsGap)
			}
		}
		key := NormGSCSite(c.Site.GSCSite)
		if c.HasGSC && !r.Live && !seenGSC[key] {
			if group, ok := shared[key]; ok {
				seenGSC[key] = true
				c.Clicks, c.ClicksPrev, c.HasSearch = group.Cur, group.Prev, group.HasData
				c.ClicksGap, c.ClicksNoCompare, c.clicksWindow = group.Gap, group.Gap != "", group.Window
			}
			ov.ClicksPrev += c.ClicksPrev
			if c.HasSearch {
				ov.HasSearch = true
				ov.Clicks += c.Clicks
				if c.ClicksNoCompare {
					ov.ClicksNoCompare = true
					ov.ClicksGap = MergeGap(ov.ClicksGap, c.ClicksGap)
				}
				if searchRef == nil {
					w := c.clicksWindow
					searchRef = &w
				} else if !c.clicksWindow.End.Equal(searchRef.End) || c.clicksWindow.Days != searchRef.Days {
					ov.ClicksNoCompare = true
					ov.ClicksGap = MergeGap(ov.ClicksGap, "本期数据不完整")
				}
			} else {
				ov.ClicksNoCompare = true
				ov.ClicksGap = MergeGap(ov.ClicksGap, c.ClicksGap)
			}
		}
		if c.Live >= 0 {
			known = true
			ov.Live += c.Live
			if c.Live > 0 {
				ov.LiveSites++
			}
		}
	}
	ov.LiveKnown = known
	series, partialCur, partialPrev := mergeOverviewSeries(r, cards, ov.GALatest)
	ov.Series = series
	if partialCur {
		ov.VisitorsNoCompare = true
		ov.VisitorsGap = MergeGap(ov.VisitorsGap, "本期数据不完整")
	}
	if partialPrev {
		ov.VisitorsNoCompare = true
		ov.VisitorsGap = MergeGap(ov.VisitorsGap, "对比期数据不完整")
	}
	return ov
}

// MergeGap 合并多站点或多指标的数据覆盖缺失提示；当各处缺失原因不同（本期 vs 对比期）时归并为“本期与对比期数据不完整”。
func MergeGap(cur, next string) string {
	if next == "" {
		return cur
	}
	if cur == "" || cur == next {
		return next
	}
	return "本期与对比期数据不完整"
}

func hasNonNil(pts []*float64) bool {
	for _, p := range pts {
		if p != nil {
			return true
		}
	}
	return false
}

func completeSeriesPoints(sums []float64, cnt []int, expected int) (pts []*float64, hasAny, partial bool) {
	pts = make([]*float64, len(sums))
	for i := range sums {
		switch cnt[i] {
		case expected:
			if expected > 0 {
				v := sums[i]
				pts[i] = &v
				hasAny = true
			}
		case 0:
		default:
			partial = true
		}
	}
	return pts, hasAny, partial
}

// mergeOverviewSeries 按真实日历日期对齐累加各网站趋势，保证结果与网站列表顺序无关；
// 某一天或某一小时仅部分已接入网站有数据时标为 nil（缺数据）并返回部分覆盖标记，避免尾部出现虚假暴跌；
// 本期暂无数据但对比期有数据的站点也要保留到对比期累加里，避免漏掉上期流量基数。
func mergeOverviewSeries(r period.Range, cards []SiteCard, gaLatest time.Time) (Series, bool, bool) {
	if len(cards) == 0 {
		return Series{}, false, false
	}
	var curActive, prevActive, allActive []SiteCard
	hasMissingCur := false
	allPrev := true
	for _, c := range cards {
		hasCur := len(c.Series.Cur) > 0 && hasNonNil(c.Series.Cur)
		hasPrev := len(c.Series.Prev) > 0 && hasNonNil(c.Series.Prev)
		if !hasCur && !hasPrev {
			continue
		}
		allActive = append(allActive, c)
		if hasCur {
			curActive = append(curActive, c)
		} else if hasPrev {
			hasMissingCur = true
		}
		if hasPrev {
			prevActive = append(prevActive, c)
		}
		if hasCur && len(c.Series.Prev) != len(c.Series.Cur) {
			allPrev = false
		}
	}
	if len(allActive) == 0 {
		return Series{}, false, false
	}
	partialPrevMiss := !allPrev && len(prevActive) > 0
	if r.Hourly {
		best := 0
		for i, c := range allActive {
			if len(c.Series.Cur) > len(allActive[best].Series.Cur) {
				best = i
			}
		}
		n := len(allActive[best].Series.Cur)
		if n == 0 {
			n = len(allActive[best].Series.Prev)
		}
		curSums, curCnt := make([]float64, n), make([]int, n)
		prevSums, prevCnt := make([]float64, n), make([]int, n)
		for _, c := range curActive {
			for j := 0; j < n && j < len(c.Series.Cur); j++ {
				if c.Series.Cur[j] != nil {
					curSums[j] += *c.Series.Cur[j]
					curCnt[j]++
				}
			}
		}
		if allPrev {
			for _, c := range prevActive {
				for j := 0; j < n && j < len(c.Series.Prev); j++ {
					if c.Series.Prev[j] != nil {
						prevSums[j] += *c.Series.Prev[j]
						prevCnt[j]++
					}
				}
			}
		}
		s := Series{Labels: allActive[best].Series.Labels, PrevLabels: allActive[best].Series.PrevLabels}
		var partialCur, partialPrev bool
		s.Cur, _, partialCur = completeSeriesPoints(curSums, curCnt, len(curActive))
		partialCur = partialCur || hasMissingCur
		if allPrev && len(prevActive) > 0 {
			prev, hasAny, p := completeSeriesPoints(prevSums, prevCnt, len(prevActive))
			partialPrev = p
			if hasAny {
				s.Prev = prev
			}
		} else if partialPrevMiss {
			partialPrev = true
		}
		return s, partialCur, partialPrev
	}

	base := r.EndAt(gaLatest)
	dates, prevDates := base.Dates(), base.PrevDates()
	s := Series{Dates: dates, PrevDates: prevDates}
	curIdx, prevIdx := map[string]int{}, map[string]int{}
	for i, d := range dates {
		curIdx[period.D(d)] = i
		s.Labels = append(s.Labels, period.MD(d))
	}
	for i, d := range prevDates {
		prevIdx[period.D(d)] = i
		if r.Compare == period.CompareYoY {
			s.PrevLabels = append(s.PrevLabels, period.YMD(d))
		} else {
			s.PrevLabels = append(s.PrevLabels, period.MD(d))
		}
	}
	curSums, curCnt := make([]float64, len(dates)), make([]int, len(dates))
	prevSums, prevCnt := make([]float64, len(prevDates)), make([]int, len(prevDates))
	for _, c := range curActive {
		for j, d := range c.Series.Dates {
			if j < len(c.Series.Cur) && c.Series.Cur[j] != nil {
				if idx, ok := curIdx[period.D(d)]; ok {
					curSums[idx] += *c.Series.Cur[j]
					curCnt[idx]++
				}
			}
		}
	}
	if allPrev {
		for _, c := range prevActive {
			for j, d := range c.Series.PrevDates {
				if j < len(c.Series.Prev) && c.Series.Prev[j] != nil {
					if idx, ok := prevIdx[period.D(d)]; ok {
						prevSums[idx] += *c.Series.Prev[j]
						prevCnt[idx]++
					}
				}
			}
		}
	}
	var partialCur, partialPrev bool
	s.Cur, _, partialCur = completeSeriesPoints(curSums, curCnt, len(curActive))
	partialCur = partialCur || hasMissingCur
	if allPrev && len(prevActive) > 0 {
		prev, hasAny, p := completeSeriesPoints(prevSums, prevCnt, len(prevActive))
		partialPrev = p
		if hasAny {
			s.Prev = prev
		}
	} else if partialPrevMiss {
		partialPrev = true
	}
	return s, partialCur, partialPrev
}

var kindRank = map[string]int{
	"tracking_broken": 0, "traffic_drop": 1, "traffic_spike": 1, "page_surge": 2, "rank_drop": 2, "new_referrer": 3,
	"ai_referrer": 4, "page_new": 4, "page_decline": 5, "low_ctr": 6, "near_top": 6, "mobile_gap": 7, "not_found": 8,
}

func kindPriority(k string) int {
	if v, ok := kindRank[k]; ok {
		return v
	}
	return 9
}

func cardStatus(c SiteCard) string {
	if c.Highlight != nil && c.Highlight.Severity == "critical" {
		return "anomaly"
	}
	if !c.HasGA {
		if !c.HasSearch || (c.Clicks == 0 && (c.ClicksNoCompare || c.ClicksPrev == 0)) {
			return "empty"
		}
		if !c.ClicksNoCompare && c.ClicksPrev >= 30 {
			sd := pct(float64(c.Clicks), float64(c.ClicksPrev))
			switch {
			case sd < -0.1:
				return "down"
			case sd > 0.1:
				return "up"
			}
		}
		return "flat"
	}
	if c.Visitors == 0 && (c.VisitorsNoCompare || c.VisitorsPrev == 0) {
		return "empty"
	}
	sd := 0.0
	if c.HasSearch && !c.ClicksNoCompare && c.ClicksPrev > 30 {
		sd = pct(float64(c.Clicks), float64(c.ClicksPrev))
	}
	switch {
	case (!c.VisitorsNoCompare && c.VisitorsPrev >= 30 && c.Delta < -0.1), sd < -0.2:
		return "down"
	case !c.VisitorsNoCompare && c.VisitorsPrev >= 30 && c.Delta > 0.1:
		return "up"
	}
	return "flat"
}

// LiveVisitors 是“此刻在线”的异步结果：总数、有在线访客的网站数，以及每个网站各自的在线人数。
type LiveVisitors struct {
	Total   int
	Sites   int           // 有人在线的网站数
	Count   int           // 参与统计的网站总数（分母）
	Known   bool          // 至少有一个网站拿到了实时数据（否则显示“需要连接 GA”）
	PerSite map[int64]int // 网站 ID → 在线人数；-1 表示这个网站没拿到
}

// LiveCounts 并发查所有网站的实时在线人数。放在单独的接口里，页面先渲染、再异步拉这个，
// 这样首屏不用等 GA 实时接口（每个站最多 8 秒、缓存只有 1 分钟且重启即清空，是首屏最常见的卡顿来源）。
func (m *Svc) LiveCounts(ctx context.Context, sites []store.Site) LiveVisitors {
	lv := LiveVisitors{PerSite: make(map[int64]int, len(sites))}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, site := range sites {
		if !site.Demo && site.GAProperty == "" {
			lv.PerSite[site.ID] = -1
			continue
		}
		lv.Count++
		wg.Add(1)
		go func(site store.Site) {
			defer wg.Done()
			n := m.Realtime(ctx, site)
			mu.Lock()
			lv.PerSite[site.ID] = n
			if n >= 0 {
				lv.Known = true
				lv.Total += n
				if n > 0 {
					lv.Sites++
				}
			}
			mu.Unlock()
		}(site)
	}
	wg.Wait()
	return lv
}
