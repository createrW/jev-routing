// Package bifrostadmin 是 Bifrost admin REST 的回环客户端（KTD12）。
//
// 机器人经它管理 governance 的 team 与 virtual key，而不直接写 Bifrost 的库，
// 以保证 Bifrost 的内存治理状态同步刷新。鉴权使用 HTTP Basic（U4 实测可用于 admin API）。
package bifrostadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 类型化错误。
var (
	ErrConflict = errors.New("bifrostadmin: conflict (name already exists)")
	ErrNotFound = errors.New("bifrostadmin: not found")
)

// Client 调用 Bifrost admin API。
type Client struct {
	base string
	user string
	pass string
	hc   *http.Client
}

// New 创建客户端；base 形如 http://127.0.0.1:8080。
func New(base, user, pass string) *Client {
	return &Client{
		base: strings.TrimRight(base, "/"),
		user: user,
		pass: pass,
		hc: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 4},
		},
	}
}

// ProviderConfig 是 VK 在某个 provider 上的配置。ID 只在更新已有条目时携带
// （Bifrost 把更新中的 provider_configs 视为完整期望集合：无 id 的新建，缺席的删除）。
type ProviderConfig struct {
	ID            uint     `json:"id,omitempty"`
	Provider      string   `json:"provider"`
	Weight        float64  `json:"weight"`
	AllowedModels []string `json:"allowed_models"`
	KeyIDs        []string `json:"key_ids,omitempty"`
}

// Budget 是 Bifrost 预算（max_limit 单位为美元）。
type Budget struct {
	MaxLimit      float64 `json:"max_limit"`
	ResetDuration string  `json:"reset_duration"`
}

// VKSpec 是机器人期望的 VK 配置（由 grant 决定）。
type VKSpec struct {
	Name                  string            `json:"name"`
	Description           string            `json:"description,omitempty"`
	IsActive              bool              `json:"is_active"`
	ExpiresAt             time.Time         `json:"expires_at"`
	TeamID                string            `json:"team_id,omitempty"`
	ProviderConfigs       []ProviderConfig  `json:"provider_configs"`
	Budgets               []Budget          `json:"budgets,omitempty"`
	Metadata              map[string]string `json:"metadata,omitempty"`
	DisableContentLogging bool              `json:"disable_content_logging"`
}

// VirtualKey 是 Bifrost 返回的 VK（Value 是明文，只在内存中短暂停留）。
type VirtualKey struct {
	ID                    string            `json:"id"`
	Name                  string            `json:"name"`
	Value                 string            `json:"value"`
	IsActive              bool              `json:"is_active"`
	ExpiresAt             *time.Time        `json:"expires_at"`
	TeamID                *string           `json:"team_id"`
	ProviderConfigs       []ProviderConfig  `json:"provider_configs"`
	Budgets               []Budget          `json:"budgets"`
	Metadata              map[string]string `json:"metadata"`
	DisableContentLogging *bool             `json:"disable_content_logging"`
}

// Team 是 Bifrost team。
type Team struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.user, c.pass)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("bifrostadmin %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusConflict:
		return ErrConflict
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode/100 != 2:
		// 响应体可能回显请求内容（包括 VK 名称），只保留状态码与有限长度的信息。
		msg := string(data)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("bifrostadmin %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("bifrostadmin %s %s: decode: %w", method, path, err)
		}
	}
	return nil
}

// EnsureTeam 确保同名 team 存在并返回其 id（重名时按名称查找）。
func (c *Client) EnsureTeam(ctx context.Context, name string) (string, error) {
	var created struct {
		Team Team `json:"team"`
	}
	err := c.do(ctx, http.MethodPost, "/api/governance/teams", map[string]any{"name": name}, &created)
	if err == nil {
		return created.Team.ID, nil
	}
	if !errors.Is(err, ErrConflict) {
		return "", err
	}
	var list struct {
		Teams []Team `json:"teams"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/governance/teams?"+url.Values{"search": {name}}.Encode(), nil, &list); err != nil {
		return "", err
	}
	for _, t := range list.Teams {
		if t.Name == name {
			return t.ID, nil
		}
	}
	return "", fmt.Errorf("bifrostadmin: team %q reported as existing but not found", name)
}

// CreateVirtualKey 创建 VK；重名返回 ErrConflict。
func (c *Client) CreateVirtualKey(ctx context.Context, spec VKSpec) (VirtualKey, error) {
	var out struct {
		VirtualKey VirtualKey `json:"virtual_key"`
	}
	err := c.do(ctx, http.MethodPost, "/api/governance/virtual-keys", spec, &out)
	return out.VirtualKey, err
}

// FindVirtualKeyByName 按名称精确查找 VK。
func (c *Client) FindVirtualKeyByName(ctx context.Context, name string) (VirtualKey, bool, error) {
	var list struct {
		VirtualKeys []VirtualKey `json:"virtual_keys"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/governance/virtual-keys?"+url.Values{"search": {name}}.Encode(), nil, &list); err != nil {
		return VirtualKey{}, false, err
	}
	for _, vk := range list.VirtualKeys {
		if vk.Name == name {
			return vk, true, nil
		}
	}
	return VirtualKey{}, false, nil
}

// GetVirtualKey 按 id 读取 VK（含明文）。
func (c *Client) GetVirtualKey(ctx context.Context, id string) (VirtualKey, error) {
	var out struct {
		VirtualKey VirtualKey `json:"virtual_key"`
	}
	err := c.do(ctx, http.MethodGet, "/api/governance/virtual-keys/"+url.PathEscape(id), nil, &out)
	return out.VirtualKey, err
}

// UpdateVirtualKey 把已有 VK 整体纠正为 spec。existing 是当前 VK：同一 provider 的条目沿用其 id 原地更新，
// 避免删除后重建。Bifrost 要求更新中的 expires_at 是未来时间，因此不能用它停用已过期的 VK（见 SetActive）。
func (c *Client) UpdateVirtualKey(ctx context.Context, existing VirtualKey, spec VKSpec) (VirtualKey, error) {
	ids := map[string]uint{}
	for _, pc := range existing.ProviderConfigs {
		ids[pc.Provider] = pc.ID
	}
	body := spec
	body.ProviderConfigs = make([]ProviderConfig, len(spec.ProviderConfigs))
	for i, pc := range spec.ProviderConfigs {
		pc.ID = ids[pc.Provider]
		body.ProviderConfigs[i] = pc
	}
	var out struct {
		VirtualKey VirtualKey `json:"virtual_key"`
	}
	err := c.do(ctx, http.MethodPut, "/api/governance/virtual-keys/"+url.PathEscape(existing.ID), body, &out)
	return out.VirtualKey, err
}

// SetActive 只修改 VK 的 is_active（其余字段在 Bifrost 更新语义下保持不变），用于撤销与过期后的停用。
func (c *Client) SetActive(ctx context.Context, id string, active bool) error {
	return c.do(ctx, http.MethodPut, "/api/governance/virtual-keys/"+url.PathEscape(id), map[string]any{"is_active": active}, nil)
}

// Matches 报告已有 VK 是否与期望配置一致（KTD12 采用同名 VK 的条件）：
// 启用状态、内容日志开关、每个 provider 的 allowed_models、expires_at（秒级）、team 与预算熔断值。
func Matches(vk VirtualKey, spec VKSpec) bool {
	if vk.IsActive != spec.IsActive {
		return false
	}
	if vk.DisableContentLogging == nil || *vk.DisableContentLogging != spec.DisableContentLogging {
		return false
	}
	if vk.ExpiresAt == nil || vk.ExpiresAt.Unix() != spec.ExpiresAt.Unix() {
		return false
	}
	team := ""
	if vk.TeamID != nil {
		team = *vk.TeamID
	}
	if team != spec.TeamID {
		return false
	}
	want := map[string]map[string]bool{}
	for _, pc := range spec.ProviderConfigs {
		want[pc.Provider] = setOf(pc.AllowedModels)
	}
	got := map[string]map[string]bool{}
	for _, pc := range vk.ProviderConfigs {
		got[pc.Provider] = setOf(pc.AllowedModels)
	}
	if len(want) != len(got) {
		return false
	}
	for p, models := range want {
		if !sameSet(models, got[p]) {
			return false
		}
	}
	if len(spec.Budgets) != len(vk.Budgets) {
		return false
	}
	for i := range spec.Budgets {
		if vk.Budgets[i].ResetDuration != spec.Budgets[i].ResetDuration || abs(vk.Budgets[i].MaxLimit-spec.Budgets[i].MaxLimit) > 1e-9 {
			return false
		}
	}
	return true
}

func setOf(xs []string) map[string]bool {
	s := make(map[string]bool, len(xs))
	for _, x := range xs {
		s[x] = true
	}
	return s
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
