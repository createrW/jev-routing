package support

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"jevrouting/internal/approval"
	"jevrouting/internal/explain"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/store"
)

// Action 是回答里可以点击的去处（控制台路由）。
type Action struct {
	Label string `json:"label"`
	Href  string `json:"href"`
}

// 控制台路由（U11 实现这些页面）。
const (
	hrefMyAI       = "#/me"
	hrefMyRequests = "#/me/requests"
	hrefRaise      = "#/me/requests?new=quota_increase"
	hrefNewKey     = "#/me/requests?new=new_key"
	hrefMyUsage    = "#/me"
)

// Answer 是机器人的一次回答。
type Answer struct {
	Intent Intent `json:"intent"`
	Text   string `json:"text"`
	// Answered 为 false 表示机器人答不了（或员工要求转人工），回答里同时提供转人工。
	Answered     bool     `json:"answered"`
	OfferHandoff bool     `json:"offer_handoff"`
	Actions      []Action `json:"actions"`
}

// LevelThreshold 是一档提额审批阈值（用来向员工说明需要几级审批）。
type LevelThreshold struct {
	UpToMicros *int64
	Levels     int
}

// AnswererConfig 是回答需要的数据来源。
type AnswererConfig struct {
	Store     *store.Store
	Ledger    *ledger.Ledger
	Approvals *approval.Engine
	Registry  *models.Registry
	Location  *time.Location
	// RaiseLevels 与 MaxRaiseDays 用来说明提额规则。
	RaiseLevels  []LevelThreshold
	MaxRaiseDays int
}

type langCtxKey struct{}

// WithLang attaches the UI language ("en" or "zh") to ctx for localized deterministic support answers.
func WithLang(ctx context.Context, lang string) context.Context {
	return context.WithValue(ctx, langCtxKey{}, lang)
}

// LangFromContext reads the language tag previously stored with WithLang, returning "" if unset.
func LangFromContext(ctx context.Context) string {
	v, _ := ctx.Value(langCtxKey{}).(string)
	return v
}

func isEnglish(ctx context.Context) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(LangFromContext(ctx))), "en")
}

// Answerer 用当前人员的系统数据回答问题。
type Answerer struct{ c AnswererConfig }

// NewAnswerer 创建回答器。
func NewAnswerer(c AnswererConfig) *Answerer {
	if c.Location == nil {
		c.Location = time.UTC
	}
	if c.MaxRaiseDays <= 0 {
		c.MaxRaiseDays = 30
	}
	return &Answerer{c: c}
}

var levelNames = map[int]string{1: "团队负责人", 2: "部门负责人", 3: "企业管理层"}
var levelNamesEN = map[int]string{1: "Team Lead", 2: "Department Head", 3: "Executive"}

func (a *Answerer) local(t time.Time) string { return t.In(a.c.Location).Format("01-02 15:04") }

// Answer 识别意图并作答。数据只取当前人员自己的；别人的请求一律回答“找不到”，不泄露是否存在。
func (a *Answerer) Answer(ctx context.Context, p store.Principal, question string) (Answer, error) {
	en := isEnglish(ctx)
	intent, requestID := Classify(question)
	ans := Answer{Intent: intent, Answered: true, Actions: []Action{}}
	var err error
	switch intent {
	case IntentGreeting:
		if en {
			ans.Text = "Hello! Ask me about your remaining daily quota, why a request was rejected, how to request a quota raise or new key, approval status, or recent usage."
		} else {
			ans.Text = "你好！我可以帮你查今天的额度、解释请求为什么被拒、说明怎么提额或申请新 Key、查看申请进度和近期用量。直接用一句话问我就行。"
		}
	case IntentQuotaToday:
		err = a.quota(ctx, p, &ans)
	case IntentWhyRejected:
		err = a.whyRejected(ctx, p, requestID, &ans)
	case IntentHowRaise:
		a.howRaise(ctx, &ans)
	case IntentRequestStatus:
		err = a.requestStatus(ctx, p, &ans)
	case IntentViewKey:
		err = a.viewKey(ctx, p, &ans)
	case IntentNewKey:
		if en {
			ans.Text = "Submit a New Key application under My Requests: pick the allowed model scope, validity (1–30 days), and purpose. Once your Team Lead approves, the key auto-provisions under My AI. All your keys share the same daily quota."
			ans.Actions = append(ans.Actions, Action{Label: "Request New Key", Href: hrefNewKey})
		} else {
			ans.Text = "需要额外的 Key 时，在“我的申请”里提交新 Key 申请：选择模型范围、有效期（1–30 天）并写明用途，团队负责人审批通过后自动签发，" +
				"然后在“我的 AI”里查看和复制。注意：你名下所有 Key 共用每天的额度，申请新 Key 不会增加额度。"
			ans.Actions = append(ans.Actions, Action{Label: "申请新 Key", Href: hrefNewKey})
		}
	case IntentModels:
		a.models(ctx, &ans)
	case IntentUsage:
		err = a.usage(ctx, p, &ans)
	case IntentHandoff:
		ans.Answered, ans.OfferHandoff = false, true
		if en {
			ans.Text = "Sure. Click \"Escalate to Human\" to route this conversation to an Enterprise AI Admin (handled offline via your ticket system)."
		} else {
			ans.Text = "好的。点“转人工”把这次对话交给 AI 管理员处理（处理在公司的工单系统里进行，结果会通过工单通知你）。"
		}
	default:
		ans.Answered, ans.OfferHandoff = false, true
		if en {
			ans.Text = "I cannot answer that directly. I cover remaining daily quota, rejected requests, quota increases, approval progress, viewing or requesting keys, available models/pricing, and recent usage. You can also click \"Escalate to Human\" for an AI Admin."
		} else {
			ans.Text = "这个问题我还答不了。我能回答：今天的额度、请求为什么被拒、怎么提额、申请进度、怎么查看 Key、怎么申请新 Key、" +
				"可用模型与价格、近期用量。也可以点“转人工”，由 AI 管理员处理。"
		}
	}
	if err != nil {
		return Answer{}, err
	}
	return ans, nil
}

func (a *Answerer) quota(ctx context.Context, p store.Principal, ans *Answer) error {
	en := isEnglish(ctx)
	if !p.IsAIUser() {
		if en {
			ans.Text = "You do not belong to a department, so you have no managed daily quota."
		} else {
			ans.Text = "你不属于任何部门，没有个人的 AI 额度。"
		}
		return nil
	}
	q, err := a.c.Ledger.TodayQuota(ctx, p.ID)
	if err != nil {
		return err
	}
	if en {
		limit := "limit " + explain.USD(q.LimitMicros)
		if q.ExtraMicros > 0 {
			limit += fmt.Sprintf(" (base %s + temporary boost %s)", explain.USD(q.BaseMicros), explain.USD(q.ExtraMicros))
		}
		ans.Text = fmt.Sprintf("Today's (%s) quota %s: settled %s, in-flight held %s, remaining %s. Quota resets at %s (%s).", q.Day, limit,
			explain.USD(q.SettledMicros), explain.USD(q.HeldMicros), explain.USD(q.RemainingMicros), a.local(q.ResetAt), a.c.Location)
		if p.AISuspended {
			ans.Text += " Note: your AI access is currently suspended; contact an AI Admin."
		}
		ans.Actions = append(ans.Actions, Action{Label: "Open My AI", Href: hrefMyAI}, Action{Label: "Request Quota Boost", Href: hrefRaise})
		return nil
	}
	limit := "上限 " + explain.USD(q.LimitMicros)
	if q.ExtraMicros > 0 {
		limit += fmt.Sprintf("（基础 %s + 临时提额 %s）", explain.USD(q.BaseMicros), explain.USD(q.ExtraMicros))
	}
	ans.Text = fmt.Sprintf("今天（%s）的额度%s，已用 %s，在途冻结 %s，还剩 %s。额度在 %s（%s）刷新。", q.Day, limit,
		explain.USD(q.SettledMicros), explain.USD(q.HeldMicros), explain.USD(q.RemainingMicros), a.local(q.ResetAt), a.c.Location)
	if p.AISuspended {
		ans.Text += "注意：你的 AI 使用权目前被停用，请联系 AI 管理员。"
	}
	ans.Actions = append(ans.Actions, Action{Label: "查看我的 AI", Href: hrefMyAI}, Action{Label: "提交提额申请", Href: hrefRaise})
	return nil
}

func (a *Answerer) whyRejected(ctx context.Context, p store.Principal, requestID string, ans *Answer) error {
	en := isEnglish(ctx)
	q := `SELECT jev_request_id, received_at, decision, coalesce(reject_code, ''), coalesce(target_model, ''), coalesce(served_model, ''),
		coalesce(attempts_count, 0), coalesce(settlement_state, ''), coalesce(route_source, ''), coalesce(cost_micros, 0)
		FROM request_traces WHERE principal_id = ?`
	args := []any{p.ID}
	if requestID != "" {
		q += ` AND jev_request_id = ?`
		args = append(args, requestID)
	} else {
		q += ` AND decision = 'rejected' AND received_at >= ? ORDER BY received_at DESC LIMIT 1`
		args = append(args, store.Millis(a.c.Store.Now().Add(-7*24*time.Hour)))
	}
	var f explain.Facts
	var id string
	var received int64
	err := a.c.Store.R.QueryRowContext(ctx, q, args...).Scan(&id, &received, &f.Decision, &f.RejectCode, &f.TargetModel, &f.ServedModel,
		&f.AttemptsCount, &f.SettlementState, &f.RouteSource, &f.CostMicros)
	if errors.Is(err, sql.ErrNoRows) {
		if en {
			if requestID != "" {
				ans.Text = "Request not found: either it does not exist or it does not belong to you. Check the x-jev-request-id response header."
			} else {
				ans.Text = "No rejected requests found in the past 7 days. Paste an x-jev-request-id header if you want me to inspect a specific failure."
			}
		} else {
			if requestID != "" {
				ans.Text = "找不到这个请求：它不存在，或者不是你发出的请求。请确认请求 ID（响应头里的 x-jev-request-id）。"
			} else {
				ans.Text = "最近 7 天没有找到你被拒绝的请求。如果调用报错，请把响应头里的 x-jev-request-id 发给我，我帮你查具体原因。"
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	f.Location = a.c.Location
	f.ResetAt, _ = a.c.Ledger.ResetAt(a.c.Ledger.QuotaDay(store.FromMillis(received)))
	lang := "zh"
	if en {
		lang = "en"
	}
	e := explain.RequestLang(f, lang)
	when := a.local(store.FromMillis(received))
	switch {
	case e.Category == explain.CategoryQuotaExhausted:
		if en {
			text := fmt.Sprintf("Your request at %s was rejected because today's daily quota was exhausted.", when)
			if quota, err := a.c.Ledger.TodayQuota(ctx, p.ID); err == nil {
				text += fmt.Sprintf(" Today: settled %s, limit %s, in-flight held %s.", explain.USD(quota.SettledMicros), explain.USD(quota.LimitMicros), explain.USD(quota.HeldMicros))
			}
			text += fmt.Sprintf(" Quota resets at %s (%s); you can request a temporary quota boost if urgent.", a.local(f.ResetAt), a.c.Location)
			ans.Text = text
			ans.Actions = append(ans.Actions, Action{Label: "Request Quota Boost", Href: hrefRaise})
		} else {
			text := fmt.Sprintf("你 %s 的请求被拒，原因：今天的额度已经不够用了。", when)
			if quota, err := a.c.Ledger.TodayQuota(ctx, p.ID); err == nil {
				text += fmt.Sprintf("今天已用 %s，上限 %s，在途冻结 %s。", explain.USD(quota.SettledMicros), explain.USD(quota.LimitMicros), explain.USD(quota.HeldMicros))
			}
			text += fmt.Sprintf("额度在 %s（%s）刷新；急需更多额度可以提交提额申请。", a.local(f.ResetAt), a.c.Location)
			ans.Text = text
			ans.Actions = append(ans.Actions, Action{Label: "提交提额申请", Href: hrefRaise})
		}
	case f.Decision == "rejected":
		if en {
			ans.Text = fmt.Sprintf("Your request at %s was rejected (%s). %s", when, e.Title, e.Text)
		} else {
			ans.Text = fmt.Sprintf("你 %s 的请求被拒，原因：%s。%s", when, e.Title, e.Text)
		}
	default:
		if en {
			ans.Text = fmt.Sprintf("This request (%s) was admitted: %s", when, e.Text)
		} else {
			ans.Text = fmt.Sprintf("这个请求（%s）没有被拒绝：%s", when, e.Text)
		}
	}
	if en {
		ans.Actions = append(ans.Actions, Action{Label: "View Request Trace", Href: "#/requests/" + id})
	} else {
		ans.Actions = append(ans.Actions, Action{Label: "查看请求详情", Href: "#/requests/" + id})
	}
	return nil
}

func (a *Answerer) howRaise(ctx context.Context, ans *Answer) {
	en := isEnglish(ctx)
	var parts []string
	prev := int64(0)
	for _, th := range a.c.RaiseLevels {
		chain := ""
		for l := 1; l <= th.Levels; l++ {
			if chain != "" {
				chain += " → "
			}
			if en {
				chain += levelNamesEN[l]
			} else {
				chain += levelNames[l]
			}
		}
		if th.UpToMicros != nil {
			if en {
				parts = append(parts, fmt.Sprintf("up to %s requires %s", explain.USD(*th.UpToMicros), chain))
			} else {
				parts = append(parts, fmt.Sprintf("总额 %s 以内由%s审批", explain.USD(*th.UpToMicros), chain))
			}
			prev = *th.UpToMicros
		} else {
			if en {
				parts = append(parts, fmt.Sprintf("over %s requires %s", explain.USD(prev), chain))
			} else {
				parts = append(parts, fmt.Sprintf("超过 %s 由%s逐级审批", explain.USD(prev), chain))
			}
		}
	}
	if en {
		rules := "routed by total boost size"
		if len(parts) > 0 {
			rules = strings.Join(parts, "; ")
		}
		base := ""
		if a.c.Ledger != nil {
			base = ", reverting automatically to " + explain.USD(a.c.Ledger.Quota().DailyBaseMicros) + "/day afterward"
		}
		ans.Text = fmt.Sprintf("Go to My Requests and submit a quota boost specifying daily extra USD, duration (1–%d days), and reason. Total boost = extra/day × days (%s). "+
			"It takes effect immediately once the final tier approves%s. Higher-role applicants skip their own tier automatically.", a.c.MaxRaiseDays, rules, base)
		ans.Actions = append(ans.Actions, Action{Label: "Request Quota Boost", Href: hrefRaise})
		return
	}
	rules := "按金额逐级审批"
	if len(parts) > 0 {
		rules = strings.Join(parts, "，")
	}
	base := ""
	if a.c.Ledger != nil {
		base = "，到期后自动恢复为每天 " + explain.USD(a.c.Ledger.Quota().DailyBaseMicros)
	}
	ans.Text = fmt.Sprintf("在“我的申请”里提交提额申请：填写每天增加多少、持续几天（1–%d 天）和理由。提额总额 = 每天增加额 × 天数；%s。"+
		"最后一级通过后立即生效（今天的额度马上提高）%s。你自己是团队负责人或部门负责人时，申请会交给更高一级。", a.c.MaxRaiseDays, rules, base)
	ans.Actions = append(ans.Actions, Action{Label: "提交提额申请", Href: hrefRaise})
}

var statusNames = map[string]string{approval.StatusPending: "审批中", approval.StatusApproved: "已通过", approval.StatusRejected: "已驳回",
	approval.StatusCancelled: "已撤回"}
var statusNamesEN = map[string]string{approval.StatusPending: "pending", approval.StatusApproved: "approved", approval.StatusRejected: "rejected",
	approval.StatusCancelled: "cancelled"}

func describeRequest(r *approval.Request, en bool) string {
	if en {
		what := "New Key request"
		if r.Kind == approval.KindQuotaIncrease {
			what = "Quota boost (" + explain.USD(r.AmountMicros) + " total)"
		}
		var steps []string
		for _, s := range r.Steps {
			state := "pending"
			switch s.Decision {
			case approval.DecisionApprove:
				state = "approved"
			case approval.DecisionReject:
				state = "rejected"
				if s.Comment != "" {
					state += " (" + s.Comment + ")"
				}
			default:
				if r.Status != approval.StatusPending {
					state = "skipped"
				} else if s.No != r.CurrentStep {
					state = "waiting"
				}
			}
			steps = append(steps, fmt.Sprintf("Step %d %s: %s", s.No+1, levelNamesEN[s.Level], state))
		}
		return fmt.Sprintf("%s — %s; %s", what, statusNamesEN[r.Status], strings.Join(steps, ", "))
	}
	what := "新 Key 申请"
	if r.Kind == approval.KindQuotaIncrease {
		what = "提额申请（总额 " + explain.USD(r.AmountMicros) + "）"
	}
	var steps []string
	for _, s := range r.Steps {
		state := "待处理"
		switch s.Decision {
		case approval.DecisionApprove:
			state = "已通过"
		case approval.DecisionReject:
			state = "已驳回"
			if s.Comment != "" {
				state += "（" + s.Comment + "）"
			}
		default:
			if r.Status != approval.StatusPending {
				state = "未处理"
			} else if s.No != r.CurrentStep {
				state = "等待前一级"
			}
		}
		steps = append(steps, fmt.Sprintf("第 %d 级 %s：%s", s.No+1, levelNames[s.Level], state))
	}
	return fmt.Sprintf("%s，%s；%s", what, statusNames[r.Status], strings.Join(steps, "，"))
}

func (a *Answerer) requestStatus(ctx context.Context, p store.Principal, ans *Answer) error {
	en := isEnglish(ctx)
	list, err := a.c.Approvals.ListMine(ctx, p.ID, "", 3)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		if en {
			ans.Text = "You have not submitted any approval requests yet. Request a quota boost or extra key under My Requests."
			ans.Actions = append(ans.Actions, Action{Label: "My Requests", Href: hrefMyRequests})
		} else {
			ans.Text = "你还没有提交过申请。额度不够时可以提交提额申请，需要额外的 Key 时可以提交新 Key 申请。"
			ans.Actions = append(ans.Actions, Action{Label: "我的申请", Href: hrefMyRequests})
		}
		return nil
	}
	lines := make([]string, 0, len(list))
	for i, r := range list {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, describeRequest(r, en)))
	}
	if en {
		ans.Text = "Your recent requests:\n" + strings.Join(lines, "\n")
		ans.Actions = append(ans.Actions, Action{Label: "My Requests", Href: hrefMyRequests})
	} else {
		ans.Text = "你最近的申请：\n" + strings.Join(lines, "\n")
		ans.Actions = append(ans.Actions, Action{Label: "我的申请", Href: hrefMyRequests})
	}
	return nil
}

func (a *Answerer) viewKey(ctx context.Context, p store.Principal, ans *Answer) error {
	en := isEnglish(ctx)
	rows, err := a.c.Store.R.QueryContext(ctx, `SELECT kind, status, coalesce(key_prefix, '') FROM grants WHERE principal_id = ? AND status IN ('issuing', 'active')
		ORDER BY created_at`, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var kind, status, prefix string
		if err := rows.Scan(&kind, &status, &prefix); err != nil {
			return err
		}
		name := "默认 Key"
		if en {
			name = "Default key"
			if kind == "applied" {
				name = "Approved key"
			}
			if status == "issuing" {
				keys = append(keys, name+" (provisioning)")
			} else {
				keys = append(keys, fmt.Sprintf("%s (%s…)", name, prefix))
			}
			continue
		}
		if kind == "applied" {
			name = "申请所得的 Key"
		}
		if status == "issuing" {
			keys = append(keys, name+"（正在签发）")
		} else {
			keys = append(keys, fmt.Sprintf("%s（%s…）", name, prefix))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if en {
		switch {
		case p.AISuspended:
			ans.Text = "Your AI access is suspended; no keys are active. Contact an AI Admin."
		case len(keys) == 0:
			ans.Text = "No active keys found yet. Department members auto-provision a default key within seconds; escalate if missing."
			ans.OfferHandoff = true
		default:
			ans.Text = "You can reveal and copy keys under My AI (every reveal is audited). Active keys: " + strings.Join(keys, ", ") + "."
		}
		ans.Actions = append(ans.Actions, Action{Label: "Open My AI", Href: hrefMyAI})
		return nil
	}
	switch {
	case p.AISuspended:
		ans.Text = "你的 AI 使用权目前被停用，名下没有可用的 Key。请联系 AI 管理员。"
	case len(keys) == 0:
		ans.Text = "你现在没有可用的 Key。属于部门的员工会自动获得默认 Key，通常在加入后几秒内签发；如果一直没有，请转人工。"
		ans.OfferHandoff = true
	default:
		ans.Text = "在“我的 AI”页面可以随时查看和复制你的 Key，次数不限，每次查看都会记录。你现在的 Key：" + strings.Join(keys, "、") + "。"
	}
	ans.Actions = append(ans.Actions, Action{Label: "查看我的 AI", Href: hrefMyAI})
	return nil
}

var tierNames = map[models.Tier]string{models.TierCheap: "便宜档", models.TierStd: "标准档", models.TierStrong: "强档"}
var tierNamesEN = map[models.Tier]string{models.TierCheap: "cheap", models.TierStd: "std", models.TierStrong: "strong"}

func (a *Answerer) models(ctx context.Context, ans *Answer) {
	en := isEnglish(ctx)
	var lines []string
	for _, m := range a.c.Registry.Models() {
		if en {
			lines = append(lines, fmt.Sprintf("%s (%s tier, %s/MTok input, %s/MTok output)", m.ID, tierNamesEN[m.Tier],
				explain.USD(m.Price.InputMicroUSDPerMTok), explain.USD(m.Price.OutputMicroUSDPerMTok)))
		} else {
			lines = append(lines, fmt.Sprintf("%s（%s，输入 %s / 百万 token，输出 %s / 百万 token）", m.ID, tierNames[m.Tier],
				explain.USD(m.Price.InputMicroUSDPerMTok), explain.USD(m.Price.OutputMicroUSDPerMTok)))
		}
	}
	if en {
		ans.Text = "Available models: " + strings.Join(lines, "; ") + ". Use model=auto to route by task complexity and downgrade automatically if quota is tight."
	} else {
		ans.Text = "可用模型：" + strings.Join(lines, "；") + "。用 model=auto 时网关按任务难度自动选择，额度紧张时会降到更便宜的档位。"
	}
}

func (a *Answerer) usage(ctx context.Context, p store.Principal, ans *Answer) error {
	en := isEnglish(ctx)
	if !p.IsAIUser() {
		if en {
			ans.Text = "You do not belong to a department, so you have no managed AI usage."
		} else {
			ans.Text = "你不属于任何部门，没有个人的 AI 用量。"
		}
		return nil
	}
	to := a.c.Ledger.Today()
	from, err := a.c.Ledger.AddDays(to, -6)
	if err != nil {
		return err
	}
	days, err := a.c.Ledger.DailyUsage(ctx, p.ID, from, to)
	if err != nil {
		return err
	}
	var total int64
	for _, d := range days {
		total += d.SettledMicros
	}
	today := days[len(days)-1]
	if en {
		ans.Text = fmt.Sprintf("Last 7 days (%s to %s): total settled %s (daily avg %s). Today: settled %s, in-flight held %s.", from, to, explain.USD(total),
			explain.USD(total/int64(len(days))), explain.USD(today.SettledMicros), explain.USD(today.HeldMicros))
		ans.Actions = append(ans.Actions, Action{Label: "Open My AI", Href: hrefMyUsage})
	} else {
		ans.Text = fmt.Sprintf("最近 7 天（%s 至 %s）你一共用了 %s，日均 %s；今天已用 %s，在途冻结 %s。", from, to, explain.USD(total),
			explain.USD(total/int64(len(days))), explain.USD(today.SettledMicros), explain.USD(today.HeldMicros))
		ans.Actions = append(ans.Actions, Action{Label: "查看我的 AI", Href: hrefMyUsage})
	}
	return nil
}
