package config

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// RealVerifyConfig 定义 scripts/dev/real-verify.sh 使用的一站式真实联调配置文件结构。
// 本地私有副本统一命名为 config/*.local.yaml（受 .gitignore 与 .dockerignore 保护）。
type RealVerifyConfig struct {
	AuthorizeRealSpend bool    `yaml:"authorize_real_spend" json:"authorize_real_spend"`
	BudgetUSD          float64 `yaml:"budget_usd" json:"budget_usd"`
	MaxTokens          int     `yaml:"max_tokens" json:"max_tokens"`
	Target             string  `yaml:"target" json:"target"`

	Gateway    RealVerifyGateway    `yaml:"gateway" json:"gateway"`
	Anthropic  RealVerifyAnthropic  `yaml:"anthropic" json:"anthropic"`
	SelfHosted RealVerifySelfHosted `yaml:"self_hosted" json:"self_hosted"`
	Jev        RealVerifyJev        `yaml:"jev" json:"jev"`
}

// RealVerifyGateway 控制联调时的网关接入方式（默认由脚本在独立隔离端口拉起临时实例）。
type RealVerifyGateway struct {
	AutoStart           bool     `yaml:"auto_start" json:"auto_start"`
	Port                int      `yaml:"port" json:"port"`
	BaseURL             string   `yaml:"base_url" json:"base_url"`
	PrincipalToken      string   `yaml:"principal_token" json:"principal_token"`
	AllowedPrivateCIDRs []string `yaml:"allowed_private_cidrs" json:"allowed_private_cidrs"`
}

// RealVerifyAnthropic 配置真实 Anthropic 官方 BYOK 连接参数。
type RealVerifyAnthropic struct {
	Enabled   bool     `yaml:"enabled" json:"enabled"`
	APIKey    string   `yaml:"api_key" json:"api_key"`
	BaseURL   string   `yaml:"base_url" json:"base_url"`
	Models    []string `yaml:"models" json:"models"`
	TestModel string   `yaml:"test_model" json:"test_model"`
}

// RealVerifySelfHosted 配置自部署（或第三方 OpenAI-compatible 兼容地址）BYOK 连接参数。
type RealVerifySelfHosted struct {
	Enabled               bool   `yaml:"enabled" json:"enabled"`
	BaseURL               string `yaml:"base_url" json:"base_url"`
	Model                 string `yaml:"model" json:"model"`
	APIKey                string `yaml:"api_key" json:"api_key"`
	Tier                  string `yaml:"tier" json:"tier"`
	PricingKnown          bool   `yaml:"pricing_known" json:"pricing_known"`
	InputMicroUSDPerMTok  int64  `yaml:"input_micro_usd_per_mtok" json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok int64  `yaml:"output_micro_usd_per_mtok" json:"output_micro_usd_per_mtok"`
}

// RealVerifyJev 配置 TypeSafe Jev（jev-1.14.0）实时意图分类参数。
type RealVerifyJev struct {
	Enabled bool     `yaml:"enabled" json:"enabled"`
	APIKey  string   `yaml:"api_key" json:"api_key"`
	BaseURL string   `yaml:"base_url" json:"base_url"`
	Model   string   `yaml:"model" json:"model"`
	Deadline Duration `yaml:"deadline" json:"-"`
}

// RealVerifyDefaults 返回带有安全默认预算与限额的初始配置。
func RealVerifyDefaults() RealVerifyConfig {
	return RealVerifyConfig{
		AuthorizeRealSpend: false,
		BudgetUSD:          0.10,
		MaxTokens:          64,
		Target:             "all",
		Gateway: RealVerifyGateway{
			AutoStart: true,
			Port:      18980,
		},
		Anthropic: RealVerifyAnthropic{
			Enabled: false,
			BaseURL: "https://api.anthropic.com",
			Models:  []string{"claude-sonnet-4-6"},
		},
		SelfHosted: RealVerifySelfHosted{
			Enabled: false,
			Tier:    "std",
		},
		Jev: RealVerifyJev{
			Enabled:  false,
			BaseURL:  "https://api.typesafe.ai",
			Model:    "jev-1.14.0",
			Deadline: Duration(1500 * time.Millisecond),
		},
	}
}

// LoadRealVerify 解析并严格校验真实联调 YAML 配置文件（拒绝未知字段、超预算或混用订阅 OAuth 凭据）。
func LoadRealVerify(path string) (*RealVerifyConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rv := RealVerifyDefaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&rv); err != nil && err != io.EOF {
		return nil, fmt.Errorf("parse real-verify config: %w", err)
	}
	if err := ValidateRealVerify(&rv); err != nil {
		return nil, err
	}
	return &rv, nil
}

// ValidateRealVerify 校验预算、token 上限、网络地址、Anthropic 凭据规范与 Jev 配置边界。
func ValidateRealVerify(rv *RealVerifyConfig) error {
	if rv.BudgetUSD <= 0 || rv.BudgetUSD > 0.50 {
		return fmt.Errorf("budget_usd must be in (0, 0.50], got %v", rv.BudgetUSD)
	}
	if rv.MaxTokens < 1 || rv.MaxTokens > 256 {
		return fmt.Errorf("max_tokens must be in 1..256, got %d", rv.MaxTokens)
	}
	switch strings.TrimSpace(rv.Target) {
	case "all", "anthropic", "self-hosted", "jev":
		rv.Target = strings.TrimSpace(rv.Target)
	default:
		return fmt.Errorf("target must be one of all|anthropic|self-hosted|jev, got %q", rv.Target)
	}
	if rv.Gateway.AutoStart {
		if rv.Gateway.Port <= 0 || rv.Gateway.Port > 65535 {
			return fmt.Errorf("gateway.port must be in 1..65535, got %d", rv.Gateway.Port)
		}
	} else {
		if strings.TrimSpace(rv.Gateway.BaseURL) == "" {
			return fmt.Errorf("gateway.base_url is required when gateway.auto_start=false")
		}
	}
	for _, rawCIDR := range rv.Gateway.AllowedPrivateCIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(rawCIDR)); err != nil {
			return fmt.Errorf("gateway.allowed_private_cidrs entry %q invalid: %w", rawCIDR, err)
		}
	}

	if err := validateAnthropicRealVerify(&rv.Anthropic); err != nil {
		return err
	}
	if err := validateSelfHostedRealVerify(&rv.SelfHosted); err != nil {
		return err
	}
	if err := validateJevRealVerify(&rv.Jev); err != nil {
		return err
	}
	return nil
}

func validateAnthropicRealVerify(a *RealVerifyAnthropic) error {
	a.APIKey = strings.TrimSpace(a.APIKey)
	a.BaseURL = strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if a.BaseURL == "" {
		a.BaseURL = "https://api.anthropic.com"
	}
	if len(a.Models) == 0 {
		a.Models = []string{"claude-sonnet-4-6"}
	}
	allowed := map[string]bool{"claude-sonnet-4-6": true, "claude-opus-4-6": true}
	selected := map[string]bool{}
	for _, m := range a.Models {
		if !allowed[m] {
			return fmt.Errorf("anthropic.models only supports claude-sonnet-4-6 and claude-opus-4-6, got %q", m)
		}
		selected[m] = true
	}
	if strings.TrimSpace(a.TestModel) == "" {
		a.TestModel = a.Models[0]
	} else if !selected[a.TestModel] {
		return fmt.Errorf("anthropic.test_model %q must be listed in anthropic.models", a.TestModel)
	}
	if a.APIKey != "" {
		lower := strings.ToLower(a.APIKey)
		for _, bad := range []string{"sk-ant-oat", "sk-ant-sid", "sessionkey=", "bearer"} {
			if strings.Contains(lower, bad) {
				return fmt.Errorf("anthropic.api_key 检测到 Claude 个人订阅/会话 OAuth 凭据（含 %s），安全策略禁止将其接入 API 网关；请从 platform.claude.com 获取标准 API Key（sk-ant-api...），若是第三方 OpenAI 兼容中转 Token 请改填到 self_hosted 段", bad)
			}
		}
	}
	if a.Enabled && a.APIKey == "" {
		return fmt.Errorf("anthropic.enabled=true requires a non-empty anthropic.api_key")
	}
	return nil
}

func validateSelfHostedRealVerify(s *RealVerifySelfHosted) error {
	s.BaseURL = strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	s.Model = strings.TrimSpace(s.Model)
	s.APIKey = strings.TrimSpace(s.APIKey)
	if strings.TrimSpace(s.Tier) == "" {
		s.Tier = "std"
	}
	switch s.Tier {
	case "cheap", "std", "strong":
	default:
		return fmt.Errorf("self_hosted.tier must be cheap|std|strong, got %q", s.Tier)
	}
	if s.PricingKnown && (s.InputMicroUSDPerMTok <= 0 || s.OutputMicroUSDPerMTok <= 0) {
		return fmt.Errorf("self_hosted.pricing_known=true requires positive input/output micro_usd_per_mtok")
	}
	if s.Enabled {
		if s.BaseURL == "" {
			return fmt.Errorf("self_hosted.enabled=true requires self_hosted.base_url")
		}
		u, err := url.Parse(s.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("self_hosted.base_url %q must be a valid http(s) URL", s.BaseURL)
		}
		if s.Model == "" {
			return fmt.Errorf("self_hosted.enabled=true requires self_hosted.model")
		}
	}
	return nil
}

func validateJevRealVerify(j *RealVerifyJev) error {
	j.APIKey = strings.TrimSpace(j.APIKey)
	j.BaseURL = strings.TrimRight(strings.TrimSpace(j.BaseURL), "/")
	if j.BaseURL == "" {
		j.BaseURL = "https://api.typesafe.ai"
	}
	if strings.TrimSpace(j.Model) == "" {
		j.Model = "jev-1.14.0"
	}
	if j.Deadline <= 0 {
		j.Deadline = Duration(1500 * time.Millisecond)
	}
	if j.Enabled && j.APIKey == "" {
		return fmt.Errorf("jev.enabled=true requires a non-empty jev.api_key")
	}
	return nil
}

// ApplyRealVerifyOverlay 将真实联调所需的网络安全白名单与 Jev 实网开关叠加到网关基础配置上，
// 并返回已校验且可重新经 config.Load 读取的完整 Config。
func ApplyRealVerifyOverlay(base *Config, rv *RealVerifyConfig) (*Config, error) {
	if base == nil {
		return nil, fmt.Errorf("base config is required")
	}
	if rv == nil {
		return nil, fmt.Errorf("real-verify config is required")
	}
	raw, err := yaml.Marshal(base)
	if err != nil {
		return nil, err
	}
	var out Config
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return nil, err
	}

	if len(rv.Gateway.AllowedPrivateCIDRs) > 0 {
		seen := map[string]bool{}
		var cidrs []string
		for _, c := range append(out.Security.AllowedPrivateCIDRs, rv.Gateway.AllowedPrivateCIDRs...) {
			c = strings.TrimSpace(c)
			if c != "" && !seen[c] {
				seen[c] = true
				cidrs = append(cidrs, c)
			}
		}
		out.Security.AllowedPrivateCIDRs = cidrs
	}

	if rv.Jev.Enabled {
		out.Jev.Mode = "real"
		out.Jev.SendContent = true
		out.Jev.BaseURL = rv.Jev.BaseURL
		out.Jev.Model = rv.Jev.Model
		out.Jev.Deadline = rv.Jev.Deadline
		if u, err := url.Parse(rv.Jev.BaseURL); err == nil {
			host := strings.TrimSpace(u.Hostname())
			if host != "" {
				hasHost := false
				for _, h := range out.Jev.HostAllowlist {
					if strings.EqualFold(h, host) {
						hasHost = true
						break
					}
				}
				if !hasHost {
					out.Jev.HostAllowlist = append(out.Jev.HostAllowlist, host)
				}
			}
		}
	}

	// 校验叠加后的 Config（确保能被 jevgw 严格加载）。
	checkBytes, err := yaml.Marshal(&out)
	if err != nil {
		return nil, fmt.Errorf("marshal overlaid jev config: %w", err)
	}
	if _, err := Parse(checkBytes); err != nil {
		return nil, fmt.Errorf("overlaid jev config invalid: %w", err)
	}
	return &out, nil
}
