package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"pingoo/internal/google"
	"pingoo/internal/llm"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

// 工具：AI 自己决定查什么。优先用本地数据（快、不耗配额），必要时再实时查 GA / Search Console。

func obj(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

var (
	pSite  = map[string]any{"type": "integer", "description": "网站临时编号（[[S1]] 对应 1）"}
	pStart = map[string]any{"type": "string", "description": "开始日期 YYYY-MM-DD"}
	pEnd   = map[string]any{"type": "string", "description": "结束日期 YYYY-MM-DD（含）"}
)

func toolDefs() []llm.Tool {
	def := func(name, desc string, params map[string]any) llm.Tool {
		return llm.Tool{Type: "function", Function: llm.ToolFunction{Name: name, Description: desc, Parameters: params}}
	}
	return []llm.Tool{
		def("site_overview", "某个网站一段时间的核心数字，并和指定对比期对比：访客（去重）、新访客、会话、浏览量、认真阅读比例、平均停留、搜索点击，有广告收益的网站还有广告收入。数字已经格式化好、变化已经算好，引用时直接用，不要自己换算；平均排名越小越好；搜索数据有 2~3 天延迟，已自动截到最新日期。", obj(map[string]any{
			"site_id": pSite, "start_date": pStart, "end_date": pEnd}, "site_id", "start_date", "end_date")),
		def("daily_metric", "某个指标每天的数值，用来找出变化从哪天开始。", obj(map[string]any{
			"site_id": pSite, "start_date": pStart, "end_date": pEnd,
			"metric": map[string]any{"type": "string", "enum": []string{"visitors", "new_visitors", "sessions", "engaged_sessions", "page_views", "search_clicks", "search_impressions", "search_position", "ad_revenue", "ad_rpm"}},
		}, "site_id", "metric", "start_date", "end_date")),
		def("breakdown", "按某个维度拆分，同时给出本期和对比期的数字（来自本地同步数据）。dimension：pages 是页面浏览，landing 是入口页，channels 是渠道，sources 是来源网站，queries 是搜索词（Search Console），search_pages 是搜索带来的页面。",
			obj(map[string]any{
				"site_id": pSite, "start_date": pStart, "end_date": pEnd,
				"dimension": map[string]any{"type": "string", "enum": []string{"pages", "landing", "channels", "sources", "countries", "devices", "browsers", "queries", "search_pages"}},
				"filter":    map[string]any{"type": "string", "description": "可选。使用同维度的编号、渠道名或设备类型精确过滤，queries 也可用页面编号"},
				"limit":     map[string]any{"type": "integer", "description": "最多返回几行，默认 8，最多 20"},
			}, "site_id", "dimension", "start_date", "end_date")),
		def("daily_breakdown", "按某个维度看每天的数值：一行一天，一列是这个维度里的一个成员（按整段时间的合计取前几名）。用来一次看清变化从哪天开始、出在哪个渠道 / 来源 / 页面 / 搜索词。channels、sources、landing（入口页）、countries、devices 的数值是访问次数，pages 是浏览量，queries、search_pages 是搜索点击。最多 92 天。",
			obj(map[string]any{
				"site_id": pSite, "start_date": pStart, "end_date": pEnd,
				"dimension": map[string]any{"type": "string", "enum": []string{"channels", "sources", "landing", "countries", "devices", "browsers", "pages", "queries", "search_pages"}},
				"filter":    map[string]any{"type": "string", "description": "可选。使用同维度的编号、渠道名或设备类型精确过滤，queries 也可用页面编号"},
				"top":       map[string]any{"type": "integer", "description": "最多几列，默认 6，最多 10"},
			}, "site_id", "dimension", "start_date", "end_date")),
		def("ga_report", "实时调用 GA4 Data API 的 runReport，可以用任意 GA4 维度和指标（例如 dimensions=[\"sessionSource\",\"landingPage\"]，metrics=[\"sessions\",\"engagementRate\"]）。只有本地数据不够时才用，会消耗配额。",
			obj(map[string]any{
				"site_id": pSite, "start_date": pStart, "end_date": pEnd,
				"dimensions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"metrics":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"filter": map[string]any{"type": "object", "description": "可选的维度过滤", "properties": map[string]any{
					"field": map[string]any{"type": "string"}, "match": map[string]any{"type": "string", "enum": []string{"EXACT", "CONTAINS", "BEGINS_WITH", "FULL_REGEXP"}},
					"value": map[string]any{"type": "string"}, "not": map[string]any{"type": "boolean"}}},
				"limit": map[string]any{"type": "integer", "description": "默认 8，最多 20"},
			}, "site_id", "start_date", "end_date", "metrics")),
		def("gsc_query", "实时查询 Search Console 的搜索数据。dimensions 可选 date、query、page、device、country。", obj(map[string]any{
			"site_id": pSite, "start_date": pStart, "end_date": pEnd,
			"dimensions": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"date", "query", "page", "device", "country"}}},
			"filter": map[string]any{"type": "object", "properties": map[string]any{
				"dimension":  map[string]any{"type": "string", "enum": []string{"query", "page", "device", "country"}},
				"operator":   map[string]any{"type": "string", "enum": []string{"equals", "contains", "notContains", "includingRegex"}},
				"expression": map[string]any{"type": "string"}}},
			"limit": map[string]any{"type": "integer", "description": "默认 8，最多 20"},
		}, "site_id", "start_date", "end_date", "dimensions")),
	}
}

func (e *toolEnv) handlers() map[string]llm.ToolFunc {
	hs := map[string]llm.ToolFunc{"site_overview": e.siteOverview, "daily_metric": e.dailyMetric, "breakdown": e.breakdown, "daily_breakdown": e.dailyBreakdown, "ga_report": e.gaReport, "gsc_query": e.gscQuery}
	for name, h := range hs {
		hs[name] = func(ctx context.Context, args json.RawMessage) (string, string, error) {
			out, trace, err := h(ctx, args)
			if err != nil {
				return "", name, errors.New("无法取得该数据，请检查网站编号、日期、维度或对象编号")
			}
			return out, trace, nil
		}
	}
	return hs
}

type baseArgs struct {
	SiteID    int64  `json:"site_id"`
	StartDate string `json:"start_date"`
	EndDate   string `json:"end_date"`
}

func (e *toolEnv) siteAndRange(ctx context.Context, b baseArgs) (store.Site, period.Range, error) {
	site, err := e.site(b.SiteID)
	if err != nil {
		return site, period.Range{}, fmt.Errorf("没有 id 为 %d 的网站", b.SiteID)
	}
	loc := site.Location()
	s, err1 := time.ParseInLocation("2006-01-02", b.StartDate, loc)
	t, err2 := time.ParseInLocation("2006-01-02", b.EndDate, loc)
	if err1 != nil || err2 != nil || t.Before(s) {
		return site, period.Range{}, errors.New("日期格式应为 YYYY-MM-DD，且结束日期不早于开始日期")
	}
	if t.Sub(s) > 500*24*time.Hour {
		return site, period.Range{}, errors.New("时间跨度太长，最多约 16 个月")
	}
	if w, ok := e.windows[site.ID]; ok {
		if period.D(s) < period.D(w.PrevStart) || period.D(t) > period.D(w.End) {
			return site, period.Range{}, errors.New("日期超出所选时段及对比期")
		}
		if s.Equal(w.Start) && t.Equal(w.End) {
			return site, w, nil
		}
		if w.Compare == period.CompareMonth {
			if t.After(w.PrevEnd) && s.Before(w.Start) {
				return site, period.Range{}, errors.New("日期超出可比区间")
			}
			if !s.Before(w.Start) {
				return site, period.Custom(s, t).WithCompare(period.CompareMonth), nil
			}
		}
	}
	return site, period.Custom(s, t), nil
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func short(d string) string { return d[5:] }

func (e *toolEnv) siteOverview(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var b baseArgs
	if err := json.Unmarshal(raw, &b); err != nil {
		return "", "", err
	}
	_, r, err := e.siteAndRange(ctx, b)
	if err != nil {
		return "", "", err
	}
	return e.overview(ctx, int(b.SiteID), r, "visitors", "pages", "new", "returning", "sessions", "search", "ads", "engagement"), "读取核心数字", nil
}

func round(v float64) float64 {
	if v > 100 {
		return float64(int64(v + 0.5))
	}
	return float64(int64(v*1000+0.5)) / 1000
}

var dailyExpr = map[string][2]string{
	"visitors":           {"ga_daily", "sum(active_users)::float8"},
	"new_visitors":       {"ga_daily", "sum(new_users)::float8"},
	"sessions":           {"ga_daily", "sum(sessions)::float8"},
	"engaged_sessions":   {"ga_daily", "sum(engaged_sessions)::float8"},
	"page_views":         {"ga_daily", "sum(page_views)::float8"},
	"search_clicks":      {"gsc_daily", "sum(clicks)::float8"},
	"search_impressions": {"gsc_daily", "sum(impressions)::float8"},
	"search_position":    {"gsc_daily", "sum(pos_x_impr)/nullif(sum(impressions),0)"},
	"ad_revenue":         {"ga_daily", "sum(ad_revenue)"},
	"ad_rpm":             {"ga_daily", "sum(ad_revenue)*1000/nullif(sum(page_views),0)"},
}

func (e *toolEnv) dailyMetric(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var b struct {
		baseArgs
		Metric string `json:"metric"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return "", "", err
	}
	site, r, err := e.siteAndRange(ctx, b.baseArgs)
	if err != nil {
		return "", "", err
	}
	ex, ok := dailyExpr[b.Metric]
	if !ok {
		return "", "", errors.New("不支持的指标")
	}
	rows, err := e.a.Store.Pool.Query(ctx, "SELECT date, "+ex[1]+" FROM "+ex[0]+" WHERE site_id=$1 AND date BETWEEN $2 AND $3 GROUP BY date ORDER BY date", site.ID, r.Start, r.End)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	var sb strings.Builder
	fmt.Fprintf(&sb, "date,%s（缺失日期无数据）\n", b.Metric)
	for rows.Next() {
		var day time.Time
		var v *float64
		if err := rows.Scan(&day, &v); err != nil {
			return "", "", err
		}
		if v != nil {
			fmt.Fprintf(&sb, "%s,%v\n", period.D(day), round(*v))
		}
	}
	return sb.String(), "每日 " + b.Metric, rows.Err()
}

func (e *toolEnv) breakdown(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var b struct {
		baseArgs
		Dimension string `json:"dimension"`
		Filter    string `json:"filter"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return "", "", err
	}
	site, r, err := e.siteAndRange(ctx, b.baseArgs)
	if err != nil {
		return "", "", err
	}
	if b.Limit <= 0 || b.Limit > 20 {
		b.Limit = 8
	}
	sp, ok := breakdownSpecs[b.Dimension]
	if !ok {
		return "", "", errors.New("不支持的维度")
	}
	where, value, err := e.breakdownFilter(site.ID, b.Dimension, b.Filter, 6)
	if err != nil {
		return "", "", err
	}
	if strings.HasPrefix(sp.table, "gsc") {
		cr, _, ok := e.a.M.SearchRange(ctx, site, r)
		if r.Hourly || !ok {
			return "所选时段暂无搜索数据，搜索统计通常延迟 2～3 天。", "搜索数据覆盖", nil
		}
		r = cr
	}
	args := []any{site.ID, r.Start, r.End, r.PrevStart, r.PrevEnd}
	if where != "" {
		args = append(args, value)
	}
	extraSel := "coalesce(sum(engaged_sessions) FILTER (WHERE date BETWEEN $2 AND $3),0)"
	if b.Dimension == "pages" {
		extraSel = "0"
	}
	posSel := "0"
	if strings.HasPrefix(sp.table, "gsc") {
		extraSel = "coalesce(sum(impressions) FILTER (WHERE date BETWEEN $2 AND $3),0)"
		posSel = "coalesce(sum(pos_x_impr) FILTER (WHERE date BETWEEN $2 AND $3)/nullif(sum(impressions) FILTER (WHERE date BETWEEN $2 AND $3),0),0)"
	}
	q := fmt.Sprintf(`SELECT %s, coalesce(%s FILTER (WHERE date BETWEEN $2 AND $3),0), coalesce(%s FILTER (WHERE date BETWEEN $4 AND $5),0), %s, %s
		FROM %s WHERE site_id=$1 AND (date BETWEEN $2 AND $3 OR date BETWEEN $4 AND $5) %s GROUP BY 1 ORDER BY 2 DESC,1 LIMIT %d`,
		sp.key, sp.val, sp.val, extraSel, posSel, sp.table, where, b.Limit)
	covered, baseline := e.coverage(ctx, site.ID, sp.table, r)
	rows, err := e.a.Store.Pool.Query(ctx, q, args...)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	pd := period.DaysBetween(r.PrevStart, r.PrevEnd) + 1
	comparable := covered >= r.Days && baseline >= pd
	head := map[string]string{
		"pages": "page,page_views,prev_page_views", "queries": "query,clicks,prev_clicks,impressions,position",
		"search_pages": "path,clicks,prev_clicks,impressions,position",
	}[b.Dimension]
	if !comparable {
		head = map[string]string{
			"pages": "page,page_views", "queries": "query,clicks,impressions,position",
			"search_pages": "path,clicks,impressions,position",
		}[b.Dimension]
		if head == "" {
			head = b.Dimension + ",sessions,engaged_sessions"
		}
	} else if head == "" {
		head = b.Dimension + ",sessions,prev_sessions,engaged_sessions"
	}
	var sb strings.Builder
	if !comparable {
		fmt.Fprintf(&sb, "同步覆盖：本期明细 %d/%d 天，对比期明细 %d/%d 天（明细覆盖不完整，已隐藏对比期数值，禁止据此计算增长率或归因）。\n", covered, r.Days, baseline, pd)
	}
	fmt.Fprintf(&sb, "本期 %s~%s，上期 %s~%s\n%s\n", period.D(r.Start), period.D(r.End), period.D(r.PrevStart), period.D(r.PrevEnd), head)
	hasRows := false
	for rows.Next() {
		hasRows = true
		var k string
		var v1, v2, x, pos float64
		if err := rows.Scan(&k, &v1, &v2, &x, &pos); err != nil {
			return "", "", err
		}
		k = e.member(site.ID, b.Dimension, k)
		switch b.Dimension {
		case "pages":
			if comparable {
				fmt.Fprintf(&sb, "%s,%v,%v\n", k, v1, v2)
			} else {
				fmt.Fprintf(&sb, "%s,%v\n", k, v1)
			}
		case "queries", "search_pages":
			if comparable {
				fmt.Fprintf(&sb, "%s,%v,%v,%v,%.1f\n", k, v1, v2, x, pos)
			} else {
				fmt.Fprintf(&sb, "%s,%v,%v,%.1f\n", k, v1, x, pos)
			}
		default:
			if comparable {
				fmt.Fprintf(&sb, "%s,%v,%v,%v\n", k, v1, v2, x)
			} else {
				fmt.Fprintf(&sb, "%s,%v,%v\n", k, v1, x)
			}
		}
	}
	if !hasRows {
		sb.WriteString("此范围没有匹配的明细记录。")
	}
	trace := fmt.Sprintf("拆分 %s · %s · %s..%s", b.Dimension, site.Name, short(period.D(r.Start)), short(period.D(r.End)))
	if b.Filter != "" {
		trace += " · 过滤 " + e.display(b.Filter)
	}
	return sb.String(), trace, rows.Err()
}

// 汇总和逐日明细使用同一分组键，编号可以跨工具复用。
var breakdownSpecs = map[string]struct{ table, key, val, unit, label string }{
	"channels":     {"ga_daily_sources", "channel", "sum(sessions)", "访问次数", "渠道"},
	"sources":      {"ga_daily_sources", "lower(source)", "sum(sessions)", "访问次数", "来源网站"},
	"landing":      {"ga_daily_landing", "path", "sum(sessions)", "访问次数", "入口页"},
	"countries":    {"ga_daily_geo", "country", "sum(sessions)", "访问次数", "国家"},
	"browsers":     {"ga_daily_tech", "browser", "sum(sessions)", "访问次数", "浏览器"},
	"devices":      {"ga_daily_tech", "device", "sum(sessions)", "访问次数", "设备"},
	"pages":        {"ga_daily_pages", "path", "sum(page_views)", "浏览量", "页面"},
	"queries":      {"gsc_daily_queries", "query", "sum(clicks)", "搜索点击", "搜索词"},
	"search_pages": {"gsc_daily_pages", "path", "sum(clicks)", "搜索点击", "搜索带来的页面"},
}

func (e *toolEnv) breakdownFilter(site int64, dim, token string, param int) (string, string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", "", nil
	}
	if dim == "queries" && e.values[token].kind == "P" {
		dim = "pages"
	}
	v, err := e.filter(site, dim, token)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf(" AND %s=$%d", breakdownSpecs[dim].key, param), v, nil
}

// dailyBreakdown 一次给出“每天 × 维度成员”的表。诊断里最常见的问题是“从哪天开始、出在哪个渠道”，
// 没有它的时候 AI 只能把日期切成几段、反复查 breakdown（实际出现过一次诊断查 6 遍渠道）。
func (e *toolEnv) dailyBreakdown(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var b struct {
		baseArgs
		Dimension string `json:"dimension"`
		Filter    string `json:"filter"`
		Top       int    `json:"top"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return "", "", err
	}
	site, r, err := e.siteAndRange(ctx, b.baseArgs)
	if err != nil {
		return "", "", err
	}
	sp, ok := breakdownSpecs[b.Dimension]
	if !ok {
		return "", "", errors.New("不支持的维度")
	}
	where, value, err := e.breakdownFilter(site.ID, b.Dimension, b.Filter, 4)
	if err != nil {
		return "", "", err
	}
	if strings.HasPrefix(sp.table, "gsc") {
		cr, _, ok := e.a.M.SearchRange(ctx, site, r)
		if r.Hourly || !ok {
			return "所选时段暂无搜索数据，搜索统计通常延迟 2～3 天。", "搜索数据覆盖", nil
		}
		r = cr
	}
	if r.Days > 92 {
		return "", "", errors.New("时间跨度太长，daily_breakdown 最多 92 天；更长的范围请缩短，或者用 daily_metric 看整体")
	}
	if b.Top <= 0 || b.Top > 10 {
		b.Top = 6
	}
	args := []any{site.ID, r.Start, r.End}
	if where != "" {
		args = append(args, value)
	}
	// 先按整段时间的合计取前几名，再查这几名每天的数
	rows, err := e.a.Store.Pool.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE site_id=$1 AND date BETWEEN $2 AND $3%s
		GROUP BY 1 ORDER BY %s DESC, 1 LIMIT %d`, sp.key, sp.table, where, sp.val, b.Top), args...)
	if err != nil {
		return "", "", err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", "", err
	}
	trace := fmt.Sprintf("每日 %s · %s · %s..%s", b.Dimension, site.Name, short(period.D(r.Start)), short(period.D(r.End)))
	if b.Filter != "" {
		trace += " · 过滤 " + e.display(b.Filter)
	}
	if len(keys) == 0 {
		return "（没有数据）\n", trace, nil
	}
	rows, err = e.a.Store.Pool.Query(ctx, fmt.Sprintf(`SELECT date, %s, %s::float8 FROM %s
		WHERE site_id=$1 AND date BETWEEN $2 AND $3%s AND %s = ANY($%d) GROUP BY 1, 2`, sp.key, sp.val, sp.table, where, sp.key, len(args)+1),
		append(args, keys)...)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	vals := map[string]float64{} // 日期 + 成员 → 数值
	for rows.Next() {
		var d time.Time
		var k string
		var v float64
		if err := rows.Scan(&d, &k, &v); err != nil {
			return "", "", err
		}
		vals[period.D(d)+"\x00"+k] = v
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}
	var sb strings.Builder
	if covered, _ := e.coverage(ctx, site.ID, sp.table, r); covered < r.Days {
		fmt.Fprintf(&sb, "同步覆盖：本期明细 %d/%d 天（空白天可能未同步，不可直接当零）。\n", covered, r.Days)
	}
	fmt.Fprintf(&sb, "每天的%s，按%s分列（按这段时间的合计从多到少，空白表示无记录）\ndate", sp.unit, sp.label)
	for _, k := range keys {
		sb.WriteString("," + e.member(site.ID, b.Dimension, k))
	}
	sb.WriteString("\n")
	for _, d := range r.Dates() {
		sb.WriteString(period.D(d))
		for _, k := range keys {
			sb.WriteByte(',')
			if v, ok := vals[period.D(d)+"\x00"+k]; ok {
				fmt.Fprint(&sb, v)
			}
		}
		sb.WriteString("\n")
	}
	return sb.String(), trace, nil
}

func (e *toolEnv) gaReport(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var b struct {
		baseArgs
		Dimensions []string `json:"dimensions"`
		Metrics    []string `json:"metrics"`
		Filter     *struct {
			Field string `json:"field"`
			Match string `json:"match"`
			Value string `json:"value"`
			Not   bool   `json:"not"`
		} `json:"filter"`
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return "", "", err
	}
	site, r, err := e.siteAndRange(ctx, b.baseArgs)
	if err != nil {
		return "", "", err
	}
	trace := fmt.Sprintf("ga.runReport  dims=[%s]  metrics=[%s]  %s..%s", strings.Join(b.Dimensions, ","), strings.Join(b.Metrics, ","), short(b.StartDate), short(b.EndDate))
	if site.Demo || site.GAProperty == "" {
		return "", trace, errors.New("这个网站没有连接 GA（演示网站），请改用 breakdown / daily_metric 查本地数据")
	}
	gc, err := e.a.Sync.Client(ctx)
	if err != nil {
		return "", trace, err
	}
	if b.Limit <= 0 || b.Limit > 20 {
		b.Limit = 8
	}
	req := google.ReportRequest{
		Ranges:     []google.DateRange{{StartDate: period.D(r.Start), EndDate: period.D(r.End)}},
		Dimensions: b.Dimensions, Metrics: b.Metrics, Limit: b.Limit,
	}
	if len(b.Metrics) > 0 {
		req.OrderBy = b.Metrics[0]
	}
	if b.Filter != nil && b.Filter.Field != "" {
		x, err := e.filter(site.ID, b.Filter.Field, b.Filter.Value)
		if err != nil {
			return "", trace, err
		}
		req.Filters = []google.Filter{{Field: b.Filter.Field, Match: b.Filter.Match, Value: x, Not: b.Filter.Not}}
		trace += fmt.Sprintf("  filter=%s~%s", b.Filter.Field, e.display(b.Filter.Value))
	}
	rep, err := gc.RunReport(ctx, site.GAProperty, req)
	if err != nil {
		return "", trace, err
	}
	var sb strings.Builder
	sb.WriteString(strings.Join(append(append([]string{}, b.Dimensions...), b.Metrics...), ",") + "\n")
	for _, row := range rep.Rows {
		parts := make([]string, 0, len(row.Dims)+len(row.Metrics))
		for i, v := range row.Dims {
			if i >= len(b.Dimensions) {
				return "", trace, errors.New("维度数量不符")
			}
			parts = append(parts, e.member(site.ID, b.Dimensions[i], v))
		}
		for _, m := range row.Metrics {
			parts = append(parts, fmt.Sprint(round(m)))
		}
		sb.WriteString(strings.Join(parts, ",") + "\n")
	}
	if len(rep.Rows) == 0 {
		sb.WriteString("（没有数据）\n")
	}
	return sb.String(), trace, nil
}

// Synced pages and GA use paths. GSC filters match absolute URLs within
// the selected property, so anchor the path and escape regex metacharacters.
func gscFilter(dim, op, v string) google.GSCFilter {
	if op == "" {
		op = "equals"
	}
	if dim == "device" {
		v = strings.ToUpper(v)
	}
	if dim == "page" && strings.HasPrefix(v, "/") && op == "equals" {
		op = "includingRegex"
		escaped := (&url.URL{Path: v}).EscapedPath()
		pattern := regexp.QuoteMeta(v)
		if escaped != v {
			pattern = "(?:" + pattern + "|" + regexp.QuoteMeta(escaped) + ")"
		}
		v = `^https?://[^/]+` + pattern + `(?:[?#].*)?$`
	}
	return google.GSCFilter{Dimension: dim, Operator: op, Expression: v}
}

func (e *toolEnv) gscQuery(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var b struct {
		baseArgs
		Dimensions []string `json:"dimensions"`
		Filter     *struct {
			Dimension  string `json:"dimension"`
			Operator   string `json:"operator"`
			Expression string `json:"expression"`
		} `json:"filter"`
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return "", "", err
	}
	site, r, err := e.siteAndRange(ctx, b.baseArgs)
	if err != nil {
		return "", "", err
	}
	if b.Limit <= 0 || b.Limit > 20 {
		b.Limit = 8
	}
	trace := fmt.Sprintf("gsc.query  dims=[%s]  %s..%s", strings.Join(b.Dimensions, ","), short(b.StartDate), short(b.EndDate))
	if b.Filter != nil && b.Filter.Expression != "" {
		trace += fmt.Sprintf("  %s %s \"%s\"", b.Filter.Dimension, b.Filter.Operator, e.display(b.Filter.Expression))
	}
	if site.Demo || site.GSCSite == "" {
		return "", trace, errors.New("这个网站没有连接 Search Console（或是演示网站），请改用 breakdown 的 queries / search_pages 查本地数据")
	}
	gc, err := e.a.Sync.Client(ctx)
	if err != nil {
		return "", trace, err
	}
	var fs []google.GSCFilter
	if b.Filter != nil && b.Filter.Expression != "" {
		x, err := e.filter(site.ID, b.Filter.Dimension, b.Filter.Expression)
		if err != nil {
			return "", trace, err
		}
		fs = append(fs, gscFilter(b.Filter.Dimension, b.Filter.Operator, x))
	}
	rows, err := gc.SearchAnalytics(ctx, site.GSCSite, period.D(r.Start), period.D(r.End), b.Dimensions, fs, b.Limit)
	if err != nil {
		return "", trace, err
	}
	var sb strings.Builder
	sb.WriteString(strings.Join(b.Dimensions, ",") + ",clicks,impressions,ctr,position\n")
	for _, x := range rows {
		keys := make([]string, 0, len(x.Keys))
		for i, v := range x.Keys {
			if i >= len(b.Dimensions) {
				return "", trace, errors.New("维度数量不符")
			}
			keys = append(keys, e.member(site.ID, b.Dimensions[i], v))
		}
		fmt.Fprintf(&sb, "%s,%v,%v,%.1f%%,%.1f\n", strings.Join(keys, ","), x.Clicks, x.Impressions, x.CTR*100, x.Position)
	}
	if len(rows) == 0 {
		sb.WriteString("（没有数据）\n")
	}
	return sb.String(), trace, nil
}

// ToolCheck 用 AI 的几个查数据工具查一遍某个网站，有一个查不到就返回错误。
// 测试里用它确认：工具和网页一样按用户隔离，AI 拿着别人的网站 ID 也查不到。
func (a *Agent) ToolCheck(ctx context.Context, siteID int64) error {
	e, err := a.scope(ctx, &siteID)
	if err != nil {
		return err
	}
	end := time.Now().AddDate(0, 0, -1)
	args := fmt.Sprintf(`{"site_id":%d,"start_date":"%s","end_date":"%s","metric":"visitors","dimension":"pages"}`,
		1, period.D(end.AddDate(0, 0, -6)), period.D(end))
	for _, name := range []string{"site_overview", "daily_metric", "breakdown", "daily_breakdown"} {
		if _, _, err := e.handlers()[name](ctx, json.RawMessage(args)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}
