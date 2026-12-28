// Package mail 发送通知邮件（Amazon SES 等任何 SMTP 服务），并在发信前检查收件域名能不能收信。
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"strings"
	"time"

	"pingoo/internal/account"
	"pingoo/internal/store"
)

// Config 是发信服务的配置，在管理后台里设置（密码加密保存）。
type Config struct {
	Host, Port, User, Password string
	From, FromName             string
	DryRun                     bool // 不真的发，只写日志（本地开发和测试用，来自 .env 的 MAIL_DRYRUN）
}

func (c Config) Enabled() bool { return c.DryRun || (c.Host != "" && c.From != "") }

type Mailer struct {
	DryRun bool
	Store  *store.Store
	Log    *slog.Logger
	MX     *MX
	// Sent 在测试里记录发出的邮件
	Sent func(Msg)
}

// Config 读取当前的发信配置（每次发信都读，后台改了马上生效，不用重启）。
func (m *Mailer) Config(ctx context.Context) Config {
	get := func(k, def string) string { return m.Store.SettingOr(ctx, k, def) }
	return Config{Host: get(store.KeySMTPHost, ""), Port: get(store.KeySMTPPort, "587"), User: get(store.KeySMTPUser, ""),
		Password: get(store.KeySMTPPassword, ""), From: get(store.KeySMTPFrom, ""), FromName: get(store.KeySMTPFromName, "Pingoo"),
		DryRun: m.DryRun}
}

type Msg struct {
	Kind    string // register / reset / email_code / notice / feedback
	To      string
	ReplyTo string // 用户反馈：管理员直接点“回复”就能回给用户
	Subject string
	// 下面四项填进所有邮件共用的模版（见 html.go）：大标题、正文、正文下面的一个文字链接。
	Title     string  // 正文里的大标题，短一些（“重新设置密码”）；不写就用 Subject
	Body      string  // 正文，纯文本：空行分段。不用写称呼和落款，落款由模版统一加
	Action    string  // 链接上的文字（“重新设置密码”）
	Digest    *Digest // 每日早报的发现和链接，与纯文本共用同一组值
	ActionURL string  // 链接地址；没有要用户去做的事就不写
	IP        string
	UserID    int64
}

var (
	ErrNotConfigured = errors.New("还没有配置发信服务（SMTP）")
	ErrUndeliverable = errors.New("该邮箱域名无法接收邮件，请检查是否拼写错误")
	ErrDailyLimit    = store.ErrMailDailyLimit
	ErrIPLimit       = store.ErrMailIPLimit
)

// ValidAddress 检查邮箱格式（只接受纯地址，不接受“名字 <地址>”这种写法）。
func ValidAddress(email string) bool {
	return account.ValidAddress(email) && Domain(email) != ""
}

func isBatchKind(kind string) bool {
	return kind == "digest" || kind == "plan_expiring" || kind == "plan_expired"
}

// Send 统一检查收件地址和额度，先记账再投递。
func (m *Mailer) Send(ctx context.Context, msg Msg) error {
	return m.send(ctx, msg, "")
}

// SendInitialPassword 只在成功预留发信额度时创建账号或更新初始密码。
func (m *Mailer) SendInitialPassword(ctx context.Context, msg Msg, passwordHash string) error {
	return m.send(ctx, msg, passwordHash)
}

func (m *Mailer) send(ctx context.Context, msg Msg, passwordHash string) error {
	if !account.IsGmail(msg.To) || (msg.ReplyTo != "" && !account.IsGmail(msg.ReplyTo)) {
		return account.ErrGmailOnly
	}
	if msg.IP == "" && !isBatchKind(msg.Kind) {
		return errors.New("缺少发信来源")
	}
	cfg := m.Config(ctx)
	if !cfg.Enabled() {
		return ErrNotConfigured
	}
	if m.MX != nil && !m.MX.CanReceive(ctx, msg.To) {
		m.Log.Warn("收件域名无法接收邮件，跳过", "kind", msg.Kind, "domain", Domain(msg.To))
		return ErrUndeliverable
	}
	limit := m.Store.MailLimit(ctx)
	if isBatchKind(msg.Kind) && limit > 4 {
		limit -= min(50, max(limit/4, 1))
	}
	id, err := m.Store.ReserveMail(ctx, store.MailReservation{
		Kind: msg.Kind, Email: msg.To, IP: msg.IP, UserID: msg.UserID, Limit: limit,
		InitialPasswordHash: passwordHash,
	})
	if err != nil {
		if errors.Is(err, ErrDailyLimit) {
			m.Log.Error("已达到 24 小时发信上限，邮件没有发出", "kind", msg.Kind, "limit", limit)
		}
		return err
	}
	if m.Sent != nil {
		m.Sent(msg)
	}
	if err := m.deliver(cfg, msg); err != nil {
		m.Log.Error("发信失败", "kind", msg.Kind, "domain", Domain(msg.To), "err", err)
		m.Store.MailFailed(context.WithoutCancel(ctx), id, err.Error())
		return err
	}
	return nil
}

func (m *Mailer) deliver(cfg Config, msg Msg) error {
	raw := build(cfg, msg)
	if cfg.DryRun {
		// 只在本地开发时打开：正文里可能有初始密码，正式环境不要用
		m.Log.Info("【试运行，没有真的发出】", "to", msg.To, "subject", msg.Subject, "body", msg.Text())
		return nil
	}
	addr := net.JoinHostPort(cfg.Host, cfg.Port)
	tlsCfg := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	var err error
	d := &net.Dialer{Timeout: 10 * time.Second}
	if cfg.Port == "465" { // 隐式 TLS
		conn, err = tls.DialWithDialer(d, "tcp", addr, tlsCfg)
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("连接发信服务失败：%w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if cfg.Port != "465" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("发信服务不支持 STARTTLS，拒绝明文发送")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return err
		}
	}
	if cfg.User != "" {
		if err := c.Auth(smtp.PlainAuth("", cfg.User, cfg.Password, cfg.Host)); err != nil {
			return fmt.Errorf("发信服务登录失败：%w", err)
		}
	}
	if err := c.Mail(cfg.From); err != nil {
		return err
	}
	if err := c.Rcpt(msg.To); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// build 拼出邮件原文：纯文本和 HTML 两个版本放在一起（multipart/alternative），邮箱显示 HTML 版，
// 不显示 HTML 的客户端、通知预览用纯文本版。两个版本的内容一样（见 Msg.Text、Msg.HTML），都是 UTF-8、base64 编码。
func build(cfg Config, msg Msg) []byte {
	from := cfg.From
	if cfg.FromName != "" {
		from = mime.BEncoding.Encode("UTF-8", cfg.FromName) + " <" + cfg.From + ">"
	}
	id := make([]byte, 20)
	_, _ = rand.Read(id)
	domain := Domain(cfg.From)
	if domain == "" {
		domain = "pingoo.local"
	}
	boundary := "pingoo-" + hex.EncodeToString(id[12:])
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + msg.To + "\r\n")
	if msg.ReplyTo != "" && ValidAddress(msg.ReplyTo) {
		b.WriteString("Reply-To: " + msg.ReplyTo + "\r\n")
	}
	b.WriteString("Subject: " + mime.BEncoding.Encode("UTF-8", msg.Subject) + "\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + hex.EncodeToString(id[:12]) + "@" + domain + ">\r\n")
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n\r\n")
	for _, part := range [][2]string{{"text/plain", msg.Text()}, {"text/html", msg.HTML()}} { // 顺序有讲究：客户端优先显示最后一个它认得的版本
		b.WriteString("--" + boundary + "\r\nContent-Type: " + part[0] + "; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString([]byte(part[1]))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return []byte(b.String())
}
