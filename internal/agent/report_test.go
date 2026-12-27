package agent

import "testing"

func TestReportRowStatusAndTotalAggregationWithGap(t *testing.T) {
	// 对比期仅有 2 天（40）vs 本期 7 天（140）表面涨 250%，但标记 VisitorsNoCompare 后绝不能标为增长（up）
	row := ReportRow{
		SiteID: 1, Name: "A", HasGA: true,
		Visitors: 140, PrevVis: 40, VisitorsNoCompare: true, VisitorsGap: "对比期数据不完整",
		Clicks: 140, PrevClicks: 40, ClicksNoCompare: true, ClicksGap: "对比期数据不完整",
		HasSearch: true,
	}
	if st := statusOf(row); st != "flat" {
		t.Fatalf("incomplete comparison must not report growth/drop, got %q", st)
	}

	var total ReportRow
	addReportRow(&total, row)
	addReportRow(&total, ReportRow{SiteID: 2, Name: "B", HasGA: true, Visitors: 100, PrevVis: 100, Clicks: 50, PrevClicks: 50, HasSearch: true})
	if !total.HasGA || !total.VisitorsNoCompare || total.VisitorsGap != "对比期数据不完整" {
		t.Fatalf("total should inherit HasGA & VisitorsNoCompare/VisitorsGap, got (%v, %v, %q)", total.HasGA, total.VisitorsNoCompare, total.VisitorsGap)
	}
	if !total.ClicksNoCompare || total.ClicksGap != "对比期数据不完整" {
		t.Fatalf("total should inherit ClicksNoCompare/ClicksGap, got (%v, %q)", total.ClicksNoCompare, total.ClicksGap)
	}
	if st := statusOf(total); st != "flat" {
		t.Fatalf("total with incomplete baseline must stay flat, got %q", st)
	}

	// 零访客且缺失时状态为 empty
	if st := statusOf(ReportRow{HasGA: true, Visitors: 0, VisitorsNoCompare: true}); st != "empty" {
		t.Fatalf("zero visitors incomplete row should be empty, got %q", st)
	}

	// 2 个完整 GA 站 + 1 个仅接入 GSC 的站：GSC-only 状态不能显示暂无数据，也不能污染 GA 访客对比
	gscOnly := ReportRow{SiteID: 3, Name: "GSC", HasGA: false, HasSearch: true, Clicks: 140, PrevClicks: 140}
	if st := statusOf(gscOnly); st != "flat" {
		t.Fatalf("GSC-only row with 140 clicks must be flat (not empty), got %q", st)
	}
	var mixed ReportRow
	addReportRow(&mixed, ReportRow{SiteID: 1, Name: "GA1", HasGA: true, Visitors: 140, PrevVis: 140})
	addReportRow(&mixed, ReportRow{SiteID: 2, Name: "GA2", HasGA: true, Visitors: 140, PrevVis: 140})
	addReportRow(&mixed, gscOnly)
	if !mixed.HasGA || mixed.Visitors != 280 || mixed.PrevVis != 280 || mixed.VisitorsNoCompare || mixed.VisitorsGap != "" {
		t.Fatalf("GSC-only site must not break complete GA total comparison: %+v", mixed)
	}

	var onlyGSC ReportRow
	addReportRow(&onlyGSC, gscOnly)
	finalizeReportTotal(&onlyGSC, []ReportRow{gscOnly})
	if onlyGSC.HasGA || onlyGSC.Status != "flat" {
		t.Fatalf("GSC-only total must have HasGA=false and status=flat, got %+v", onlyGSC)
	}

	// P2：A 站完整（70->140），B 站已连 GSC 但本期尚未同步（上周 700 / 本期 0）；Total 不能误标为 +100%
	fullA := ReportRow{SiteID: 1, Name: "A", HasGA: true, HasGSC: true, HasSearch: true, Visitors: 100, PrevVis: 100, Clicks: 140, PrevClicks: 70}
	unsyncedB := ReportRow{SiteID: 2, Name: "B", HasGA: true, HasGSC: true, HasSearch: false, Visitors: 100, PrevVis: 100, ClicksNoCompare: true, ClicksGap: "本期数据不完整", ClicksNote: "本期尚未同步 GSC"}
	var totUnsynced ReportRow
	for _, row := range []ReportRow{fullA, unsyncedB} {
		addReportRow(&totUnsynced, row)
	}
	finalizeReportTotal(&totUnsynced, []ReportRow{fullA, unsyncedB})
	if !totUnsynced.ClicksNoCompare || totUnsynced.Clicks != 140 || totUnsynced.ClicksGap != "本期数据不完整" || totUnsynced.ClicksNote != "部分站点 GSC 尚未同步完整" {
		t.Fatalf("multi-site report with one unsynced GSC site must mark incomplete: %+v", totUnsynced)
	}

	// P2：B 站仅同步 1 天（ClicksNote=仅统计至 12月7日），不论站点顺序如何，合计标注应反映进度不一致而非误用 B 站日期
	lag1dB := ReportRow{SiteID: 2, Name: "B", HasGA: true, HasGSC: true, HasSearch: true, Visitors: 100, PrevVis: 100, Clicks: 100, PrevClicks: 100, ClicksNoCompare: true, ClicksGap: "本期数据不完整", ClicksNote: "仅统计至 12月7日（GSC 延迟）"}
	for _, rows := range [][]ReportRow{{fullA, lag1dB}, {lag1dB, fullA}} {
		var totLag ReportRow
		for _, r := range rows {
			addReportRow(&totLag, r)
		}
		finalizeReportTotal(&totLag, rows)
		if !totLag.ClicksNoCompare || totLag.ClicksNote != "部分站点 GSC 尚未同步完整" {
			t.Fatalf("mixed GSC delay total note expected 部分站点 GSC 尚未同步完整, got %+v", totLag)
		}
	}

	// 所有接入 GSC 的站点仅统一滞后到同一天时，保留具体截止日期标注
	lagBothA := fullA
	lagBothA.ClicksNoCompare, lagBothA.ClicksGap, lagBothA.ClicksNote = true, "本期数据不完整", "仅统计至 12月11日（GSC 延迟）"
	lagBothB := lag1dB
	lagBothB.ClicksNote = "仅统计至 12月11日（GSC 延迟）"
	var totSame ReportRow
	addReportRow(&totSame, lagBothA)
	addReportRow(&totSame, lagBothB)
	finalizeReportTotal(&totSame, []ReportRow{lagBothA, lagBothB})
	if totSame.ClicksNote != "仅统计至 12月11日（GSC 延迟）" {
		t.Fatalf("uniform GSC lag across sites should keep shared cutoff note, got %q", totSame.ClicksNote)
	}

	// P2：多个网站绑定同一个 GSC 资源（如不同子路径共享 sc-domain）时，合计点击不能翻倍（140 不能变成 280）
	dup1 := ReportRow{SiteID: 10, Name: "Blog", GSCSite: "SC-Domain:Dup.example ", HasSearch: true, HasGSC: true, Clicks: 140, PrevClicks: 70}
	dup2 := ReportRow{SiteID: 11, Name: "Docs", GSCSite: "sc-domain:dup.example", HasSearch: true, HasGSC: true, Clicks: 140, PrevClicks: 70}
	other := ReportRow{SiteID: 12, Name: "Other", GSCSite: "sc-domain:other.example", HasSearch: true, HasGSC: true, Clicks: 50, PrevClicks: 25}
	var totDup ReportRow
	dupRows := []ReportRow{dup1, dup2, other}
	for _, r := range dupRows {
		addReportRow(&totDup, r)
	}
	finalizeReportTotal(&totDup, dupRows)
	if totDup.Clicks != 190 || totDup.PrevClicks != 95 {
		t.Fatalf("duplicate GSCSite clicks should only be counted once: got clicks=%d prev=%d, want 190/95", totDup.Clicks, totDup.PrevClicks)
	}
}

func TestReportNamesAndCitations(t *testing.T) {
	rows := make([]ReportRow, 6)
	rows[5].Name = "Moovie"
	c := ReportContent{Title: "S6 拉动增长", Lede: "S6（（未知对象））", Stories: []Story{{Title: "[S6] 的变化", Body: "《走马上任》(S01E01) - 在线播放免费高清线路 - Moovie 影牛（E13、E14），/search 增长"}}, Next: []NextItem{{Text: "检查 S6", Why: "核对 E2"}}}
	c.FormatLegacy(rows)
	if c.Title != "Moovie 拉动增长" || c.Lede != "Moovie" || c.Stories[0].Body != "《走马上任》，站内搜索页 增长" || c.Next[0].Text != "检查 Moovie" {
		t.Fatalf("旧报告还原失败 %+v", c)
	}
	fresh := ReportContent{Title: "S6 拉动增长", Stories: []Story{{Body: "[P1]和P2（E13、E14）", Basis: "E13"}}, Next: []NextItem{{Text: "检查 S6"}}}
	refs := insightRefs{"[[S6]]": true, "[[P1]]": true, "[[P2]]": true}
	if err := fresh.normalize(refs); err != "" || fresh.Title != "[[S6]] 拉动增长" || fresh.Stories[0].Body != "[[P1]]和[[P2]]" || fresh.Stories[0].Basis != "E13" || fresh.Next[0].Text != "检查 [[S6]]" {
		t.Fatalf("生成报告还原失败 %+v", fresh)
	}
	fresh.Next[0].Why = "检查 S7"
	if fresh.normalize(refs) == "" {
		t.Fatal("应拒绝没有证据的编号")
	}
}
