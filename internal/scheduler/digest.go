package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"pingoo/internal/mail"
	"pingoo/internal/metrics"
	"pingoo/internal/period"
	"pingoo/internal/signals"
	"pingoo/internal/store"
)

type digestSite struct {
	site store.Site
	day  time.Time
	store.DigestStats
}

func changeSize(now, prev *int, floor int) int {
	if now == nil || prev == nil {
		return 0
	}
	diff := int(math.Abs(float64(*now - *prev)))
	if diff < floor || float64(diff) < 0.1*float64(*prev) {
		return 0
	}
	return diff
}

func (d digestSite) link(base string, day time.Time, section, label string) mail.DigestLink {
	if base == "" {
		return mail.DigestLink{}
	}
	return mail.DigestLink{Label: "查看" + d.site.Name + "的" + label,
		URL: fmt.Sprintf("%s/sites/%d?range=%s&cmp=%s#%s", base, d.site.ID, period.CustomKey(day, day), period.CompareWeek, section)}
}

func changeWords(cur, prev int) string {
	verb := "多了"
	diff := cur - prev
	if diff < 0 {
		verb, diff = "少了", -diff
	}
	if prev == 0 {
		return fmt.Sprintf("从零增加到 %d", cur)
	}
	if prev < 10 && cur > prev {
		return fmt.Sprintf("从 %d 增加到 %d", prev, cur)
	}
	ratio := float64(diff) / float64(prev)
	if ratio >= 1 {
		return fmt.Sprintf("%s约 %.1f 倍", verb, ratio)
	}
	if ratio >= 0.63 && ratio <= 0.70 {
		return verb + "近三分之二"
	}
	if ratio >= 0.37 && ratio < 0.45 {
		return verb + "四成"
	}
	return fmt.Sprintf("%s约 %.0f%%", verb, ratio*100)
}

func (d digestSite) visitorLine(reportDay time.Time) string {
	if changeSize(d.Visitors, d.PreviousVisitors, 30) == 0 {
		return ""
	}
	date := "昨天"
	if period.D(d.day) != period.D(reportDay) {
		date = period.MD(d.day)
	}
	return date + "，" + d.site.Name + "的访客比上周同一天" + changeWords(*d.Visitors, *d.PreviousVisitors) + "。"
}

func (d digestSite) searchLine() string {
	day := *d.SearchDay
	date := ""
	if period.D(day) != period.D(d.day) {
		date = period.MD(day) + "的搜索数据较上周同日显示，"
	}
	line := date + "Google 搜索点击" + changeWords(*d.Clicks, *d.PreviousClicks) + "。"
	if d.Impressions == nil || d.PreviousImpressions == nil || *d.Impressions == 0 || *d.PreviousImpressions == 0 {
		return line + "先看哪些页面的搜索点击变化最大。"
	}
	prev := 100 * float64(*d.PreviousClicks) / float64(*d.PreviousImpressions)
	cur := 100 * float64(*d.Clicks) / float64(*d.Impressions)
	if *d.Impressions < *d.PreviousImpressions && math.Round(cur) > math.Round(prev) && *d.Clicks < *d.PreviousClicks {
		return fmt.Sprintf("%s网站在 Google 搜索结果里出现的次数%s，但点击率从 %.0f%% 升到了 %.0f%%。先看哪些页面损失了最多曝光，再查这些页面的排名有没有下降。", date, changeWords(*d.Impressions, *d.PreviousImpressions), prev, cur)
	}
	if *d.Impressions < *d.PreviousImpressions && *d.Clicks < *d.PreviousClicks {
		return line + "搜索曝光也在减少。先查哪些页面的曝光和排名下降了。"
	}
	if *d.Clicks < *d.PreviousClicks {
		return line + "先看哪些页面的点击率下降了，再核对排名和搜索结果里的标题。"
	}
	return line + "可以看看哪些页面和搜索词带来了更多点击。"
}

func (s *Scheduler) trafficItem(ctx context.Context, d digestSite, base string) (mail.DigestItem, error) {
	item := mail.DigestItem{Title: d.site.Name + "的增长来自哪里？", Link: d.link(base, d.day, "sources", "流量来源")}
	delta := *d.Visitors - *d.PreviousVisitors
	if delta >= 1000 {
		delta = (delta + 50) / 100 * 100
	}
	item.Detail = fmt.Sprintf("比上周同一天多了约 %s 位访客。", metrics.Thousands(float64(delta)))
	if d.Views != nil && d.PreviousViews != nil && *d.Views > *d.PreviousViews {
		if *d.PreviousViews > 0 && *d.PreviousVisitors > 0 && float64(*d.Views)/float64(*d.PreviousViews) > float64(*d.Visitors)/float64(*d.PreviousVisitors) {
			item.Detail = strings.TrimSuffix(item.Detail, "。") + "，浏览量涨得更快。"
		}
		pages, err := s.Store.DigestPages(ctx, d.site, d.day, true)
		if err != nil {
			return item, err
		}
		var total int
		var names []string
		for _, page := range pages {
			total += page.Views - page.Previous
			name := page.Path
			switch name {
			case "/":
				name = "首页"
			case "/search":
				name = "站内搜索页"
			}
			names = append(names, name)
		}
		share := float64(total) / float64(*d.Views-*d.PreviousViews)
		if share >= 0.3 && share <= 1 {
			label := strings.Join(names, "和")
			if len([]rune(label)) > 32 {
				label = fmt.Sprintf("这 %d 个主要页面", len(names))
			}
			if share >= 0.57 && share < 0.65 {
				item.Detail += "新增浏览里，六成来自" + label + "。"
			} else {
				item.Detail += fmt.Sprintf("新增浏览里，约 %.0f%% 来自%s。", share*100, label)
			}
		}
	}
	item.Detail += "想知道这批访客从哪里来，可以先看哪些渠道带来的访问增加了。"
	return item, nil
}

// 同站访客与搜索同时下滑时优先排查，增长单独挑出影响最大的站。
type digestHighlights struct {
	loss, gain, search              digestSite
	lossScore, gainSize, searchSize int
}

func (h *digestHighlights) consider(d digestSite) {
	visits := changeSize(d.Visitors, d.PreviousVisitors, 30)
	clicks := changeSize(d.Clicks, d.PreviousClicks, 10)
	if visits > 0 && *d.Visitors > *d.PreviousVisitors && visits > h.gainSize {
		h.gain, h.gainSize = d, visits
	}
	if clicks > 0 && *d.Clicks < *d.PreviousClicks && clicks > h.searchSize {
		h.search, h.searchSize = d, clicks
	}
	if visits > 0 && *d.Visitors < *d.PreviousVisitors {
		score := visits
		if clicks > 0 && *d.Clicks < *d.PreviousClicks && period.D(*d.SearchDay) == period.D(d.day) {
			score += clicks
		}
		if score > h.lossScore {
			h.loss, h.lossScore = d, score
		}
	}
}

func (h digestHighlights) focus() digestSite {
	if h.lossScore == 0 {
		return h.search
	}
	return h.loss
}

func (h digestHighlights) items(ctx context.Context, s *Scheduler, reportDay time.Time, base string, d *mail.Digest) error {
	loss := h.focus()
	if loss.site.ID != 0 {
		d.Intro = loss.visitorLine(reportDay)
		item := mail.DigestItem{Title: "今天先查" + loss.site.Name}
		if changeSize(loss.Clicks, loss.PreviousClicks, 10) > 0 && *loss.Clicks < *loss.PreviousClicks {
			item.Detail = loss.searchLine()
			item.Link = loss.link(base, *loss.SearchDay, "search", "搜索表现")
			if d.Intro != "" && *loss.Visitors < *loss.PreviousVisitors && period.D(*loss.SearchDay) == period.D(loss.day) {
				item.Detail += "搜索变化能解释多少访客流失，还要对照流量来源。"
			}
		} else {
			item.Detail = "先看哪些渠道带来的访问减少了，再核对相关入口页。"
			item.Link = loss.link(base, loss.day, "sources", "流量来源")
		}
		if d.Intro == "" {
			d.Intro = period.MD(*loss.SearchDay) + "，" + loss.site.Name + "的搜索点击比上周同日" + changeWords(*loss.Clicks, *loss.PreviousClicks) + "。"
		}
		d.Findings = append(d.Findings, item)
	}
	if (h.gainSize == 0 || h.gain.site.ID == loss.site.ID) && h.searchSize > 0 && h.search.site.ID != loss.site.ID {
		d.Findings = append(d.Findings, mail.DigestItem{Title: h.search.site.Name + "的搜索表现", Detail: h.search.searchLine(), Link: h.search.link(base, *h.search.SearchDay, "search", "搜索表现")})
	}
	if h.gainSize > 0 && h.gain.site.ID != loss.site.ID {
		item, err := s.trafficItem(ctx, h.gain, base)
		if err != nil {
			return err
		}
		growth := h.gain.visitorLine(reportDay)
		if loss.visitorLine(reportDay) != "" && period.D(h.gain.day) == period.D(loss.day) {
			growth = h.gain.site.Name + "的访客则" + changeWords(*h.gain.Visitors, *h.gain.PreviousVisitors) + "。"
		}
		d.Intro += growth
		d.Findings = append(d.Findings, item)
	}
	return nil
}

func (s *Scheduler) digest(ctx context.Context, u store.User, now time.Time) (mail.Msg, bool) {
	return s.buildDigest(ctx, u, now, false)
}

// DemoDigest 使用只读演示数据渲染真实邮件模板，不进入投递队列。
func (s *Scheduler) DemoDigest(ctx context.Context, u store.User, now time.Time) (mail.Msg, bool) {
	if !u.Demo || u.ID != store.UserID(ctx) {
		return mail.Msg{}, false
	}
	return s.buildDigest(ctx, u, now, true)
}

func (s *Scheduler) buildDigest(ctx context.Context, u store.User, now time.Time, demo bool) (mail.Msg, bool) {
	sites, err := s.Store.Sites(ctx)
	if err != nil {
		return mail.Msg{}, false
	}
	plan := s.Store.PlanOf(ctx, u.ID)
	base := s.siteURL(ctx)
	reportDay := now.AddDate(0, 0, -1)
	if demo {
		// 演示数据按上海日期批量生成，实例的夜间刷新可能尚未执行。
		reportDay, err = s.Store.LatestDemoDay(ctx)
		if err != nil || reportDay.IsZero() {
			return mail.Msg{}, false
		}
	}
	d := new(mail.Digest)
	var highlights digestHighlights
	var missing []string
	var hasData bool
	eligible := map[int64]time.Time{}
	for _, site := range sites {
		if site.Demo != demo || (!demo && plan.Paused(site)) {
			continue
		}
		day := reportDay
		if !demo {
			day = now.In(site.Location()).AddDate(0, 0, -1)
		}
		stats, err := s.Store.DigestStats(ctx, site.ID, day)
		if err != nil {
			s.Log.Warn("读取早报数据失败", "site", site.ID, "err", err)
			return mail.Msg{}, false
		}
		entry := digestSite{site, day, stats}
		eligible[site.ID] = day
		hasData = hasData || stats.Visitors != nil || stats.SearchDay != nil
		highlights.consider(entry)
		date := "昨天"
		if period.D(day) != period.D(reportDay) {
			date = period.MD(day)
		}
		if stats.Visitors == nil && (site.GAProperty != "" || site.GSCSite == "") {
			missing = append(missing, site.Name+"暂无"+date+"的访客记录")
		}
		if (stats.SearchDay == nil || period.D(*stats.SearchDay) != period.D(day)) && (site.GSCSite != "" || site.GAProperty == "") {
			missing = append(missing, site.Name+"暂无"+date+"的搜索记录")
		}
	}
	if !hasData {
		return mail.Msg{}, false
	}
	if len(missing) > 0 {
		d.DataNote = strings.Join(missing, "，") + "。Google 搜索数据后续可能补记。"
	}
	d.Period = fmt.Sprintf("昨天的数据按各站当地日期统计，对比 %s。", period.MD(reportDay.AddDate(0, 0, -7)))
	if demo {
		d.Period = "演示数据统计至 " + period.MD(reportDay) + "，对比上周同一天。"
	}
	if err := highlights.items(ctx, s, reportDay, base, d); err != nil {
		s.Log.Warn("读取早报页面明细失败", "err", err)
		return mail.Msg{}, false
	}
	// 各站的昨日可能与报告时区差一天，先读并集，再按网站日期筛选。
	alerts, err := s.Store.OpenSignalsAt(ctx, 0, 3, reportDay.AddDate(0, 0, 1))
	if err != nil {
		s.Log.Warn("读取早报提醒失败", "err", err)
		return mail.Msg{}, false
	}
	var critical string
	var surge []string
	growthIndex := len(d.Findings) - 1
	direct := true
	for _, a := range alerts {
		day, ok := eligible[a.SiteID]
		if !ok || period.D(a.EventDate) > period.D(day) || period.D(a.EventDate) < period.D(day.AddDate(0, 0, -1)) {
			continue
		}
		if a.Kind == "page_surge" && a.SiteID == highlights.gain.site.ID && a.SiteID != highlights.focus().site.ID {
			name, _, found := strings.Cut(a.Title, "近 7 天浏览")
			if !found {
				continue
			}
			if title, _, ok := strings.Cut(name, "》"); ok {
				name = title + "》"
			}
			if len(surge) < 2 && len([]rune(name)) <= 40 {
				surge = append(surge, name)
				direct = direct && strings.Contains(a.Title, "主要来自 直接访问")
			}
			continue
		}
		if a.Severity != "critical" && (len(d.Findings) >= 2 || a.Severity != "warn" || a.SiteID == highlights.focus().site.ID || a.SiteID == highlights.gain.site.ID) {
			continue
		}
		item := mail.DigestItem{Title: "今天先查" + a.SiteName, Detail: a.Title}
		if base != "" {
			item.Link = mail.DigestLink{Label: "查看" + a.SiteName + "的相关数据", URL: base + signals.DataURL(a)}
		}
		if a.Severity == "critical" {
			critical = a.SiteName + "有紧急提醒"
			d.Findings = append([]mail.DigestItem{item}, d.Findings...)
			growthIndex++
			break
		}
		d.Findings = append(d.Findings, item)
	}
	if len(surge) > 0 && len(d.Findings) > 0 {
		item := &d.Findings[growthIndex]
		item.Extra = "另外，" + strings.Join(surge, "和") + "近一周的浏览量明显增加。"
		if direct {
			item.Extra += "这些页面的访问大多被归为「直接访问」。"
		}
	}
	reps, _ := s.Store.Reports(ctx, -1, "", 10)
	for _, r := range reps {
		if r.Status != "done" || r.FinishedAt == nil || r.FinishedAt.After(now) || now.Sub(*r.FinishedAt) > 24*time.Hour {
			continue
		}
		var c struct{ Title string }
		_ = json.Unmarshal(r.Content, &c)
		name := map[string]string{"weekly": "周报", "monthly": "月报"}[r.Kind]
		if name == "" {
			name = "报告"
		}
		l := mail.DigestLink{Label: "新" + name + " · " + c.Title}
		if base != "" {
			l.URL = fmt.Sprintf("%s/reports/%d", base, r.ID)
		}
		d.Reports = append(d.Reports, l)
	}
	title := fmt.Sprintf("每日早报 · %s", period.MD(now))
	if demo {
		title = fmt.Sprintf("每日早报 · %s 演示数据", period.MD(reportDay))
	}
	subject := "每日早报 · " + period.MD(reportDay)
	if critical != "" {
		subject = critical
		d.Intro = critical + "。" + d.Intro
	} else if len(d.Findings) > 0 {
		subject = d.Findings[0].Title
		focus := highlights.focus()
		if changeSize(focus.Clicks, focus.PreviousClicks, 10) > 0 && *focus.Clicks < *focus.PreviousClicks &&
			changeSize(focus.Impressions, focus.PreviousImpressions, 10) > 0 && *focus.Impressions < *focus.PreviousImpressions {
			subject = focus.site.Name + "搜索曝光明显减少，今天先查这个站"
		}
	}
	if d.Intro == "" {
		d.Intro = "昨天没有发现明显的流量变化。"
		if len(d.Findings) > 0 {
			d.Intro = d.Findings[0].Title + "。"
		} else if len(missing) > 0 {
			d.Intro = "部分网站的数据还没到，暂时无法判断所有网站的变化。"
		}
	}
	d.Preview = d.Intro
	if len(d.Findings) > 0 {
		d.Preview += d.Findings[0].Detail
		if runes := []rune(d.Preview); len(runes) > 85 {
			d.Preview = string(runes[:85]) + "…"
		}
	}
	if base != "" {
		d.Overview = mail.DigestLink{Label: fmt.Sprintf("查看全部 %d 个网站的数据", len(eligible)), URL: base + "/overview"}
	}
	return mail.Msg{Kind: "digest", To: u.Email, UserID: u.ID, Subject: "Pingoo｜" + subject, Title: title, Digest: d}, true
}
