// Package config 加载并严格校验 jevgw 的运行时配置（config/jev.yaml）。
//
// 配置中不出现任何 token 或密钥；dev 模式只来自环境变量（KTD11）。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	// 内嵌时区数据库：精简容器镜像（Debian 12 起基础镜像不带 tzdata）里也能解析 org.timezone，
	// 企业时区决定每日额度的刷新时刻，解析失败会让网关拒绝启动。
	_ "time/tzdata"
	// 内嵌时区数据库：容器的精简镜像可能没有 /usr/share/zoneinfo，企业时区仍能解析（计划 003 的 KTD2）。
	_ "time/tzdata"

	"go.yaml.in/yaml/v3"

	"jevrouting/internal/models"
)

// Duration 是可以从 "800ms"、"10m" 这类字符串解析的时长。
type Duration time.Duration

// D 返回 time.Duration。
func (d Duration) D() time.Duration { return time.Duration(d) }

// MarshalYAML 把 Duration 序列化为 Go 时长字符串，保证配置修改后仍可被 config.Load 严格解码。
func (d Duration) MarshalYAML() (any, error) { return d.D().String(), nil }

// UnmarshalYAML 解析 Go 时长字符串。
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return fmt.Errorf("line %d: duration must be a string such as \"800ms\"", n.Line)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q: %v", n.Line, s, err)
	}
	*d = Duration(v)
	return nil
}

// Role 是 principal 的角色（计划 003 的 KTD3）。
type Role string

// 角色取值。
const (
	RoleEmployee  Role = "employee"
	RoleTeamLead  Role = "team_lead"
	RoleDeptHead  Role = "dept_head"
	RoleExecutive Role = "executive"
	RoleAIAdmin   Role = "ai_admin"
	RoleDeveloper Role = "developer"
	RoleFinance   Role = "finance"
	RoleAdmin     Role = "admin"
)

// legacyRoles 是 v0.2 的角色名与它们的新名字；出现时给出改名提示。
var legacyRoles = map[Role]Role{"engineer": RoleEmployee, "manager": RoleDeptHead, "ops": RoleAIAdmin}

// Config 是运行时配置。
type Config struct {
	Org          Org          `yaml:"org"`
	Departments  []Department `yaml:"departments"`
	Principals   []Principal  `yaml:"principals"`
	Policy       Policy       `yaml:"policy"`
	Quota        Quota        `yaml:"quota"`
	Approvals    Approvals    `yaml:"approvals"`
	Provisioning Provisioning `yaml:"provisioning"`
	Support      Support      `yaml:"support"`
	Router       Router       `yaml:"router"`
	Jev          Jev          `yaml:"jev"`
	Reconcile    Reconcile    `yaml:"reconcile"`
	Security     Security     `yaml:"security"`

	location *time.Location
}

// Security 是网络安全出口配置。
type Security struct {
	// AllowedPrivateCIDRs 是管理员允许 BYOK 自部署连接访问的私有网段或回环地址白名单；
	// 仅由管理员配置控制，普通用户无法绕过，云元数据与链路本地段永久禁止。
	AllowedPrivateCIDRs []string `yaml:"allowed_private_cidrs"`
}

// Org 是企业级设置。
type Org struct {
	// Timezone 是企业时区（IANA 名称）：每日额度在这个时区的 0 点刷新，用量按这个时区的日期汇总（KTD2）。
	Timezone string `yaml:"timezone"`
}

// Department 是部门。
type Department struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// BudgetLimitMicroUSD 是部门预算上限（可选）；为空表示不限。上限只约束创建该上限之后准入的请求。
	BudgetLimitMicroUSD *int64 `yaml:"budget_limit_micro_usd"`
	// Teams 是部门下设的团队（KTD14）。
	Teams []Team `yaml:"teams"`
}

// Team 是团队；团队的一级审批人是该团队的 team_lead。
type Team struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
}

// Principal 是可以登录控制面的身份（不含 token）。属于部门的人是 AI 用户：自动获得 Key 与每日额度。
type Principal struct {
	ID         string `yaml:"id"`
	Name       string `yaml:"name"`
	Role       Role   `yaml:"role"`
	Department string `yaml:"department"`
	Team       string `yaml:"team"`
}

// Quota 是每人每天的 AI 额度（KTD1、KTD4）。没有关闭开关：默认 Key 的授权账户不设上限，每日额度是按人封顶的唯一手段。
type Quota struct {
	// DailyBaseMicroUSD 是每人每天的基础额度。
	DailyBaseMicroUSD int64 `yaml:"daily_base_micro_usd"`
	// MaxExtraPerDayMicroUSD 是单人每天的有效临时提额合计上限。
	MaxExtraPerDayMicroUSD int64 `yaml:"max_extra_per_day_micro_usd"`
	// MaxRaiseDays 是单次提额最长覆盖的天数。
	MaxRaiseDays int `yaml:"max_raise_days"`
}

// Approvals 是分级审批策略（KTD7）。
type Approvals struct {
	// QuotaIncreaseLevels 按提额总额（每天增加额 × 天数）给出需要的审批层数，按金额升序；最后一档不写上限。
	QuotaIncreaseLevels []LevelThreshold `yaml:"quota_increase_levels"`
	// NewKeyLevels 是新 Key 申请需要的审批层数。
	NewKeyLevels int `yaml:"new_key_levels"`
	// MaxPendingPerPrincipal 是每人同时处于审批中的申请数上限。
	MaxPendingPerPrincipal int `yaml:"max_pending_per_principal"`
}

// LevelThreshold 是一档审批阈值：金额不超过 UpToMicroUSD 时需要 Levels 层；UpToMicroUSD 为空表示不设上限。
type LevelThreshold struct {
	UpToMicroUSD *int64 `yaml:"up_to_micro_usd"`
	Levels       int    `yaml:"levels"`
}

// Provisioning 是默认 Key 的自动开通策略（KTD5）。
type Provisioning struct {
	// DefaultKeyValidity 是默认 Key 的有效期；到期后自动换发。
	DefaultKeyValidity Duration `yaml:"default_key_validity"`
	// DefaultModels 是默认 Key 的模型范围；为空表示注册表中全部启用的模型（启动时解析并校验）。
	DefaultModels []string `yaml:"default_models"`
	// DefaultBudgetPolicy 是默认 Key 在额度不足时是否降档：downgrade 或 reject。
	DefaultBudgetPolicy string `yaml:"default_budget_policy"`
}

// Support 是问答机器人的设置（KTD12）。
type Support struct {
	// MessageRetentionDays 是问答消息的保留天数，超期的在清扫周期里删除。
	MessageRetentionDays int `yaml:"message_retention_days"`
}

// Policy 是签发与路由策略。
type Policy struct {
	DefaultMaxOutputTokens int   `yaml:"default_max_output_tokens"`
	MaxFallbacks           int   `yaml:"max_fallbacks"`
	MaxGrantBudgetMicroUSD int64 `yaml:"max_grant_budget_micro_usd"`
	// MaxInFlightPerGrant 是每个 grant 同时进行的请求数上限；0 表示不限。
	MaxInFlightPerGrant int      `yaml:"max_in_flight_per_grant"`
	MaxGrantValidity    Duration `yaml:"max_grant_validity"`
	DefaultBudgetPolicy string   `yaml:"default_budget_policy"`
	// CapabilityFloor 开启能力下限：期望档位及以下没有可服务的模型时，升到 Key 范围内可服务的最低档位。
	CapabilityFloor bool `yaml:"capability_floor"`
}

// Router 是路由策略与静态规则。
type Router struct {
	DefaultStrategy   string       `yaml:"default_strategy"`
	StaticDefaultTier string       `yaml:"static_default_tier"`
	StaticRules       []StaticRule `yaml:"static_rules"`
}

// StaticRule 是一条静态路由规则；所有已设置的条件都满足时命中。
type StaticRule struct {
	Name            string   `yaml:"name"`
	HasTools        *bool    `yaml:"has_tools"`
	KeywordsAny     []string `yaml:"keywords_any"`
	MinPromptTokens int64    `yaml:"min_prompt_tokens"`
	Tier            string   `yaml:"tier"`
}

// Jev 是 Jev 分类器配置（KTD8）。
type Jev struct {
	Mode                      string            `yaml:"mode"`
	BaseURL                   string            `yaml:"base_url"`
	Model                     string            `yaml:"model"`
	Deadline                  Duration          `yaml:"deadline"`
	ProbabilityThreshold      float64           `yaml:"probability_threshold"`
	MaxStateChars             int               `yaml:"max_state_chars"`
	SendContent               bool              `yaml:"send_content"`
	HostAllowlist             []string          `yaml:"host_allowlist"`
	ComplexityStrongThreshold int               `yaml:"complexity_strong_threshold"`
	DisableComplexityUpgrade  bool              `yaml:"disable_complexity_upgrade"`
	InputMicroUSDPerMTok      int64             `yaml:"input_micro_usd_per_mtok"`
	TaskTierMap               map[string]string `yaml:"task_tier_map"`
	Breaker                   Breaker           `yaml:"breaker"`
	MaxConcurrency            int               `yaml:"max_concurrency"`
}

// Breaker 是 Jev 熔断参数。
type Breaker struct {
	FailureThreshold int      `yaml:"failure_threshold"`
	Cooldown         Duration `yaml:"cooldown"`
}

// Reconcile 是对账与清扫参数（KTD6）。
type Reconcile struct {
	GracePeriod            Duration `yaml:"grace_period"`
	TailAllowanceTokens    int64    `yaml:"tail_allowance_tokens"`
	ProviderRequestTimeout Duration `yaml:"provider_request_timeout"`
	StreamIdleTimeout      Duration `yaml:"stream_idle_timeout"`
	MaxStreamDuration      Duration `yaml:"max_stream_duration"`
	SweepInterval          Duration `yaml:"sweep_interval"`
}

// JevTaskTypes 是 Jev task_type 问题的全部选项（KTD8）。
var JevTaskTypes = []string{"chitchat", "simple_qa", "rewrite_summarize", "extraction", "coding", "complex_reasoning"}

// Defaults 返回默认配置；文件中未出现的键保持默认值。
func Defaults() Config {
	return Config{
		Policy: Policy{
			DefaultMaxOutputTokens: 1024,
			MaxFallbacks:           2,
			MaxGrantBudgetMicroUSD: 50_000_000,
			MaxGrantValidity:       Duration(720 * time.Hour),
			DefaultBudgetPolicy:    "downgrade",
			MaxInFlightPerGrant:    16,
			CapabilityFloor:        true,
		},
		Quota: Quota{
			DailyBaseMicroUSD:      25_000_000,
			MaxExtraPerDayMicroUSD: 200_000_000,
			MaxRaiseDays:           30,
		},
		Approvals: Approvals{
			QuotaIncreaseLevels: []LevelThreshold{
				{UpToMicroUSD: ptr(int64(100_000_000)), Levels: 1},
				{UpToMicroUSD: ptr(int64(500_000_000)), Levels: 2},
				{Levels: 3},
			},
			NewKeyLevels:           1,
			MaxPendingPerPrincipal: 5,
		},
		Provisioning: Provisioning{
			DefaultKeyValidity:  Duration(365 * 24 * time.Hour),
			DefaultBudgetPolicy: "downgrade",
		},
		Support: Support{MessageRetentionDays: 90},
		Org:     Org{Timezone: "Asia/Shanghai"},
		Router:  Router{DefaultStrategy: "jev", StaticDefaultTier: "cheap"},
		Jev: Jev{
			Mode:                      "mock",
			BaseURL:                   "https://api.typesafe.ai",
			Model:                     "jev-1.14.0",
			Deadline:                  Duration(800 * time.Millisecond),
			ProbabilityThreshold:      0.6,
			MaxStateChars:             4000,
			HostAllowlist:             []string{"api.typesafe.ai"},
			ComplexityStrongThreshold: 3,
			InputMicroUSDPerMTok:      42_000,
			TaskTierMap: map[string]string{
				"chitchat": "cheap", "simple_qa": "cheap", "rewrite_summarize": "cheap",
				"extraction": "std", "coding": "std", "complex_reasoning": "strong",
			},
			Breaker:        Breaker{FailureThreshold: 5, Cooldown: Duration(30 * time.Second)},
			MaxConcurrency: 32,
		},
		Reconcile: Reconcile{
			GracePeriod:            Duration(10 * time.Minute),
			TailAllowanceTokens:    512,
			ProviderRequestTimeout: Duration(120 * time.Second),
			StreamIdleTimeout:      Duration(60 * time.Second),
			MaxStreamDuration:      Duration(10 * time.Minute),
			SweepInterval:          Duration(time.Minute),
		},
	}
}

// Load 读取、解析并校验配置文件。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse 在默认值之上解析配置并校验；未知键一律拒绝。
func Parse(data []byte) (*Config, error) {
	cfg := Defaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty config")
		}
		return nil, fmt.Errorf("decode: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	// principal id 会成为环境变量 JEV_TOKEN_<ID> 的后缀，只允许小写字母、数字与下划线。
	principalIDRe  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	departmentIDRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	validRoles     = map[Role]bool{RoleEmployee: true, RoleTeamLead: true, RoleDeptHead: true, RoleExecutive: true,
		RoleAIAdmin: true, RoleDeveloper: true, RoleFinance: true, RoleAdmin: true}
	validStrategy = map[string]bool{"jev": true, "static": true, "fixed_cheap": true, "fixed_strong": true}
	validJevMode  = map[string]bool{"mock": true, "real": true, "off": true}
)

// Validate 校验配置并收集全部错误。
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	positive := func(name string, d Duration) {
		if d <= 0 {
			add("%s must be a positive duration", name)
		}
	}
	bounded := func(name string, d Duration, limit time.Duration) {
		if d.D() > limit {
			add("%s must not exceed %s", name, limit)
		}
	}

	if c.Org.Timezone == "" {
		add("org.timezone must not be empty")
	} else if loc, err := time.LoadLocation(c.Org.Timezone); err != nil {
		add("org.timezone %q is not a valid IANA time zone: %v", c.Org.Timezone, err)
	} else {
		c.location = loc
	}

	depts := map[string]bool{}
	teamDept := map[string]string{}
	for i, d := range c.Departments {
		where := fmt.Sprintf("departments[%d] (%s)", i, d.ID)
		if !departmentIDRe.MatchString(d.ID) {
			add("%s: invalid id (want lowercase letters, digits, '_' or '-')", where)
		}
		if depts[d.ID] {
			add("%s: duplicate department id %s", where, d.ID)
		}
		depts[d.ID] = true
		if d.BudgetLimitMicroUSD != nil && (*d.BudgetLimitMicroUSD < 0 || *d.BudgetLimitMicroUSD > maxMoneyMicroUSD) {
			add("%s: budget_limit_micro_usd must be within [0,%d]", where, maxMoneyMicroUSD)
		}
		for j, t := range d.Teams {
			twhere := fmt.Sprintf("%s.teams[%d] (%s)", where, j, t.ID)
			if !departmentIDRe.MatchString(t.ID) {
				add("%s: invalid id (want lowercase letters, digits, '_' or '-')", twhere)
			}
			if _, dup := teamDept[t.ID]; dup {
				add("%s: duplicate team id %s (team ids are unique across departments)", twhere, t.ID)
			}
			teamDept[t.ID] = d.ID
		}
	}

	principals := map[string]bool{}
	for i, p := range c.Principals {
		where := fmt.Sprintf("principals[%d] (%s)", i, p.ID)
		if !principalIDRe.MatchString(p.ID) {
			add("%s: invalid id %q (want ^[a-z][a-z0-9_]{0,31}$, used in JEV_TOKEN_<ID>)", where, p.ID)
		}
		if principals[p.ID] {
			add("%s: duplicate principal id %s", where, p.ID)
		}
		principals[p.ID] = true
		if renamed, ok := legacyRoles[p.Role]; ok {
			add("%s: role %q was renamed in v0.3; use %q", where, p.Role, renamed)
			continue
		}
		if !validRoles[p.Role] {
			add("%s: invalid role %q (want employee, team_lead, dept_head, executive, ai_admin, developer, finance or admin)", where, p.Role)
			continue
		}
		switch {
		case p.Department == "" && (p.Role == RoleEmployee || p.Role == RoleTeamLead || p.Role == RoleDeptHead):
			add("%s: role %s requires a department", where, p.Role)
		case p.Department != "" && p.Role == RoleExecutive:
			add("%s: role executive must not belong to a department (executives approve the third level for everyone)", where)
		case p.Department != "" && !depts[p.Department]:
			add("%s: unknown department %q", where, p.Department)
		}
		switch {
		case p.Team == "" && p.Role == RoleTeamLead:
			add("%s: role team_lead requires a team", where)
		case p.Team != "" && p.Role == RoleDeptHead:
			add("%s: role dept_head must not belong to a team (a team lead would otherwise approve their own department head)", where)
		case p.Team != "" && p.Department == "":
			add("%s: team %q requires a department", where, p.Team)
		case p.Team != "" && teamDept[p.Team] == "":
			add("%s: unknown team %q", where, p.Team)
		case p.Team != "" && teamDept[p.Team] != p.Department:
			add("%s: team %q belongs to department %q, not %q", where, p.Team, teamDept[p.Team], p.Department)
		}
	}

	q := c.Quota
	if q.DailyBaseMicroUSD <= 0 || q.DailyBaseMicroUSD > maxMoneyMicroUSD {
		add("quota.daily_base_micro_usd must be within (0,%d]", maxMoneyMicroUSD)
	}
	if q.MaxExtraPerDayMicroUSD < 0 || q.MaxExtraPerDayMicroUSD > maxMoneyMicroUSD {
		add("quota.max_extra_per_day_micro_usd must be within [0,%d]", maxMoneyMicroUSD)
	}
	if q.MaxRaiseDays < 1 || q.MaxRaiseDays > 366 {
		add("quota.max_raise_days must be within [1,366]")
	}

	ap := c.Approvals
	if len(ap.QuotaIncreaseLevels) == 0 {
		add("approvals.quota_increase_levels must not be empty")
	}
	prevUpTo, prevLevels := int64(0), 0
	for i, th := range ap.QuotaIncreaseLevels {
		where := fmt.Sprintf("approvals.quota_increase_levels[%d]", i)
		last := i == len(ap.QuotaIncreaseLevels)-1
		if th.Levels < 1 || th.Levels > 3 {
			add("%s: levels must be within [1,3]", where)
		}
		if th.Levels < prevLevels {
			add("%s: levels must not decrease as the amount grows", where)
		}
		prevLevels = th.Levels
		switch {
		case last && th.UpToMicroUSD != nil:
			add("%s: the last threshold must not set up_to_micro_usd (it covers every larger amount)", where)
		case !last && th.UpToMicroUSD == nil:
			add("%s: only the last threshold may omit up_to_micro_usd", where)
		case th.UpToMicroUSD != nil && (*th.UpToMicroUSD <= prevUpTo || *th.UpToMicroUSD > maxMoneyMicroUSD*366):
			add("%s: up_to_micro_usd must be strictly increasing and positive", where)
		}
		if th.UpToMicroUSD != nil {
			prevUpTo = *th.UpToMicroUSD
		}
	}
	if ap.NewKeyLevels < 1 || ap.NewKeyLevels > 3 {
		add("approvals.new_key_levels must be within [1,3]")
	}
	if ap.MaxPendingPerPrincipal < 1 || ap.MaxPendingPerPrincipal > 100 {
		add("approvals.max_pending_per_principal must be within [1,100]")
	}

	pv := c.Provisioning
	if pv.DefaultKeyValidity <= 0 || pv.DefaultKeyValidity.D() > 5*366*24*time.Hour {
		add("provisioning.default_key_validity must be within (0, 5 years]")
	}
	if pv.DefaultBudgetPolicy != "downgrade" && pv.DefaultBudgetPolicy != "reject" {
		add("provisioning.default_budget_policy must be downgrade or reject, got %q", pv.DefaultBudgetPolicy)
	}
	seenModel := map[string]bool{}
	for _, m := range pv.DefaultModels {
		if strings.TrimSpace(m) == "" || seenModel[m] {
			add("provisioning.default_models must not contain empty or duplicate entries")
		}
		seenModel[m] = true
	}
	if c.Support.MessageRetentionDays < 1 || c.Support.MessageRetentionDays > 3650 {
		add("support.message_retention_days must be within [1,3650]")
	}

	pol := c.Policy
	if pol.DefaultMaxOutputTokens <= 0 || pol.DefaultMaxOutputTokens > 1_000_000 {
		add("policy.default_max_output_tokens must be within (0,1000000]")
	}
	if pol.MaxFallbacks < 0 || pol.MaxFallbacks > 5 {
		add("policy.max_fallbacks must be within [0,5]")
	}
	if pol.MaxGrantBudgetMicroUSD <= 0 || pol.MaxGrantBudgetMicroUSD > maxMoneyMicroUSD {
		add("policy.max_grant_budget_micro_usd must be within (0,%d]", maxMoneyMicroUSD)
	}
	if pol.MaxInFlightPerGrant < 0 || pol.MaxInFlightPerGrant > 10_000 {
		add("policy.max_in_flight_per_grant must be within [0,10000] (0 means unlimited)")
	}
	positive("policy.max_grant_validity", pol.MaxGrantValidity)
	bounded("policy.max_grant_validity", pol.MaxGrantValidity, 366*24*time.Hour)
	if pol.DefaultBudgetPolicy != "downgrade" && pol.DefaultBudgetPolicy != "reject" {
		add("policy.default_budget_policy must be downgrade or reject, got %q", pol.DefaultBudgetPolicy)
	}

	r := c.Router
	if !validStrategy[r.DefaultStrategy] {
		add("router.default_strategy %q is invalid (want jev, static, fixed_cheap or fixed_strong)", r.DefaultStrategy)
	}
	if _, err := models.ParseTier(r.StaticDefaultTier); err != nil {
		add("router.static_default_tier: %v", err)
	}
	ruleNames := map[string]bool{}
	for i, rule := range r.StaticRules {
		where := fmt.Sprintf("router.static_rules[%d] (%s)", i, rule.Name)
		if rule.Name == "" || ruleNames[rule.Name] {
			add("%s: rule needs a unique non-empty name", where)
		}
		ruleNames[rule.Name] = true
		if _, err := models.ParseTier(rule.Tier); err != nil {
			add("%s: %v", where, err)
		}
		if rule.HasTools == nil && len(rule.KeywordsAny) == 0 && rule.MinPromptTokens == 0 {
			add("%s: rule needs at least one condition (has_tools, keywords_any, min_prompt_tokens)", where)
		}
		if rule.MinPromptTokens < 0 {
			add("%s: min_prompt_tokens must not be negative", where)
		}
		for _, kw := range rule.KeywordsAny {
			if strings.TrimSpace(kw) == "" {
				add("%s: keywords_any contains an empty keyword", where)
			}
		}
	}

	j := c.Jev
	if !validJevMode[j.Mode] {
		add("jev.mode %q is invalid (want mock, real or off)", j.Mode)
	}
	if u, err := url.Parse(j.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		add("jev.base_url %q must be an http(s) URL", j.BaseURL)
	}
	if j.Model == "" {
		add("jev.model must not be empty")
	}
	positive("jev.deadline", j.Deadline)
	bounded("jev.deadline", j.Deadline, time.Minute)
	// 用“不在区间内”的写法：NaN 与任何数比较都为假，直接写 <= 0 || > 1 会让 NaN 通过。
	if math.IsNaN(j.ProbabilityThreshold) || !(j.ProbabilityThreshold > 0 && j.ProbabilityThreshold <= 1) {
		add("jev.probability_threshold must be within (0,1]")
	}
	if j.MaxStateChars <= 0 || j.MaxStateChars > 1_000_000 {
		add("jev.max_state_chars must be within (0,1000000]")
	}
	if j.Mode == "real" && len(j.HostAllowlist) == 0 {
		add("jev.host_allowlist must not be empty when jev.mode is real")
	}
	if j.ComplexityStrongThreshold < 0 || j.ComplexityStrongThreshold > 4 {
		add("jev.complexity_strong_threshold must be within [0,4]")
	}
	if j.InputMicroUSDPerMTok < 0 || j.InputMicroUSDPerMTok > maxMoneyMicroUSD {
		add("jev.input_micro_usd_per_mtok must be within [0,%d]", maxMoneyMicroUSD)
	}
	known := map[string]bool{}
	for _, tt := range JevTaskTypes {
		known[tt] = true
		tier, ok := j.TaskTierMap[tt]
		if !ok {
			add("jev.task_tier_map: missing task type %s", tt)
		} else if _, err := models.ParseTier(tier); err != nil {
			add("jev.task_tier_map.%s: %v", tt, err)
		}
	}
	for tt := range j.TaskTierMap {
		if !known[tt] {
			add("jev.task_tier_map: unknown task type %q", tt)
		}
	}
	if j.Breaker.FailureThreshold <= 0 || j.Breaker.FailureThreshold > 1000 {
		add("jev.breaker.failure_threshold must be within (0,1000]")
	}
	positive("jev.breaker.cooldown", j.Breaker.Cooldown)
	bounded("jev.breaker.cooldown", j.Breaker.Cooldown, time.Hour)
	if j.MaxConcurrency <= 0 || j.MaxConcurrency > 10_000 {
		add("jev.max_concurrency must be within (0,10000]")
	}

	rc := c.Reconcile
	positive("reconcile.grace_period", rc.GracePeriod)
	positive("reconcile.provider_request_timeout", rc.ProviderRequestTimeout)
	positive("reconcile.stream_idle_timeout", rc.StreamIdleTimeout)
	positive("reconcile.max_stream_duration", rc.MaxStreamDuration)
	positive("reconcile.sweep_interval", rc.SweepInterval)
	bounded("reconcile.grace_period", rc.GracePeriod, 7*24*time.Hour)
	bounded("reconcile.provider_request_timeout", rc.ProviderRequestTimeout, time.Hour)
	bounded("reconcile.stream_idle_timeout", rc.StreamIdleTimeout, time.Hour)
	bounded("reconcile.max_stream_duration", rc.MaxStreamDuration, 24*time.Hour)
	bounded("reconcile.sweep_interval", rc.SweepInterval, time.Hour)
	if rc.TailAllowanceTokens < 0 || rc.TailAllowanceTokens > 1_000_000 {
		add("reconcile.tail_allowance_tokens must be within [0,1000000]")
	}
	for i, raw := range c.Security.AllowedPrivateCIDRs {
		pfx, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			add("security.allowed_private_cidrs[%d] (%q): invalid CIDR: %v", i, raw, err)
			continue
		}
		addr := pfx.Addr().Unmap()
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
			add("security.allowed_private_cidrs[%d] (%q): link-local/multicast/unspecified ranges are permanently forbidden", i, raw)
		}
	}
	return errors.Join(errs...)
}

// maxMoneyMicroUSD 是配置里单个金额的上界（$1,000,000）：防止误配与金额运算溢出。
const maxMoneyMicroUSD int64 = 1_000_000_000_000

func ptr[T any](v T) *T { return &v }

// Location 返回企业时区；配置通过校验后一定非空。
func (c *Config) Location() *time.Location {
	if c.location == nil {
		if loc, err := time.LoadLocation(c.Org.Timezone); err == nil {
			c.location = loc
		} else {
			c.location = time.UTC
		}
	}
	return c.location
}

// QuotaIncreaseLevels 返回提额总额需要的审批层数。
func (c *Config) QuotaIncreaseLevels(amountMicroUSD int64) int {
	for _, th := range c.Approvals.QuotaIncreaseLevels {
		if th.UpToMicroUSD == nil || amountMicroUSD <= *th.UpToMicroUSD {
			return th.Levels
		}
	}
	return 3
}

// IsAIUser 报告配置中的人员是否是 AI 用户（属于某个部门）。
func (p Principal) IsAIUser() bool { return p.Department != "" }

// Department 按 id 查找部门。
func (c *Config) Department(id string) (Department, bool) {
	for _, d := range c.Departments {
		if d.ID == id {
			return d, true
		}
	}
	return Department{}, false
}

// Principal 按 id 查找 principal。
func (c *Config) Principal(id string) (Principal, bool) {
	for _, p := range c.Principals {
		if p.ID == id {
			return p, true
		}
	}
	return Principal{}, false
}
