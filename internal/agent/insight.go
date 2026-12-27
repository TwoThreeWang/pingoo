package agent

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

const insightPrompt = `给站长写中文洞察。标题和正文引用对象时都要原样复制证据里的完整编号（包括双层方括号，如 [[S1]]）。区分事实和推测。数据覆盖不全、同步滞后或低基数会影响判断时要说明。访客增量不等于新增用户，搜索点击不等于访客，峰值日不能代表整周。没有明显变化时说明依据，不凑数字或建议。`

const overviewInsightPrompt = insightPrompt + `
你在给每天看自己网站的站长写首页简报。旁边的图表已经展示了日期、访客总数和涨跌幅，下面可以展开看每个数字。站长想听你说，什么变化值得留意，为什么，接下来怎么看。
先在心里选一件事。优先看可比站点的访客变化，辨别整体升降主要来自哪个站，或是否掩盖了某个站的明显下滑。浏览量、搜索或收入有更值得关注的变化时，直接点明指标。别把浏览量当成访客。
标题用一句自然的话给出判断，点明站点和变化。正文先解释影响，再说怎么核实。需要说明核查方法时分两段，段落之间用 JSON 的 \n\n 分隔。情况简单时一段就够。像给熟悉网站的同事留言。省掉日期、总量、前后数值和逐站对比。只有数字能改变判断时才写，比如“这几篇文章此前带来了近一半的搜索点击”。同一个数字只说一次。
有疑点时给一个有针对性的检查方法，说清不同结果意味着什么。数据平稳时简短交代依据即可。数据缺失影响判断时说明缺什么、哪些结论要等数据齐了再下。不同时间窗口要说清楚。单期数据不能证明趋势，没有逐日证据就别说持续下滑。具体页面和搜索词留在展开的依据里。
写法示例，假设某个站贡献了几乎全部访客降幅：
{"headline":"这次访客下滑主要集中在[[S1]]","lede":"其他站的变化对整体影响很小。\n\n先对比[[S1]]的流量来源，看看是某个渠道少了人，还是各渠道都在下滑。"}
示例只示范写法。根据本次证据独立判断，使用本次的站点编号。只输出 headline 和 lede 两个字段的 JSON。`

const siteInsightPrompt = insightPrompt + `
这是单站页面，站名、日期、对比期和详细数字已经单独展示。标题用一句话点明最重要的变化，省略站名、日期和页面名称。正文先说变化集中在哪些渠道或页面，再说为什么值得留意、怎么核实。需要分段时用 JSON 的 \n\n 分隔。
保留能说明影响大小的数字，例如“新增浏览有六成集中在两个页面”。详细数值留给卡片和数据依据。渠道带来的访问和页面浏览量分开说。只说明会影响本次判断的数据限制，省略通用统计注意事项。
结合来源、页面、搜索词或广告数据说明哪些变化影响了这个网站，以及还有哪些原因需要核实。正文提到的重点页面优先选入 items，方便站长查看完整标题和路径。只输出 JSON：
{"headline":"本期最重要的结论","lede":"关键变化、影响和核查建议","items":[{"title":"值得关注的变化","evidence":"E3"}],"todos":[{"text":"优先核查的事","why":"用哪些指标验证"}]}。items 选最有用的几条，只引用标为可展开的证据编号，系统会自动附上对应说明。待办只选最优先的一件。`

type briefing struct {
	lines          factLines
	headline, lede string
	next, section  string
}

// Keep presentation metadata out of the model input, even during JSON repair.
func (d *briefing) add(text string) {
	d.lines = append(d.lines, briefFact{prompt: text, detail: text})
}

func (d *briefing) finding(text, detail string, card InsightItem, priority int) {
	d.lines = append(d.lines, briefFact{prompt: "可展开 " + text, detail: detail, card: card, priority: priority})
}

func amount(n int, unit string) string {
	if n >= 10000 {
		return "约 " + strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/10000), ".0") + " 万" + unit
	}
	return " " + metrics.Thousands(float64(n)) + " " + unit
}

func changeText(cur, prev int, unit string) string {
	if cur == prev {
		return "与上期持平"
	}
	direction := "多"
	if cur < prev {
		direction = "少"
	}
	return "比上期" + direction + "了" + amount(absDelta(cur, prev), unit)
}

func significant(cur, prev int) bool {
	return absDelta(cur, prev) >= max(10, prev/20)
}

func absDelta(a, b int) int { return max(a-b, b-a) }

type siteStats struct {
	n         int
	r         period.Range
	cur, prev metrics.Totals
	c, p      int
	gscOnly   bool
}

func (x siteStats) comparable() bool {
	return !x.gscOnly && x.c == x.r.Days && x.p == period.DaysBetween(x.r.PrevStart, x.r.PrevEnd)+1
}

func (x siteStats) impact() int {
	if !x.comparable() {
		return 0
	}
	if x.r.Live {
		return absDelta(x.cur.Users, x.prev.Users)
	}
	return absDelta(x.cur.PV, x.prev.PV)
}

func (d *briefing) summary(x siteStats) {
	cur, prev := x.cur, x.prev
	switch {
	case x.c == 0:
		d.headline = "这段时间还没有访客数据"
		d.lede = "暂时无法判断流量变化。可以先查看网站的同步状态。"
		return
	case !x.comparable():
		d.headline = "数据还不完整，暂时无法比较"
		d.lede = "已记录" + amount(cur.PV, "次") + "浏览。等两段时间的数据都齐了，再判断流量涨跌。"
		return
	}
	d.describeTraffic(cur, prev, x.r.Live)
}

func (d *briefing) describeTraffic(cur, prev metrics.Totals, live bool) {
	if cur.Users == 0 && prev.Users == 0 && cur.PV == 0 && prev.PV == 0 {
		d.headline = "两个时段都没有记录到访问"
		d.lede = "如果网站已有访客，可以检查统计代码是否正常工作。"
		return
	}
	visits := significant(cur.Users, prev.Users)
	views := !live && significant(cur.PV, prev.PV)
	switch {
	case visits && cur.Users > prev.Users:
		d.headline = "来访的人更多了"
	case visits:
		d.headline = "访客人数有所回落"
	case views && cur.PV > prev.PV:
		d.headline = "浏览量有所增长"
	case views:
		d.headline = "浏览量有所回落"
	default:
		d.headline = "整体访问量变化不大"
	}
	d.lede = "访客数" + changeText(cur.Users, prev.Users, "人") + "。"
	if cur.Approx || prev.Approx {
		d.lede = "按现有记录估算，" + d.lede
	}
	if live {
		d.lede = strings.Replace(d.lede, "上期", "昨天同一时段", 1)
	} else if views && !visits {
		d.lede = "浏览量" + changeText(cur.PV, prev.PV, "次") + "。"
	}
	if !live {
		now, was, ok := d.browsingDepth(cur, prev)
		if ok && math.Abs(now-was) >= 0.1 {
			change := "多"
			if now < was {
				change = "少"
			}
			if visits && cur.Users > prev.Users && now > was {
				d.headline = "访客更多了，人均浏览页数也在涨"
			}
			if visits && cur.Users > prev.Users && now < was {
				d.headline = "访客增加了，但平均每人浏览的页面变少了"
			}
			if visits && cur.Users < prev.Users && now > was {
				d.headline = "访客减少了，但平均每人浏览的页面更多了"
			}
			d.lede += fmt.Sprintf("平均每位访客%s看了约 %.1f 页。", change, math.Abs(now-was))
		}
	}
	if visits || views {
		d.next, d.section = "对比各渠道的访问次数，看看流量变化主要来自哪里。", "sources"
	}
}

func (d *briefing) browsingDepth(cur, prev metrics.Totals) (float64, float64, bool) {
	if cur.Users <= 0 || prev.Users <= 0 || cur.Approx || prev.Approx {
		return 0, 0, false
	}
	now, was := float64(cur.PV)/float64(cur.Users), float64(prev.PV)/float64(prev.Users)
	if math.Abs(now-was) >= 0.1 {
		d.add(fmt.Sprintf("人均浏览页数：%.2f，上期 %.2f", now, was))
	}
	return now, was, true
}

// rows is sorted by absolute impact. Live comparisons use visitors per
// site. Only complete, non-live periods can contribute to the PV total.
func (d *briefing) portfolio(rows []siteStats) {
	r := rows[0].r
	var gaTotal, total, previous, complete int
	for _, x := range rows {
		if !x.gscOnly {
			gaTotal++
		}
		if x.comparable() {
			complete++
			if !r.Live {
				total += x.cur.PV
				previous += x.prev.PV
			}
		}
	}
	if gaTotal == 0 {
		d.add(fmt.Sprintf("共 %d 个网站，均只接入 Search Console，展开最近搜索表现变化。", len(rows)))
		d.headline = "当前仅接入了搜索数据"
		d.lede = "接入 Google Analytics 后可在这里查看全站访客和浏览量变化。"
		return
	}
	scope := "按统一统计窗口"
	if !r.Hourly {
		scope = fmt.Sprintf("统一按 %s 统计", rangeText(r))
	}
	d.add(fmt.Sprintf("共 %d 个网站，%s，可比较 %d 站，展开变化最大的 %d 站。", len(rows), scope, complete, min(5, len(rows))))
	if complete == 0 {
		d.headline = "各站数据还不能完整比较"
		d.lede = "各站尚缺完整覆盖数据。请先核对各站的数据覆盖情况。"
		return
	}
	if r.Live {
		d.headline = "今日访客变化"
		d.lede = fmt.Sprintf("与昨天同时段相比，[[S%d]] 的访客数变化最大。各站人数未合并去重。", rows[0].n)
		if rows[0].impact() == 0 {
			d.headline = "今日访客与昨天同时段持平"
			d.lede = fmt.Sprintf("截至目前，能比较的 %d 个网站都没有变化。", complete)
		}
		return
	}
	d.add(fmt.Sprintf("%d 个可比网站合计浏览量 %s", complete, countLine(total, previous)))
	d.headline = "合计浏览量变化不大"
	if significant(total, previous) {
		if total > previous {
			d.headline = "合计浏览量有所增长"
		} else {
			d.headline = "合计浏览量有所回落"
		}
	}
	d.lede = fmt.Sprintf("%d 个网站两期数据完整，合计浏览量%s。", complete, changeText(total, previous, "次"))
	if complete == gaTotal && r.Key == "d7" {
		d.lede = fmt.Sprintf("%d 个网站近 7 天共记录了%s浏览，%s。", complete, amount(total, "次"), changeText(total, previous, "次"))
	}
	if rows[0].impact() > 0 {
		d.lede += fmt.Sprintf("其中 [[S%d]] 的浏览量变化最大。", rows[0].n)
	}
}

func (e *toolEnv) briefFacts(ctx context.Context, r period.Range) briefing {
	return e.collectFacts(ctx, r, false)
}

func (e *toolEnv) collectFacts(ctx context.Context, r period.Range, report bool) briefing {
	d := briefing{headline: "暂无可分析的网站", lede: "连接网站并同步数据后即可查看变化。"}
	var rows []siteStats
	for i, s := range e.sites {
		cur, prev, c, p := e.traffic(ctx, s, r)
		gscOnly := !s.Demo && s.GAProperty == "" && c == 0 && e.a != nil && e.a.M != nil && !e.a.M.GSCLatest(ctx, s.ID).IsZero()
		rows = append(rows, siteStats{i + 1, r, cur, prev, c, p, gscOnly})
	}
	if len(rows) > 1 {
		slices.SortStableFunc(rows, func(a, b siteStats) int { return b.impact() - a.impact() })
		d.portfolio(rows)
	}
	e.labels = map[string]string{}
	for rank, x := range topN(rows, 5) {
		s := e.sites[x.n-1]
		header := fmt.Sprintf("[[S%d]] %s", x.n, rangeText(x.r))
		if x.r.Live {
			header += "（截至当前，对比昨日同时段）"
		}
		d.add(header)
		if !x.gscOnly {
			var topics []string
			if report {
				topics = []string{"visitors", "pages", "sessions", "engagement"}
			}
			for _, line := range trafficLines(x.r, x.cur, x.prev, x.c, x.p, topics) {
				d.add(line)
			}
			if report && len(rows) > 1 && x.comparable() {
				d.browsingDepth(x.cur, x.prev)
			}
			if len(rows) == 1 {
				d.summary(x)
			}
			for _, line := range e.adLines(ctx, s, x.r, x.cur, x.prev, x.c, x.p) {
				d.add(line)
			}
		} else if len(rows) == 1 {
			d.headline = "当前仅接入了搜索数据"
			d.lede = "下方是 Search Console 搜索表现。接入 Google Analytics 后可查看访客和浏览量分析。"
		}
		if !x.r.Hourly {
			e.searchEvidence(ctx, &d, s, x.r, rank < 2, report)
			if len(rows) == 1 || report {
				e.channelEvidence(ctx, &d, s, x.r, report)
			}
			if len(rows) == 1 {
				e.searchOpportunities(ctx, &d, s, x.r)
			}
		}
		if rank < 2 || report {
			e.collectHighlights(ctx, &d, x, report)
		}
	}
	return d
}

// channelEvidence 为单站洞察补充渠道结构与对比变化（只包含标准渠道名称，不含站点和路径隐私；对比期不完整时不作增长比较）。
func (e *toolEnv) channelEvidence(ctx context.Context, d *briefing, s store.Site, r period.Range, report bool) {
	if e.a == nil || e.a.M == nil {
		return
	}
	c, p := e.coverage(ctx, s.ID, "ga_daily_sources", r)
	if c == 0 {
		return
	}
	rows, err := e.a.M.Sources(ctx, s, r, "channels")
	if err != nil {
		return
	}
	pd := period.DaysBetween(r.PrevStart, r.PrevEnd) + 1
	comparable := c >= r.Days && p >= pd
	if report && comparable {
		slices.SortStableFunc(rows, func(a, b metrics.SourceRow) int {
			return absDelta(b.Sessions, b.Prev) - absDelta(a.Sessions, a.Prev)
		})
	}
	for _, x := range topN(rows, 3) {
		if x.Sessions < 20 && (!comparable || x.Prev < 20) {
			continue
		}
		var line string
		if comparable {
			line = fmt.Sprintf("渠道 %s 会话 %s，%s", x.Name, amount(x.Sessions, "次"), changeText(x.Sessions, x.Prev, "次"))
		} else {
			line = fmt.Sprintf("渠道 %s：本期会话 %s（覆盖 %d/%d 天，对比期覆盖 %d/%d 天，无法完整比较）",
				x.Name, amount(x.Sessions, "次"), c, r.Days, p, pd)
		}
		if x.EngRate > 0 || (report && x.Sessions > 0) {
			line += fmt.Sprintf("，认真阅读 %.0f%%", x.EngRate*100)
		}
		if report {
			d.finding(line, line, InsightItem{Section: "sources"}, 0)
		} else {
			d.add(line)
		}
	}
}

// searchOpportunities 为单站洞察补充差一点上首页 / 高曝光低点击机会（单次查询合并计算，搜索词经匿名编号脱敏）。
func (e *toolEnv) searchOpportunities(ctx context.Context, d *briefing, s store.Site, r period.Range) {
	if e.a == nil || e.a.M == nil || s.GSCSite == "" {
		return
	}
	near, ctr, err := e.a.M.SearchOpportunities(ctx, s, r)
	if err != nil {
		return
	}
	if len(near) > 0 {
		q := near[0]
		qref := e.member(s.ID, "queries", q.Query)
		e.labels[qref] = q.Query
		prompt := fmt.Sprintf("差一点上首页：%s 排第 %.1f 位，曝光 %s，点击 %s（点击率 %.1f%%）",
			qref, q.Pos, amount(q.Impr, "次"), amount(q.Clicks, "次"), q.CTR*100)
		detail := fmt.Sprintf("差一点上首页：搜索词“%s”排第 %.1f 位，曝光 %s，点击 %s（点击率 %.1f%%）",
			q.Query, q.Pos, amount(q.Impr, "次"), amount(q.Clicks, "次"), q.CTR*100)
		d.finding(prompt, detail, InsightItem{Title: qref, Section: "search", Query: q.Query, Path: q.Path, Evidence: detail}, alertPriority("near_top"))
	}
	if len(ctr) > 0 {
		q := ctr[0]
		qref := e.member(s.ID, "queries", q.Query)
		e.labels[qref] = q.Query
		prompt := fmt.Sprintf("高曝光低点击：%s 排第 %.1f 位，曝光 %s，点击率 %.1f%%（同排名平均约 %.0f%%）",
			qref, q.Pos, amount(q.Impr, "次"), q.CTR*100, q.Expected*100)
		detail := fmt.Sprintf("高曝光低点击：搜索词“%s”排第 %.1f 位，曝光 %s，点击率 %.1f%%（同排名平均约 %.0f%%）",
			q.Query, q.Pos, amount(q.Impr, "次"), q.CTR*100, q.Expected*100)
		d.finding(prompt, detail, InsightItem{Title: qref, Section: "search", Query: q.Query, Path: q.Path, Evidence: detail}, alertPriority("low_ctr"))
	}
}

const maxSearchPriority = 80

func (e *toolEnv) searchEvidence(ctx context.Context, d *briefing, s store.Site, r period.Range, detail, report bool) {
	cr, latest, ok := e.a.M.SearchRange(ctx, s, r)
	if !ok {
		if r.Compare == period.CompareWeek && s.GSCSite != "" {
			d.add("本期搜索数据尚未同步，无法比较搜索点击")
		}
		return
	}
	through := r.ClampEnd(latest).End
	if report {
		cr = r
	}
	cur, prev, imp, prevImp := e.a.M.ExactSearchCounts(ctx, s.ID, cr)
	c, p := e.coverage(ctx, s.ID, "gsc_daily", cr)
	pd := period.DaysBetween(cr.PrevStart, cr.PrevEnd) + 1
	if !report && !through.Equal(r.End) {
		d.add(fmt.Sprintf("搜索数据仅同步至 %s（%s）", period.MD(through), rangeText(cr)))
	}
	line := measured("Google 搜索点击", float64(cur), float64(prev), c, p, cr, "count")
	if c != cr.Days || p != pd {
		d.add(line)
		return
	}
	if report {
		line += "，" + measured("曝光", float64(imp), float64(prevImp), c, p, cr, "count")
		if imp > 0 && prevImp > 0 {
			line += fmt.Sprintf("，点击率 %.2f%%，上期 %.2f%%", 100*float64(cur)/float64(imp), 100*float64(prev)/float64(prevImp))
		}
	}
	if significant(cur, prev) {
		title := "Google 搜索带来的点击增加了"
		if cur < prev {
			title = "Google 搜索点击有所回落"
		}
		body := "搜索点击" + changeText(cur, prev, "次") + "。"
		if !report && !through.Equal(r.End) {
			body = "截至 " + period.MD(through) + "，" + body
		}
		d.finding(line, line, InsightItem{Type: itemType2(float64(cur), float64(prev)), Section: "search", Title: title, Evidence: body}, min(maxSearchPriority, absDelta(cur, prev)))
		if len(e.sites) == 1 && d.next == "" {
			d.next, d.section = "先看哪些搜索词的点击变了，再对照曝光量和点击率。", "search"
		}
	} else {
		d.add(line)
	}
	if detail {
		c, p := e.coverage(ctx, s.ID, "gsc_daily_queries", cr)
		pd := period.DaysBetween(cr.PrevStart, cr.PrevEnd) + 1
		comp := c >= cr.Days && p >= pd
		rows, _ := e.a.M.Search(ctx, s, r, "top")
		for _, q := range topN(rows, 2) {
			if comp {
				d.add(fmt.Sprintf("搜索词 %s 点击 %d，上期 %d，曝光 %d，点击率 %.1f%%，平均排名 %.1f", e.member(s.ID, "queries", q.Query), q.Clicks, q.PrevClicks, q.Impr, q.CTR*100, q.Pos))
			} else {
				d.add(fmt.Sprintf("搜索词 %s 本期点击 %d，曝光 %d，点击率 %.1f%%，平均排名 %.1f（搜索词明细覆盖 %d/%d 天，对比期 %d/%d 天）", e.member(s.ID, "queries", q.Query), q.Clicks, q.Impr, q.CTR*100, q.Pos, c, cr.Days, p, pd))
			}
		}
	}
}

// Surface actionable alerts before routine search fluctuations, while
// still letting high-impact pages lead. Keep the store order within a tier.
func alertPriority(kind string) int {
	switch kind {
	case "tracking_broken":
		return math.MaxInt
	case "ad_rpm_drop":
		return math.MaxInt - 1
	case "traffic_spike", "traffic_drop":
		return maxSearchPriority + 2
	case "rank_drop", "ad_low_page":
		return maxSearchPriority + 1
	}
	return 30
}

func (e *toolEnv) highlights(ctx context.Context, d *briefing, x siteStats) {
	e.collectHighlights(ctx, d, x, false)
}

func (e *toolEnv) collectHighlights(ctx context.Context, d *briefing, x siteStats, report bool) {
	s := e.sites[x.n-1]
	r := x.r
	var pages []metrics.PageChange
	var paths []string
	if !r.Hourly && x.comparable() && (r.Compare == "" || r.Compare == period.CompareWeek) && e.a.M.Comparable(ctx, s.ID, "ga_daily_pages", r) {
		rows, _ := e.a.M.PageChanges(ctx, s, r)
		for _, row := range rows {
			// Tiny swings on a large site are rarely useful, even at 100%.
			if absDelta(row.Views, row.PrevViews) < max(x.cur.PV, x.prev.PV)/1000 {
				continue
			}
			pages = append(pages, row)
			paths = append(paths, row.Path)
			if len(pages) == 3 {
				break
			}
		}
	}
	sigs, _ := e.a.Store.OpenSignalsAt(ctx, s.ID, r.Days-1, r.End)
	slices.SortStableFunc(sigs, func(a, b store.Signal) int {
		return alertPriority(b.Kind) - alertPriority(a.Kind)
	})
	var alerts []store.Signal
	for _, sig := range sigs {
		if report && r.Days == 1 && strings.HasPrefix(sig.Kind, "page_") {
			continue
		}
		if path, _ := sig.Evidence["path"].(string); path != "" {
			if strings.HasPrefix(sig.Kind, "page_") && slices.Contains(paths, path) {
				continue
			}
			paths = append(paths, path)
		}
		alerts = append(alerts, sig)
		if len(alerts) == 2 {
			break
		}
	}
	for path, title := range e.a.M.PageTitles(ctx, s.ID, r.PrevStart, r.End, paths) {
		if title = strings.TrimSpace(title); title != "" && title != "(not set)" {
			e.labels[e.member(s.ID, "pages", path)] = title
		}
	}
	var gains int
	var leaders []string
	var leaderNote string
	firstLeader := -1
	for _, page := range pages {
		ref := e.member(s.ID, "pages", page.Path)
		text := ref + " 浏览量 " + countLine(page.Views, page.PrevViews)
		body := "这个页面的浏览量" + changeText(page.Views, page.PrevViews, "次") + "。"
		priority := absDelta(page.Views, page.PrevViews)
		kind := itemType2(float64(page.Views), float64(page.PrevViews))
		switch {
		case !page.HasPrevious:
			text = fmt.Sprintf("%s 本期浏览 %d 次，上期未记录", ref, page.Views)
			body = "本期有" + amount(page.Views, "次") + "浏览，上期未见记录。"
			kind = "chance"
		case !page.HasCurrent:
			text = fmt.Sprintf("%s 上期浏览 %d 次，本期未记录", ref, page.PrevViews)
			body = "上期有" + amount(page.PrevViews, "次") + "浏览，本期未见记录。"
		case page.Views > page.PrevViews && len(leaders) < 2:
			if firstLeader < 0 {
				firstLeader = len(d.lines)
			}
			gains += page.Views - page.PrevViews
			leaders = append(leaders, ref)
		}
		if page.ActiveDays > 0 && r.Days > 1 {
			text += fmt.Sprintf("，本期有浏览记录 %d 天", page.ActiveDays)
			if page.ActiveDays == 1 {
				const note = "这个页面的浏览集中在一天。"
				body += note
				if firstLeader == len(d.lines) {
					leaderNote = note
				}
				priority /= 2
			}
		}
		d.finding(text, text, InsightItem{Type: kind, Title: ref, Path: page.Path, Section: "content", Evidence: body}, priority)
	}
	delta := x.cur.PV - x.prev.PV
	if len(leaders) > 0 && delta > 0 && gains <= delta && gains >= delta/10 {
		share := 100 * float64(gains) / float64(delta)
		d.add(fmt.Sprintf("%s的浏览增量占全站净增量的 %.1f%%", strings.Join(leaders, "、"), share))
		if len(leaders) == 2 && share >= 20 && utf8.RuneCountInString(e.display(leaders[1])) <= 18 {
			d.lines[firstLeader].card.Evidence = fmt.Sprintf("与「%s」合计占浏览量净增长的约 %.0f%%。", e.display(leaders[1]), share) + leaderNote
		}
	}
	for _, sig := range alerts {
		line := e.signalText(x.n, sig)
		if line == "" {
			continue
		}
		path, _ := sig.Evidence["path"].(string)
		query, _ := sig.Evidence["query"].(string)
		card := InsightItem{Type: itemType(sig.Severity), Section: sectionOf(sig.Kind), SignalID: sig.ID, Path: path, Query: query}
		k := signalKind(sig.Kind)
		card.Title, card.Evidence = k.Label, k.Desc+"。"
		priority := alertPriority(sig.Kind)
		if sig.Kind == "ad_rpm_drop" {
			card.Title = "每千次浏览带来的广告收入下降了"
			card.Evidence = "最近一周的每千次浏览收入比此前四周低了至少三成。"
			if len(e.sites) == 1 && d.section != "health" {
				d.next, d.section = "检查最近改动过的广告位，对照广告展示次数和单价，看看收入降在哪里。", "ads"
			}
		}
		if sig.Kind == "tracking_broken" && len(e.sites) == 1 {
			d.headline = "先确认网站是否还在记录访问"
			d.lede = "有一天的访客数接近零。统计中断也可能造成这种变化，暂时无法判断真实流量。"
			d.next, d.section = "检查统计代码和最近一次同步，再核对当天的访问记录。", "health"
		}
		if path != "" {
			ref := e.member(s.ID, "pages", path)
			card.Title = ref
			if sig.Kind == "page_surge" {
				// The alert date is the peak day, not the measurement period.
				cur, _ := sig.Evidence["views"].(float64)
				prev, _ := sig.Evidence["prev"].(float64)
				if prev > 0 && cur > prev {
					card.Evidence = fmt.Sprintf("触发提醒时，近 7 天的浏览量达到前一周的 %.1f 倍。", cur/prev)
					priority = int(cur - prev)
				}
			}
		}
		if query != "" {
			if path == "" {
				card.Title = "搜索词「" + e.member(s.ID, "queries", query) + "」"
			} else if sig.Kind == "low_ctr" {
				card.Evidence = "搜索词「" + query + "」曝光很多，但点击率明显偏低。"
			} else if sig.Kind == "near_top" {
				card.Evidence = "搜索词「" + query + "」排在第 8～20 位，曝光不少。"
			}
		}
		d.finding(line, period.MD(sig.EventDate)+" 提醒 · "+sig.Title, card, priority)
	}
}

// 先匹配有明确语境的周期和产品名，避免把它们当成本次分析的对象。
var insightLiteral = regexp.MustCompile(`(?:今年|去年|[0-9]{4}年)[ \t]*Q[1-4]\b|\bQ[1-4]\b[ \t]*(?:季度|同比|环比)|\bD[0-9]{1,3}\b[ \t]*留存|\b(?:Amazon|AWS)[ \t]+S3\b|\bS3\b[ \t]*(?:对象存储|存储桶|存储服务)`)
var insightToken = regexp.MustCompile(insightLiteral.String() + `|\[+[SPQD][0-9]+\]+|\b[SPQD][0-9]+\b|\[\[|\]\]`)

type insightRefs map[string]bool

func (d briefing) insightRefs() insightRefs {
	refs := make(insightRefs)
	for _, line := range d.lines {
		for _, ref := range refPattern.FindAllString(line.prompt, -1) {
			refs[ref] = true
		}
	}
	return refs
}

// 模型有时在标题中省略一层或两层方括号。只补全本次证据里的精确编号，
// 不猜测未知编号，也不对已经还原的站名、页面标题或搜索词做二次替换。
func (refs insightRefs) normalize(text string) (string, string) {
	var out strings.Builder
	last := 0
	for _, span := range insightToken.FindAllStringIndex(text, -1) {
		start, end := span[0], span[1]
		token := text[start:end]
		if insightLiteral.MatchString(token) || refs[token] {
			continue
		}
		id := strings.Trim(token, "[]")
		canonical := "[[" + id + "]]"
		if id == "" || (token != id && token != "["+id+"]" && token != canonical) ||
			(start > 0 && text[start-1] == '[') || (end < len(text) && text[end] == ']') {
			return text, "对象编号格式错误"
		}
		if !refs[canonical] {
			return text, "对象编号未出现在本次证据中"
		}
		out.WriteString(text[last:start])
		out.WriteString(canonical)
		last = end
	}
	if last == 0 {
		return text, ""
	}
	out.WriteString(text[last:])
	return out.String(), ""
}

// 字数和指标数量由模型按证据决定。只检查必填字段和本次证据中的对象编号。
func (refs insightRefs) validate(x *InsightContent) string {
	var problems []string
	if strings.TrimSpace(x.Headline) == "" {
		problems = append(problems, "headline 为空")
	}
	if strings.TrimSpace(x.Lede) == "" {
		problems = append(problems, "lede 为空")
	}
	for _, text := range []*string{&x.Headline, &x.Lede} {
		normalized, problem := refs.normalize(*text)
		if problem != "" {
			problems = append(problems, problem)
			break
		}
		*text = normalized
	}
	return strings.Join(problems, "；")
}

func insightRepairHint(reason string) string {
	var hints []string
	if strings.Contains(reason, "headline ") {
		hints = append(hints, "缺少 headline，请补充本期的主要结论。")
	}
	if strings.Contains(reason, "lede ") {
		hints = append(hints, "缺少 lede，请根据证据补充具体变化、影响和核查建议。")
	}
	if strings.Contains(reason, "对象编号") {
		hints = append(hints, "上次的对象编号不合规。标题和正文都要逐字复制本次证据中的双层方括号编号。找不到对应编号时请省略该引用。")
	}
	if len(hints) == 0 {
		return "上次回答未通过格式校验，请按要求重新生成。"
	}
	return strings.Join(hints, "")
}

// InsightPageName 用于叙述和卡片标题。详细依据保留原始页面标题。
func InsightPageName(path, title string) string {
	switch path {
	case "/":
		return "首页"
	case "/search", "/search/":
		return "站内搜索页"
	case "/discover", "/discover/":
		return "发现页"
	}
	if strings.HasPrefix(title, "《") {
		if name, _, ok := strings.Cut(title, "》"); ok {
			return name + "》"
		}
	}
	if title == "" {
		return path
	}
	return title
}

func (e *toolEnv) insightCopy(text string) string {
	return refPattern.ReplaceAllStringFunc(text, func(ref string) string {
		label := e.display(ref)
		if x, ok := e.values[ref]; ok && x.kind == "P" {
			return InsightPageName(x.value, label)
		}
		return label
	})
}

// 老缓存中正文已还原为完整标题，只替换能从卡片确认的页面名称。
func (c *InsightContent) FormatPageNames() {
	for i := range c.Items {
		item := &c.Items[i]
		if item.Path == "" || item.PageName != "" {
			continue
		}
		item.PageName = InsightPageName(item.Path, item.Title)
		if item.Title != "" && item.Title != "/" && item.Title != item.PageName {
			c.Headline = strings.ReplaceAll(c.Headline, item.Title, item.PageName)
			c.Lede = strings.ReplaceAll(c.Lede, item.Title, item.PageName)
		}
	}
}

// 卡片的证据、链接和诊断目标始终来自本地统计。
func (e *toolEnv) presentInsight(d briefing, draft InsightContent, single bool) InsightContent {
	out := InsightContent{Headline: d.headline, Lede: d.lede}
	refs := d.insightRefs()
	if refs.validate(&draft) == "" {
		out.Headline, out.Lede = draft.Headline, draft.Lede
	}
	out.Headline = e.insightCopy(out.Headline)
	out.Lede = e.insightCopy(out.Lede)
	for _, f := range d.lines {
		detail := f.detail
		if f.card.SignalID == 0 {
			detail = e.display(detail)
		}
		out.Details = append(out.Details, detail)
	}
	if !single {
		return out
	}
	seen := map[*briefFact]bool{}
	add := func(f *briefFact, title string) {
		if f == nil || f.card.Title == "" || seen[f] {
			return
		}
		seen[f] = true
		card := f.card
		if card.Path == "" && card.Query == "" && strings.TrimSpace(title) != "" {
			if normalized, problem := refs.normalize(title); problem == "" && !refPattern.MatchString(normalized) {
				card.Title = normalized
			}
		}
		card.Title = e.display(card.Title)
		if card.Path != "" {
			card.PageName = InsightPageName(card.Path, card.Title)
		}
		out.Items = append(out.Items, card)
	}
	for i := range d.lines {
		if d.lines[i].priority == math.MaxInt {
			add(&d.lines[i], "")
			break
		}
	}
	for _, item := range draft.Items {
		add(d.lines.lookup(item.Evidence), item.Title)
		if len(out.Items) == 3 {
			break
		}
	}
	if len(out.Items) == 0 {
		var choices []*briefFact
		for i := range d.lines {
			if d.lines[i].card.Title != "" {
				choices = append(choices, &d.lines[i])
			}
		}
		slices.SortStableFunc(choices, func(a, b *briefFact) int { return b.priority - a.priority })
		for _, f := range choices {
			if len(out.Items) > 0 && f.card.Section == out.Items[0].Section {
				continue
			}
			add(f, "")
			if len(out.Items) == 2 {
				break
			}
		}
	}
	// 待办是可选项。跳过无效任务或去掉无效说明，避免为此重试整份洞察。
	for _, t := range draft.Todos {
		if d.section == "health" || strings.TrimSpace(t.Text) == "" {
			continue
		}
		text, problem := refs.normalize(t.Text)
		if problem != "" {
			continue
		}
		why, problem := refs.normalize(t.Why)
		if problem != "" {
			why = ""
		}
		out.Todos = []InsightTodo{{Text: e.display(text), Why: e.display(why)}}
		break
	}
	if len(out.Todos) == 0 {
		out.Next, out.NextSection = d.next, d.section
	}
	return out
}

// Older cached fallbacks put the entire prompt in Lede. Read only the
// measured totals. Never reinterpret a title, path or JSON signal as markup.
var oldTotal = regexp.MustCompile(`^(访客（近似）|访客|浏览量|搜索点击)：([0-9,]+)，上期 ([0-9,]+)（[^{}]*）$`)

func (c *InsightContent) FormatCachedSummary(single bool) {
	if len(c.Details) > 0 || !strings.HasPrefix(c.Headline, localModel+"摘要") {
		return
	}
	raw := c.Lede
	c.Headline = "这期仅有本地统计"
	c.Lede = "可以在下方查看已记录的数据，或重新生成洞察。"
	if !single {
		return
	}
	var curTotals, prevTotals metrics.Totals
	var haveVisitors, haveViews bool
	for _, line := range strings.Split(raw, "\n") {
		m := oldTotal.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		cur, _ := strconv.Atoi(strings.ReplaceAll(m[2], ",", ""))
		prev, _ := strconv.Atoi(strings.ReplaceAll(m[3], ",", ""))
		c.Details = append(c.Details, line)
		switch m[1] {
		case "访客", "访客（近似）":
			curTotals.Users, prevTotals.Users = cur, prev
			curTotals.Approx = m[1] != "访客"
			haveVisitors = true
		case "浏览量":
			curTotals.PV, prevTotals.PV = cur, prev
			haveViews = true
		}
	}
	if haveVisitors && haveViews {
		var d briefing
		d.describeTraffic(curTotals, prevTotals, false)
		c.Headline, c.Lede, c.Next, c.NextSection = d.headline, d.lede, d.next, d.section
	}
}
