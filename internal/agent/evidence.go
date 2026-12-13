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
	signals []int64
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

func (e *toolEnv) signalText(n int, sig store.Signal) string {
	label := ""
	for _, k := range signals.Kinds {
		if k.Key == sig.Kind {
			label = k.Label
			break
		}
	}
	if label == "" {
		return ""
	}
	i := slices.Index(e.signals, sig.ID)
	if i < 0 {
		i = len(e.signals)
		e.signals = append(e.signals, sig.ID)
	}
	ev := map[string]any{}
	for _, k := range strings.Fields("views prev sessions from to count impressions mobile desktop rpm base_rpm revenue value median mean") {
		switch v := sig.Evidence[k].(type) {
		case float64:
			ev[k] = v
		case int:
			ev[k] = v
		}
	}
	for _, k := range []struct{ key, dim string }{{"path", "pages"}, {"query", "queries"}, {"source", "sources"}} {
		if v, ok := sig.Evidence[k.key].(string); ok {
			ev[k.key] = e.member(sig.SiteID, k.dim, v)
		}
	}
	b, _ := json.Marshal(ev)
	return fmt.Sprintf("信号%d [[S%d]] %s %s %s", i+1, n, period.D(sig.EventDate), label, b)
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
	var cur, prev int
	err := e.a.Store.Pool.QueryRow(ctx, `SELECT count(DISTINCT date) FILTER (WHERE date BETWEEN $2 AND $3),
	count(DISTINCT date) FILTER (WHERE date BETWEEN $4 AND $5) FROM `+table+` WHERE site_id=$1 AND ((date BETWEEN $2 AND $3) OR (date BETWEEN $4 AND $5))`, id, r.Start, r.End, r.PrevStart, r.PrevEnd).Scan(&cur, &prev)
	if err != nil {
		return 0, 0
	}
	return cur, prev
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
		lines = append(lines, trafficLines(r, cur, prev, c, p, topics)...)
		if !r.Hourly && (wants("ads") || all) && e.a.M.HasAds(ctx, s.ID) {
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
	}
	if all || wants("search") {
		cr, _, ok := e.a.M.SearchRange(ctx, s, r)
		if ok && !r.Hourly {
			cur, prev, _ := e.a.M.SearchTotals(ctx, s.ID, r, cr.End)
			c, p := e.coverage(ctx, s.ID, "gsc_daily", cr)
			lines = append(lines, "搜索 "+rangeText(cr), measured("搜索点击", float64(cur), float64(prev), c, p, cr, "count"))
		} else {
			lines = append(lines, "所选时段暂无搜索数据")
		}
	}
	return strings.Join(lines, "\n")
}

var currency = regexp.MustCompile(`^[A-Z]{3}$`)

// Use absolute traffic contribution to select sites, rather than a percentage
// swing on a tiny base. Only complete windows contribute to the portfolio sum.
func (e *toolEnv) briefFacts(ctx context.Context, r period.Range) []string {
	if len(e.sites) == 1 {
		return []string{e.overview(ctx, 1, r), e.highlights(ctx, 1, r)}
	}
	var facts []string
	type row struct {
		index, impact int
		r             period.Range
	}
	var rows []row
	var views, previous, complete int
	for i, site := range e.sites {
		sr := r
		if len(e.sites) > 1 && period.Valid(r.Key) {
			sr = e.a.M.SyncedRange(ctx, site, r.Key).WithCompare(r.Compare)
		}
		cur, prev := e.a.M.Totals(ctx, site, sr)
		ready := !cur.Approx && !prev.Approx
		if !ready && !sr.Live {
			c, p := e.coverage(ctx, site.ID, "ga_daily", sr)
			ready = c == sr.Days && p == sr.Days
		}
		impact := 0
		if ready {
			views += cur.PV
			previous += prev.PV
			complete++
			impact = max(cur.PV-prev.PV, prev.PV-cur.PV)
		}
		rows = append(rows, row{i, impact, sr})
	}
	if len(rows) > 1 {
		facts = append(facts, fmt.Sprintf("共 %d 站，其中 %d 站两期可比（各站当地日期）。", len(rows), complete))
		if complete > 0 {
			facts = append(facts, "可比网站合计浏览量 "+countLine(views, previous))
		}
	}
	slices.SortStableFunc(rows, func(a, b row) int { return b.impact - a.impact })
	if len(rows) > 5 {
		facts = append(facts, "以下是浏览量绝对变化最大的五站，其他站仅计入合计。")
	}
	for rank, row := range topN(rows, 5) {
		n := row.index + 1
		facts = append(facts, e.overview(ctx, n, row.r))
		if rank < 2 {
			facts = append(facts, e.highlights(ctx, n, row.r))
		} else {
			facts = append(facts, e.siteSignals(ctx, n, row.r))
		}
	}
	return facts
}

func (e *toolEnv) highlights(ctx context.Context, n int, r period.Range) string {
	s := e.sites[n-1]
	var lines []string
	if !r.Hourly {
		r = r.Sequential()
		c, prev := e.coverage(ctx, s.ID, "ga_daily", r)
		if c == r.Days && prev == r.Days {
			for _, tab := range []string{"rising", "declining"} {
				rows, _ := e.a.M.Content(ctx, s, r, tab)
				for _, p := range topN(rows, 2) {
					if len(lines) == 0 {
						lines = append(lines, "页面明细 "+rangeText(r))
					}
					lines = append(lines, fmt.Sprintf("%s 浏览量 %s", e.member(s.ID, "pages", p.Path), countLine(p.Views, p.PrevViews)))
				}
			}
		}
	}
	if q := e.searchFacts(ctx, s, r, "top"); q != "" {
		lines = append(lines, q)
	}
	if sigs := e.siteSignals(ctx, n, r); sigs != "" {
		lines = append(lines, sigs)
	}
	return strings.Join(lines, "\n")
}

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
const localSummary = localModel + "摘要（本次未扣积分）"

func (e *toolEnv) pageFacts(ctx context.Context, s store.Site, r period.Range, path string) string {
	if r.Hourly {
		return "页面明细按日同步，所选小时范围没有可比明细。"
	}
	p := e.a.M.PageAnalysis(ctx, s, r, path)
	c, prev := e.coverage(ctx, s.ID, "ga_daily", r)
	lines := []string{fmt.Sprintf("%s %s", e.member(s.ID, "pages", path), rangeText(r)), measured("页面浏览量", p.Views, p.PrevViews, c, prev, r, "count"), measured("入口访问次数", p.Entries, p.PrevEntries, c, prev, r, "count")}
	if p.HasSearch {
		c, prev = e.coverage(ctx, s.ID, "gsc_daily", p.SearchRange)
		lines = append(lines, "搜索 "+rangeText(p.SearchRange), measured("页面搜索点击", p.Clicks, p.PrevClicks, c, prev, p.SearchRange, "count"))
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
	lines := []string{"搜索词 " + rangeText(cr)}
	for _, q := range topN(rows, 3) {
		lines = append(lines, fmt.Sprintf("%s 点击 %d，上期 %d；曝光 %d，点击率 %.1f%%，平均排名 %.1f", e.member(s.ID, "queries", q.Query), q.Clicks, q.PrevClicks, q.Impr, q.CTR*100, q.Pos))
	}
	return strings.Join(lines, "\n")
}
