package bifrostboot

import (
	"encoding/json"
	"testing"
	"time"
)

func testOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		AppDir:     "/srv/jev/bifrost",
		ListenHost: "127.0.0.1",
		ListenPort: 8080,
		Datasheet: DatasheetFiles{
			PricingURL: "file:///srv/jev/bifrost/" + PricingFileName,
			ParamsURL:  "file:///srv/jev/bifrost/" + ParamsFileName,
		},
		ProviderRequestTimeout: 120 * time.Second,
		StreamIdleTimeout:      60 * time.Second,
	}
}

func TestGeneratedConfigMatchesGolden(t *testing.T) {
	data, err := GenerateConfig(loadRegistry(t, nil), testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "config.golden.json", data)
	again, _ := GenerateConfig(loadRegistry(t, nil), testOptions(t))
	if string(again) != string(data) {
		t.Error("config generation is not deterministic")
	}
}

func TestGeneratedConfigSecuritySwitchesAndOwnership(t *testing.T) {
	data, err := GenerateConfig(loadRegistry(t, map[string]string{"OPENAI_API_KEY": "sk-test"}), testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["source_of_truth"] != "config.json" {
		t.Errorf("source_of_truth = %v", cfg["source_of_truth"])
	}
	// governance 段归机器人经 REST 管理；出现在文件中会让 config.json 模式删除机器人创建的 VK（KTD23）。
	if _, ok := cfg["governance"]; ok {
		t.Error("generated config must not contain a governance section")
	}
	for _, k := range []string{"mcp", "vector_store", "webhooks", "agents", "relays"} {
		if _, ok := cfg[k]; ok {
			t.Errorf("generated config must not enable %s", k)
		}
	}
	client := cfg["client"].(map[string]any)
	want := map[string]any{
		"enforce_auth_on_inference":                  true,
		"disable_content_logging":                    true,
		"allow_direct_keys":                          false,
		"allow_per_request_content_storage_override": false,
		"allow_per_request_raw_override":             false,
		"enable_logging":                             true,
	}
	for k, v := range want {
		if client[k] != v {
			t.Errorf("client.%s = %v, want %v", k, client[k], v)
		}
	}
	if origins := client["allowed_origins"].([]any); len(origins) != 2 || origins[0] != "http://127.0.0.1:8080" {
		t.Errorf("allowed_origins = %v, want explicit loopback origins (no wildcard)", origins)
	}
	auth := cfg["auth_config"].(map[string]any)
	if auth["is_enabled"] != true || auth["admin_password"] != "env."+EnvAdminPassword || auth["admin_username"] != "env."+EnvAdminUser {
		t.Errorf("auth_config = %v", auth)
	}
	if cfg["encryption_key"] != "env."+EnvEncryptionKey {
		t.Errorf("encryption_key = %v", cfg["encryption_key"])
	}
	providers := cfg["providers"].(map[string]any)
	for name, raw := range providers {
		p := raw.(map[string]any)
		nc := p["network_config"].(map[string]any)
		if nc["max_retries"] != float64(0) {
			t.Errorf("provider %s max_retries = %v, want 0", name, nc["max_retries"])
		}
	}
	mock := providers["mockllm"].(map[string]any)
	cpc := mock["custom_provider_config"].(map[string]any)
	ar := cpc["allowed_requests"].(map[string]any)
	if cpc["base_provider_type"] != "openai" || cpc["is_key_less"] != true || ar["chat_completion"] != true || len(ar) != 3 {
		t.Errorf("mockllm custom provider config = %v", cpc)
	}
	openai := providers["openai"].(map[string]any)
	keys := openai["keys"].([]any)
	key := keys[0].(map[string]any)
	if key["value"] != "env.OPENAI_API_KEY" || len(key["models"].([]any)) != 1 || key["models"].([]any)[0] != "gpt-4o-mini" {
		t.Errorf("openai key = %v, want env reference restricted to registry models", key)
	}
	plugins := cfg["plugins"].([]any)
	if len(plugins) != 1 || plugins[0].(map[string]any)["name"] != "telemetry" || plugins[0].(map[string]any)["enabled"] != false {
		t.Errorf("plugins = %v", plugins)
	}
	pricing := cfg["framework"].(map[string]any)["pricing"].(map[string]any)
	if pricing["mcp_library_sync_interval"] != float64(0) || pricing["live_models_sync_interval"] != float64(0) {
		t.Errorf("background catalog syncs must be disabled: %v", pricing)
	}
}

func TestGenerateConfigRejectsRelativeAppDir(t *testing.T) {
	opt := testOptions(t)
	opt.AppDir = "relative/dir"
	if _, err := GenerateConfig(loadRegistry(t, nil), opt); err == nil {
		t.Fatal("relative app-dir must be rejected (upstream would otherwise resolve it against the cwd or ~/.config)")
	}
}

// 非回环监听主机必须进入 allowed_origins，通配与回环地址则不新增。
func TestGeneratedConfigAllowsExplicitListenHostOrigin(t *testing.T) {
	for host, want := range map[string]int{"10.0.0.5": 3, "0.0.0.0": 2, "127.0.0.1": 2} {
		opt := testOptions(t)
		opt.ListenHost = host
		data, err := GenerateConfig(loadRegistry(t, nil), opt)
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		origins := cfg["client"].(map[string]any)["allowed_origins"].([]any)
		if len(origins) != want {
			t.Errorf("host %s: allowed_origins = %v, want %d entries", host, origins, want)
		}
		if host == "10.0.0.5" && origins[2] != "http://10.0.0.5:8080" {
			t.Errorf("origins = %v, want listen host origin", origins)
		}
	}
}
