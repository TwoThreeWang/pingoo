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
	if out.Headline != d.headline || out.Lede != d.lede || len(out.Items) != 3 || len(out.Todos) != 1 || out.Todos[0].ID != 0 || len(out.Details) != 4 || strings.Contains(js(out), "伪造") {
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

func TestInsightCopyValidation(t *testing.T) {
	e := toolEnv{labels: map[string]string{"[[P1]]": strings.Repeat("长", 101)}}
	good := InsightContent{Headline: "近 7 天访客增长 20%", Lede: "近 28 天访客多了 1.2 万人，浏览量多了 12,300 次。"}
	if !e.validInsight(good) || !e.concise("第 3 名的页面增长了 20%", 30, 1) {
		t.Fatal("period or ordinal counted as an extra metric")
	}
	for _, tc := range []struct {
		lede string
		want string
	}{
		{"", "为空"},
		{"增长 3%，下降 5%，持平 6 次", "数字超过 2 个（3、5、6）"},
		{strings.Repeat("长", 101), "还原后 101 字 > 100"},
		{"查看[[P1]]的增长", "还原后 106 字 > 100"},
		{"第一行\n第二行", "包含换行或花括号"},
	} {
		bad := InsightContent{Headline: good.Headline, Lede: tc.lede}
		if e.validInsight(bad) {
			t.Fatalf("invalid introduction accepted: %+v", bad)
		}
		if got := e.insightInvalidReason(bad); !strings.Contains(got, tc.want) {
			t.Fatalf("insightInvalidReason(%q) = %q, want %q", tc.lede, got, tc.want)
		}
	}
	good.Todos = []InsightTodo{{Text: "检查[[P1]]"}, {Text: "对比来源", Why: "查看[[P1]]"}}
	out := e.presentInsight(briefing{}, good, true)
	if out.Headline != good.Headline || out.Lede != good.Lede || len(out.Todos) != 1 || out.Todos[0].Text != "对比来源" || out.Todos[0].Why != "" {
		t.Fatal(out)
	}
}

func TestOverviewCompactsLengthFailures(t *testing.T) {
	e := toolEnv{sites: []store.Site{{Name: "主站"}, {Name: "分站"}}}
	d := briefing{comparableSites: 2}
	d.add("[[S1]] 和 [[S2]]")
	x := InsightContent{
		Headline: "2 个可比网站合计浏览量增长，[[S1]]贡献最大",
		Lede:     "2 个可比网站合计浏览量增长，其中[[S1]]" + strings.Repeat("增长明显，", 20) + "贡献最大；[[S2]]浏览量下降，请核对来源。",
	}
	if reason := e.insightInvalidReason(x); !strings.Contains(reason, "字 > 100") || strings.Contains(reason, "数字超过") {
		t.Fatalf("expected a length-only failure: %s", reason)
	}
	single := x
	if reason := e.checkInsight(d, false)(&single); reason == "" || single.Lede != x.Lede {
		t.Fatal("single-site content must not be compacted")
	}
	if reason := e.checkInsight(d, true)(&x); reason != "" || x.Lede != "[[S2]]浏览量下降，请核对来源。" {
		t.Fatalf("length-only overview was not compacted: %+v %s", x, reason)
	}
	x.Headline = "2 个可比网站合计浏览量增长，[[S1]]" + strings.Repeat("甲", 14)
	if reason := e.insightInvalidReason(x); !strings.Contains(reason, "字 > 30") {
		t.Fatalf("expected an overlong headline: %s", reason)
	}
	if reason := e.checkInsight(d, true)(&x); reason != "" || !strings.HasPrefix(x.Headline, "可比网站合计") {
		t.Fatalf("overlong headline was not compacted: %+v %s", x, reason)
	}
	x.Lede = strings.Repeat("长", 101)
	if reason := e.checkInsight(d, true)(&x); !strings.Contains(reason, "字 > 100") {
		t.Fatal("irreducible introduction bypassed validation")
	}
}

func TestInsightPeriodAndTodoReferences(t *testing.T) {
	e := toolEnv{sites: []store.Site{{Name: "S3 数据站"}}, labels: map[string]string{"[[P1]]": "首页", "[[P2]]": "未授权页面"}}
	d := briefing{next: "核对来源"}
	d.add("[[S1]] [[P1]]")
	check := e.checkInsight(d, false)
	for _, title := range []string{"今年 Q4 访客增长 8%", "Q1同比下降 4%", "D7 留存增长 3%", "[[S1]]流量上升"} {
		if reason := check(&InsightContent{Headline: title, Lede: "对比访问来源。"}); reason != "" {
			t.Errorf("%s: %s", title, reason)
		}
	}
	for _, bad := range []string{"核查P1", "查看 S1", "核查Q1", "分析D7", "核查[[P2]]", "检查[[P1"} {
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
	if hint := insightRepairHint("未知规则：敏感内容"); hint == "" || strings.Contains(hint, "敏感内容") {
		t.Errorf("unsafe or empty fallback hint: %q", hint)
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
