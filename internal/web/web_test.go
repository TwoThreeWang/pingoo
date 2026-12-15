package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pingoo/internal/agent"
	"pingoo/internal/config"
	"pingoo/internal/google"
	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

func TestTemplatesParse(t *testing.T) {
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"overview", "site", "reports", "report", "chat", "settings", "login"} {
		if s.pages[p] == nil {
			t.Fatalf("缺少页面模板 %s", p)
		}
	}
}

func TestNum(t *testing.T) {
	cases := map[any]string{0: "0", 999: "999", 12400: "12,400", 1234567.4: "1,234,567", -2583: "−2,583"}
	for in, want := range cases {
		if got := num(in); got != want {
			t.Errorf("num(%v) = %q，期望 %q", in, got, want)
		}
	}
}

func TestDelta(t *testing.T) {
	if got := string(delta(110, 100, 1)); !strings.Contains(got, "good") || !strings.Contains(got, "+10.0%") {
		t.Errorf("增长应为 good: %s", got)
	}
	if got := string(delta(90, 100, -1)); !strings.Contains(got, "good") {
		t.Errorf("越小越好时下降应为 good: %s", got)
	}
	if got := string(delta(5, 3, 1)); !strings.Contains(got, "样本少") {
		t.Errorf("小样本应提示: %s", got)
	}
}

func TestTileDeltaPos(t *testing.T) {
	got := string(tileDelta(metrics.Tile{Kind: "pos", Better: -1, Cur: 14.2, Prev: 15.0, HasVal: true}))
	if !strings.Contains(got, "前进 0.8 位") || !strings.Contains(got, "good") {
		t.Errorf("排名提升显示不对: %s", got)
	}
}

func TestBoldEscapes(t *testing.T) {
	got := string(bold(`访客 **12** <script>x</script>`))
	if strings.Contains(got, "<script>") || !strings.Contains(got, "<b>12</b>") {
		t.Errorf("bold 处理不对: %s", got)
	}
}

func TestAsciiJSON(t *testing.T) {
	in := `{"toast":"已保存 🐧"}`
	got := asciiJSON(in)
	for _, r := range got {
		if r > 127 {
			t.Fatalf("还有非 ASCII 字符: %s", got)
		}
	}
	var v map[string]string
	if err := json.Unmarshal([]byte(got), &v); err != nil || v["toast"] != "已保存 🐧" {
		t.Fatalf("转换后无法还原: %s %v", got, err)
	}
}

func TestSafeNext(t *testing.T) {
	// 不合格的都退回登录后的默认页（概览），首页 / 也一样：登录后不该回到介绍页
	h := homeApp
	for in, want := range map[string]string{"": h, "/": h, "/sites/1": "/sites/1", "//evil.com": h, "https://evil.com": h, "/\\evil": h,
		"/sites/1?range=d7&tab=top#search": "/sites/1?range=d7&tab=top#search", "/help#feedback": "/help#feedback",
		// 浏览器会先去掉 Tab 和换行："/\t/evil.com" 实际会跳到 //evil.com
		"/\t/evil.com": h, "/\n/evil.com": h, "/\t\\evil.com": h, "/a\\b": h, "sites/1": h} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q", in, got)
		}
	}
}

func TestMoney(t *testing.T) {
	for in, want := range map[float64]string{0: "0.00", 3.456: "3.46", 1234.5: "1,234.50", 1234567.891: "1,234,567.89", -1234.5: "-1,234.50"} {
		if got := money(in); got != want {
			t.Errorf("money(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitOverviewSignals(t *testing.T) {
	in := []store.Signal{
		{ID: 1, Kind: "page_surge", Severity: "good"},
		{ID: 2, Kind: "traffic_drop", Severity: "warn"},
		{ID: 3, Kind: "near_top", Severity: "chance"},
		{ID: 4, Kind: "low_ctr", Severity: "chance"},
		{ID: 5, Kind: "ad_rpm_drop", Severity: "warn"},
		{ID: 6, Kind: "page_decline", Severity: "warn"},
		{ID: 7, Kind: "ad_low_page", Severity: "chance"},
	}
	opps, alerts := splitOverviewSignals(in)
	if len(opps) != 5 || len(alerts) != 2 {
		t.Fatalf("split counts wrong: opps=%d alerts=%d", len(opps), len(alerts))
	}
	wantOpps := []string{"near_top", "low_ctr", "ad_low_page", "page_decline", "page_surge"}
	for i, w := range wantOpps {
		if opps[i].Kind != w {
			t.Errorf("opps[%d] = %s, want %s", i, opps[i].Kind, w)
		}
	}
	fm := funcMap()
	diag := fm["diagnosable"].(func(string) bool)
	if !diag("chance") || !diag("critical") || !diag("warn") {
		t.Error("chance/critical/warn should all be diagnosable")
	}
}

func TestSignupOpenDefaults(t *testing.T) {
	ctx := context.Background()
	saas := &Server{Cfg: &config.Config{SelfHosted: false}}
	if !saas.signupOpen(ctx) {
		t.Error("SaaS mode should allow signup by default")
	}
	sh := &Server{Cfg: &config.Config{SelfHosted: true, ListenAddr: ":5004"}}
	if sh.signupOpen(ctx) {
		t.Error("SelfHosted mode should close public signup by default")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	sv := sh.seoFor(rec, req, "landing", "Pingoo", "public")
	if sv.GTM != "" || strings.Contains(rec.Header().Get("Content-Security-Policy"), "googletagmanager") {
		t.Errorf("SelfHosted should never load official GTM or publicCSP: gtm=%q csp=%q", sv.GTM, rec.Header().Get("Content-Security-Policy"))
	}
	b, _ := json.Marshal(sv.LD)
	if strings.Contains(string(b), "#pricing") || strings.Contains(string(b), `"offers"`) {
		t.Errorf("SelfHosted landing JSON-LD should not include SaaS pricing offers: %s", b)
	}
}

func TestLandingProCanYoYAndHelpSelfHosted(t *testing.T) {
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	renderPage := func(page string, selfHosted bool, d map[string]any) string {
		d["SelfHosted"] = selfHosted
		var buf bytes.Buffer
		err := s.pages[page].ExecuteTemplate(&buf, "public", view{
			Asset:      s.assetVer,
			Page:       page,
			Title:      "Pingoo",
			SelfHosted: selfHosted,
			SignupOpen: !selfHosted,
			D:          d,
		})
		if err != nil {
			t.Fatalf("execute %s: %v", page, err)
		}
		return buf.String()
	}

	plans := store.DefaultPlans()
	out := renderPage("landing", false, map[string]any{"Plans": plans, "SignupOpen": true})
	if !strings.Contains(out, "（可同比）") {
		t.Error("default Pro TotalDays=395 should render （可同比） on landing")
	}

	pro := plans.Plans[store.PlanPro]
	pro.TotalDays = 240
	plans.Plans[store.PlanPro] = pro
	outShort := renderPage("landing", false, map[string]any{"Plans": plans, "SignupOpen": true})
	if strings.Contains(outShort, "（可同比）") {
		t.Error("Pro TotalDays=240 should not advertise （可同比） on landing")
	}

	helpOut := renderPage("help", true, map[string]any{
		"Plans":    store.DefaultPlans(),
		"Grace":    store.GraceDays,
		"MaxDays":  365,
		"SyncHour": 3,
		"Topics":   feedbackTopics,
	})
	if strings.Contains(helpOut, "#plans") {
		t.Error("SelfHosted help page should not contain dead #plans link")
	}
}

func TestTileDeltaNoCompareAndIncompleteTemplates(t *testing.T) {
	td := string(tileDelta(metrics.Tile{Kind: "count", Better: 1, Cur: 336, Prev: 48, HasVal: true, NoCompare: true}))
	if !strings.Contains(td, "对比期数据不完整") || strings.Contains(td, "+600") {
		t.Fatalf("NoCompare tileDelta should suppress fake percentage: %s", td)
	}
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	execPart := func(name string, data any) string {
		var buf bytes.Buffer
		if err := s.base.ExecuteTemplate(&buf, name, data); err != nil {
			t.Fatalf("execute %s: %v", name, err)
		}
		return buf.String()
	}

	out := execPart("site-content", tabView{SiteID: 1, Range: period.Range{Key: "d28"}, Tab: "rising", Tabs: metrics.ContentTabs, Incomplete: true})
	if !strings.Contains(out, "对比期数据不完整") {
		t.Errorf("site-content should warn when incomplete: %s", out)
	}

	srcRows := []metrics.SourceRow{{Name: "chatgpt.com", Sessions: 224, Prev: 32}}
	out = execPart("site-sources", tabView{SiteID: 1, Range: period.Range{Key: "d28"}, Tab: "channels", Tabs: metrics.SourceTabs, Rows: srcRows, Max: 224, Incomplete: true})
	if !strings.Contains(out, "对比期数据不完整") || strings.Contains(out, "+600") {
		t.Errorf("site-sources should hide +600%% when incomplete: %s", out)
	}

	out = execPart("search-tab", searchView{tabView: tabView{SiteID: 1, Range: period.Range{Key: "d28"}, Tab: "rising", Tabs: metrics.SearchTabs, Incomplete: true}})
	if !strings.Contains(out, "对比期数据不完整") {
		t.Errorf("search-tab rising should warn when incomplete: %s", out)
	}

	var pbuf bytes.Buffer
	err := s.pages["page"].ExecuteTemplate(&pbuf, "layout", view{
		Asset: s.assetVer,
		Page:  "page",
		Title: "Page",
		D: pageAnalysisView{
			Site:   store.Site{ID: 1, Name: "S"},
			Ranges: period.Keys[2:],
			Range:  period.Range{Key: "d28"},
			P:      metrics.PageAnalysis{Path: "/p", Views: 336, PrevViews: 48},
			Tiles:  []metrics.Tile{{Label: "浏览", Kind: "count", Better: 1, Cur: 336, Prev: 48, HasVal: true, NoCompare: true}},
			Chart:  chartJSON(metrics.Series{Cur: pts(12, 12), Labels: []string{"12-01", "12-02"}}, "", "浏览", "count"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pbuf.String(), "对比期数据不完整") || strings.Contains(pbuf.String(), "上期 48") {
		t.Errorf("page analysis should suppress prev/delta on NoCompare tile: %s", pbuf.String())
	}
	if !strings.Contains(pbuf.String(), `&#34;prev&#34;:[]`) {
		t.Errorf("page analysis should omit incomplete prev series from chart JSON: %s", pbuf.String())
	}

	var obuf bytes.Buffer
	err = s.pages["overview"].ExecuteTemplate(&obuf, "layout", view{
		Asset: s.assetVer,
		Page:  "overview",
		Title: "Overview",
		D: overviewData{
			Ranges:   period.Keys,
			Range:    period.Range{Key: "d90", Label: "近 90 天"},
			MaxAlert: 4,
			O: metrics.Overview{
				HasGA:             true,
				GASites:           1,
				Visitors:          1080,
				VisitorsPrev:      24,
				VisitorsNoCompare: true,
				Clicks:            336,
				ClicksPrev:        48,
				HasSearch:         true,
				ClicksNoCompare:   true,
				Cards: []metrics.SiteCard{
					{
						Site:              store.Site{ID: 1, Name: "S"},
						HasGA:             true,
						Visitors:          1080,
						VisitorsPrev:      24,
						VisitorsNoCompare: true,
						Clicks:            336,
						ClicksPrev:        48,
						HasSearch:         true,
						ClicksNoCompare:   true,
						Series:            metrics.Series{Cur: pts(12, 12), Labels: []string{"12-01", "12-02"}},
					},
					{
						Site:      store.Site{ID: 2, Name: "GSCOnly"},
						HasGA:     false,
						HasSearch: true,
						Clicks:    140,
						Status:    "flat",
					},
				},
				Series: metrics.Series{Cur: pts(12, 12), Labels: []string{"12-01", "12-02"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ovHTML := obuf.String()
	if strings.Contains(ovHTML, "+4400") || strings.Contains(ovHTML, "+600") || !strings.Contains(ovHTML, "对比期数据不完整") || !strings.Contains(ovHTML, `&#34;prev&#34;:[]`) {
		t.Errorf("overview should show incomplete baseline notice and hide fake deltas/prev series: %s", ovHTML)
	}
	if !strings.Contains(ovHTML, "访客 · 1 个网站合计") || strings.Contains(ovHTML, "2 个网站合计") {
		t.Errorf("overview hero site count should only count GA sites (1, not 2): %s", ovHTML)
	}
	if !strings.Contains(ovHTML, `浏览量 <b>—</b>`) || strings.Contains(ovHTML, "暂无数据") {
		t.Errorf("GSC-only card should render — for PV and avoid 暂无数据 status: %s", ovHTML)
	}

	var obufGSCOnly bytes.Buffer
	err = s.pages["overview"].ExecuteTemplate(&obufGSCOnly, "layout", view{
		Asset: s.assetVer,
		Page:  "overview",
		Title: "Overview",
		D: overviewData{
			Ranges:   period.Keys,
			Range:    period.Range{Key: "d7", Label: "近 7 天"},
			MaxAlert: 4,
			O: metrics.Overview{
				HasGA:     false,
				GASites:   0,
				HasSearch: true,
				Clicks:    140,
				Cards: []metrics.SiteCard{{
					Site: store.Site{ID: 2, Name: "GSCOnly"}, HasGA: false, HasSearch: true, Clicks: 140, Status: "flat",
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	onlyGSCHTML := obufGSCOnly.String()
	if strings.Contains(onlyGSCHTML, "个网站合计") || !strings.Contains(onlyGSCHTML, "未连接 Google Analytics") || strings.Contains(onlyGSCHTML, `<div class="chart" tabindex="0" aria-label="合计访客趋势`) {
		t.Errorf("pure GSC-only overview hero should show — and hide empty visitor chart: %s", onlyGSCHTML)
	}

	var sbuf bytes.Buffer
	err = s.pages["site"].ExecuteTemplate(&sbuf, "layout", view{
		Asset: s.assetVer,
		Page:  "site",
		Title: "Site",
		D: siteData{
			Site:   store.Site{ID: 1, Name: "S"},
			Ranges: period.Keys,
			Range:  period.Range{Key: "d28", Compare: period.CompareYoY},
			Tiles: []metrics.Tile{
				{Key: "v", Label: "访客", Kind: "count", Better: 1, Cur: 1080, Prev: 24, HasVal: true, NoCompare: true},
				{Key: "sc", Label: "搜索点击", Kind: "count", Better: 1, Cur: 336, Prev: 48, HasVal: true, NoCompare: true},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	siteHTML := sbuf.String()
	if strings.Contains(siteHTML, "+4400") || strings.Contains(siteHTML, "+600") || !strings.Contains(siteHTML, "去年同期 不完整") || !strings.Contains(siteHTML, "对比期数据不完整") {
		t.Errorf("site tiles should hide fake deltas and show 去年同期 不完整: %s", siteHTML)
	}
}

func pts(vals ...float64) []*float64 {
	out := make([]*float64, len(vals))
	for i := range vals {
		v := vals[i]
		out[i] = &v
	}
	return out
}

func TestSiteStatusAndMissingCurTemplate(t *testing.T) {
	tiles := []metrics.Tile{{Key: "v", Cur: 1800, Prev: 40, HasVal: true, NoCompare: true, GapNote: "对比期数据不完整"}}
	if got := siteStatus(tiles, ""); got != "flat" {
		t.Fatalf("incomplete comparison should keep site status flat, got %q", got)
	}
	if got := siteStatus(tiles, "critical"); got != "anomaly" {
		t.Fatalf("critical signal should mark site anomaly even when incomplete, got %q", got)
	}
	if got := siteStatus([]metrics.Tile{{Key: "v", Cur: 200, Prev: 100, HasVal: true}}, ""); got != "up" {
		t.Fatalf("complete growth should mark site up, got %q", got)
	}
	if got := siteStatus([]metrics.Tile{{Key: "v", HasVal: false}, {Key: "sc", Cur: 200, Prev: 100, HasVal: true}}, ""); got != "up" {
		t.Fatalf("GSC-only site search growth should mark site up, got %q", got)
	}

	td := string(tileDelta(metrics.Tile{Kind: "count", Better: 1, Cur: 72, Prev: 84, HasVal: true, NoCompare: true, GapNote: "本期数据不完整"}))
	if !strings.Contains(td, "本期数据不完整") || strings.Contains(td, "对比期") {
		t.Fatalf("missing current period should report 本期数据不完整, got: %s", td)
	}

	f12 := 12.0
	ch := chartJSON(metrics.Series{Cur: []*float64{&f12, nil, &f12}, Labels: []string{"12-01", "12-02", "12-03"}}, "", "浏览", "count")
	raw := toJSON(ch)
	if !strings.Contains(raw, `"cur":[12,null,12]`) {
		t.Fatalf("missing date in series should serialize to JSON null, got: %s", raw)
	}
}

func TestReportTemplatesHideFalseGrowthWhenIncomplete(t *testing.T) {
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	snap := agent.ReportSnapshot{
		PrevStart: "2026-12-01",
		PrevEnd:   "2026-12-07",
		Rows: []agent.ReportRow{
			{SiteID: 1, Name: "甲", HasGA: true, Visitors: 140, PrevVis: 40, VisitorsNoCompare: true, VisitorsGap: "对比期数据不完整", Clicks: 100, PrevClicks: 60, ClicksNoCompare: true, ClicksGap: "本期数据不完整", ClicksNote: "仅统计至 12月11日（GSC 延迟）", HasSearch: true, Status: "flat"},
			{SiteID: 2, Name: "乙", HasGA: true, Visitors: 140, PrevVis: 140, Clicks: 140, PrevClicks: 140, HasSearch: true, Status: "flat"},
			{SiteID: 3, Name: "仅搜索", HasGA: false, Clicks: 140, PrevClicks: 140, HasSearch: true, Status: "flat"},
		},
		Total: agent.ReportRow{
			Name: "全部网站", HasGA: true, Visitors: 280, PrevVis: 180, VisitorsNoCompare: true, VisitorsGap: "对比期数据不完整",
			Clicks: 380, PrevClicks: 340, ClicksNoCompare: true, ClicksGap: "本期与对比期数据不完整", ClicksNote: "仅统计至 12月11日（GSC 延迟）", HasSearch: true, Status: "flat",
		},
	}

	var rbuf bytes.Buffer
	err := s.pages["report"].ExecuteTemplate(&rbuf, "layout", view{
		Asset: s.assetVer,
		Page:  "report",
		Title: "周报",
		D: reportView{
			reportItem: reportItem{R: store.Report{ID: 1, Kind: "weekly", Status: "done"}, C: agent.ReportContent{Title: "周报"}, Snap: snap, Label: "第 50 周"},
			Total:      snap.Total,
			Range:      period.Custom(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	repHTML := rbuf.String()
	if strings.Contains(repHTML, "+250") || strings.Contains(repHTML, "+66.7") || strings.Contains(repHTML, "+55.") || strings.Contains(repHTML, "增长") || strings.Contains(repHTML, "暂无数据") {
		t.Fatalf("report detail should hide fake growth deltas, 暂无数据, and status when incomplete: %s", repHTML)
	}
	if strings.Count(repHTML, "对比期数据不完整") < 2 || !strings.Contains(repHTML, "仅统计至 12月11日（GSC 延迟）") || !strings.Contains(repHTML, `<td style="color:var(--ink-3)">—</td>`) {
		t.Fatalf("report detail should render gap badges, GSC delay note, and — for GSC-only row, got: %s", repHTML)
	}

	var lbuf bytes.Buffer
	err = s.base.ExecuteTemplate(&lbuf, "report-list", reportsData{
		Items: []reportItem{
			{R: store.Report{ID: 1, Kind: "weekly", Status: "done"}, C: agent.ReportContent{Title: "周报"}, Snap: snap, Month: "2026 年 12 月", Label: "第 50 周"},
			{R: store.Report{ID: 2, Kind: "weekly", Status: "done"}, C: agent.ReportContent{Title: "纯搜索周报"}, Snap: agent.ReportSnapshot{Total: agent.ReportRow{HasGA: false, HasSearch: true, Clicks: 140, PrevClicks: 140}}, Month: "2026 年 12 月", Label: "第 50 周"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	listHTML := lbuf.String()
	if strings.Contains(listHTML, "+55.") || strings.Contains(listHTML, "+11.") || !strings.Contains(listHTML, "对比期数据不完整") || !strings.Contains(listHTML, "仅统计至 12月11日（GSC 延迟）") || strings.Contains(listHTML, "访客 <b>0</b>") {
		t.Fatalf("report list should render gap badges, delay note, and hide 访客 0 for GSC-only reports: %s", listHTML)
	}
}

func TestSiteFormPreservesBoundSourcesAbsentFromLists(t *testing.T) {
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := s.base.ExecuteTemplate(&buf, "site-form", siteFormView{
		Site:     store.Site{ID: 7, Name: "MySite", GAProperty: "properties/999", GSCSite: "sc-domain:missing.example"},
		Props:    []google.Property{{Property: "properties/1", DisplayName: "OtherGA"}},
		GSCSites: []google.GSCSite{{SiteURL: "sc-domain:other.example"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if !strings.Contains(html, `value="properties/999" selected`) || !strings.Contains(html, `value="sc-domain:missing.example" selected`) {
		t.Fatalf("site-form must keep currently bound GA/GSC selected even when omitted from live lists: %s", html)
	}
}

func TestSearchConsoleListFailure(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sites":
			http.Error(w, "GSC disabled <test>", http.StatusForbidden)
		case "/accountSummaries":
			w.Write([]byte(`{"accountSummaries":[{"propertySummaries":[{"property":"properties/123","displayName":"GA example"}]}]}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	defer api.Close()
	gc := google.NewWithHTTP(api.Client(), google.Endpoints{Admin: api.URL, GSC: api.URL})
	s := &Server{}
	if err := s.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"gsc", "both", "", "ga"} {
		t.Run("source="+source, func(t *testing.T) {
			l := fetchGoogleLists(context.Background(), gc, source)
			if l.GAErr != nil || (len(l.P) > 0) != (source != "gsc") || (l.GSCErr != nil) != (source != "ga") {
				t.Fatalf("unexpected lists: %+v", l)
			}
			if source == "ga" {
				return
			}
			check := func(name string, v any) string {
				t.Helper()
				r := httptest.NewRecorder()
				s.part(r, name, v)
				body := r.Body.String()
				if r.Code != 200 || !strings.Contains(body, "GSC disabled &lt;test&gt;") || !strings.Contains(body, "无法列出 Search Console") {
					t.Fatalf("%s missed escaped error: %s", name, body)
				}
				return body
			}
			body := check("site-form", siteFormView{New: true, Source: source, Props: l.P, GSCErr: l.GSCErr})
			if source == "gsc" {
				if strings.Contains(body, "ga_property") {
					t.Error("unexpected GA field")
				}
				return
			}
			body = check("import-form", map[string]any{"GSCErr": l.GSCErr, "Rows": []importRow{{P: l.P[0]}}, "New": 1, "Total": 1})
			if !strings.Contains(body, "GA example") || strings.Contains(body, "不连接 Search Console") || strings.Contains(body, `form="importForm" disabled`) {
				t.Error("GSC failure should leave GA available without suggesting search has no sites")
			}
		})
	}
}
