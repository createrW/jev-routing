// Package models 加载可路由模型注册表（config/models.yaml，KTD9）。
package models

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"jevrouting/internal/pricing"
)

// Tier 是模型档位。
type Tier string

// 档位取值固定为 cheap、std、strong。
const (
	TierCheap  Tier = "cheap"
	TierStd    Tier = "std"
	TierStrong Tier = "strong"
)

// Tiers 按从便宜到昂贵排列。
var Tiers = []Tier{TierCheap, TierStd, TierStrong}

// Rank 返回档位序号（cheap=0、std=1、strong=2），非法档位返回 -1。
func (t Tier) Rank() int {
	for i, x := range Tiers {
		if x == t {
			return i
		}
	}
	return -1
}

// ParseTier 解析档位字符串。
func ParseTier(s string) (Tier, error) {
	t := Tier(s)
	if t.Rank() < 0 {
		return "", fmt.Errorf("invalid tier %q (want cheap, std or strong)", s)
	}
	return t, nil
}

// Supports 是模型能力。
type Supports struct {
	Stream bool `yaml:"stream"`
	Tools  bool `yaml:"tools"`
	Vision bool `yaml:"vision"`
	JSON   bool `yaml:"json"`
}

// Provider 描述如何接入一个 provider。
type Provider struct {
	Name string
	// CustomBaseProvider 非空表示 Bifrost custom provider，取值为其 base_provider_type。
	CustomBaseProvider string
	BaseURL            string
	// KeyEnv 是保存 API key 的环境变量名。
	KeyEnv  string
	Keyless bool
}

// Model 是一个可路由模型。
type Model struct {
	// ID 形如 provider/model。
	ID              string
	Provider        string
	Name            string
	Tier            Tier
	Price           pricing.Price
	ContextWindow   int
	MaxOutputTokens int
	Supports        Supports
	EnabledWhen     string
}

// Registry 是加载并校验后的注册表，只包含已启用的模型。
type Registry struct {
	providers map[string]Provider
	models    []Model
	byID      map[string]int
	disabled  []string
}

type fileYAML struct {
	Providers []providerYAML `yaml:"providers"`
	Models    []modelYAML    `yaml:"models"`
}

type providerYAML struct {
	Name               string `yaml:"name"`
	CustomBaseProvider string `yaml:"custom_base_provider"`
	BaseURL            string `yaml:"base_url"`
	KeyEnv             string `yaml:"key_env"`
	Keyless            bool   `yaml:"keyless"`
}

type modelYAML struct {
	ID                    string   `yaml:"id"`
	Tier                  string   `yaml:"tier"`
	InputMicroUSDPerMTok  *int64   `yaml:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok *int64   `yaml:"output_micro_usd_per_mtok"`
	ContextWindow         int      `yaml:"context_window"`
	MaxOutputTokens       int      `yaml:"max_output_tokens"`
	Supports              Supports `yaml:"supports"`
	EnabledWhen           string   `yaml:"enabled_when"`
}

// Load 读取并校验注册表文件；getenv 为 nil 时使用 os.Getenv。
func Load(path string, getenv func(string) string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read model registry: %w", err)
	}
	reg, err := Parse(data, getenv)
	if err != nil {
		return nil, fmt.Errorf("model registry %s: %w", path, err)
	}
	return reg, nil
}

// Parse 解析并校验注册表内容。
func Parse(data []byte, getenv func(string) string) (*Registry, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var f fileYAML
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty model registry")
		}
		return nil, fmt.Errorf("decode: %w", err)
	}
	if err := validate(&f); err != nil {
		return nil, err
	}

	reg := &Registry{providers: map[string]Provider{}, byID: map[string]int{}}
	for _, p := range f.Providers {
		reg.providers[p.Name] = Provider{
			Name:               p.Name,
			CustomBaseProvider: p.CustomBaseProvider,
			BaseURL:            strings.TrimRight(p.BaseURL, "/"),
			KeyEnv:             p.KeyEnv,
			Keyless:            p.Keyless,
		}
	}
	for _, m := range f.Models {
		provider, name, _ := strings.Cut(m.ID, "/")
		prov := reg.providers[provider]
		enabled := (m.EnabledWhen == "" || getenv(m.EnabledWhen) != "") &&
			(prov.KeyEnv == "" || getenv(prov.KeyEnv) != "")
		if !enabled {
			reg.disabled = append(reg.disabled, m.ID)
			continue
		}
		reg.byID[m.ID] = len(reg.models)
		reg.models = append(reg.models, Model{
			ID:              m.ID,
			Provider:        provider,
			Name:            name,
			Tier:            Tier(m.Tier),
			Price:           pricing.Price{InputMicroUSDPerMTok: *m.InputMicroUSDPerMTok, OutputMicroUSDPerMTok: *m.OutputMicroUSDPerMTok},
			ContextWindow:   m.ContextWindow,
			MaxOutputTokens: m.MaxOutputTokens,
			Supports:        m.Supports,
			EnabledWhen:     m.EnabledWhen,
		})
	}
	if len(reg.models) == 0 {
		return nil, errors.New("no routable model is enabled")
	}
	return reg, nil
}

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	envVarRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

// builtinProviders 是生成 Bifrost 配置时支持的内置 provider。
var builtinProviders = map[string]bool{"openai": true, "anthropic": true}

// validate 校验原始注册表，收集全部错误。
func validate(f *fileYAML) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	providers := map[string]providerYAML{}
	for i, p := range f.Providers {
		where := fmt.Sprintf("providers[%d] (%s)", i, p.Name)
		switch {
		case !nameRe.MatchString(p.Name):
			add("%s: invalid name", where)
		case providers[p.Name].Name != "":
			add("%s: duplicate provider name", where)
		}
		providers[p.Name] = p
		if p.CustomBaseProvider != "" {
			if p.CustomBaseProvider != "openai" {
				add("%s: custom_base_provider must be openai", where)
			}
			if u, err := url.Parse(p.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("%s: custom provider needs an http(s) base_url", where)
			}
		} else {
			if !builtinProviders[p.Name] {
				add("%s: unsupported built-in provider (supported: openai, anthropic)", where)
			}
			if p.BaseURL != "" {
				add("%s: base_url is only allowed for custom providers", where)
			}
			if p.Keyless {
				add("%s: keyless is only allowed for custom providers", where)
			}
		}
		switch {
		case p.Keyless && p.KeyEnv != "":
			add("%s: keyless and key_env are mutually exclusive", where)
		case !p.Keyless && p.KeyEnv == "":
			add("%s: needs key_env (or keyless: true for a custom provider)", where)
		case p.KeyEnv != "" && !envVarRe.MatchString(p.KeyEnv):
			add("%s: key_env %q is not a valid environment variable name", where, p.KeyEnv)
		}
	}

	seen := map[string]bool{}
	for i, m := range f.Models {
		where := fmt.Sprintf("models[%d] (%s)", i, m.ID)
		provider, name, ok := strings.Cut(m.ID, "/")
		switch {
		case !ok || provider == "" || name == "":
			add("%s: id must be provider/model", where)
		case providers[provider].Name == "":
			add("%s: provider %q is not declared in providers", where, provider)
		}
		if seen[m.ID] {
			add("%s: duplicate model id %s", where, m.ID)
		}
		seen[m.ID] = true
		if _, err := ParseTier(m.Tier); err != nil {
			add("%s: %v", where, err)
		}
		if m.InputMicroUSDPerMTok == nil || *m.InputMicroUSDPerMTok <= 0 {
			add("%s: input_micro_usd_per_mtok must be a positive integer (unpriced models would cost 0)", where)
		}
		if m.OutputMicroUSDPerMTok == nil || *m.OutputMicroUSDPerMTok <= 0 {
			add("%s: output_micro_usd_per_mtok must be a positive integer (unpriced models would cost 0)", where)
		}
		if m.ContextWindow <= 0 || m.MaxOutputTokens <= 0 {
			add("%s: context_window and max_output_tokens must be positive", where)
		} else if m.ContextWindow < m.MaxOutputTokens {
			add("%s: context_window (%d) is smaller than max_output_tokens (%d)", where, m.ContextWindow, m.MaxOutputTokens)
		}
		if m.EnabledWhen != "" && !envVarRe.MatchString(m.EnabledWhen) {
			add("%s: enabled_when %q is not a valid environment variable name", where, m.EnabledWhen)
		}
	}
	if len(f.Models) == 0 {
		add("no models defined")
	}
	return errors.Join(errs...)
}

// Models 返回已启用模型的副本（保持文件顺序）。
func (r *Registry) Models() []Model {
	return append([]Model(nil), r.models...)
}

// Get 按 id 查找已启用模型。
func (r *Registry) Get(id string) (Model, bool) {
	i, ok := r.byID[id]
	if !ok {
		return Model{}, false
	}
	return r.models[i], true
}

// Providers 返回至少有一个已启用模型的 provider，按名称排序。
func (r *Registry) Providers() []Provider {
	seen := map[string]bool{}
	var out []Provider
	for _, m := range r.models {
		if !seen[m.Provider] {
			seen[m.Provider] = true
			out = append(out, r.providers[m.Provider])
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Disabled 返回因环境变量未设置而未加载的模型 id。
func (r *Registry) Disabled() []string {
	return append([]string(nil), r.disabled...)
}
