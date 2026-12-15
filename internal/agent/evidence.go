package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/signals"
	"pingoo/internal/store"
)

// Each run has its own site numbers and reversible entity references. The lookup
// table stays here, including when a tool resolves a reference for a follow-up.
type entity struct {
	site        int64
	kind, value string
}
type toolEnv struct {
	a       *Agent
	sites   []store.Site
	refs    map[entity]string
	values  map[string]entity
	labels  map[string]string // Local page titles, only for presenting briefs.
	windows map[int64]period.Range
}

func (a *Agent) scope(ctx context.Context, id *int64) (*toolEnv, error) {
	var sites []store.Site
	if id != nil {
		s, err := a.Store.Site(ctx, *id)
		if err != nil {
			return nil, err
		}
		sites = []store.Site{s}
	} else {
		ss, err := a.Store.Sites(ctx)
		if err != nil {
			return nil, err
		}
		sites = RealSites(ss)
	}
	if ids, limited := ctx.Value(keyReportSites).([]int64); limited {
		plan := a.Store.PlanOf(ctx, store.UserID(ctx))
		sites = slices.DeleteFunc(sites, func(s store.Site) bool {
			return s.Demo || plan.Paused(s) || !slices.Contains(ids, s.ID)
		})
		if len(sites) == 0 || len(sites) != len(ids) {
			return nil, ErrSourceChanged
		}
	}
	return &toolEnv{a: a, sites: sites, windows: map[int64]period.Range{}, refs: map[entity]string{}, values: map[string]entity{}}, nil
}

func (e *toolEnv) site(n int64) (store.Site, error) {
	if n < 1 || n > int64(len(e.sites)) {
		return store.Site{}, errors.New("网站编号不在本次范围内")
	}
	return e.sites[n-1], nil
}

func (e *toolEnv) ref(id int64, kind, value string) string {
	if value == "" {
		return ""
	}
	key := entity{id, kind, value}
	if ref, ok := e.refs[key]; ok {
		return ref
	}
	prefix := kind
	if kind != "P" && kind != "Q" {
		prefix = "D"
	}
	ref := fmt.Sprintf("[[%s%d]]", prefix, len(e.refs)+1)
	e.refs[key], e.values[ref] = ref, key
	return ref
}

var refPattern = regexp.MustCompile(`\[\[([A-Z]+)([0-9]+)\]\]`)

func (e *toolEnv) display(s string) string {
	return refPattern.ReplaceAllStringFunc(s, func(token string) string {
		if strings.HasPrefix(token, "[[S") && token[3] >= '0' && token[3] <= '9' {
			n, _ := strconv.ParseInt(token[3:len(token)-2], 10, 64)
			if site, err := e.site(n); err == nil {
				return site.Name
			}
		}
		if label := e.labels[token]; label != "" {
			return label
		}
		if x, ok := e.values[token]; ok {
			return x.value
		}
		return "（未知对象）"
	})
}

// Keep the dimension in the local lookup even for opaque D references.
func memberKind(dim string) string {
	switch dim {
	case "pages", "landing", "search_pages", "pagePath", "landingPage", "page":
		return "P"
	case "queries", "query":
		return "Q"
	case "sessionDefaultChannelGroup":
		return "channels"
	case "device", "deviceCategory":
		return "devices"
	case "sessionSource":
		return "sources"
	case "country":
		return "countries"
	case "browser":
		return "browsers"
	}
	return dim
}

func (e *toolEnv) member(id int64, dim, raw string) string {
	kind := memberKind(dim)
	switch kind {
	case "P":
		if dim == "page" {
			if u, err := url.Parse(raw); err == nil && u.IsAbs() {
				raw = u.Path
				if raw == "" {
					raw = "/"
				}
			}
		}
	case "sources":
		raw = strings.ToLower(raw)
	case "channels":
		if v := metrics.ChannelName(raw); v != raw {
			return v
		}
	case "devices":
		switch strings.ToLower(raw) {
		case "mobile", "desktop", "tablet":
			return strings.ToLower(raw)
		}
	case "date":
		for _, layout := range []string{time.DateOnly, "20060102"} {
			if day, err := time.Parse(layout, raw); err == nil {
				return period.D(day)
			}
		}
	}
	return e.ref(id, kind, raw)
}

func (e *toolEnv) filter(site int64, dim, token string) (string, error) {
	kind := memberKind(dim)
	switch kind {
	case "devices":
		switch strings.ToLower(token) {
		case "mobile", "desktop", "tablet":
			return strings.ToLower(token), nil
		}
	case "channels":
		if c, ok := metrics.ChannelKey(token); ok {
			return c, nil
		}
	}
	x, ok := e.values[token]
	if !ok || x.site != site || x.kind != kind {
		return "", errors.New("请使用本网站对应维度的对象编号")
	}
	return x.value, nil
}

func signalKind(key string) signals.Kind {
	for _, k := range signals.Kinds {
		if k.Key == key {
			return k
		}
	}
	return signals.Kind{}
}

func (e *toolEnv) signalText(n int, sig store.Signal) string {
	label := signalKind(sig.Kind).Label
	if label == "" {
		return ""
	}
	if sig.Kind == "page_surge" {
		label += "（日期为峰值日，浏览量为检测时连续 7 天合计）"
	}
	parts := []string{fmt.Sprintf("[[S%d]] %s 提醒 · %s", n, period.D(sig.EventDate), label)}
	for _, k := range []struct{ key, dim string }{{"path", "pages"}, {"query", "queries"}, {"source", "sources"}} {
		if v, ok := sig.Evidence[k.key].(string); ok && v != "" {
			parts = append(parts, e.member(sig.SiteID, k.dim, v))
		}
	}
	for _, k := range []struct{ key, label string }{
		{"views", "浏览"}, {"prev", "上期"}, {"sessions", "访问次数"}, {"from", "原排名"}, {"to", "现排名"}, {"count", "数量"}, {"impressions", "曝光"},
		{"mobile", "手机端互动率"}, {"desktop", "电脑端互动率"}, {"rpm", "每千次浏览收入"}, {"base_rpm", "基准收入"}, {"revenue", "收入"}, {"value", "访客"}, {"median", "中位数"}, {"mean", "平均值"},
	} {
		switch v := sig.Evidence[k.key].(type) {
		case float64:
			parts = append(parts, fmt.Sprintf("%s %v", k.label, round(v)))
		case int:
			parts = append(parts, fmt.Sprintf("%s %d", k.label, v))
		}
	}
	return strings.Join(parts, "，")
}

func (e *toolEnv) siteSignals(ctx context.Context, n int, r period.Range) string {
	sigs, _ := e.a.Store.OpenSignalsAt(ctx, e.sites[n-1].ID, r.Days-1, r.End)
	var lines []string
	for _, s := range topN(sigs, 3) {
		if line := e.signalText(n, s); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func (e *toolEnv) coverage(ctx context.Context, id int64, table string, r period.Range) (int, int) {
	if e.a == nil || e.a.M == nil {
		return 0, 0
	}
	return e.a.M.Coverage(ctx, id, table, r)
}

func measured(label string, cur, prev float64, c, p int, r period.Range, kind string) string {
	if c == 0 {
		return label + "：本期缺数据"
	}
	v, w, d := tileText(metrics.Tile{Kind: kind, Cur: cur, Prev: prev})
	if r.Live && p == 0 {
		return fmt.Sprintf("%s：%s（昨日同时段缺少该指标，无法比较）", label, v)
	}
	pd := period.DaysBetween(r.PrevStart, r.PrevEnd) + 1
	if c < r.Days || p < pd {
		return fmt.Sprintf("%s：本期 %s（覆盖 %d/%d 天），对比期覆盖 %d/%d 天，无法完整比较", label, v, c, r.Days, p, pd)
	}
	return fmt.Sprintf("%s：%s，上期 %s（%s）", label, v, w, d)
}

func trafficLines(r period.Range, cur, prev metrics.Totals, c, p int, topics []string) []string {
	var lines []string
	all := len(topics) == 0
	wants := func(t string) bool { return slices.Contains(topics, t) }
	if all || wants("visitors") {
		label := "访客"
		if cur.Approx || prev.Approx {
			label += "（近似）"
		}
		lines = append(lines, measured(label, float64(cur.Users), float64(prev.Users), c, p, r, "count"))
	}
	// Yesterday's hourly table contains only users and sessions.
	detailPrev := p
	if r.Live && prev.Approx {
		detailPrev = 0
	}
	if wants("new") {
		lines = append(lines, measured("新访客", float64(cur.NewUsers), float64(prev.NewUsers), c, detailPrev, r, "count"))
	}
	if wants("returning") {
		lines = append(lines, measured("回头客", float64(cur.Returning()), float64(prev.Returning()), c, detailPrev, r, "count"))
	}
	if all || wants("pages") || wants("ads") {
		lines = append(lines, measured("浏览量", float64(cur.PV), float64(prev.PV), c, detailPrev, r, "count"))
	}
	if wants("sessions") {
		lines = append(lines, measured("访问次数", float64(cur.Sessions), float64(prev.Sessions), c, p, r, "count"))
	}
	if wants("engagement") && cur.Sessions > 0 {
		lines = append(lines, measured("每位访客平均停留", cur.AvgDur(), prev.AvgDur(), c, detailPrev, r, "dur"))
		lines = append(lines, measured("认真阅读比例", cur.EngRate(), prev.EngRate(), c, detailPrev, r, "pct"))
	}
	return lines
}

func (e *toolEnv) traffic(ctx context.Context, s store.Site, r period.Range) (metrics.Totals, metrics.Totals, int, int) {
	cur, prev := e.a.M.Totals(ctx, s, r)
	c, p := r.Days, period.DaysBetween(r.PrevStart, r.PrevEnd)+1
	if cur.Approx || prev.Approx {
		table := "ga_daily"
		if r.Live {
			table = "ga_hourly"
		}
		c, p = e.coverage(ctx, s.ID, table, r)
		if !cur.Approx {
			c = r.Days
		}
		if !prev.Approx {
			p = period.DaysBetween(r.PrevStart, r.PrevEnd) + 1
		}
		if r.Live && cur.Approx {
			c = 0
		}
	}
	return cur, prev, c, p
}

func (e *toolEnv) adLines(ctx context.Context, s store.Site, r period.Range, cur, prev metrics.Totals, c, p int) []string {
	var lines []string
	if !r.Hourly && e.a.M.HasAds(ctx, s.ID) {
		// Only the fully local totals already used ga_daily coverage for both periods.
		if !cur.Approx || !prev.Approx {
			c, p = e.coverage(ctx, s.ID, "ga_daily", r)
		}
		for _, t := range metrics.AdTiles(e.a.M.AdTotals(ctx, s.ID, r.Start, r.End), e.a.M.AdTotals(ctx, s.ID, r.PrevStart, r.PrevEnd))[:2] {
			label := t.Label
			if currency.MatchString(s.Currency) {
				label += "（" + s.Currency + "）"
			}
			lines = append(lines, measured(label, t.Cur, t.Prev, c, p, r, t.Kind))
		}
	}
	return lines
}

// overview uses the same totals as the dashboard. Locally summed visitors are
// approximate. Only make a comparison when both windows are available.
func (e *toolEnv) overview(ctx context.Context, n int, r period.Range, topics ...string) string {
	s := e.sites[n-1]
	var lines []string
	lines = append(lines, fmt.Sprintf("[[S%d]] %s", n, rangeText(r)))
	if r.Live {
		lines = append(lines, "今日截至当前，对比昨日同时段")
	}
	all := len(topics) == 0
	wants := func(t string) bool { return slices.Contains(topics, t) }
	if all || wants("visitors") || wants("pages") || wants("engagement") || wants("ads") || wants("sessions") || wants("new") || wants("returning") {
		cur, prev, c, p := e.traffic(ctx, s, r)
		lines = append(lines, trafficLines(r, cur, prev, c, p, topics)...)
		if wants("ads") || all {
			lines = append(lines, e.adLines(ctx, s, r, cur, prev, c, p)...)
		}
	}
	if all || wants("search") {
		cr, _, ok := e.a.M.SearchRange(ctx, s, r)
		if ok && !r.Hourly {
			cur, prev := e.a.M.ExactSearchTotals(ctx, s.ID, cr)
			c, p := e.coverage(ctx, s.ID, "gsc_daily", cr)
			lines = append(lines, "搜索 "+rangeText(cr), measured("搜索点击", float64(cur), float64(prev), c, p, cr, "count"))
		} else {
			lines = append(lines, "所选时段暂无搜索数据")
		}
	}
	return strings.Join(lines, "\n")
}

var currency = regexp.MustCompile(`^[A-Z]{3}$`)

// Replace inside JSON string values using JSON escaping (titles may contain
// quotes, newlines or backslashes). Local values are never recursively expanded.
func restore[T any](e *toolEnv, v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	b = refPattern.ReplaceAllFunc(b, func(ref []byte) []byte {
		escaped, _ := json.Marshal(e.display(string(ref)))
		return escaped[1 : len(escaped)-1]
	})
	var out T
	if json.Unmarshal(b, &out) != nil {
		return v
	}
	return out
}

const localModel = "本地统计"
const localSummary = localModel + "摘要（本次未计入次数）"

func (e *toolEnv) pageFacts(ctx context.Context, s store.Site, r period.Range, path string) string {
	if r.Hourly {
		return "页面明细按日同步，所选小时范围没有可比明细。"
	}
	p := e.a.M.PageAnalysis(ctx, s, r, path)
	vc, vprev := e.coverage(ctx, s.ID, "ga_daily_pages", r)
	ec, eprev := e.coverage(ctx, s.ID, "ga_daily_landing", r)
	lines := []string{
		fmt.Sprintf("%s %s", e.member(s.ID, "pages", path), rangeText(r)),
		measured("页面浏览量", p.Views, p.PrevViews, vc, vprev, r, "count"),
		measured("入口访问次数", p.Entries, p.PrevEntries, ec, eprev, r, "count"),
	}
	if p.HasSearch {
		sc, sprev := e.coverage(ctx, s.ID, "gsc_daily_pages", p.SearchRange)
		lines = append(lines, "搜索 "+rangeText(p.SearchRange), measured("页面搜索点击", p.Clicks, p.PrevClicks, sc, sprev, p.SearchRange, "count"))
		for _, q := range topN(p.Queries, 3) {
			lines = append(lines, fmt.Sprintf("%s 点击 %d，曝光 %d", e.member(s.ID, "queries", q.Query), q.Clicks, q.Impr))
		}
	}
	sources := make([]string, 0, len(p.SourceSessions))
	for src := range p.SourceSessions {
		sources = append(sources, src)
	}
	slices.SortFunc(sources, func(a, b string) int {
		if n := p.SourceSessions[b] - p.SourceSessions[a]; n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	for _, src := range topN(sources, 3) {
		lines = append(lines, fmt.Sprintf("%s 入口访问 %d", e.member(s.ID, "sources", src), p.SourceSessions[src]))
	}
	return strings.Join(lines, "\n")
}

func (e *toolEnv) searchFacts(ctx context.Context, s store.Site, r period.Range, tab string) string {
	if r.Hourly {
		return ""
	}
	cr, _, ok := e.a.M.SearchRange(ctx, s, r)
	if !ok {
		return ""
	}
	rows, err := e.a.M.Search(ctx, s, r, tab)
	if err != nil || len(rows) == 0 {
		return ""
	}
	c, p := e.coverage(ctx, s.ID, "gsc_daily_queries", cr)
	pd := period.DaysBetween(cr.PrevStart, cr.PrevEnd) + 1
	comp := c >= cr.Days && p >= pd
	lines := []string{"搜索词 " + rangeText(cr)}
	if !comp {
		lines = append(lines, fmt.Sprintf("（搜索词明细覆盖：本期 %d/%d 天，对比期 %d/%d 天，覆盖不完整，暂不比较）", c, cr.Days, p, pd))
	}
	for _, q := range topN(rows, 3) {
		if comp {
			lines = append(lines, fmt.Sprintf("%s 点击 %d，上期 %d；曝光 %d，点击率 %.1f%%，平均排名 %.1f", e.member(s.ID, "queries", q.Query), q.Clicks, q.PrevClicks, q.Impr, q.CTR*100, q.Pos))
		} else {
			lines = append(lines, fmt.Sprintf("%s 本期点击 %d；曝光 %d，点击率 %.1f%%，平均排名 %.1f", e.member(s.ID, "queries", q.Query), q.Clicks, q.Impr, q.CTR*100, q.Pos))
		}
	}
	return strings.Join(lines, "\n")
}
