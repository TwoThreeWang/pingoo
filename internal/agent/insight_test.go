package agent

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

func TestCachedLocalSummary(t *testing.T) {
	c := InsightContent{Headline: localSummary, Lede: "Moovie 本期 2026-12-07 ~ 2026-12-13\n访客：249,179，上期 192,235（增长 29.6%）\n浏览量：1,111,589，上期 768,392（增长 44.7%）\n搜索点击：146，上期 210（下降 30.5%）\n信号1 页面飙升 {\"views\":3312}\n/watch/secret"}
	c.FormatCachedSummary(true)
	if !strings.Contains(c.Lede, "5.7 万") || !strings.Contains(c.Lede, "0.5 页") || len(c.Details) != 3 || strings.Contains(js(c), "secret") || strings.Contains(js(c), "3312") || strings.Contains(c.Lede, "新访客") {
		t.Fatalf("%+v", c)
	}
	legacy := InsightContent{Headline: "本地统计摘要（本次未扣积分）", Lede: "访客：200，上期 100（增长 100.0%）\n浏览量：400，上期 200（增长 100.0%）"}
	legacy.FormatCachedSummary(true)
	if len(legacy.Details) != 2 || strings.Contains(legacy.Headline, "摘要") {
		t.Fatalf("legacy cached summary should also format cleanly: %+v", legacy)
	}
}

func TestInsightLimitsAndLocalTargets(t *testing.T) {
	e := toolEnv{sites: []store.Site{{ID: 7, Name: "本站"}}, refs: map[entity]string{}, values: map[string]entity{}, labels: map[string]string{}}
	d := briefing{headline: "本地结论", lede: "本地概述"}
	draft := InsightContent{Headline: strings.Repeat("长", 31), Lede: "访客从 1 到 2，浏览量从 3 到 4", Details: []string{"伪造证据"}, Todos: []InsightTodo{{Text: "优先核实", ID: 77}, {Text: "不展示"}}}
	for i := 1; i <= 4; i++ {
		path := fmt.Sprintf("/p%d", i)
		ref := e.member(7, "pages", path)
		e.labels[ref] = "标题 " + path
		d.finding(ref+" 访客 10", ref+" 访客 10", InsightItem{Title: ref, Path: path, Evidence: "本地说明"}, 100)
		x := InsightItem{Title: "假标题", Evidence: fmt.Sprintf("E%d", i), Path: "/other", SignalID: 123}
		draft.Items = append(draft.Items, x, x)
	}
	out := e.presentInsight(d, draft, true)
	if out.Headline != draft.Headline || out.Lede != draft.Lede || len(out.Items) != 3 || len(out.Todos) != 1 || out.Todos[0].ID != 0 || len(out.Details) != 4 || strings.Contains(js(out), "伪造") {
		t.Fatal(out)
	}
	for i, card := range out.Items {
		if card.Path != fmt.Sprintf("/p%d", i+1) || card.Title != "标题 "+card.Path || card.Evidence != "本地说明" || card.SignalID != 0 {
			t.Fatal(card)
		}
	}
}

func TestLocalCoverageAndNoForcedAdvice(t *testing.T) {
	r := period.Resolve("d7", time.Now(), time.UTC)
	x := siteStats{r: r, cur: metrics.Totals{Users: 101, PV: 204}, prev: metrics.Totals{Users: 100, PV: 200}, c: 7, p: 7}
	var d briefing
	d.summary(x)
	if d.next != "" || !strings.Contains(d.headline, "变化不大") {
		t.Fatal(d)
	}
	x.p = 3
	x.prev.Users = 0
	d.summary(x)
	if !strings.Contains(d.headline, "无法比较") || strings.Contains(d.lede, "增长") {
		t.Fatal(d)
	}
	x.c = 0
	d.summary(x)
	if strings.Contains(d.lede, "0") || !strings.Contains(d.headline, "没有访客数据") {
		t.Fatal(d)
	}
}

func TestInsightPreservesDetailWithoutLengthOrNumberLimits(t *testing.T) {
	e := toolEnv{labels: map[string]string{"[[P1]]": strings.Repeat("长页面标题", 22)}}
	d := briefing{headline: "本地结论", lede: "本地概述"}
	d.finding("搜索词对应 [[P1]]", "本地证据", InsightItem{Title: "原始标题", Section: "search"}, 1)
	draft := InsightContent{
		Headline: "近 7 天搜索点击从 1,630 次降到 259 次，需要排查流量下滑的页面",
		Lede:     "查看[[P1]]的增长。\n访客增长 3%，浏览量增长 5%，搜索点击减少 6 次。" + strings.Repeat("需结合排名和曝光量变化判断。", 12),
		Items:    []InsightItem{{Title: "搜索点击从 1,630 次降到 259 次", Evidence: "E1"}},
		Todos:    []InsightTodo{{Text: "核查[[P1]]", Why: "对比[[P1]]近 7 天和前 7 天的数据。"}},
	}
	if reason := d.insightRefs().validate(&draft); reason != "" {
		t.Fatal(reason)
	}
	out := e.presentInsight(d, draft, true)
	if out.Headline != draft.Headline || out.Lede != e.display(draft.Lede) ||
		len(out.Items) != 1 || out.Items[0].Title != draft.Items[0].Title ||
		len(out.Todos) != 1 || out.Todos[0].Text != e.display(draft.Todos[0].Text) || out.Todos[0].Why != e.display(draft.Todos[0].Why) {
		t.Fatalf("detailed copy was lost: %+v", out)
	}
	for _, bad := range []InsightContent{{Headline: "缺少导语", Lede: "  "}, {Headline: "\n", Lede: "缺少标题"}} {
		if reason := d.insightRefs().validate(&bad); !strings.Contains(reason, "为空") {
			t.Errorf("missing required content: %q", reason)
		}
		if out := e.presentInsight(d, bad, true); out.Headline != d.headline || out.Lede != d.lede {
			t.Error("empty content should use local fallback")
		}
	}
}

func TestInsightPeriodAndTodoReferences(t *testing.T) {
	e := toolEnv{sites: []store.Site{{Name: "S3 数据站"}}, labels: map[string]string{"[[P1]]": "首页", "[[P2]]": "未授权页面"}}
	d := briefing{next: "核对来源"}
	d.add("[[S1]] [[P1]]")
	check := d.insightRefs().validate
	for _, title := range []string{"今年 Q4 访客增长 8%", "Q1同比下降 4%", "D7 留存增长 3%", "[[S1]]流量上升"} {
		if reason := check(&InsightContent{Headline: title, Lede: "对比访问来源。"}); reason != "" {
			t.Errorf("%s: %s", title, reason)
		}
	}
	for _, bad := range []string{"核查P2", "查看 [S2]", "核查Q1", "分析D7", "核查[[P2]]", "检查[[P1", "检查[P1", "核查[[S1]", "核查[S1]]"} {
		if reason := check(&InsightContent{Headline: bad, Lede: "查看来源。"}); !strings.Contains(reason, "对象编号") {
			t.Errorf("accepted invalid title: %s", bad)
		}
		x := InsightContent{Headline: "流量上升", Lede: "查看来源。", Todos: []InsightTodo{{Text: bad}, {Text: "核查[[P1]]", Why: bad}}}
		out := e.presentInsight(d, x, true)
		if len(out.Todos) != 1 || out.Todos[0].Text != "核查首页" || out.Todos[0].Why != "" {
			t.Errorf("unexpected todo for %q: %+v", bad, out.Todos)
		}
		x.Todos = x.Todos[:1]
		if out := e.presentInsight(d, x, true); len(out.Todos) != 0 || out.Next != d.next {
			t.Errorf("invalid todo should use the local suggestion: %+v", out)
		}
	}
	x := InsightContent{
		Headline: "S1流量上升", Lede: "查看[P1]来源。",
		Todos: []InsightTodo{{Text: "核查P1", Why: "对比[S1]和[[P1]]的来源变化"}},
	}
	out := e.presentInsight(d, x, true)
	if out.Headline != "S3 数据站流量上升" || out.Lede != "查看首页来源。" || len(out.Todos) != 1 ||
		out.Todos[0].Text != "核查首页" || out.Todos[0].Why != "对比S3 数据站和首页的来源变化" {
		t.Fatalf("local references not restored: %+v", out)
	}
	if hint := insightRepairHint("未知规则：敏感内容"); hint == "" || strings.Contains(hint, "敏感内容") {
		t.Errorf("unsafe or empty fallback hint: %q", hint)
	}
}

func TestInsightReferenceNormalization(t *testing.T) {
	d := briefing{}
	d.add("[[S3]] [[S30]] [[Q1]] [[Q4]] [[D7]] [[P8]]")
	refs := d.insightRefs()
	for _, tc := range []struct{ raw, want string }{
		{"S3、[S30]、[[S3]]、S3", "[[S3]]、[[S30]]、[[S3]]、[[S3]]"},
		{"页面P8、词[Q1]及渠道D7", "页面[[P8]]、词[[Q1]]及渠道[[D7]]"},
		{"今年 Q4 访客增长，Q1同比下降，D7 留存上升", "今年 Q4 访客增长，Q1同比下降，D7 留存上升"},
		{"S3使用 Amazon S3 和 AWS S3 存储桶", "[[S3]]使用 Amazon S3 和 AWS S3 存储桶"},
		{"S3存储桶、AS3、S3beta、v3.0、84.1%", "S3存储桶、AS3、S3beta、v3.0、84.1%"},
	} {
		got, problem := refs.normalize(tc.raw)
		if got != tc.want || problem != "" {
			t.Errorf("normalize(%q) = %q, %q, want %q", tc.raw, got, problem, tc.want)
		}
		if again, reason := refs.normalize(got); reason != "" || again != got {
			t.Errorf("second pass changed %q to %q (%s)", got, again, reason)
		}
	}
	for _, bad := range []string{"S300", "[S03]", "[[S1]]", "[[S3]", "[S3]]", "[[[S3]]]", "S3、P80"} {
		if text, problem := refs.normalize(bad); problem == "" || text != bad {
			t.Errorf("unexpected partial or unauthorized repair for %q: %q, %s", bad, text, problem)
		}
	}
}

func TestInsightPortfolio(t *testing.T) {
	r := period.Resolve("today", time.Now(), time.UTC)
	rows := []siteStats{{n: 1, r: r, c: 1, p: 1}, {n: 2, r: r, c: 1, p: 1}}
	for _, n := range []int{0, 32} {
		rows[0].cur.Users, rows[0].prev.Users = n, n
		var d briefing
		d.portfolio(rows)
		if !strings.Contains(d.headline, "持平") || !strings.Contains(d.lede, "2 个网站") || strings.Contains(d.lede, "最大") {
			t.Fatal(d)
		}
	}
	var d briefing
	rows[1].p = 0
	d.portfolio(rows)
	if !strings.Contains(d.lede, "1 个网站") {
		t.Fatal(d)
	}
	rows[0].p = 0
	d.portfolio(rows)
	if !strings.Contains(d.headline, "不能完整比较") {
		t.Fatal(d)
	}

	r = period.Resolve("d7", time.Now(), time.UTC)
	for i := range rows {
		rows[i] = siteStats{n: i + 1, r: r, c: 7, p: 7, cur: metrics.Totals{PV: 250}, prev: metrics.Totals{PV: 200}}
	}
	d.portfolio(rows)
	if !strings.Contains(d.lede, " 500 次浏览") || !strings.Contains(d.lede, "多了 100 次") {
		t.Fatal(d)
	}

	// 2 个完整 GA 网站 + 1 个仅连接 GSC 的网站：只对 2 个 GA 网站汇总近 7 天浏览量，不能被 GSC-only 拉低成“部分不可比”
	rowsWithGSC := append(slices.Clone(rows), siteStats{n: 3, r: r, gscOnly: true})
	var dm briefing
	dm.portfolio(rowsWithGSC)
	if !strings.Contains(dm.lede, "2 个网站近 7 天共记录了 500 次浏览") {
		t.Fatalf("GSC-only site should not suppress complete GA portfolio summary: %+v", dm)
	}
}

func TestInsightLocalPriority(t *testing.T) {
	for _, kind := range []string{"traffic_spike", "traffic_drop", "rank_drop", "ad_low_page"} {
		var d briefing
		d.finding("", "", InsightItem{Title: "页面", Section: "content"}, 500)
		d.finding("", "", InsightItem{Title: "点击", Section: "search"}, maxSearchPriority)
		d.finding("", "", InsightItem{Title: kind, Section: sectionOf(kind)}, alertPriority(kind))
		out := new(toolEnv).presentInsight(d, InsightContent{}, true)
		if len(out.Items) != 2 || out.Items[1].Title != kind {
			t.Fatal(out)
		}
	}
}

func TestInsightPageNames(t *testing.T) {
	e := toolEnv{sites: []store.Site{{ID: 1, Name: "Moovie"}}, refs: map[entity]string{}, values: map[string]entity{}, labels: map[string]string{}}
	home := e.member(1, "pages", "/")
	search := e.member(1, "pages", "/search")
	const title = "Moovie 影牛 - 发现你的下一部电影"
	e.labels[home] = title
	var d briefing
	d.finding(home+" 浏览量增长 156%", home+" 浏览量增长 156%", InsightItem{Path: "/", Title: home}, 10)
	d.finding(search+" 浏览量增长 78%", search+" 浏览量增长 78%", InsightItem{Path: "/search", Title: search}, 9)
	out := e.presentInsight(d, InsightContent{
		Headline: "浏览量增长", Lede: home + "和" + search + "贡献了六成增量。",
		Items: []InsightItem{{Evidence: "E1"}, {Evidence: "E2"}},
	}, true)
	if out.Lede != "首页和站内搜索页贡献了六成增量。" || len(out.Items) != 2 || out.Items[0].Title != title || out.Items[0].PageName != "首页" || !strings.Contains(out.Details[0], title) {
		t.Fatalf("unexpected page labels: %+v", out)
	}
	out.Lede = title + "和/search贡献了六成增量。"
	for i := range out.Items {
		out.Items[i].PageName = ""
	}
	out.FormatPageNames()
	if out.Lede != "首页和站内搜索页贡献了六成增量。" {
		t.Fatal(out.Lede)
	}
}
