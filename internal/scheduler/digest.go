package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pingoo/internal/mail"
	"pingoo/internal/period"
	"pingoo/internal/store"
)

type digestSite struct {
	site store.Site
	day  time.Time
	store.DigestStats
}

func count(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func value(n *int) string {
	if n == nil {
		return "—"
	}
	return count(*n)
}

func signed(n int) string {
	if n < 0 {
		return "−" + count(-n)
	}
	if n > 0 {
		return "+" + count(n)
	}
	return "0"
}

func changePercent(cur, prev int) string {
	if prev == 0 {
		return ""
	}
	return fmt.Sprintf("（%+.1f%%）", 100*float64(cur-prev)/float64(prev))
}

func movement(delta int) string {
	if delta < 0 {
		return "减少 " + count(-delta)
	}
	return "增加 " + count(delta)
}

func (d digestSite) row(reportDay time.Time) mail.DigestRow {
	row := mail.DigestRow{Name: d.site.Name, Visitors: value(d.Visitors), Views: value(d.Views), Search: value(d.Clicks), Delta: "—"}
	if period.D(d.day) != period.D(reportDay) {
		row.Date = "（" + period.MD(d.day) + "）"
	}
	if d.Visitors != nil && d.PreviousVisitors != nil {
		row.Delta = signed(*d.Visitors - *d.PreviousVisitors)
	}
	if d.SearchDay != nil && period.D(*d.SearchDay) != period.D(d.day) {
		row.Search += "（" + period.MD(*d.SearchDay) + "）"
	}
	return row
}

// 每一类选绝对变化最大的一站；同时设量级和相对变化下限，避免小基数翻倍占满主题。
func changeSize(now, prev *int, floor int) int {
	if now == nil || prev == nil {
		return 0
	}
	diff := *now - *prev
	if diff < 0 {
		diff = -diff
	}
	if diff < floor || float64(diff) < 0.10*float64(*prev) {
		return 0
	}
	return diff
}

func siteLink(base string, id int64, day time.Time) string {
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/sites/%d?range=%s", base, id, period.CustomKey(day, day))
}

func (s *Scheduler) trafficItem(ctx context.Context, d digestSite, base string) (mail.DigestItem, error) {
	change := *d.Views - *d.PreviousViews
	item := mail.DigestItem{Title: fmt.Sprintf("%s 浏览量%s 次", d.site.Name, movement(change))}
	var b strings.Builder
	fmt.Fprintf(&b, "%s对比%s，浏览量从 %s 变为 %s%s，访客从 %s 变为 %s%s。", period.MD(d.day), period.MD(d.day.AddDate(0, 0, -7)), value(d.PreviousViews), value(d.Views), changePercent(*d.Views, *d.PreviousViews), value(d.PreviousVisitors), value(d.Visitors), changePercent(*d.Visitors, *d.PreviousVisitors))
	pages, err := s.Store.DigestPages(ctx, d.site, d.day, change > 0)
	if err != nil {
		return item, err
	}
	var total int
	for _, p := range pages {
		total += p.Views - p.Previous
	}
	// 净变化可能小于个别页面变化（其他页面在抵消），这时不把贡献写成占比。
	share := 100 * float64(total) / float64(change)
	if len(pages) > 0 && share >= 1 && share <= 100 {
		paths := make([]string, 0, len(pages))
		for _, p := range pages {
			paths = append(paths, p.Path)
		}
		label := strings.Join(paths, " 和 ")
		if len([]rune(label)) > 32 {
			label = fmt.Sprintf("%d 个页面", len(pages))
		}
		item.Title += fmt.Sprintf("，其中约 %.0f%% 来自 %s", share, label)
	}
	for _, p := range pages {
		fmt.Fprintf(&b, "\n%s　%s → %s 次（%s）", p.Path, count(p.Previous), count(p.Views), signed(p.Views-p.Previous))
		if base != "" {
			u := fmt.Sprintf("%s/sites/%d/page?range=%s&path=%s", base, d.site.ID, period.CustomKey(d.day, d.day), url.QueryEscape(p.Path))
			item.Links = append(item.Links, mail.DigestLink{Label: "查看 " + p.Path + " 的来源与访问情况", URL: u})
		}
	}
	if len(pages) == 0 && base != "" {
		item.Links = append(item.Links, mail.DigestLink{Label: "查看网站数据", URL: siteLink(base, d.site.ID, d.day)})
	}
	item.Detail = b.String()
	return item, nil
}

func searchItem(d digestSite, base string) mail.DigestItem {
	day := *d.SearchDay
	item := mail.DigestItem{Title: fmt.Sprintf("%s 的 Google 搜索点击%s 次", d.site.Name, movement(*d.Clicks-*d.PreviousClicks))}
	item.Detail = fmt.Sprintf("%s对比%s，点击从 %s 变为 %s，曝光从 %s 变为 %s。", period.MD(day), period.MD(day.AddDate(0, 0, -7)), value(d.PreviousClicks), value(d.Clicks), value(d.PreviousImpressions), value(d.Impressions))
	if *d.Impressions > 0 && *d.PreviousImpressions > 0 {
		prev := 100 * float64(*d.PreviousClicks) / float64(*d.PreviousImpressions)
		cur := 100 * float64(*d.Clicks) / float64(*d.Impressions)
		item.Detail += fmt.Sprintf("点击率 %.2f%% → %.2f%%。", prev, cur)
		if prev > 0 && math.Abs(cur-prev) <= prev*0.05 && (*d.Impressions > *d.PreviousImpressions) == (*d.Clicks > *d.PreviousClicks) {
			item.Detail += "点击率接近上周，可以先看哪些页面和搜索词的曝光变了。"
		}
	}
	if base != "" {
		item.Links = []mail.DigestLink{{Label: "查看页面和搜索词", URL: siteLink(base, d.site.ID, day) + "#search"}}
	}
	return item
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
	var traffic, search digestSite
	var maxTraffic, maxSearch, gaCount, searchCount int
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
		d.Sites = append(d.Sites, entry.row(reportDay))
		if stats.Visitors != nil {
			gaCount++
		}
		if stats.SearchDay != nil && period.D(*stats.SearchDay) == period.D(day) {
			searchCount++
		}
		hasData = hasData || stats.Visitors != nil || stats.SearchDay != nil
		if size := changeSize(stats.Views, stats.PreviousViews, 30); size > maxTraffic {
			maxTraffic, traffic = size, entry
		}
		if size := changeSize(stats.Clicks, stats.PreviousClicks, 10); size > maxSearch {
			maxSearch, search = size, entry
		}
	}
	if !hasData {
		return mail.Msg{}, false
	}
	intro := fmt.Sprintf("按各站当地日期统计昨天（%s，跨时区的网站另标日期）。", period.MD(reportDay))
	if demo {
		intro = fmt.Sprintf("演示数据统计至 %s，搜索数据另标实际日期。", period.MD(reportDay))
	}
	d.Intro = intro + fmt.Sprintf("%d 个网站中，%d 个有当天的访客与浏览量，%d 个有当天的 Google 搜索数据。", len(d.Sites), gaCount, searchCount)
	if maxTraffic > 0 {
		item, err := s.trafficItem(ctx, traffic, base)
		if err != nil {
			s.Log.Warn("读取早报页面明细失败", "site", traffic.site.ID, "err", err)
			return mail.Msg{}, false
		}
		d.Findings = append(d.Findings, item)
	}
	if maxSearch > 0 {
		d.Findings = append(d.Findings, searchItem(search, base))
	}
	// 各站的昨日可能与报告时区差一天，先读并集，再按网站日期筛选。
	alerts, err := s.Store.OpenSignalsAt(ctx, 0, 3, reportDay.AddDate(0, 0, 1))
	if err != nil {
		s.Log.Warn("读取早报提醒失败", "err", err)
		return mail.Msg{}, false
	}
	var critical string
	for _, a := range alerts {
		day, ok := eligible[a.SiteID]
		if !ok || period.D(a.EventDate) > period.D(day) || period.D(a.EventDate) < period.D(day.AddDate(0, 0, -1)) {
			continue
		}
		label := fmt.Sprintf("%s · %s · %s", period.MD(a.EventDate), a.SiteName, a.Title)
		d.Alerts = append(d.Alerts, mail.DigestLink{Label: label, URL: siteLink(base, a.SiteID, a.EventDate)})
		if a.Severity == "critical" && critical == "" {
			critical = a.SiteName + " · " + a.Title
		}
		if len(d.Alerts) == 3 {
			break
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
	subject := title + fmt.Sprintf(" · %d 个网站的数据概览", len(d.Sites))
	if critical != "" {
		subject = critical
	} else if len(d.Findings) > 0 {
		subject = d.Findings[0].Title
	} else if len(d.Alerts) > 0 {
		subject = d.Alerts[0].Label
	} else if gaCount < len(d.Sites) {
		subject = fmt.Sprintf("%d 个网站中有 %d 个缺少昨日访客数据", len(d.Sites), len(d.Sites)-gaCount)
	}
	msg := mail.Msg{Kind: "digest", To: u.Email, UserID: u.ID, Subject: "Pingoo · " + subject, Title: title, Digest: d}
	if base != "" {
		msg.Action, msg.ActionURL = "打开 Pingoo 看详情", base+"/overview"
	}
	return msg, true
}
