package robot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/store"
	"jevrouting/internal/testutil"
)

// 这些测试对真实嵌入的 Bifrost 运行机器人（只在非 race 那一遍执行，见 testutil.RaceEnabled）。

type lossyAdmin struct {
	*bifrostadmin.Client
	mu       sync.Mutex
	loseNext bool
}

// CreateVirtualKey 在 loseNext 时让 Bifrost 真实创建 VK，但向调用方返回错误（模拟响应丢失）。
func (l *lossyAdmin) CreateVirtualKey(ctx context.Context, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	vk, err := l.Client.CreateVirtualKey(ctx, spec)
	l.mu.Lock()
	lose := l.loseNext
	l.loseNext = false
	l.mu.Unlock()
	if err == nil && lose {
		return bifrostadmin.VirtualKey{}, errors.New("connection reset after write")
	}
	return vk, err
}

type itEnv struct {
	t     *testing.T
	ctx   context.Context
	stack *testutil.Stack
	st    *store.Store
	admin *lossyAdmin
	r     *Robot
}

func newIntegration(t *testing.T) *itEnv {
	t.Helper()
	stack := testutil.StartStack(t, testutil.StackOptions{})
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(context.Background(), []store.Department{{ID: "platform"}}, nil, []store.Principal{
		{ID: "alice", Role: "employee", DepartmentID: "platform"}, {ID: "olivia", Role: "ai_admin"}}); err != nil {
		t.Fatal(err)
	}
	admin := &lossyAdmin{Client: bifrostadmin.New(stack.BaseURL, testutil.TestAdminUser, testutil.TestAdminPassword)}
	return &itEnv{t: t, ctx: context.Background(), stack: stack, st: st, admin: admin, r: New(st, admin, nil, Config{}, nil)}
}

func (e *itEnv) approve(models []string, limit int64) string {
	e.t.Helper()
	gid := store.NewID()
	app := "app-" + gid
	now := time.Now()
	err := e.st.WriteTx(e.ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
			VALUES (?, 'alice', 'platform', '[]', ?, 86400, 'downgrade', 'test', 'approved', 0, 0)`, app, limit); err != nil {
			return err
		}
		return EnqueueIssue(e.ctx, tx, NewGrant{ID: gid, Kind: KindApplied, ApplicationID: app, PrincipalID: "alice", DepartmentID: "platform",
			Models: models, BudgetPolicy: "downgrade", ExpiresAt: now.Add(24 * time.Hour), LimitMicros: &limit}, now)
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return gid
}

func (e *itEnv) grant(id string) store.GrantInfo {
	e.t.Helper()
	g, err := e.st.GrantByID(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return g
}

func (e *itEnv) vk(id string) bifrostadmin.VirtualKey {
	e.t.Helper()
	vk, err := e.admin.GetVirtualKey(e.ctx, id)
	if err != nil {
		e.t.Fatalf("get VK %s: %v", id, err)
	}
	return vk
}

func (e *itEnv) chat(key, model string) int {
	e.t.Helper()
	resp, _ := e.stack.Do(http.MethodPost, "/v1/chat/completions", testutil.ChatJSON(model, "hello", false, nil),
		map[string]string{"Authorization": "Bearer " + key})
	return resp.StatusCode
}

func allowed(vk bifrostadmin.VirtualKey) map[string]string {
	out := map[string]string{}
	for _, pc := range vk.ProviderConfigs {
		m := append([]string(nil), pc.AllowedModels...)
		sort.Strings(m)
		out[pc.Provider] = strings.Join(m, ",")
	}
	return out
}

func TestIntegrationIssueRevealCallRevoke(t *testing.T) {
	e := newIntegration(t)
	gid := e.approve([]string{"mockllm/cheap-mini", "mockllm/std-plus"}, 2_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatalf("issue against real Bifrost: %v", err)
	}
	g := e.grant(gid)
	if g.Status != "active" || g.VKID == "" {
		t.Fatalf("grant = %+v", g)
	}
	vk := e.vk(g.VKID)
	if vk.Name != VKName(gid) || !vk.IsActive || allowed(vk)["mockllm"] != "cheap-mini,std-plus" || len(vk.ProviderConfigs) != 1 {
		t.Fatalf("VK scope = %+v", vk)
	}
	if vk.ExpiresAt == nil || vk.ExpiresAt.Unix() != g.ExpiresAt.Unix() {
		t.Fatalf("VK expires_at = %v, grant expires_at = %v", vk.ExpiresAt, g.ExpiresAt)
	}
	if vk.DisableContentLogging == nil || !*vk.DisableContentLogging {
		t.Fatalf("VK must disable content logging: %v", vk.DisableContentLogging)
	}
	if len(vk.Budgets) != 1 || vk.Budgets[0].MaxLimit != 5.0 || vk.Budgets[0].ResetDuration != "1Y" {
		t.Fatalf("VK breaker budget = %+v, want $5 / 1Y", vk.Budgets)
	}
	if vk.Metadata["jev.grant_id"] != gid || vk.Metadata["jev.department"] != "platform" {
		t.Fatalf("VK metadata = %v", vk.Metadata)
	}
	team, err := e.admin.EnsureTeam(e.ctx, "jev-dept-platform")
	if err != nil || vk.TeamID == nil || *vk.TeamID != team {
		t.Fatalf("VK team = %v, department team = %q (%v)", vk.TeamID, team, err)
	}
	limit := int64(2_000_000)
	if !bifrostadmin.Matches(vk, e.r.spec(g, &limit, team, true)) {
		t.Fatal("issued VK must match the grant spec as read back from Bifrost (adoption relies on it)")
	}

	key, err := e.r.Reveal(e.ctx, gid, "alice")
	if err != nil {
		t.Fatalf("reveal: %v", err)
	}
	sum := sha256.Sum256([]byte(key))
	var hash string
	e.st.R.QueryRow(`SELECT key_sha256 FROM grants WHERE id = ?`, gid).Scan(&hash)
	if !strings.HasPrefix(key, "sk-bf-") || hash != hex.EncodeToString(sum[:]) || !strings.HasPrefix(key, g.KeyPrefix) {
		t.Fatalf("revealed key does not match the recorded hash/prefix")
	}
	// 查看可以重复（计划 003 的 KTD6），每次都拿到同一个 Key。
	if again, err := e.r.Reveal(e.ctx, gid, "alice"); err != nil || again != key {
		t.Fatalf("second reveal: %v", err)
	}

	if code := e.chat(key, "mockllm/cheap-mini"); code != http.StatusOK {
		t.Fatalf("call with the issued key: HTTP %d", code)
	}
	if code := e.chat(key, "mockllm/strong-pro"); code == http.StatusOK {
		t.Fatal("Bifrost must block a model outside the grant scope")
	}

	if changed, err := e.r.RequestRevocation(e.ctx, gid, Actor{Kind: store.ActorPrincipal, ID: "olivia"}, "test"); err != nil || !changed {
		t.Fatalf("revoke: %v %v", changed, err)
	}
	if err := e.r.RevokeNow(e.ctx, gid); err != nil {
		t.Fatalf("deactivate VK: %v", err)
	}
	if vk := e.vk(g.VKID); vk.IsActive {
		t.Fatal("VK must be inactive after revocation")
	}
	if code := e.chat(key, "mockllm/cheap-mini"); code == http.StatusOK {
		t.Fatal("Bifrost must reject a revoked key")
	}
	var leaks int
	e.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE coalesce(details_json, '') LIKE '%sk-bf-%' OR coalesce(reason, '') LIKE '%sk-bf-%'`).Scan(&leaks)
	if leaks != 0 {
		t.Fatal("audit log contains key material")
	}
}

func TestIntegrationConcurrentIssueProducesOneVK(t *testing.T) { // AE4（真实 Bifrost）
	e := newIntegration(t)
	gid := e.approve([]string{"mockllm/cheap-mini"}, 1_000_000)
	r2 := New(e.st, e.admin, nil, Config{}, nil)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rb := e.r
			if i%2 == 1 {
				rb = r2
			}
			errs[i] = rb.issue(e.ctx, gid)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent issue: %v", err)
		}
	}
	var list struct {
		VirtualKeys []bifrostadmin.VirtualKey `json:"virtual_keys"`
	}
	if status := e.stack.Admin(http.MethodGet, "/api/governance/virtual-keys?search="+VKName(gid), nil, &list); status != http.StatusOK {
		t.Fatalf("list VKs: %d", status)
	}
	n := 0
	for _, vk := range list.VirtualKeys {
		if vk.Name == VKName(gid) {
			n++
		}
	}
	g := e.grant(gid)
	if n != 1 || g.Status != "active" || e.vk(g.VKID).Name != VKName(gid) {
		t.Fatalf("%d VKs named %s, grant %+v", n, VKName(gid), g)
	}
}

func TestIntegrationLostCreateIsAdopted(t *testing.T) {
	e := newIntegration(t)
	gid := e.approve([]string{"mockllm/cheap-mini"}, 1_000_000)
	e.admin.loseNext = true
	if err := e.r.IssueNow(e.ctx, gid); err == nil {
		t.Fatal("first attempt must fail (response lost after Bifrost created the VK)")
	}
	created, found, err := e.admin.FindVirtualKeyByName(e.ctx, VKName(gid))
	if err != nil || !found {
		t.Fatalf("Bifrost should hold the VK from the lost call: %v %v", found, err)
	}
	if g := e.grant(gid); g.Status != "issuing" {
		t.Fatalf("grant must stay issuing: %s", g.Status)
	}
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if g := e.grant(gid); g.Status != "active" || g.VKID != created.ID {
		t.Fatalf("retry must adopt VK %s: %+v", created.ID, g)
	}
}

func TestIntegrationMismatchedVKIsCorrectedBeforeAdoption(t *testing.T) {
	e := newIntegration(t)
	gid := e.approve([]string{"mockllm/cheap-mini", "mockllm/std-plus"}, 1_000_000)
	foreign, err := e.admin.CreateVirtualKey(e.ctx, bifrostadmin.VKSpec{Name: VKName(gid), IsActive: true,
		ExpiresAt:       time.Now().Add(time.Hour).UTC().Truncate(time.Second),
		ProviderConfigs: []bifrostadmin.ProviderConfig{{Provider: "mockllm", Weight: 1, AllowedModels: []string{"strong-pro"}, KeyIDs: []string{"*"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatalf("issue with a mismatched same-name VK: %v", err)
	}
	g := e.grant(gid)
	vk := e.vk(foreign.ID)
	if g.Status != "active" || g.VKID != foreign.ID {
		t.Fatalf("grant = %+v", g)
	}
	if allowed(vk)["mockllm"] != "cheap-mini,std-plus" || vk.ExpiresAt.Unix() != g.ExpiresAt.Unix() || vk.DisableContentLogging == nil || !*vk.DisableContentLogging {
		t.Fatalf("adopted VK was not corrected to the grant: %+v", vk)
	}
	if len(vk.ProviderConfigs) != 1 || vk.ProviderConfigs[0].ID != foreign.ProviderConfigs[0].ID {
		t.Fatalf("provider config should be updated in place: before %+v after %+v", foreign.ProviderConfigs, vk.ProviderConfigs)
	}
}

func TestIntegrationBifrostDownThenRecovers(t *testing.T) {
	e := newIntegration(t)
	gid := e.approve([]string{"mockllm/cheap-mini"}, 1_000_000)
	e.stack.Stop()
	if err := e.r.IssueNow(e.ctx, gid); err == nil {
		t.Fatal("issue must fail while Bifrost is down")
	}
	var attempts int
	var lastErr sql.NullString
	e.st.R.QueryRow(`SELECT attempts, last_error FROM outbox WHERE grant_id = ? AND kind = 'issue_vk'`, gid).Scan(&attempts, &lastErr)
	if g := e.grant(gid); g.Status != "issuing" || attempts != 1 || !lastErr.Valid {
		t.Fatalf("grant %s, outbox attempts %d, last_error %v", g.Status, attempts, lastErr)
	}
	e.stack.Restart()
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatalf("issue after Bifrost recovered: %v", err)
	}
	g := e.grant(gid)
	if g.Status != "active" {
		t.Fatalf("grant = %s", g.Status)
	}
	// 由 API 创建的 VK 与 team 必须在 Bifrost 重启后保留（source_of_truth: config.json 且无 governance 段）。
	e.stack.Restart()
	if vk := e.vk(g.VKID); !vk.IsActive || vk.Name != VKName(gid) {
		t.Fatalf("VK after restart = %+v", vk)
	}
}
