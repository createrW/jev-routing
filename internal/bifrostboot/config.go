package bifrostboot

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"time"

	"jevrouting/internal/models"
)

// 生成配置引用的环境变量（值由 scripts/dev/up.sh 写入 .devenv/run/secrets.env，KTD11）。
const (
	EnvAdminUser     = "JEV_BIFROST_ADMIN_USER"
	EnvAdminPassword = "JEV_BIFROST_ADMIN_PASSWORD"
	EnvEncryptionKey = "JEV_BIFROST_ENCRYPTION_KEY"
)

// ConfigFileName 是 Bifrost 在 app-dir 中读取的配置文件。
const ConfigFileName = "config.json"

// Options 是生成 Bifrost 配置的输入。
type Options struct {
	// AppDir 是 Bifrost app-dir 的绝对路径，必须显式给出（否则上游默认写入 ~/.config/bifrost）。
	AppDir     string
	ListenHost string
	ListenPort int
	Datasheet  DatasheetFiles
	// BaseURLOverrides 按 provider 名覆盖注册表中的 base_url（测试用随机端口）。
	BaseURLOverrides map[string]string
	// ProviderRequestTimeout 与 StreamIdleTimeout 写入每个 provider 的 network_config。
	ProviderRequestTimeout time.Duration
	StreamIdleTimeout      time.Duration
	LogRetentionDays       int
}

// bifrostConfig 是生成的 config.json。字段顺序固定，保证字节稳定（KTD23）。
//
// 归属矩阵：本文件拥有 providers、client、auth_config、plugins、framework.pricing 与两个 store，
// 每次启动重新生成并以 source_of_truth=config.json 强制生效；governance（virtual_keys、teams、预算）
// 归机器人经 REST 管理，因此本文件绝不包含 governance 段，否则 config.json 模式会删除机器人创建的 VK。
type bifrostConfig struct {
	Schema            string                    `json:"$schema"`
	SourceOfTruth     string                    `json:"source_of_truth"`
	DisableOnboarding bool                      `json:"disable_onboarding"`
	EncryptionKey     string                    `json:"encryption_key"`
	AuthConfig        authConfig                `json:"auth_config"`
	Client            clientConfig              `json:"client"`
	Providers         map[string]providerConfig `json:"providers"`
	ConfigStore       storeConfig               `json:"config_store"`
	LogsStore         storeConfig               `json:"logs_store"`
	Plugins           []pluginConfig            `json:"plugins"`
	Framework         frameworkConfig           `json:"framework"`
}

type authConfig struct {
	IsEnabled     bool   `json:"is_enabled"`
	AdminUsername string `json:"admin_username"`
	AdminPassword string `json:"admin_password"`
}

// clientConfig 中的安全开关由启动自检复核（KTD11、KTD20、KTD21）。
type clientConfig struct {
	EnforceAuthOnInference                bool     `json:"enforce_auth_on_inference"`
	EnableLogging                         bool     `json:"enable_logging"`
	DisableContentLogging                 bool     `json:"disable_content_logging"`
	AllowDirectKeys                       bool     `json:"allow_direct_keys"`
	AllowPerRequestContentStorageOverride bool     `json:"allow_per_request_content_storage_override"`
	AllowPerRequestRawOverride            bool     `json:"allow_per_request_raw_override"`
	DropExcessRequests                    bool     `json:"drop_excess_requests"`
	LogRetentionDays                      int      `json:"log_retention_days"`
	MaxRequestBodySizeMB                  int      `json:"max_request_body_size_mb"`
	AllowedOrigins                        []string `json:"allowed_origins"`
	MCPDisableAutoToolInject              bool     `json:"mcp_disable_auto_tool_inject"`
}

type providerConfig struct {
	Keys                 []providerKey         `json:"keys"`
	NetworkConfig        networkConfig         `json:"network_config"`
	CustomProviderConfig *customProviderConfig `json:"custom_provider_config,omitempty"`
}

type providerKey struct {
	Name   string   `json:"name"`
	Value  string   `json:"value"`
	Models []string `json:"models"`
	Weight float64  `json:"weight"`
}

type networkConfig struct {
	BaseURL                        string `json:"base_url,omitempty"`
	DefaultRequestTimeoutInSeconds int    `json:"default_request_timeout_in_seconds"`
	// MaxRetries 固定为 0：重试会让单个 attempt 产生多次计费调用（KTD5）。
	MaxRetries                 int `json:"max_retries"`
	StreamIdleTimeoutInSeconds int `json:"stream_idle_timeout_in_seconds"`
}

type customProviderConfig struct {
	BaseProviderType string          `json:"base_provider_type"`
	IsKeyLess        bool            `json:"is_key_less"`
	AllowedRequests  allowedRequests `json:"allowed_requests"`
}

// allowedRequests 只放行 chat completions（KTD17）；list_models 供 Bifrost 启动时探测模型。
type allowedRequests struct {
	ListModels           bool `json:"list_models"`
	ChatCompletion       bool `json:"chat_completion"`
	ChatCompletionStream bool `json:"chat_completion_stream"`
}

type storeConfig struct {
	Enabled bool            `json:"enabled"`
	Type    string          `json:"type"`
	Config  storePathConfig `json:"config"`
}

type storePathConfig struct {
	Path string `json:"path"`
}

type pluginConfig struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type frameworkConfig struct {
	Pricing pricingConfig `json:"pricing"`
}

type pricingConfig struct {
	PricingURL             string `json:"pricing_url"`
	ModelParametersURL     string `json:"model_parameters_url"`
	PricingSyncInterval    int    `json:"pricing_sync_interval"`
	MCPLibrarySyncInterval int    `json:"mcp_library_sync_interval"`
	LiveModelsSyncInterval int    `json:"live_models_sync_interval"`
}

// GenerateConfig 由注册表与选项确定性地生成 Bifrost config.json。
func GenerateConfig(reg *models.Registry, opt Options) ([]byte, error) {
	if !filepath.IsAbs(opt.AppDir) {
		return nil, fmt.Errorf("bifrost app-dir must be an absolute path, got %q", opt.AppDir)
	}
	if opt.ListenHost == "" || opt.ListenPort <= 0 {
		return nil, errors.New("listen host and port are required")
	}
	if opt.Datasheet.PricingURL == "" || opt.Datasheet.ParamsURL == "" {
		return nil, errors.New("datasheet URLs are required (generate them with WriteDatasheet first)")
	}
	timeout := secondsOr(opt.ProviderRequestTimeout, 120)
	idle := secondsOr(opt.StreamIdleTimeout, 60)
	retention := opt.LogRetentionDays
	if retention <= 0 {
		retention = 30
	}

	providers := map[string]providerConfig{}
	byProvider := map[string][]string{}
	for _, m := range reg.Models() {
		byProvider[m.Provider] = append(byProvider[m.Provider], m.Name)
	}
	for _, p := range reg.Providers() {
		pc := providerConfig{
			Keys: []providerKey{},
			NetworkConfig: networkConfig{
				DefaultRequestTimeoutInSeconds: timeout,
				MaxRetries:                     0,
				StreamIdleTimeoutInSeconds:     idle,
			},
		}
		if p.CustomBaseProvider != "" {
			baseURL := p.BaseURL
			if o, ok := opt.BaseURLOverrides[p.Name]; ok {
				baseURL = o
			}
			pc.NetworkConfig.BaseURL = baseURL
			pc.CustomProviderConfig = &customProviderConfig{
				BaseProviderType: p.CustomBaseProvider,
				IsKeyLess:        p.Keyless,
				AllowedRequests:  allowedRequests{ListModels: true, ChatCompletion: true, ChatCompletionStream: true},
			}
		}
		if !p.Keyless {
			// key 只放行注册表中的模型，即使某个 VK 配置成 "*" 也到不了其他模型。
			pc.Keys = append(pc.Keys, providerKey{
				Name:   p.Name + "-env",
				Value:  "env." + p.KeyEnv,
				Models: byProvider[p.Name],
				Weight: 1.0,
			})
		}
		providers[p.Name] = pc
	}

	origin := func(host string) string {
		return "http://" + net.JoinHostPort(host, strconv.Itoa(opt.ListenPort))
	}
	allowedOrigins := []string{origin("127.0.0.1"), origin("localhost")}
	if h := explicitListenHost(opt.ListenHost); h != "" {
		allowedOrigins = append(allowedOrigins, origin(h))
	}
	cfg := bifrostConfig{
		Schema:            "https://www.getbifrost.ai/schema",
		SourceOfTruth:     "config.json",
		DisableOnboarding: true,
		EncryptionKey:     "env." + EnvEncryptionKey,
		AuthConfig: authConfig{
			IsEnabled:     true,
			AdminUsername: "env." + EnvAdminUser,
			AdminPassword: "env." + EnvAdminPassword,
		},
		Client: clientConfig{
			EnforceAuthOnInference:                true,
			EnableLogging:                         true,
			DisableContentLogging:                 true,
			AllowDirectKeys:                       false,
			AllowPerRequestContentStorageOverride: false,
			AllowPerRequestRawOverride:            false,
			DropExcessRequests:                    false,
			LogRetentionDays:                      retention,
			MaxRequestBodySizeMB:                  20,
			// 不使用默认的 "*"：控制面 /jev 共用这套 CORS 中间件，只允许同源（KTD11）。
			AllowedOrigins:           allowedOrigins,
			MCPDisableAutoToolInject: true,
		},
		Providers: providers,
		ConfigStore: storeConfig{Enabled: true, Type: "sqlite",
			Config: storePathConfig{Path: filepath.Join(opt.AppDir, "config.db")}},
		LogsStore: storeConfig{Enabled: true, Type: "sqlite",
			Config: storePathConfig{Path: filepath.Join(opt.AppDir, "logs.db")}},
		// telemetry 插件提供 Prometheus /metrics，本期不需要；otel、semantic_cache、maxim 不列出即不加载。
		Plugins: []pluginConfig{{Name: "telemetry", Enabled: false}},
		Framework: frameworkConfig{Pricing: pricingConfig{
			PricingURL:             opt.Datasheet.PricingURL,
			ModelParametersURL:     opt.Datasheet.ParamsURL,
			PricingSyncInterval:    86400,
			MCPLibrarySyncInterval: 0,
			LiveModelsSyncInterval: 0,
		}},
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// WriteConfig 生成并原子写入 {AppDir}/config.json，返回写入的字节。
func WriteConfig(reg *models.Registry, opt Options) ([]byte, error) {
	data, err := GenerateConfig(reg, opt)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(opt.AppDir, ConfigFileName), data); err != nil {
		return nil, fmt.Errorf("write bifrost config: %w", err)
	}
	return data, nil
}

func secondsOr(d time.Duration, def int) int {
	if d <= 0 {
		return def
	}
	s := int(d / time.Second)
	if s < 1 {
		s = 1
	}
	return s
}

// explicitListenHost 返回需要额外加入 Host/Origin 白名单的监听主机；回环与通配地址返回空串。
func explicitListenHost(host string) string {
	if host == "" || host == "localhost" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return ""
	}
	return host
}
