package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"pingoo/internal/account"
	"pingoo/internal/llm"
	"pingoo/internal/secret"
)

// ========== 当前用户 ==========
//
// 用户 ID 跟着 context 走：网页请求由登录中间件放进去，后台任务从网站或对话的主人那里取。
// 所有按用户区分的查询都从 context 里取 ID 并写进 WHERE；没有用户（ID 为 0）时什么都查不到。
// 这样漏传用户只会“查不到”，不会查到别人的数据。

type userKey struct{}

func WithUser(ctx context.Context, uid int64) context.Context {
	return context.WithValue(ctx, userKey{}, uid)
}

func UserID(ctx context.Context) int64 {
	id, _ := ctx.Value(userKey{}).(int64)
	return id
}

// ========== 用户 ==========

type User struct {
	ID            int64
	Email         string
	PassHash      string
	IsAdmin       bool
	ModelID       *int64
	AutoAI        bool
	Disabled      bool
	Demo          bool
	CreatedAt     time.Time
	LastLoginAt   *time.Time
	Plan          string     // 套餐记录：free / basic / pro（是否还有效看 PlanID）
	PlanExpiresAt *time.Time // 付费套餐的到期时间
	Sites         int        // 只在后台用户列表里填
}

const userCols = `id,email,pass_hash,is_admin,model_id,auto_ai,disabled,demo,created_at,last_login_at,plan,plan_expires_at`

// scanUser 读出 userCols 这些列；extra 是查询里跟在后面的其他列。
func scanUser(r pgx.Row, extra ...func(*User) any) (User, error) {
	var u User
	dest := []any{&u.ID, &u.Email, &u.PassHash, &u.IsAdmin, &u.ModelID, &u.AutoAI, &u.Disabled, &u.Demo, &u.CreatedAt, &u.LastLoginAt,
		&u.Plan, &u.PlanExpiresAt}
	for _, f := range extra {
		dest = append(dest, f(&u))
	}
	err := r.Scan(dest...)
	return u, notFound(err)
}

func NormEmail(e string) string { return account.Normalize(e) }

func (s *Store) User(ctx context.Context, id int64) (User, error) {
	return scanUser(s.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

func (s *Store) UserByEmail(ctx context.Context, email string) (User, error) {
	return scanUser(s.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE email=$1`, NormEmail(email)))
}

// CreateUser 新建用户。
func (s *Store) CreateUser(ctx context.Context, email, passHash string) (int64, error) {
	if !account.IsGmail(email) {
		return 0, account.ErrGmailOnly
	}
	var id int64
	err := s.Pool.QueryRow(ctx, `INSERT INTO users(email,pass_hash) VALUES($1,$2) RETURNING id`, NormEmail(email), passHash).Scan(&id)
	return id, err
}

func (s *Store) SetPassword(ctx context.Context, uid int64, passHash string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE users SET pass_hash=$2 WHERE id=$1`, uid, passHash)
	return err
}

func (s *Store) MarkLogin(ctx context.Context, uid int64) {
	_, _ = s.Pool.Exec(ctx, `UPDATE users SET last_login_at=now() WHERE id=$1`, uid)
}

func (s *Store) SetEmail(ctx context.Context, uid int64, email string) error {
	if !account.IsGmail(email) {
		return account.ErrGmailOnly
	}
	_, err := s.Pool.Exec(ctx, `UPDATE users SET email=$2 WHERE id=$1`, uid, NormEmail(email))
	return err
}

func (s *Store) SetUserPrefs(ctx context.Context, uid int64, modelID *int64, autoAI bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE users SET model_id=$2, auto_ai=$3 WHERE id=$1`, uid, modelID, autoAI)
	return err
}

func (s *Store) SetDisabled(ctx context.Context, uid int64, disabled bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE users SET disabled=$2 WHERE id=$1 AND NOT is_admin`, uid, disabled)
	if err == nil && disabled {
		_, err = s.Pool.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, uid)
	}
	return err
}

// DeleteUser 注销账号：网站、同步下来的数据、报告、对话、流水都随外键级联删除。管理员不能注销自己。
func (s *Store) DeleteUser(ctx context.Context, uid int64) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM users WHERE id=$1 AND NOT is_admin`, uid)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("管理员账号不能注销")
	}
	_, err = s.Pool.Exec(ctx, `DELETE FROM app_settings WHERE user_id=$1`, uid)
	return err
}

// EnsureAdmin 在启动时确保有管理员：一个都没有（第一次启动）就用 ADMIN_EMAIL / ADMIN_PASSWORD 建一个。
// 已经有管理员就什么都不做，之后改密码、改邮箱都在网页里。
func (s *Store) EnsureAdmin(ctx context.Context, email, password string) error {
	if !account.IsGmail(email) {
		return account.ErrGmailOnly
	}
	var has bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE is_admin)`).Scan(&has); err != nil || has {
		return err
	}
	// 这个邮箱已经注册过普通账号时直接提升为管理员（密码不变）
	_, err := s.Pool.Exec(ctx, `INSERT INTO users(email,pass_hash,is_admin) VALUES ($1,$2,true) ON CONFLICT (email) DO UPDATE SET is_admin=true`,
		NormEmail(email), secret.HashPassword(password))
	return err
}

// Users 是后台的用户列表，q 按邮箱模糊搜索。
func (s *Store) Users(ctx context.Context, q string, limit int) ([]User, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+prefixed("u.", userCols)+`, (SELECT count(*) FROM sites WHERE user_id=u.id)
		FROM users u WHERE NOT u.demo AND ($1='' OR u.email ILIKE '%'||$1||'%') ORDER BY u.id DESC LIMIT $2`, strings.TrimSpace(q), limit)
	if err != nil {
		return nil, err
	}
	// 以前这里少扫了套餐那几列，列数对不上，整个列表都读不出来（后台看不到套餐和到期时间）
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) {
		return scanUser(r, func(u *User) any { return &u.Sites })
	})
}

func prefixed(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i := range parts {
		parts[i] = p + parts[i]
	}
	return strings.Join(parts, ",")
}

// LastSeen 返回用户最近一次打开 Pingoo 的时间（没有有效的登录会话时是零值）。
func (s *Store) LastSeen(ctx context.Context, uid int64) (t time.Time) {
	var v *time.Time
	if s.Pool.QueryRow(ctx, `SELECT max(last_seen_at) FROM sessions WHERE user_id=$1`, uid).Scan(&v) == nil && v != nil {
		t = *v
	}
	return t
}

// AutoAIUsers 返回开了“自动生成 AI 内容”的活跃用户。
func (s *Store) AutoAIUsers(ctx context.Context) ([]User, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+userCols+` FROM users WHERE auto_ai AND NOT disabled AND NOT demo`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) { return scanUser(r) })
}

// ========== AI 模型 ==========

type AIModel struct {
	ID                            int64
	Name, Model, BaseURL, APIKey  string
	PriceIn, PriceOut, PriceCache float64 // 元 / 百万 tokens（服务商原价）
	Multiplier                    float64
	ExtraParams                   string // 附加到每次请求里的参数（JSON 对象），空表示没有
	ThinkingStyle                 string // 这家服务商控制思考的写法（llm.ThinkingStyles），auto 表示按接口地址判断
	TaskEffort                    string // 各类任务的思考强度（JSON 对象，例如 {"insight":"off"}），没写的用 DefaultEffort
	Enabled, IsDefault            bool
}

// DefaultEffort 是各类任务默认的思考强度。思考的内容按输出价格计费，常常占一次任务一半以上的花费，
// 所以只在真的需要推理的任务上花：
//   - 洞察：数据已经全写在提示里，只是归纳成几条结论，不需要思考。
//   - 问答：大多是查几个数再回答，少想一点就够。
//   - 诊断、报告：要自己决定查什么、把几份数据对起来找原因，正常思考。
//   - repair：只是把已经写好的结论整理成 JSON，不需要思考。
var DefaultEffort = map[string]string{
	"insight": llm.EffortOff, "chat": llm.EffortLow, "diagnose": llm.EffortMedium, "report": llm.EffortMedium, "repair": llm.EffortOff,
}

// EffortTasks 是后台可以单独设思考强度的任务，按页面上的顺序。
var EffortTasks = []struct{ Key, Label string }{{"insight", "洞察"}, {"chat", "问答"}, {"diagnose", "诊断"}, {"report", "报告"}}

// Effort 返回这个模型做某类任务时的思考强度：管理员设了就用他设的，否则用默认值。
func (m AIModel) Effort(kind string) string {
	var set map[string]string
	if strings.TrimSpace(m.TaskEffort) != "" && json.Unmarshal([]byte(m.TaskEffort), &set) == nil {
		if e := llm.ValidEffort(set[kind]); e != "" {
			return e
		}
	}
	return DefaultEffort[kind]
}

// KeepReasoning 表示这家服务商要求把思考过程原样传回去（见 llm.KeepsReasoning）。
func (m AIModel) KeepReasoning() bool { return llm.KeepsReasoning(m.ThinkingStyle, m.BaseURL) }

// Thinking 返回做某类任务时要带的思考参数（这家服务商不控制思考时是 nil）。
func (m AIModel) Thinking(kind string) map[string]any {
	return llm.ThinkingParams(m.ThinkingStyle, m.BaseURL, m.Effort(kind))
}

// Extra 把附加参数解析成 map（格式不对时返回 nil，保存时已经校验过）。
func (m AIModel) Extra() map[string]any {
	if strings.TrimSpace(m.ExtraParams) == "" {
		return nil
	}
	var v map[string]any
	if json.Unmarshal([]byte(m.ExtraParams), &v) != nil {
		return nil
	}
	return v
}

// Cost 按实际用量估算成本（单位：分，1 元 = 100 分，仅用于管理后台成本统计）。
func (m AIModel) Cost(in, out, cached int) int64 {
	cached = min(max(cached, 0), in)
	yuan := (float64(in-cached)*m.PriceIn + float64(cached)*m.PriceCache + float64(out)*m.PriceOut) / 1e6
	c := int64(math.Round(math.Round(yuan*m.Multiplier*100*1e6) / 1e6))
	if c < 1 && in+out > 0 && (m.PriceIn > 0 || m.PriceOut > 0) {
		c = 1
	}
	return c
}

const modelCols = `id,name,model,base_url,api_key,price_in,price_out,price_cache,multiplier,extra_params,thinking_style,task_effort,enabled,is_default`

func (s *Store) scanModel(r pgx.Row) (AIModel, error) {
	var m AIModel
	err := r.Scan(&m.ID, &m.Name, &m.Model, &m.BaseURL, &m.APIKey, &m.PriceIn, &m.PriceOut, &m.PriceCache, &m.Multiplier, &m.ExtraParams, &m.ThinkingStyle, &m.TaskEffort, &m.Enabled, &m.IsDefault)
	if err == nil && m.APIKey != "" {
		if k, derr := s.Box.Decrypt(m.APIKey); derr == nil {
			m.APIKey = k
		} else {
			m.APIKey = ""
		}
	}
	return m, notFound(err)
}

// Models 列出模型；onlyEnabled 时只给用户能选的。
func (s *Store) Models(ctx context.Context, onlyEnabled bool) ([]AIModel, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+modelCols+` FROM ai_models WHERE NOT $1 OR enabled ORDER BY is_default DESC, multiplier, id`, onlyEnabled)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AIModel, error) { return s.scanModel(r) })
}

func (s *Store) Model(ctx context.Context, id int64) (AIModel, error) {
	return s.scanModel(s.Pool.QueryRow(ctx, `SELECT `+modelCols+` FROM ai_models WHERE id=$1`, id))
}

// ModelFor 返回用户选的模型；没选、或者选的被停用了，就用默认模型。都没有时返回 ErrNotFound。
func (s *Store) ModelFor(ctx context.Context, uid int64) (AIModel, error) {
	return s.scanModel(s.Pool.QueryRow(ctx, `SELECT `+prefixed("m.", modelCols)+` FROM ai_models m
		WHERE m.enabled ORDER BY (m.id = (SELECT model_id FROM users WHERE id=$1)) DESC, m.is_default DESC, m.id LIMIT 1`, uid))
}

// SaveModel 新建或修改模型；apiKey 为空表示不改原来的 Key。设成默认模型时取消其他模型的默认。
func (s *Store) SaveModel(ctx context.Context, m AIModel) (int64, error) {
	key := ""
	if m.APIKey != "" {
		var err error
		if key, err = s.Box.Encrypt(m.APIKey); err != nil {
			return 0, err
		}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if m.ID == 0 {
		err = tx.QueryRow(ctx, `INSERT INTO ai_models(name,model,base_url,api_key,price_in,price_out,price_cache,multiplier,enabled,is_default,extra_params,thinking_style,task_effort)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
			m.Name, m.Model, m.BaseURL, key, m.PriceIn, m.PriceOut, m.PriceCache, m.Multiplier, m.Enabled, m.IsDefault, m.ExtraParams, m.ThinkingStyle, m.TaskEffort).Scan(&m.ID)
	} else {
		_, err = tx.Exec(ctx, `UPDATE ai_models SET name=$2,model=$3,base_url=$4,api_key=CASE WHEN $5='' THEN api_key ELSE $5 END,
			price_in=$6,price_out=$7,price_cache=$8,multiplier=$9,enabled=$10,is_default=$11,extra_params=$12,thinking_style=$13,task_effort=$14 WHERE id=$1`,
			m.ID, m.Name, m.Model, m.BaseURL, key, m.PriceIn, m.PriceOut, m.PriceCache, m.Multiplier, m.Enabled, m.IsDefault, m.ExtraParams, m.ThinkingStyle, m.TaskEffort)
	}
	if err != nil {
		return 0, err
	}
	if m.IsDefault {
		if _, err := tx.Exec(ctx, `UPDATE ai_models SET is_default=false WHERE id<>$1`, m.ID); err != nil {
			return 0, err
		}
	}
	return m.ID, tx.Commit(ctx)
}

func (s *Store) DeleteModel(ctx context.Context, id int64) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM ai_models WHERE id=$1`, id)
	return err
}

// ========== AI 调用次数与记录 ==========

var ErrQuotaExceeded = errors.New("本月 AI 次数已用完，下月 1 日重置（或升级套餐增加次数）")

var aiKinds = []string{"insight", "diagnose", "chat", "report"}

// UserAIUsed 返回用户自 monthStart 以来有效（或进行中）的 AI 调用次数。
func (s *Store) UserAIUsed(ctx context.Context, uid int64, monthStart time.Time) (n int) {
	_ = s.Pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE user_id=$1 AND kind = ANY($2) AND NOT failed AND created_at >= $3`,
		uid, aiKinds, monthStart).Scan(&n)
	return n
}

var ErrAutoAIDisabled = errors.New("自动 AI 已关闭")

// ReserveCall 在 AI 任务开始前占用一次本月配额；自部署模式或管理员不限制。
func (s *Store) ReserveCall(ctx context.Context, uid int64, kind, model string, monthLimit int, monthStart time.Time) (int64, error) {
	return s.reserveCall(ctx, uid, kind, model, monthLimit, monthStart, false)
}

// ReserveAutoCall 供自动调度任务使用：在同一用户锁内复核 auto_ai 仍处于开启状态，再占用本月配额。
func (s *Store) ReserveAutoCall(ctx context.Context, uid int64, kind, model string, monthLimit int, monthStart time.Time) (int64, error) {
	return s.reserveCall(ctx, uid, kind, model, monthLimit, monthStart, true)
}

func (s *Store) reserveCall(ctx context.Context, uid int64, kind, model string, monthLimit int, monthStart time.Time, requireAuto bool) (int64, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var isAdmin, disabled, demo, autoAI bool
	if err := tx.QueryRow(ctx, `SELECT is_admin, disabled, demo, auto_ai FROM users WHERE id=$1 FOR UPDATE`, uid).Scan(&isAdmin, &disabled, &demo, &autoAI); err != nil {
		return 0, notFound(err)
	}
	if disabled || demo {
		return 0, ErrQuotaExceeded
	}
	if requireAuto && !autoAI {
		return 0, ErrAutoAIDisabled
	}
	if !s.SelfHosted && !isAdmin {
		var used int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE user_id=$1 AND kind = ANY($2) AND NOT failed AND created_at >= $3`,
			uid, aiKinds, monthStart).Scan(&used); err != nil {
			return 0, err
		}
		if used >= monthLimit {
			return 0, ErrQuotaExceeded
		}
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO ledger(user_id,kind,model,credits,pending,failed) VALUES($1,$2,$3,0,true,false) RETURNING id`,
		uid, kind, model).Scan(&id); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

// FinishCall 结束一次 AI 调用记录；failed 为 true 时标成失败（不计入用户本月次数），仍按实际 token 记录成本（分）供后台统计。
func (s *Store) FinishCall(ctx context.Context, ledgerID int64, in, out, cached int, cost int64, failed bool, note string) error {
	c := -max(cost, 0)
	_, err := s.Pool.Exec(ctx, `UPDATE ledger SET pending=false, failed=$2, credits=$3, prompt_tokens=$4, completion_tokens=$5, cached_tokens=$6, note=$7 WHERE id=$1 AND pending`,
		ledgerID, failed, c, in, out, cached, note)
	return err
}

// CleanupPendingCalls 在启动时把上次进程退出未结束的调用标成失败，避免占用用户的本月配额。
func (s *Store) CleanupPendingCalls(ctx context.Context) int64 {
	tag, err := s.Pool.Exec(ctx, `UPDATE ledger SET pending=false, failed=true, credits=0, note='服务重启，任务中断，未计入本月次数' WHERE pending`)
	if err != nil {
		return 0
	}
	return tag.RowsAffected()
}

type LedgerRow struct {
	ID                int64
	Kind, Model, Note string
	In, Out, Cached   int
	Cost              int64 // 内部估算成本（分，仅后台统计）
	Pending, Failed   bool
	CreatedAt         time.Time
}

// LedgerPage 按 id 倒序分页返回当前用户的 AI 调用与套餐记录。
func (s *Store) LedgerPage(ctx context.Context, before int64, limit int) (out []LedgerRow, more bool, err error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	rows, err := s.Pool.Query(ctx, `SELECT id,kind,model,note,prompt_tokens,completion_tokens,cached_tokens,-credits,pending,failed,created_at
		FROM ledger WHERE user_id=$1 AND id<$2 ORDER BY id DESC LIMIT $3`, UserID(ctx), before, limit+1)
	if err != nil {
		return nil, false, err
	}
	out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (LedgerRow, error) {
		var x LedgerRow
		err := r.Scan(&x.ID, &x.Kind, &x.Model, &x.Note, &x.In, &x.Out, &x.Cached, &x.Cost, &x.Pending, &x.Failed, &x.CreatedAt)
		return x, err
	})
	if err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		out, more = out[:limit], true
	}
	return out, more, nil
}

type UsageRow struct {
	Purpose         string
	Calls           int
	In, Out, Cached int64
	Cost            int64 // 内部估算成本（分）
}

// UsageSince 按用途统计当前用户某个时间点之后的有效 AI 用量。
func (s *Store) UsageSince(ctx context.Context, since time.Time) ([]UsageRow, error) {
	return s.usage(ctx, "kind", since, UserID(ctx), false)
}

// AdminEmail 返回接收用户反馈的邮箱（最早的那个管理员）。
func (s *Store) AdminEmail(ctx context.Context) (string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT email FROM users WHERE is_admin AND NOT disabled ORDER BY id`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return "", err
		}
		if account.IsGmail(email) {
			return email, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", ErrNotFound
}

// UsageByModel 是后台用的：所有用户按模型统计实际 token 与估算成本（含失败调用产生的实际消耗）。
func (s *Store) UsageByModel(ctx context.Context, since time.Time) ([]UsageRow, error) {
	return s.usage(ctx, "model", since, 0, true)
}

// usage 按 group（kind 或 model）汇总 AI 用量；uid 为 0 表示全站，includeFailed 控制是否计入失败调用。
func (s *Store) usage(ctx context.Context, group string, since time.Time, uid int64, includeFailed bool) ([]UsageRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+group+`,count(*),coalesce(sum(prompt_tokens),0),coalesce(sum(completion_tokens),0),coalesce(sum(cached_tokens),0),coalesce(-sum(credits),0)
		FROM ledger WHERE kind = ANY($1) AND NOT pending AND ($4 OR NOT failed) AND created_at >= $2 AND ($3=0 OR user_id=$3) GROUP BY 1 ORDER BY 2 DESC, 3 DESC`,
		aiKinds, since, uid, includeFailed)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (UsageRow, error) {
		var x UsageRow
		err := r.Scan(&x.Purpose, &x.Calls, &x.In, &x.Out, &x.Cached, &x.Cost)
		return x, err
	})
}

// TokensSince 返回全站某个时间点之后一共用了多少 token（输入 + 输出），用于全站每日上限。
func (s *Store) TokensSince(ctx context.Context, since time.Time) (n int64) {
	_ = s.Pool.QueryRow(ctx, `SELECT coalesce(sum(prompt_tokens + completion_tokens),0) FROM ledger WHERE created_at >= $1`, since).Scan(&n)
	return n
}

// ========== 卡密 ==========

// CreateCodes 生成一批套餐卡密，返回原文（只在这时能拿到，数据库里只存哈希）。
func (s *Store) CreateCodes(ctx context.Context, n int, plan string, days int, batch string, expires *time.Time) ([]string, error) {
	if planRank(plan) == 0 || days <= 0 {
		return nil, errors.New("套餐或天数无效")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	codes := make([]string, 0, n)
	for len(codes) < n {
		c := secret.RedeemCode()
		tag, err := tx.Exec(ctx, `INSERT INTO redeem_codes(code_hash,credits,plan,days,batch,expires_at) VALUES($1,0,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
			secret.Hash(c), plan, days, batch, expires)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 1 {
			codes = append(codes, c)
		}
	}
	return codes, tx.Commit(ctx)
}

var ErrBadCode = errors.New("卡密无效、已经用过或已过期")

// Redeem 兑换套餐卡密：开通、续期或升级套餐（见 applyPlan）。同一张卡密并发兑换只会成功一次。
func (s *Store) Redeem(ctx context.Context, uid int64, code string) (RedeemResult, error) {
	code = secret.NormalizeCode(code)
	if code == "" {
		return RedeemResult{}, ErrBadCode
	}
	cfg := s.Plans(ctx)
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return RedeemResult{}, err
	}
	defer tx.Rollback(ctx)
	var plan string
	var days int
	err = tx.QueryRow(ctx, `UPDATE redeem_codes SET used_by=$2, used_at=now()
		WHERE code_hash=$1 AND used_at IS NULL AND (expires_at IS NULL OR expires_at > now()) RETURNING plan, days`,
		secret.Hash(code), uid).Scan(&plan, &days)
	if errors.Is(err, pgx.ErrNoRows) || plan == "" {
		return RedeemResult{}, ErrBadCode
	}
	if err != nil {
		return RedeemResult{}, err
	}
	res, err := applyPlan(ctx, tx, cfg, uid, plan, days, time.Now())
	if err != nil {
		return res, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ledger(user_id,kind,note) VALUES($1,'plan',$2)`, uid,
		fmt.Sprintf("卡密 %s…：%s %d 天", code[:8], cfg.Get(plan).Name, days)); err != nil {
		return res, err
	}
	return res, tx.Commit(ctx)
}

type CodeBatch struct {
	Batch       string
	Plan        string
	Days        int
	Total, Used int
	ExpiresAt   *time.Time
	CreatedAt   time.Time
}

func (s *Store) CodeBatches(ctx context.Context) ([]CodeBatch, error) {
	rows, err := s.Pool.Query(ctx, `SELECT batch, max(plan), max(days), count(*), count(used_at), max(expires_at), min(created_at)
		FROM redeem_codes GROUP BY batch ORDER BY min(created_at) DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CodeBatch, error) {
		var x CodeBatch
		err := r.Scan(&x.Batch, &x.Plan, &x.Days, &x.Total, &x.Used, &x.ExpiresAt, &x.CreatedAt)
		return x, err
	})
}

// DeleteUnusedCodes 作废一批里还没用过的卡密。
func (s *Store) DeleteUnusedCodes(ctx context.Context, batch string) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM redeem_codes WHERE batch=$1 AND used_at IS NULL`, batch)
	return tag.RowsAffected(), err
}

// ========== 发信记录 ==========

const mailLockKey int64 = 7010942

const (
	MailPerIP10Minutes = 5
	MailPerIPDay       = 20
)

var (
	ErrMailIPLimit    = errors.New("当前网络发信过于频繁，请稍后再试")
	ErrMailDailyLimit = errors.New("今天的发信额度已经用完，请明天再试")
)

type MailReservation struct {
	Kind, Email, IP string
	UserID          int64
	Limit           int
	// 只有发送初始密码时填写，账号写入与发信记录一起提交。
	InitialPasswordHash string
}

// ReserveMail 在同一事务锁内检查全站和来源额度。只统计已预留的尝试，投递失败也计数。
func (s *Store) ReserveMail(ctx context.Context, req MailReservation) (int64, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, mailLockKey); err != nil {
		return 0, err
	}
	var total, ipDay, ipRecent int
	err = tx.QueryRow(ctx, `SELECT count(*),
		count(*) FILTER (WHERE ip=$1),
		count(*) FILTER (WHERE ip=$1 AND created_at >= statement_timestamp() - interval '10 minutes')
		FROM mail_log WHERE created_at >= statement_timestamp() - interval '24 hours'`, req.IP).Scan(&total, &ipDay, &ipRecent)
	if err != nil {
		return 0, err
	}
	if req.IP != "" && (ipRecent >= MailPerIP10Minutes || ipDay >= MailPerIPDay) {
		return 0, ErrMailIPLimit
	}
	if total >= req.Limit {
		return 0, ErrMailDailyLimit
	}
	if req.InitialPasswordHash != "" {
		if !account.IsGmail(req.Email) {
			return 0, account.ErrGmailOnly
		}
		// 仅允许给尚未登录的原账号重发初始密码，避免覆盖并发登录或换绑后的密码。
		err = tx.QueryRow(ctx, `INSERT INTO users(email,pass_hash) VALUES($1,$2)
			ON CONFLICT (email) DO UPDATE SET pass_hash=EXCLUDED.pass_hash
			WHERE users.id=$3 AND users.last_login_at IS NULL AND NOT users.disabled AND NOT users.demo
			RETURNING id`, NormEmail(req.Email), req.InitialPasswordHash, req.UserID).Scan(&req.UserID)
		if err != nil {
			return 0, err
		}
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO mail_log(kind,email,ip,user_id) VALUES($1,$2,$3,NULLIF($4,0)) RETURNING id`,
		req.Kind, NormEmail(req.Email), req.IP, req.UserID).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

func (s *Store) MailFailed(ctx context.Context, id int64, errMsg string) {
	_, _ = s.Pool.Exec(ctx, `UPDATE mail_log SET ok=false, error=$2 WHERE id=$1`, id, errMsg)
}

type MailStat struct {
	Kind      string
	Hour, Day int
	FailedDay int
}

// MailStats 是后台用的：各类邮件最近 1 小时、24 小时发了多少。
func (s *Store) MailStats(ctx context.Context) ([]MailStat, error) {
	rows, err := s.Pool.Query(ctx, `SELECT kind, count(*) FILTER (WHERE created_at > now()-interval '1 hour'), count(*), count(*) FILTER (WHERE NOT ok)
		FROM mail_log WHERE created_at > now()-interval '24 hours' GROUP BY kind ORDER BY 3 DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (MailStat, error) {
		var x MailStat
		err := r.Scan(&x.Kind, &x.Hour, &x.Day, &x.FailedDay)
		return x, err
	})
}

// MailCount 统计 since 之后某类邮件的数量；email、ip、uid 哪个非空就按哪个过滤（都空表示全站）。
func (s *Store) MailCount(ctx context.Context, kind, email, ip string, uid int64, since time.Time) (n int) {
	_ = s.Pool.QueryRow(ctx, `SELECT count(*) FROM mail_log WHERE created_at >= $1 AND ($2='' OR kind=$2)
		AND ($3='' OR email=$3) AND ($4='' OR ip=$4) AND ($5=0 OR user_id=$5)`, since, kind, NormEmail(email), ip, uid).Scan(&n)
	return n
}

// ========== 演示账号 ==========

// DemoEmail 是共享演示账号的邮箱（.invalid 域名，永远不会真的发信）。
const DemoEmail = "demo@pingoo.invalid"

// DemoUserID 返回演示账号的 ID；create 为 true 时没有就建一个（没有密码，只能从“看看演示”进入）。
func (s *Store) DemoUserID(ctx context.Context, create bool) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `SELECT id FROM users WHERE demo LIMIT 1`).Scan(&id)
	if err == nil || !create || !errors.Is(err, pgx.ErrNoRows) {
		return id, notFound(err)
	}
	err = s.Pool.QueryRow(ctx, `INSERT INTO users(email,demo) VALUES($1,true) ON CONFLICT (email) DO UPDATE SET demo=true RETURNING id`, DemoEmail).Scan(&id)
	return id, err
}
