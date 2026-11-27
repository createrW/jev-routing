// Package config 加载并严格校验 jevgw 的运行时配置（config/jev.yaml）。
//
// 配置中不出现任何 token 或密钥；dev 模式只来自环境变量（KTD11）。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"jevrouting/internal/models"
)

// Duration 是可以从 "800ms"、"10m" 这类字符串解析的时长。
type Duration time.Duration

// D 返回 time.Duration。
func (d Duration) D() time.Duration { return time.Duration(d) }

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

// Role 是 principal 的角色。
type Role string

// 角色取值。
const (
	RoleEngineer Role = "engineer"
	RoleManager  Role = "manager"
	RoleOps      Role = "ops"
	RoleFinance  Role = "finance"
	RoleAdmin    Role = "admin"
)

// Config 是运行时配置。
type Config struct {
	Departments []Department `yaml:"departments"`
	Principals  []Principal  `yaml:"principals"`
	Policy      Policy       `yaml:"policy"`
	Router      Router       `yaml:"router"`
	Jev         Jev          `yaml:"jev"`
	Reconcile   Reconcile    `yaml:"reconcile"`
}

// Department 是部门。
type Department struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// BudgetLimitMicroUSD 是部门预算上限（可选）；为空表示不限。上限只约束创建该上限之后准入的请求。
	BudgetLimitMicroUSD *int64 `yaml:"budget_limit_micro_usd"`
}

// Principal 是可以登录控制面的身份（不含 token）。
type Principal struct {
	ID         string `yaml:"id"`
	Name       string `yaml:"name"`
	Role       Role   `yaml:"role"`
	Department string `yaml:"department"`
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
		Router: Router{DefaultStrategy: "jev", StaticDefaultTier: "cheap"},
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
	validRoles     = map[Role]bool{RoleEngineer: true, RoleManager: true, RoleOps: true, RoleFinance: true, RoleAdmin: true}
	validStrategy  = map[string]bool{"jev": true, "static": true, "fixed_cheap": true, "fixed_strong": true}
	validJevMode   = map[string]bool{"mock": true, "real": true, "off": true}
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

	depts := map[string]bool{}
	for i, d := range c.Departments {
		where := fmt.Sprintf("departments[%d] (%s)", i, d.ID)
		if !departmentIDRe.MatchString(d.ID) {
			add("%s: invalid id (want lowercase letters, digits, '_' or '-')", where)
		}
		if depts[d.ID] {
			add("%s: duplicate department id %s", where, d.ID)
		}
		depts[d.ID] = true
		if d.BudgetLimitMicroUSD != nil && *d.BudgetLimitMicroUSD < 0 {
			add("%s: budget_limit_micro_usd must not be negative", where)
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
		if !validRoles[p.Role] {
			add("%s: invalid role %q (want engineer, manager, ops, finance or admin)", where, p.Role)
		}
		switch {
		case p.Department == "" && (p.Role == RoleEngineer || p.Role == RoleManager):
			add("%s: role %s requires a department", where, p.Role)
		case p.Department != "" && !depts[p.Department]:
			add("%s: unknown department %q", where, p.Department)
		}
	}

	pol := c.Policy
	if pol.DefaultMaxOutputTokens <= 0 {
		add("policy.default_max_output_tokens must be positive")
	}
	if pol.MaxFallbacks < 0 || pol.MaxFallbacks > 5 {
		add("policy.max_fallbacks must be within [0,5]")
	}
	if pol.MaxGrantBudgetMicroUSD <= 0 {
		add("policy.max_grant_budget_micro_usd must be positive")
	}
	if pol.MaxInFlightPerGrant < 0 {
		add("policy.max_in_flight_per_grant must not be negative (0 means unlimited)")
	}
	positive("policy.max_grant_validity", pol.MaxGrantValidity)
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
	if j.ProbabilityThreshold <= 0 || j.ProbabilityThreshold > 1 {
		add("jev.probability_threshold must be within (0,1]")
	}
	if j.MaxStateChars <= 0 {
		add("jev.max_state_chars must be positive")
	}
	if j.Mode == "real" && len(j.HostAllowlist) == 0 {
		add("jev.host_allowlist must not be empty when jev.mode is real")
	}
	if j.ComplexityStrongThreshold < 0 || j.ComplexityStrongThreshold > 4 {
		add("jev.complexity_strong_threshold must be within [0,4]")
	}
	if j.InputMicroUSDPerMTok < 0 {
		add("jev.input_micro_usd_per_mtok must not be negative")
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
	if j.Breaker.FailureThreshold <= 0 {
		add("jev.breaker.failure_threshold must be positive")
	}
	positive("jev.breaker.cooldown", j.Breaker.Cooldown)
	if j.MaxConcurrency <= 0 {
		add("jev.max_concurrency must be positive")
	}

	rc := c.Reconcile
	positive("reconcile.grace_period", rc.GracePeriod)
	positive("reconcile.provider_request_timeout", rc.ProviderRequestTimeout)
	positive("reconcile.stream_idle_timeout", rc.StreamIdleTimeout)
	positive("reconcile.max_stream_duration", rc.MaxStreamDuration)
	positive("reconcile.sweep_interval", rc.SweepInterval)
	if rc.TailAllowanceTokens < 0 {
		add("reconcile.tail_allowance_tokens must not be negative")
	}
	return errors.Join(errs...)
}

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
