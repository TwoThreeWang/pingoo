package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"pingoo/internal/period"
	"pingoo/internal/store"
)

// Only this local query plan is retained for follow-ups. Its entity values are
// resolved inside the scoped repository and never serialized into model input.
type chatObject struct {
	Site       int64
	Dim, Value string
}
type chatPlan struct {
	Version       int
	Scope, Sites  []int64
	LastMention   []chatObject
	Compare       string
	Range         string
	Topics, Goals []string
	Objects       []chatObject
	Simple        bool
	Clarify       string
	pathOnly      bool // Local display hint for this turn only.
}

type concept struct{ key, label, words string }

var topics = []concept{
	{"visitors", "访客人数", "访客 用户 人数 人访问 流量 visitors users uv"},
	{"new", "新访客人数", "新用户 新访客 拉新"},
	{"returning", "回访人数", "老用户 回头客 回访 老读者"},
	{"pages", "页面浏览", "页面 文章 内容 浏览 pv page"},
	{"search", "搜索表现", "搜索 关键词 搜索词 排名 曝光 点击率 seo gsc query"},
	{"channels", "流量渠道及来源", "哪来 渠道 来源 外链 推荐 引荐 channel source"},
	{"ads", "广告收入及每千次浏览收益", "收益 收入 广告 变现 rpm adsense"},
	{"engagement", "阅读质量和停留", "停留 阅读 互动 跳出 engagement"},
	{"sessions", "访问次数", "访问次数 次访问 会话 sessions"},
	{"devices", "设备表现", "设备 手机 移动 桌面 电脑 pc device"},
	{"countries", "地域分布", "国家 地区 地域 country"},
	{"landing", "入口页面", "入口 着陆 落地 landing"},
}
var goals = []concept{
	{"cause", "定位变化的贡献与可能原因", "为什么 原因 为何 归因 哪来 导致 分析"},
	{"action", "给出优先改进和验证方法", "建议 优化 怎么办 改进 应该 优先 提升 下一步"},
	{"ranking", "按数值找出贡献最大的对象", "最多 最大 哪些 哪个 哪篇 排行 最好 top"},
	{"down", "定位减少的部分", "减少 降 跌 掉 流失"},
	{"up", "定位增长的部分", "增长 涨 增加 提高 飙升"},
	{"trend", "查看逐日变化", "哪天 每天 每日 趋势 波动 走势"},
	{"compare", "对比指定对象或时段", "对比 相比 比较 差异"},
	{"near", "找出有机会进入搜索首页的搜索词", "首页 前十 前十名"},
	{"ctr", "分析搜索曝光、点击率和排名", "点击率 ctr"},
	{"impressions", "查看搜索曝光次数", "曝光 展现 impressions"},
	{"position", "分析搜索平均排名", "排名 排位 position"},
	{"conversions", "检查 GA 记录的关键事件和转化率，缺少相应事件时说明无法判断", "转化 注册 付费 订阅"},
	{"quality", "比较来源带来的访问量和阅读质量", "质量 差别"},
	{"update", "找出有流量下滑、值得更新的页面", "更新 改版"},
	{"health", "检查统计中断和异常信号", "不正常 异常 中断"},
	{"potential", "查找值得优先投入的机会", "潜力 值得 机会"},
}

func mentions(q, words string) bool {
	for _, w := range strings.Fields(words) {
		if strings.Contains(q, w) {
			return true
		}
	}
	return false
}

var isoDay = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
var dayCount = regexp.MustCompile(`(?:近|过去|最近)\s*([0-9]{1,3})\s*天`)

func questionRange(q string, now time.Time, loc *time.Location) (string, bool) {
	ds := isoDay.FindAllString(strings.ReplaceAll(q, "_", " "), -1)
	if len(ds) > 0 {
		key := ds[0] + "_" + ds[len(ds)-1]
		if len(ds) > 2 || !period.Valid(key) || ds[len(ds)-1] > period.D(now.In(loc)) {
			return "", true
		}
		if ds[len(ds)-1] == period.D(now.In(loc)) {
			if ds[0] == ds[len(ds)-1] {
				return "today", true
			}
			return "", true
		}
		return key, true
	}
	today := period.Resolve("today", now, loc).Start
	end := today.AddDate(0, 0, -1)
	if m := dayCount.FindStringSubmatch(q); len(m) > 0 {
		n, _ := strconv.Atoi(m[1])
		if n < 1 || n > period.MaxCustomDays {
			return "", true
		}
		return period.CustomKey(end.AddDate(0, 0, 1-n), end), true
	}
	if mentions(q, "今天 今日 today") {
		return "today", true
	}
	if mentions(q, "昨天 昨日 yesterday") {
		return "yesterday", true
	}
	if mentions(q, "前天") {
		d := end.AddDate(0, 0, -1)
		return period.CustomKey(d, d), true
	}
	monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7)
	first := today.AddDate(0, 0, 1-today.Day())
	switch {
	case mentions(q, "上周 上星期"):
		return period.CustomKey(monday.AddDate(0, 0, -7), monday.AddDate(0, 0, -1)), true
	case mentions(q, "上月 上个月"):
		return period.CustomKey(first.AddDate(0, -1, 0), first.AddDate(0, 0, -1)), true
	case mentions(q, "本周 这周"):
		if monday.After(end) {
			return "today", true
		}
		return period.CustomKey(monday, end), true
	case mentions(q, "本月 这个月"):
		if first.After(end) {
			return "today", true
		}
		return period.CustomKey(first, end), true
	case mentions(q, "近一周 最近一周 过去一周 最近七天"):
		return "d7", true
	case mentions(q, "近一个月 过去一个月 最近一个月"):
		return period.CustomKey(end.AddDate(0, 0, -29), end), true
	}
	return "", false
}

// Compare only completed dates that exist in both months.
func monthRange(now time.Time, loc *time.Location) string {
	today := period.Resolve("today", now, loc).Start
	first := today.AddDate(0, 0, 1-today.Day())
	days := min(today.Day()-1, first.AddDate(0, 0, -1).Day())
	if days == 0 {
		return ""
	}
	return period.CustomKey(first, first.AddDate(0, 0, days-1))
}

var quoted = regexp.MustCompile(`[“「"《]([^”」"》]+)[”」"》]`)
var entityPrefix = regexp.MustCompile(`(?:标题|搜索词|关键词|页面|文章)\s*[:：]?\s*$`)
var pagePath = regexp.MustCompile(`(?:^|[^a-z0-9_./:])(/[a-z0-9%_~.+/@=-]+)`)
var pathWithParams = regexp.MustCompile(`(` + pagePath.String() + `)[?#][^\s，。！？；、,;”」"》）)]+`)

// Only explicit names trigger a lookup. Common words in a question can also
// happen to be article titles or popular queries.
func (e *toolEnv) objectNames(q string) []string {
	var names []string
	add := func(v string) {
		if v != "" && !slices.Contains(names, v) {
			names = append(names, v)
		}
	}
	for _, m := range quoted.FindAllStringSubmatchIndex(q, -1) {
		v := strings.TrimSpace(q[m[2]:m[3]])
		explicit := entityPrefix.MatchString(q[:m[0]])
		if !explicit && (slices.ContainsFunc(e.sites, func(s store.Site) bool { return strings.EqualFold(s.Name, v) || strings.EqualFold(s.Domain, v) }) ||
			slices.ContainsFunc(topics, func(t concept) bool { return t.label == v || slices.Contains(strings.Fields(t.words), v) }) ||
			slices.Contains(strings.Fields("跳出率 浏览量 访问量 转化率 点击数 搜索点击 平均停留时间 ctr pv/uv"), v)) {
			continue
		}
		add(v)
	}
	for _, m := range pagePath.FindAllStringSubmatch(quoted.ReplaceAllString(q, " "), -1) {
		add(m[1])
	}
	return names
}

func (e *toolEnv) matchObjects(ctx context.Context, names []string, p *chatPlan) {
	if len(names) > 3 {
		p.Clarify = "请一次指定不超过三个页面或搜索词。"
		return
	}
	matched := map[string]bool{}
	for _, s := range e.sites {
		r := e.chatRange(ctx, s, *p)
		// A recently seen query is still a valid object while GSC is delayed.
		// Only resolve its identity here; facts use the exact requested dates.
		rows, err := e.a.Store.Pool.Query(ctx, `WITH names AS (SELECT unnest($4::text[]) AS name)
			SELECT name,'pages',path FROM names JOIN ga_daily_pages ON lower(path)=name OR lower(title)=name
			WHERE site_id=$1 AND date BETWEEN $2 AND $3
			UNION SELECT name,'queries',query FROM names JOIN gsc_daily_queries ON lower(query)=name
			WHERE site_id=$1 AND date BETWEEN least($2::date,$3::date-14) AND $3
			LIMIT 10`, s.ID, r.PrevStart, r.End, names)
		if err != nil {
			p.Clarify = "暂时无法核对对象，请稍后重试。"
			return
		}
		for rows.Next() {
			var name string
			o := chatObject{Site: s.ID}
			if rows.Scan(&name, &o.Dim, &o.Value) != nil {
				break
			}
			matched[name] = true
			if !slices.Contains(p.Objects, o) {
				p.Objects = append(p.Objects, o)
			}
		}
		rows.Close()
		if rows.Err() != nil {
			p.Clarify = "暂时无法核对对象，请稍后重试。"
			return
		}
		if len(p.Objects) > 3 {
			p.Clarify = "匹配到多个页面或搜索词，请缩小网站范围或指定完整路径。"
			return
		}
	}
	if len(matched) != len(names) {
		p.Clarify = "所选网站和时段没有匹配到全部对象，请核对完整页面路径或搜索词。"
	}
}

func (e *toolEnv) plan(ctx context.Context, q string, last chatPlan) chatPlan {
	q = strings.ToLower(strings.TrimSpace(q))
	p := chatPlan{Version: 1, Range: "d7", Simple: DirectMetricQuestion(q)}
	if p.Simple {
		q = strings.Join(strings.Fields(q), "")
	} else {
		// Page statistics are keyed by path. Parameters must not select a
		// different site, date or metric before object matching either.
		pathQuery := pathWithParams.ReplaceAllString(q, "$1")
		p.pathOnly = pathQuery != q
		q = pathQuery
	}
	var selected []store.Site
	for _, s := range e.sites {
		p.Scope = append(p.Scope, s.ID)
		if s.Name != "" && strings.Contains(q, strings.ToLower(s.Name)) || s.Domain != "" && strings.Contains(q, strings.ToLower(s.Domain)) {
			selected = append(selected, s)
		}
	}
	for _, t := range topics {
		if mentions(q, t.words) {
			p.Topics = append(p.Topics, t.key)
		}
	}
	for _, g := range goals {
		if mentions(q, g.words) {
			p.Goals = append(p.Goals, g.key)
		}
	}
	prior := !p.Simple && last.Version == 1 && slices.Equal(last.Scope, p.Scope) && last.Clarify == ""
	ref := mentions(q, "这个页面 这篇 这个词 这个搜索词 该页 该词 它") || strings.HasPrefix(q, "这个呢")
	follow := ref || mentions(q, "继续 追问 呢 再看 刚才 上面 上一条") || q == "为什么" || q == "为什么？" || q == "怎么办"
	all := mentions(q, "全部 所有 全站")
	// A site named in this turn overrides any previous object selection.
	if len(selected) > 0 && !slices.EqualFunc(selected, last.Sites, func(s store.Site, id int64) bool { return s.ID == id }) {
		prior = prior && follow
		last.Objects, last.LastMention = nil, nil
	}
	if prior && follow && len(selected) == 0 && !all {
		for _, s := range e.sites {
			if slices.Contains(last.Sites, s.ID) {
				selected = append(selected, s)
			}
		}
	}
	if len(selected) > 0 {
		e.sites = selected
	}
	loc := time.UTC
	if len(e.sites) > 0 {
		loc = e.sites[0].Location()
	}
	now := time.Now()
	key, dated := questionRange(q, now, loc)
	switch {
	case mentions(q, "本月 这个月") && mentions(q, "上月 上个月"):
		p.Range, p.Compare = monthRange(now, loc), period.CompareMonth
		if p.Range == "" {
			p.Clarify = "本月还没有完整的一天，明天起可以和上月同期比较。"
			return p
		}
	case dated:
		if key == "" {
			p.Clarify = "请给出一个有效日期或连续日期范围，最多 366 天。"
			return p
		}
		p.Range = key
	case prior && follow:
		p.Range, p.Compare = last.Range, last.Compare
	}
	var names []string
	if !p.Simple {
		names = e.objectNames(q)
	}
	if len(names) > 0 {
		e.matchObjects(ctx, names, &p)
		if p.Clarify != "" {
			return p
		}
	} else if prior && (follow || dated) && !all {
		if follow && (len(p.Topics) == 0 || ref) {
			if len(p.Goals) == 0 {
				p.Goals = slices.Clone(last.Goals)
			}
			if !slices.ContainsFunc(p.Topics, func(t string) bool { return t != "pages" && t != "search" }) {
				p.Objects = slices.Clone(last.Objects)
				if ref && len(p.Objects) == 0 {
					if len(last.LastMention) != 1 {
						p.Clarify = "上一条分析涉及的对象不明确，请给出要追问的页面路径或搜索词。"
						return p
					}
					p.Objects = slices.Clone(last.LastMention)
				}
			}
		}
		if len(p.Topics) == 0 {
			p.Topics = slices.Clone(last.Topics)
		}
	}
	if len(p.Objects) > 0 {
		e.sites = slices.DeleteFunc(slices.Clone(e.sites), func(s store.Site) bool {
			return !slices.ContainsFunc(p.Objects, func(o chatObject) bool { return o.Site == s.ID })
		})
	}
	for _, s := range e.sites {
		p.Sites = append(p.Sites, s.ID)
	}
	if len(p.Objects) == 0 && len(p.Topics) == 0 && len(p.Goals) == 0 && !(follow && prior) && !dated && !mentions(q, "最近 近况 怎么样 概况 概览 表现 简报 健康 异常 分析 报告 总结") {
		p.Clarify = "你想查哪个指标、哪段时间？例如“上周搜索点击为什么下降”，也可以写上页面路径或搜索词。"
	}
	return p
}

// DirectMetricQuestion is shared by admission and execution so a local lookup
// can work without a configured model or an AI credit reservation.
var directQuestion = regexp.MustCompile(`^(?:请问|看一下|查一下)?(?:今天|今日|昨天|昨日|前天|上周|上月|本周|本月|最近|近[0-9]{1,3}天|过去[0-9]{1,3}天|[0-9]{4}-[0-9]{2}-[0-9]{2})?(?:网站|全站|所有网站)?(?:的)?(?:有多少(?:访客|访客人数|人访问|次访问|次浏览|次搜索点击)|(?:访客人数|访客|浏览量|访问次数|搜索点击)(?:一共|共有|有|是|为)?(?:多少|几人|几次)(?:人|次|个)?)[?？。]?$`)

func DirectMetricQuestion(q string) bool {
	return directQuestion.MatchString(strings.Join(strings.Fields(q), ""))
}

func (e *toolEnv) chatRange(ctx context.Context, s store.Site, p chatPlan) period.Range {
	r := e.a.M.SyncedRange(ctx, s, p.Range)
	if r.Key == "yesterday" && p.Compare == "" {
		return r.Daily()
	}
	return r.Daily().WithCompare(p.Compare)
}

func (e *toolEnv) chatFacts(ctx context.Context, p chatPlan) string {
	var lines, labels []string
	for _, set := range [][]concept{topics, goals} {
		for _, c := range set {
			if slices.Contains(p.Topics, c.key) || slices.Contains(p.Goals, c.key) {
				labels = append(labels, c.label)
			}
		}
	}
	if len(labels) == 0 {
		labels = []string{"概括重要变化"}
	}
	lines = append(lines, "问题目标："+strings.Join(labels, "、"))
	for i, s := range e.sites {
		r := e.chatRange(ctx, s, p)
		e.windows[s.ID] = r
		var details []string
		for _, o := range p.Objects {
			if o.Site != s.ID {
				continue
			}
			switch o.Dim {
			case "pages":
				details = append(details, e.pageFacts(ctx, s, r, o.Value))
			case "queries":
				ref := e.member(s.ID, "queries", o.Value)
				out, _, err := e.breakdown(ctx, []byte(js(map[string]any{"site_id": i + 1, "dimension": "queries", "start_date": period.D(r.Start), "end_date": period.D(r.End), "filter": ref})))
				if err != nil {
					out = "未能取得所选时段的搜索数据。"
				}
				details = append(details, ref+" 搜索表现 "+rangeText(r)+"\n"+out)
			}
		}
		if len(details) > 0 {
			lines = append(lines, fmt.Sprintf("[[S%d]]", i+1), strings.Join(details, "\n"))
			continue
		}
		lines = append(lines, e.overview(ctx, i+1, r, p.Topics...))
		if !p.Simple && !r.Hourly {
			for _, t := range p.Topics {
				switch t {
				case "search":
					tab := "top"
					switch {
					case slices.Contains(p.Goals, "near"):
						tab = "near"
					case slices.Contains(p.Goals, "ctr"):
						tab = "ctr"
					case slices.Contains(p.Goals, "down"):
						tab = "drops"
					}
					lines = append(lines, e.searchFacts(ctx, s, r, tab))
				case "pages", "channels", "landing", "devices", "countries":
					out, _, err := e.breakdown(ctx, []byte(js(map[string]any{"site_id": i + 1, "dimension": t, "limit": 4, "start_date": period.D(r.Start), "end_date": period.D(r.End)})))
					if err == nil {
						lines = append(lines, out)
					}
				}
			}
		}
		if !p.Simple && (len(p.Topics) == 0 || slices.Contains(p.Goals, "health")) {
			lines = append(lines, e.siteSignals(ctx, i+1, r))
		}
	}
	if len(e.sites) == 0 {
		lines = append(lines, "没有可分析的网站")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
