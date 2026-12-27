package scheduler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"pingoo/internal/mail"
	"pingoo/internal/secret"
	"pingoo/internal/store"
	"pingoo/internal/testdb"
)

// 付费用户每天收一封简报（过了 8 点才发，一天只发一次）；免费用户和关掉简报的不发；到期前提醒一次。
func TestDigestAndReminders(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	var mu sync.Mutex
	var sent []mail.Msg
	mailer := &mail.Mailer{DryRun: true, Store: st, Log: log, Sent: func(m mail.Msg) { mu.Lock(); sent = append(sent, m); mu.Unlock() }}
	s := &Scheduler{Store: st, Log: log, Mail: mailer}
	byKind := func(kind string, to string) (n int, last mail.Msg) {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range sent {
			if m.Kind == kind && m.To == to {
				n, last = n+1, m
			}
		}
		return
	}
	// 找一个现在已经过了早上 8 点（还没到半夜）的时区，用它当用户的报告时区
	tz := ""
	for off := -12; off <= 14 && tz == ""; off++ {
		name := fmt.Sprintf("Etc/GMT%+d", -off)
		if loc, err := time.LoadLocation(name); err == nil {
			if h := time.Now().In(loc).Hour(); h >= DigestHour+1 && h <= 22 {
				tz = name
			}
		}
	}
	if tz == "" {
		t.Skip("找不到合适的时区")
	}
	paid := testdb.User(t, pool, "paid@example.com")
	free := testdb.User(t, pool, "free@example.com")
	for _, uid := range []int64{paid, free} {
		uctx := store.WithUser(ctx, uid)
		_ = st.SetSetting(uctx, store.KeyReportTZ, tz)
		id, _ := st.CreateSite(uctx, store.Site{Name: fmt.Sprint("网站", uid), Timezone: "UTC"})
		for d, users := range map[int]int{1: 120, 8: 100} {
			if _, err := pool.Exec(ctx, `INSERT INTO ga_daily(site_id,date,active_users,new_users,returning_users,sessions,engaged_sessions,page_views,engagement_seconds)
				VALUES($1,(now() AT TIME ZONE 'UTC')::date - $2::int,$3,0,0,150,100,300,0)`, id, d, users); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := pool.Exec(ctx, `INSERT INTO signals(site_id,kind,severity,title,event_date,dedupe_key) VALUES($1,'traffic_drop','warn','流量下滑了',(now() AT TIME ZONE 'UTC')::date - 1,$2)`, id, fmt.Sprint("s", id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetPlan(ctx, paid, store.PlanBasic, 2); err != nil { // 两天后到期：会收到到期提醒
		t.Fatal(err)
	}
	s.mails(ctx)
	s.mails(ctx)
	n, m := byKind("digest", "paid@example.com")
	if n != 1 || !strings.HasPrefix(m.Subject, "Pingoo｜") || !strings.Contains(m.Text(), "流量下滑了") {
		t.Fatalf("付费用户应该收到一封简报: n=%d\n%s", n, m.Text())
	}
	if n, _ := byKind("digest", "free@example.com"); n != 1 {
		t.Errorf("免费用户也应该收到每日纯统计简报: n=%d", n)
	}
	if n, m := byKind("plan_expiring", "paid@example.com"); n != 1 || !strings.Contains(m.Body, "快到期") && !strings.Contains(m.Subject, "快到期") {
		t.Errorf("到期前应该提醒一次: n=%d %q", n, m.Subject)
	}
	// 关掉简报：明天也不会再发（这里把今天的发信记录挪到昨天来模拟）
	_ = st.SetSetting(store.WithUser(ctx, paid), store.KeyDigestOff, "true")
	if _, err := pool.Exec(ctx, `UPDATE mail_log SET created_at = created_at - interval '1 day' WHERE kind='digest'`); err != nil {
		t.Fatal(err)
	}
	s.mails(ctx)
	if n, _ := byKind("digest", "paid@example.com"); n != 1 {
		t.Error("关掉简报后不应该再发")
	}
}

// 用固定统计日检查跨时区、搜索延迟、缺失基准和页面贡献，验证两种邮件格式。
func TestDigestEvidence(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	uid := testdb.User(t, pool, "owner@example.com")
	ctx = store.WithUser(ctx, uid)
	if err := st.SetPlan(ctx, uid, store.PlanPro, 30); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.KeySiteURL, "https://pingoo.example.com"); err != nil {
		t.Fatal(err)
	}
	newSite := func(name, tz string) int64 {
		t.Helper()
		id, err := st.CreateSite(ctx, store.Site{Name: name, Timezone: tz, ExcludePaths: []string{"/hidden"}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	site := newSite("电影 <站>", "Asia/Shanghai")
	search := newSite("搜索站", "Asia/Shanghai")
	newSite("西岸站", "America/Los_Angeles")
	unchanged := newSite("新站", "Asia/Shanghai")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES
		($1,'2026-11-07',160,200),($1,'2026-11-14',110,300),($2,'2026-11-14',0,0)`, site, unchanged)
	exec(`INSERT INTO ga_daily_pages(site_id,date,path,page_views) VALUES
		($1,'2026-11-07','/a&b',10),($1,'2026-11-14','/a&b',70),
		($1,'2026-11-07','/',20),($1,'2026-11-14','/',35),
		($1,'2026-11-07','/hidden/file',10),($1,'2026-11-14','/hidden/file',120),
		($1,'2026-11-14','/missing-before',130)`, site)
	exec(`INSERT INTO gsc_daily(site_id,date,clicks,impressions) VALUES
		($1,'2026-11-12',20,200),($1,'2026-11-05',60,600),($1,'2026-11-07',100,2000),
		($2,'2026-11-14',0,5)`, search, unchanged)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := Scheduler{Store: st, Log: log}
	now := time.Date(2026, 11, 15, 8, 0, 0, 0, time.FixedZone("SGT", 8*60*60))
	msg, ok := s.digest(ctx, store.User{ID: uid}, now)
	if !ok {
		t.Fatal("未生成简报")
	}
	text, html := msg.Text(), msg.HTML()
	for _, want := range []string{"电影 <站>", "搜索站", "11月12日", "比上周同一天", "西岸站", "11月13日", "查看全部 4 个网站的数据"} {
		if !strings.Contains(text, want) {
			t.Errorf("缺少 %q: %s", want, text)
		}
	}
	for _, bad := range []string{"/hidden", "/missing-before", "NaN", "Inf"} {
		if strings.Contains(text, bad) {
			t.Errorf("简报出现 %q", bad)
		}
	}
	if !strings.HasPrefix(msg.Subject, "Pingoo｜") || strings.Contains(html, "<table") || !strings.Contains(html, "电影 &lt;站&gt;") || !strings.Contains(html, "range=2026-11-14_2026-11-14&amp;cmp=week#sources") || !strings.Contains(html, "range=2026-11-12_2026-11-12&amp;cmp=week#search") {
		t.Errorf("主题或 HTML 不对：%s\n%s", msg.Subject, html)
	}
}

func TestDigestMorningBrief(t *testing.T) {
	pool := testdb.Open(t)
	ctx := store.WithUser(context.Background(), testdb.User(t, pool, "brief@example.com"))
	st := store.New(pool, secret.New("0123456789abcdef0123456789abcdef"))
	if err := st.SetPlan(ctx, store.UserID(ctx), store.PlanPro, 30); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.KeySiteURL, "https://pingoo.example.com"); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	var ids []int64
	for i, name := range []string{"福利门web", "Moovie", "Pingoo", "Pockoo", "Zhulink", "BtGoogle", "福利导航", "C2V2 Tools", "王国思睿"} {
		id, err := st.CreateSite(ctx, store.Site{Name: name, Timezone: "UTC", GAProperty: fmt.Sprintf("properties/%d", i+1), GSCSite: "sc-domain:" + fmt.Sprint(i) + ".test"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if i != 2 {
			exec("INSERT INTO ga_daily(site_id,date,active_users,page_views) VALUES ($1,'2026-12-26',20,30),($1,'2026-12-19',20,30)", id)
		}
		if i != 3 {
			exec("INSERT INTO gsc_daily(site_id,date,clicks,impressions) VALUES ($1,'2026-12-26',0,10),($1,'2026-12-19',0,10)", id)
		}
	}
	exec("UPDATE ga_daily SET active_users=CASE WHEN date='2026-12-26' THEN 275 ELSE 478 END WHERE site_id=$1", ids[0])
	exec("UPDATE gsc_daily SET clicks=CASE WHEN date='2026-12-26' THEN 39 ELSE 97 END, impressions=CASE WHEN date='2026-12-26' THEN 271 ELSE 790 END WHERE site_id=$1", ids[0])
	exec("UPDATE ga_daily SET active_users=CASE WHEN date='2026-12-26' THEN 29105 ELSE 20737 END, page_views=CASE WHEN date='2026-12-26' THEN 150583 ELSE 87070 END WHERE site_id=$1", ids[1])
	exec(`INSERT INTO ga_daily_pages(site_id,date,path,page_views) VALUES
		($1,'2026-12-26','/',44381),($1,'2026-12-19','/',17330),
		($1,'2026-12-26','/search',27611),($1,'2026-12-19','/search',15517)`, ids[1])
	for _, name := range []string{"《梦响年代》", "《哈利·波特与魔法石》"} {
		exec("INSERT INTO signals(site_id,kind,severity,title,event_date,dedupe_key) VALUES($1,'page_surge','good',$2,'2026-12-26',$3)", ids[1], name+" – Moovie近 7 天浏览 407（上期 3，+13467%），主要来自 直接访问 92%", name)
	}
	s := Scheduler{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	msg, ok := s.digest(ctx, store.User{ID: store.UserID(ctx)}, time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC))
	if !ok || msg.Subject != "Pingoo｜福利门web搜索曝光明显减少，今天先查这个站" {
		t.Fatalf("unexpected subject: %s", msg.Subject)
	}
	t.Log(msg.Text())
	for _, body := range []string{msg.Text(), msg.HTML()} {
		for _, want := range []string{"福利门web的访客比上周同一天少了四成", "点击率从 12% 升到了 14%", "Moovie的访客则多了四成", "六成来自首页和站内搜索页", "《梦响年代》", "《哈利·波特与魔法石》", "直接访问", "Pingoo暂无昨天的访客记录", "Pockoo暂无昨天的搜索记录", "查看全部 9 个网站的数据", "cmp=week#search", "cmp=week#sources"} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %q", want)
			}
		}
		for _, bad := range []string{"各站一览", "<table", "13467%", "63,513"} {
			if strings.Contains(body, bad) {
				t.Errorf("unexpected %q", bad)
			}
		}
	}
}
