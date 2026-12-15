package web

import (
	"fmt"
	"net/http"
	"time"

	"pingoo/internal/demo"
	"pingoo/internal/period"
)

func (s *Server) guide(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "guide", "图文教程 · 连接 Google", "help", nil)
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	if currentUser(r).Demo {
		http.Redirect(w, r, "/tour", http.StatusSeeOther)
		return
	}
	s.page(w, r, "setup", "连接第一个网站", "settings", map[string]any{
		"Google": s.googleView(r.Context()), "HasSites": s.Store.SiteCount(r.Context()) > 0,
	})
}

func (s *Server) tour(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "tour", "练习导入网站", "", demo.SampleSites())
}

// 演示入口只接受预定义的场景。创建演示会话后再读取该账号的站点和报告。
func demoTarget(scene string) string {
	switch scene {
	case "search", "ads", "traffic", "weekly":
		return "/demo/brief#" + scene
	case "mail":
		return "/demo/mail"
	case "chat":
		return "/chat"
	}
	return homeApp
}

type demoAnswer struct {
	ID, Question, Answer, Evidence, Link, Label string
	Diagnose                                    int64
}

func (s *Server) demoBrief(w http.ResponseWriter, r *http.Request) {
	if !currentUser(r).Demo {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	sites, err := s.Store.Sites(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var best, traffic, search, ads demoAnswer
	top, drop, impressions := -1, 0, 0
	for _, site := range sites {
		if !site.Demo {
			continue
		}
		rg := s.M.SyncedRange(ctx, site, "d7")
		link := fmt.Sprintf("/sites/%d?range=d7", site.ID)
		cur, prev := s.M.Totals(ctx, site, rg)
		if s.M.TotalsGap(ctx, site.ID, rg, cur, prev) == "" {
			if cur.PV > top {
				top = cur.PV
				best = demoAnswer{ID: "leader", Question: "最近 7 天，哪个网站浏览量最高？", Answer: fmt.Sprintf("%s 的浏览量最高，共 %d 次。", site.Name, cur.PV), Evidence: fmt.Sprintf("按各站最近 7 个已同步日的浏览量排序。该站本期为 %s 至 %s，上期有 %d 次浏览。", period.MD(rg.Start), period.MD(rg.End), prev.PV), Link: link + "#metrics", Label: "查看网站趋势"}
			}
			if s.M.Comparable(ctx, site.ID, "ga_daily_pages", rg) {
				rows, _ := s.M.PageChanges(ctx, site, rg)
				for _, p := range rows {
					delta := p.PrevViews - p.Views
					if !p.HasPrevious || !p.HasCurrent || delta <= drop {
						continue
					}
					drop = delta
					traffic = demoAnswer{ID: "traffic", Question: "哪个页面的浏览量下降最多？", Answer: fmt.Sprintf("%s 的 %s 比前 7 天少了 %d 次浏览。", site.Name, p.Path, delta), Evidence: fmt.Sprintf("本期 %d 次，上期 %d 次。先核对这个页面的搜索点击和入口来源，判断变化集中在哪个渠道。", p.Views, p.PrevViews), Link: link + "#content", Label: "查看内容表现"}
					if _, err := s.Store.LatestDiagnosis(ctx, site.ID); err == nil {
						traffic.Diagnose = site.ID
					}
				}
			}
		}
		if rows, _ := s.M.Search(ctx, site, rg, "near"); len(rows) > 0 {
			cr, latest, _ := s.M.SearchRange(ctx, site, rg)
			for _, q := range rows {
				if q.Impr <= impressions {
					continue
				}
				impressions = q.Impr
				search = demoAnswer{ID: "search", Question: "哪些搜索词有增长潜力？", Answer: fmt.Sprintf("%s 的「%s」平均排在第 %.1f 位。", site.Name, q.Query, q.Pos), Evidence: fmt.Sprintf("该词在 %s 至 %s 有 %d 次曝光、%d 次点击。打开 %s，检查标题和正文是否回答了这个问题。", period.MD(cr.Start), period.MD(cr.ClampEnd(latest).End), q.Impr, q.Clicks, q.Path), Link: link + "#search", Label: "查看搜索表现"}
			}
		}
		if s.M.HasAds(ctx, site.ID) && ads.ID == "" {
			a, b := s.M.AdTotals(ctx, site.ID, rg.Start, rg.End), s.M.AdTotals(ctx, site.ID, rg.PrevStart, rg.PrevEnd)
			if a.Views > 0 && b.Views > 0 && a.RPM() < b.RPM() {
				ads = demoAnswer{ID: "ads", Question: "为什么广告收益会跟浏览量走势不同？", Answer: fmt.Sprintf("%s 的每千次浏览收入从 %.2f 降到了 %.2f。", site.Name, b.RPM(), a.RPM()), Evidence: fmt.Sprintf("浏览量从 %d 变为 %d，广告收入从 %.2f 变为 %.2f。打开广告收益，检查高流量页面的展示量和单价。", b.Views, a.Views, b.Revenue, a.Revenue), Link: link + "#ads", Label: "查看广告收益"}
			}
		}
	}
	var answers []demoAnswer
	for _, a := range []demoAnswer{best, traffic, search, ads} {
		if a.ID != "" {
			answers = append(answers, a)
		}
	}
	if reports, _ := s.Store.Reports(ctx, -1, "weekly", 10); len(reports) > 0 {
		for _, rp := range reports {
			if rp.Status == "done" {
				answers = append(answers, demoAnswer{ID: "weekly", Question: "本周应该优先做什么？", Answer: "打开示例周报，按影响范围挑选一项改动。", Evidence: fmt.Sprintf("周报覆盖 %s 至 %s，包含网站对比、具体提醒和建议。", period.D(rp.PeriodStart), period.D(rp.PeriodEnd)), Link: fmt.Sprintf("/reports/%d", rp.ID), Label: "阅读完整周报"})
				break
			}
		}
	}
	s.page(w, r, "brief", "演示问答", "chat", answers)
}

func (s *Server) demoMail(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if !u.Demo {
		s.notFound(w, r)
		return
	}
	msg, ok := s.Sched.DemoDigest(r.Context(), *u, time.Now().In(s.loc()))
	if !ok {
		s.notFound(w, r)
		return
	}
	// 复用发送时的完整模板，不经过发信服务。
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Write([]byte(msg.HTML()))
}
