package web

import (
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"pingoo/internal/mail"
	"pingoo/internal/period"
	"pingoo/internal/scheduler"
	"pingoo/internal/store"
)

// home 是对外的首页（登录后也能看，右上角是“进入 Pingoo”）；登录后的概览在 /overview。
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "landing", "开源的网站数据分析助手", "", map[string]any{
		"Cases": []struct{ ID, Title, Body, File string }{
			{"traffic", "哪些页面的流量下降了？", "比较两期浏览量，找到变化最大的页面，再查来源。", "metrics"},
			{"search", "哪些搜索词值得优先优化？", "把排名、曝光和点击放在一起，定位对应的落地页。", "search"},
			{"ads", "流量在涨，为什么收入在掉？", "对照每千次浏览收入和广告展示量，找出低收益页面。", "ads"},
			{"weekly", "这周的工作该怎么排？", "回看各站表现，把报告里的建议加入待办。", "weekly"},
		},
		"Plans": s.Store.Plans(r.Context()),
	})
}

// staticPage 渲染关于、隐私政策、服务条款这类固定内容的页面。
func (s *Server) staticPage(name, title string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.page(w, r, name, title, "", map[string]any{"Grace": store.GraceDays, "Updated": "2026 年 12 月 15 日", "Contact": s.Store.SettingOr(r.Context(), store.KeySMTPFrom, "")})
	}
}

// ========== 帮助 ==========

// helpPage 是给新手的帮助：怎么连接 Google、各功能怎么用、套餐与额度、有哪些限制、常见问题、反馈。
func (s *Server) helpPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	models, _ := s.Store.Models(ctx, true)
	d := map[string]any{
		"Models":         models,
		"SelfHosted":     s.Cfg != nil && s.Cfg.SelfHosted,
		"Plans":          s.Store.Plans(ctx),
		"Grace":          store.GraceDays,
		"DailyCap":       s.Store.IntSetting(ctx, store.KeyAIDailyCap, 0) > 0,
		"MaxDays":        period.MaxCustomDays,
		"SyncHour":       scheduler.SyncHour,
		"Contact":        s.Store.SettingOr(ctx, store.KeySMTPFrom, ""),
		"Topics":         feedbackTopics,
		"FeedbackPerDay": feedbackPerDay,
	}
	if u := currentUser(r); u != nil && !u.Demo {
		d["Google"] = s.googleView(ctx)
		p := s.Store.PlanOf(ctx, u.ID)
		d["PlanName"] = p.Name
		d["Unlimited"] = u.IsAdmin || s.Store.SelfHosted
		d["CallsUsed"] = s.Store.UserAIUsed(ctx, u.ID, s.Store.MonthStart(ctx))
		d["CallsLimit"] = p.MonthlyCalls
		if m, err := s.Store.ModelFor(ctx, u.ID); err == nil {
			d["MyModel"] = m.Name
		}
		d["CanFeedback"] = true
	}
	s.page(w, r, "help", "帮助", "help", d)
}

// ========== 反馈 ==========

var feedbackTopics = []string{"使用问题", "连接 Google", "套餐与额度", "功能建议", "数据不对", "其他"}

const (
	feedbackPerDay = 5
	feedbackMinLen = 5
	feedbackMaxLen = 3000
)

// feedback 把用户的反馈发到管理员的邮箱（Reply-To 是用户的邮箱，直接回复就能联系到用户）。
// 不单独建表：发信记录里有一条 kind=feedback 的记录，限额也按它算。
func (s *Server) feedback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(r)
	say := func(msg string) { toast(w, msg); w.WriteHeader(http.StatusNoContent) }
	topic := r.FormValue("topic")
	ok := false
	for _, t := range feedbackTopics {
		ok = ok || t == topic
	}
	if !ok {
		topic = "其他"
	}
	text := strings.TrimSpace(r.FormValue("text"))
	if n := utf8.RuneCountInString(text); n < feedbackMinLen || n > feedbackMaxLen {
		say(fmt.Sprintf("请写 %d～%d 个字", feedbackMinLen, feedbackMaxLen))
		return
	}
	if s.Store.MailCount(ctx, "feedback", "", "", u.ID, time.Now().Add(-24*time.Hour)) >= feedbackPerDay {
		say("今天已经提交过好几条了，我们会尽快看。还有问题的话明天再提交")
		return
	}
	to, err := s.Store.AdminEmail(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p := s.Store.PlanOf(ctx, u.ID)
	quota := p.Name
	if s.Cfg != nil && s.Cfg.SelfHosted {
		quota = "自部署完整版"
	} else if !u.IsAdmin {
		quota = fmt.Sprintf("%s（本月 AI %d/%d 次）", p.Name, s.Store.UserAIUsed(ctx, u.ID, s.Store.MonthStart(ctx)), p.MonthlyCalls)
	}
	body := fmt.Sprintf("类型：%s\n用户：%s（ID %d）\n套餐：%s\n网站数：%d\n时间：%s\n浏览器：%s\n\n%s",
		topic, u.Email, u.ID, quota, s.Store.SiteCount(ctx), inAppLoc(time.Now()).Format("2006-01-02 15:04"), truncate(r.UserAgent(), 160), text)
	err = s.Mail.Send(ctx, mail.Msg{Kind: "feedback", To: to, ReplyTo: u.Email, IP: rateKey(s.clientIP(r)), UserID: u.ID,
		Subject: "[Pingoo 反馈] " + topic + " · " + u.Email, Title: "用户反馈：" + topic, Body: body})
	if err != nil {
		s.Log.Error("反馈没能发出", "err", err)
		say("没能提交，请稍后再试")
		return
	}
	toast(w, "收到了，谢谢！我们会通过邮件回复你")
	s.part(w, "feedback-done", nil)
}
