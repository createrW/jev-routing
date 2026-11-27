package bifrostadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientUsesBasicAuthAndMapsStatuses(t *testing.T) {
	var gotAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		gotAuth = append(gotAuth, user+":"+pass)
		if !ok || user != "robot" || pass != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/governance/teams":
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/api/governance/teams":
			_ = json.NewEncoder(w).Encode(map[string]any{"teams": []Team{{ID: "t-0", Name: "jev-dept-plat"}, {ID: "t-1", Name: "jev-dept-platform"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/governance/virtual-keys":
			var spec VKSpec
			_ = json.NewDecoder(r.Body).Decode(&spec)
			if spec.Name == "dup" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"virtual_key": VirtualKey{ID: "vk-1", Name: spec.Name, Value: "sk-bf-xyz", IsActive: true}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/governance/virtual-keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"virtual_keys": []VirtualKey{{ID: "vk-a", Name: "dup-2"}, {ID: "vk-b", Name: "dup"}}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/governance/virtual-keys/"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "robot", "secret")
	ctx := context.Background()
	if id, err := c.EnsureTeam(ctx, "jev-dept-platform"); err != nil || id != "t-1" {
		t.Fatalf("EnsureTeam on conflict must find the exact name: %q %v", id, err)
	}
	if vk, err := c.CreateVirtualKey(ctx, VKSpec{Name: "jev-grant-1"}); err != nil || vk.ID != "vk-1" || vk.Value != "sk-bf-xyz" {
		t.Fatalf("create = %+v %v", vk, err)
	}
	if _, err := c.CreateVirtualKey(ctx, VKSpec{Name: "dup"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if vk, ok, err := c.FindVirtualKeyByName(ctx, "dup"); err != nil || !ok || vk.ID != "vk-b" {
		t.Fatalf("find by exact name = %+v %v %v", vk, ok, err)
	}
	if _, err := c.GetVirtualKey(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	for _, a := range gotAuth {
		if a != "robot:secret" {
			t.Fatalf("request without the admin credential: %q", a)
		}
	}
	bad := New(srv.URL, "robot", "wrong")
	if _, err := bad.GetVirtualKey(ctx, "x"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong credential: %v", err)
	}
}

func TestMatches(t *testing.T) {
	exp := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	team := "t-1"
	dcl := true
	spec := VKSpec{IsActive: true, DisableContentLogging: true, ExpiresAt: exp, TeamID: team,
		ProviderConfigs: []ProviderConfig{{Provider: "mockllm", AllowedModels: []string{"a", "b"}}},
		Budgets:         []Budget{{MaxLimit: 3.5, ResetDuration: "1Y"}}}
	vk := VirtualKey{IsActive: true, DisableContentLogging: &dcl, ExpiresAt: &exp, TeamID: &team,
		ProviderConfigs: []ProviderConfig{{Provider: "mockllm", AllowedModels: []string{"b", "a"}}},
		Budgets:         []Budget{{MaxLimit: 3.5, ResetDuration: "1Y"}}}
	if !Matches(vk, spec) {
		t.Fatal("identical configuration (model order aside) must match")
	}
	other := exp.Add(time.Hour)
	for name, mutate := range map[string]func(v *VirtualKey){
		"inactive":        func(v *VirtualKey) { v.IsActive = false },
		"content logging": func(v *VirtualKey) { v.DisableContentLogging = nil },
		"expiry":          func(v *VirtualKey) { v.ExpiresAt = &other },
		"team":            func(v *VirtualKey) { v.TeamID = nil },
		"models": func(v *VirtualKey) {
			v.ProviderConfigs = []ProviderConfig{{Provider: "mockllm", AllowedModels: []string{"a"}}}
		},
		"budget": func(v *VirtualKey) { v.Budgets = []Budget{{MaxLimit: 99, ResetDuration: "1Y"}} },
		"reset":  func(v *VirtualKey) { v.Budgets = []Budget{{MaxLimit: 3.5, ResetDuration: "1M"}} },
		"extra pc": func(v *VirtualKey) {
			v.ProviderConfigs = append(v.ProviderConfigs, ProviderConfig{Provider: "openai", AllowedModels: []string{"x"}})
		},
	} {
		c := vk
		c.ProviderConfigs = append([]ProviderConfig(nil), vk.ProviderConfigs...)
		mutate(&c)
		if Matches(c, spec) {
			t.Errorf("%s mismatch not detected", name)
		}
	}
}
