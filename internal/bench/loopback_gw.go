package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
)

// LoopbackGateway 使用本仓库真实的 store + ledger + policy + router + mockllm
// 组成可复现的本机闭环压测网关（不依赖外部网络或未完成模块，且兼容 -race）。
type LoopbackGateway struct {
	BaseURL  string
	MockURL  string
	APIKey   string
	GrantID  string
	Store    *store.Store
	Ledger   *ledger.Ledger
	Registry *models.Registry
	Router   *router.Router
	Mock     *mockllm.Server

	srv      *httptest.Server
	mockSrv  *httptest.Server
	tmpDir   string
	inFlight atomic.Int64
	seq      atomic.Int64
	httpCli  *http.Client
	pol      policy.Settings
}

// LoopbackOptions 配置内置可复现压测网关。
type LoopbackOptions struct {
	MockDefaultLatency time.Duration
	MockStreamInterval time.Duration
	ModelsPath         string
}

// StartLoopbackGateway 启动内置可复现闭环压测网关。
func StartLoopbackGateway(opts LoopbackOptions) (*LoopbackGateway, error) {
	tmpDir, err := os.MkdirTemp("", "jevbench-gw-*")
	if err != nil {
		return nil, err
	}
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "jev.db"), store.Options{})
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	if _, err := st.SyncDirectory(ctx,
		[]store.Department{{ID: "platform", Name: "平台工程部"}},
		[]store.Team{{ID: "platform-infra", Name: "基础设施组", DepartmentID: "platform"}},
		[]store.Principal{{ID: "alice", Name: "Alice", Role: "employee", DepartmentID: "platform", TeamID: "platform-infra"}},
	); err != nil {
		st.Close()
		return nil, fmt.Errorf("sync directory: %w", err)
	}

	reg, err := loadBenchRegistry(opts.ModelsPath)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("load registry: %w", err)
	}

	apiKey := "sk-jevbench-loopback-0123456789abcdef"
	grantID := "grant-jevbench-01"
	now := time.Now().UTC()
	var modelIDs []string
	for _, m := range reg.Models() {
		if m.Provider == "mockllm" {
			modelIDs = append(modelIDs, m.ID)
		}
	}
	modelsJSON, _ := json.Marshal(modelIDs)
	exp := now.Add(24 * time.Hour)
	if _, err := st.W.ExecContext(ctx, `INSERT INTO grants (id, kind, principal_id, department_id, models_json, budget_policy,
		allow_strategy_override, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, created_at, updated_at)
		VALUES (?, 'default', 'alice', 'platform', ?, 'downgrade', 1, 'active', ?, 'jevbench-vk', 'vk-bench', ?, ?, ?, ?)`,
		grantID, string(modelsJSON), store.Millis(exp), apiKey[:10], store.KeyHash(apiKey), store.Millis(now), store.Millis(now)); err != nil {
		st.Close()
		return nil, fmt.Errorf("insert grant: %w", err)
	}
	if _, err := st.W.ExecContext(ctx, `INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at)
		VALUES (?, 'grant', ?, NULL, ?, ?)`,
		ledger.GrantAccountID(grantID), grantID, store.Millis(now), store.Millis(now)); err != nil {
		st.Close()
		return nil, fmt.Errorf("insert budget account: %w", err)
	}

	mock := mockllm.New(mockllm.Config{
		DefaultLatency:        opts.MockDefaultLatency,
		StreamInterval:        opts.MockStreamInterval,
		DeterministicTaskMode: true,
	})
	mockSrv := httptest.NewServer(mock.Handler())

	cfg := defaultBenchConfig("")
	cfg.Jev.Deadline = config.Duration(800 * time.Millisecond)
	led := ledger.New(st, nil).WithQuota(ledger.QuotaConfig{
		Location:             time.UTC,
		DailyBaseMicros:      10_000_000_000, // $10,000/day 防止压测被日限额阻断
		MaxExtraPerDayMicros: 10_000_000_000,
	})
	rt := router.New(jev.NewMock(cfg.Jev.MaxStateChars), cfg.Router, cfg.Jev)

	gw := &LoopbackGateway{
		APIKey:   apiKey,
		GrantID:  grantID,
		Store:    st,
		Ledger:   led,
		Registry: reg,
		Router:   rt,
		Mock:     mock,
		MockURL:  mockSrv.URL,
		mockSrv:  mockSrv,
		tmpDir:   tmpDir,
		httpCli: &http.Client{
			Timeout:   60 * time.Second,
			Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 128},
		},
		pol: policy.Settings{
			MaxFallbacks:           cfg.Policy.MaxFallbacks,
			DefaultMaxOutputTokens: int64(cfg.Policy.DefaultMaxOutputTokens),
			TailAllowanceTokens:    cfg.Reconcile.TailAllowanceTokens,
			CapabilityFloor:        true,
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", gw.handleInference(mockllm.ProtocolOpenAI))
	mux.HandleFunc("POST /v1/messages", gw.handleInference(mockllm.ProtocolAnthropic))
	gw.srv = httptest.NewServer(mux)
	gw.BaseURL = gw.srv.URL
	cleanupDir = false
	return gw, nil
}

// Close 关闭网关、mockllm 与临时数据库目录。
func (g *LoopbackGateway) Close() {
	if g.srv != nil {
		g.srv.Close()
	}
	if g.Mock != nil {
		g.Mock.Close()
	}
	if g.mockSrv != nil {
		g.mockSrv.Close()
	}
	if g.Store != nil {
		_ = g.Store.Close()
	}
	if g.tmpDir != "" {
		_ = os.RemoveAll(g.tmpDir)
	}
}

// InFlight 返回当前网关内在途请求数。
func (g *LoopbackGateway) InFlight() int64 { return g.inFlight.Load() }

// HeldReservationsCount 查询当前仍停留在 held 状态的预留数量。
func (g *LoopbackGateway) HeldReservationsCount(ctx context.Context) (int, error) {
	var n int
	err := g.Store.R.QueryRowContext(ctx, `SELECT count(*) FROM reservations WHERE state = 'held'`).Scan(&n)
	return n, err
}

// VerifyDrifts 运行账本一致性校验并返回漂移条目数。
func (g *LoopbackGateway) VerifyDrifts(ctx context.Context) (int, error) {
	rep, err := g.Ledger.Verify(ctx)
	if err != nil {
		return 0, err
	}
	return len(rep.Drifts), nil
}

// TargetBaseURL 返回网关监听地址。
func (g *LoopbackGateway) TargetBaseURL() string { return g.BaseURL }

// TargetAPIKey 返回网关授权凭证。
func (g *LoopbackGateway) TargetAPIKey() string { return g.APIKey }

func loadBenchRegistry(path string) (*models.Registry, error) {
	if path != "" {
		if reg, err := models.Load(path, func(string) string { return "" }); err == nil {
			return reg, nil
		}
	}
	// 内置回退模型表，保证在任意工作目录运行 jevbench 时均零外部依赖可启。
	tmpYAML := `providers:
  - name: mockllm
    custom_base_provider: openai
    base_url: http://127.0.0.1:18080
    keyless: true
models:
  - id: mockllm/cheap-mini
    tier: cheap
    input_micro_usd_per_mtok: 100000
    output_micro_usd_per_mtok: 400000
    context_window: 16000
    max_output_tokens: 4096
    supports: {stream: true, tools: false, vision: false, json: true}
  - id: mockllm/std-plus
    tier: std
    input_micro_usd_per_mtok: 1000000
    output_micro_usd_per_mtok: 4000000
    context_window: 64000
    max_output_tokens: 8192
    supports: {stream: true, tools: true, vision: false, json: true}
  - id: mockllm/strong-pro
    tier: strong
    input_micro_usd_per_mtok: 5000000
    output_micro_usd_per_mtok: 20000000
    context_window: 128000
    max_output_tokens: 16384
    supports: {stream: true, tools: true, vision: true, json: true}
`
	f, err := os.CreateTemp("", "jevbench-models-*.yaml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(tmpYAML); err != nil {
		f.Close()
		return nil, err
	}
	f.Close()
	return models.Load(f.Name(), func(string) string { return "" })
}

func (g *LoopbackGateway) handleInference(protocol string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g.inFlight.Add(1)
		defer g.inFlight.Add(-1)

		reqID := fmt.Sprintf("bench-%d", g.seq.Add(1))
		ctx := r.Context()

		// 1. Auth 阶段计时
		authStart := time.Now()
		cred := extractCredentialFromRequest(r)
		if cred == "" {
			http.Error(w, `{"error":{"code":"invalid_api_key"}}`, http.StatusUnauthorized)
			return
		}
		grant, err := g.Store.GrantByKeyHash(ctx, store.KeyHash(cred))
		if err != nil {
			http.Error(w, `{"error":{"code":"invalid_api_key"}}`, http.StatusUnauthorized)
			return
		}
		authMS := float64(time.Since(authStart).Microseconds()) / 1000.0

		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, `{"error":{"code":"invalid_request"}}`, http.StatusBadRequest)
			return
		}
		var reqPayload map[string]any
		if err := json.Unmarshal(bodyBytes, &reqPayload); err != nil {
			http.Error(w, `{"error":{"code":"invalid_request"}}`, http.StatusBadRequest)
			return
		}
		stream, _ := reqPayload["stream"].(bool)
		lastUser := extractLastUserFromBody(reqPayload)

		// 2. Route 阶段计时
		routeStart := time.Now()
		strategy := router.Strategy(r.Header.Get("x-jev-strategy"))
		if strategy == "" {
			strategy = router.StrategyJev
		}
		pb, err := g.Ledger.PathRemaining(ctx, grant.ID)
		if err != nil {
			http.Error(w, `{"error":{"code":"ledger_unavailable"}}`, http.StatusServiceUnavailable)
			return
		}
		budget := policy.Budget{RemainingMicros: pb.RemainingMicros, Unlimited: pb.Unlimited()}
		promptEst := int64(len(lastUser)/4 + 12)
		features := policy.Features{PromptTokensEst: promptEst, Stream: stream}
		gp := policy.Grant{Models: grant.Models, BudgetPolicy: grant.BudgetPolicy}
		prep := policy.Prepare(g.Registry.Models(), gp, features, g.pol, budget)
		if prep.Rejection != nil {
			http.Error(w, `{"error":{"code":"rejected"}}`, http.StatusBadRequest)
			return
		}
		dec := g.Router.Decide(ctx, strategy, router.Signals{
			PromptTokensEst: promptEst,
			LastUserMessage: lastUser,
		}, jev.Input{LastUserMessage: lastUser})
		admitTier, _ := prep.EffectiveTier(dec.DesiredTier)
		cands, _ := prep.Plan(admitTier, gp)
		if len(cands) == 0 {
			http.Error(w, `{"error":{"code":"no_capable_model"}}`, http.StatusBadRequest)
			return
		}
		routeMS := float64(time.Since(routeStart).Microseconds()) / 1000.0

		// 3. Admit 阶段计时（真实 SQLite BEGIN IMMEDIATE 事务预留）
		admitStart := time.Now()
		ledgerCands := make([]ledger.Candidate, len(cands))
		for i, c := range cands {
			chain := make([]ledger.ChainAttempt, len(c.Chain))
			for j, a := range c.Chain {
				chain[j] = ledger.ChainAttempt{Model: a.Model, Price: a.Price, MaxOutputTokens: a.MaxOutputTokens}
			}
			ledgerCands[i] = ledger.Candidate{Model: c.Model, Tier: string(c.Tier), Chain: chain, ReserveMicros: c.ReserveMicros}
		}
		adm, err := g.Ledger.Admit(ctx, ledger.AdmitRequest{
			ReservationID:       reqID,
			GrantID:             grant.ID,
			Candidates:          ledgerCands,
			DesiredTier:         string(admitTier),
			PromptTokensEst:     promptEst,
			MaxOutputTokens:     g.pol.DefaultMaxOutputTokens,
			TailAllowanceTokens: g.pol.TailAllowanceTokens,
		})
		if err != nil {
			http.Error(w, `{"error":{"code":"admit_failed"}}`, http.StatusServiceUnavailable)
			return
		}
		chosenModel := adm.Chosen.Model
		if err := g.Ledger.RegisterAttempt(ctx, ledger.AttemptStart{
			ReservationID: reqID,
			AttemptNo:     0,
			Model:         chosenModel,
		}); err != nil {
			g.finalizeDetached(reqID, ledger.AttemptEvidence{AttemptNo: 0, UsageState: ledger.UsageNoneDefinitive, Outcome: "error"})
			http.Error(w, `{"error":{"code":"attempt_failed"}}`, http.StatusServiceUnavailable)
			return
		}
		admitMS := float64(time.Since(admitStart).Microseconds()) / 1000.0

		// 转发到 mockllm（去掉 mockllm/ 前缀）
		reqPayload["model"] = strings.TrimPrefix(chosenModel, "mockllm/")
		if stream && protocol == mockllm.ProtocolOpenAI {
			reqPayload["stream_options"] = map[string]any{"include_usage": true}
		}
		upBody, _ := json.Marshal(reqPayload)
		upPath := "/v1/chat/completions"
		if protocol == mockllm.ProtocolAnthropic {
			upPath = "/v1/messages"
		}
		upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, g.MockURL+upPath, bytes.NewReader(upBody))
		if err != nil {
			g.finalizeDetached(reqID, ledger.AttemptEvidence{AttemptNo: 0, UsageState: ledger.UsageNoneDefinitive, Outcome: "error"})
			http.Error(w, `{"error":{"code":"upstream_build"}}`, http.StatusBadGateway)
			return
		}
		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set(mockllm.CorrelationHeader, reqID)
		upReq.Header.Set("Authorization", "Bearer up-bench-key")

		upResp, err := g.httpCli.Do(upReq)
		if err != nil {
			g.finalizeDetached(reqID, ledger.AttemptEvidence{AttemptNo: 0, UsageState: ledger.UsageNoneDefinitive, Outcome: "cancelled"})
			if ctx.Err() == nil {
				http.Error(w, `{"error":{"code":"upstream_error"}}`, http.StatusBadGateway)
			}
			return
		}
		defer upResp.Body.Close()

		w.Header().Set("x-jev-request-id", reqID)
		w.Header().Set("X-Jev-Auth-Ms", fmt.Sprintf("%.3f", authMS))
		w.Header().Set("X-Jev-Route-Ms", fmt.Sprintf("%.3f", routeMS))
		w.Header().Set("X-Jev-Admit-Ms", fmt.Sprintf("%.3f", admitMS))
		if ct := upResp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(upResp.StatusCode)

		if !stream || upResp.StatusCode != http.StatusOK {
			respBytes, readErr := io.ReadAll(upResp.Body)
			if readErr == nil {
				_, _ = w.Write(respBytes)
			}
			ev := extractNonStreamEvidence(protocol, upResp.StatusCode, respBytes, readErr)
			g.finalizeDetached(reqID, ev)
			return
		}

		// 流式转发并逐块 flush，同时捕获 usage 与终态。
		flusher, _ := w.(http.Flusher)
		sc := bufio.NewScanner(upResp.Body)
		sc.Buffer(make([]byte, 64*1024), 4<<20)
		var deliveredBytes int64
		var promptToks, compToks int64
		var sawUsage, sawTerminal bool
		for sc.Scan() {
			line := sc.Text()
			if _, werr := io.WriteString(w, line+"\n"); werr != nil {
				break
			}
			if flusher != nil && line == "" {
				flusher.Flush()
			}
			if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				deliveredBytes += int64(len(data))
				if data == "[DONE]" {
					sawTerminal = true
					continue
				}
				var obj map[string]any
				if json.Unmarshal([]byte(data), &obj) == nil {
					if t, _ := obj["type"].(string); t == "message_stop" {
						sawTerminal = true
					}
					if u, ok := obj["usage"].(map[string]any); ok {
						if p, ok := asInt64(u["prompt_tokens"]); ok {
							promptToks = p
						}
						if p, ok := asInt64(u["input_tokens"]); ok {
							promptToks = p
						}
						if c, ok := asInt64(u["completion_tokens"]); ok {
							compToks = c
							sawUsage = true
						}
						if c, ok := asInt64(u["output_tokens"]); ok {
							compToks = c
							sawUsage = true
						}
					}
					if msg, ok := obj["message"].(map[string]any); ok {
						if u, ok := msg["usage"].(map[string]any); ok {
							if p, ok := asInt64(u["input_tokens"]); ok {
								promptToks = p
							}
						}
					}
				}
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
		var ev ledger.AttemptEvidence
		switch {
		case ctx.Err() != nil || !sawTerminal:
			est := max(int64(1), (deliveredBytes+1)/2)
			ev = ledger.AttemptEvidence{
				AttemptNo:                0,
				UsageState:               ledger.UsageAmbiguous,
				Outcome:                  "cancelled",
				StatusCode:               499,
				DeliveredOutputTokensEst: &est,
			}
		case sawUsage:
			ev = ledger.AttemptEvidence{
				AttemptNo:        0,
				UsageState:       ledger.UsageReported,
				Outcome:          "success",
				StatusCode:       200,
				PromptTokens:     promptToks,
				CompletionTokens: compToks,
			}
		default:
			ev = ledger.AttemptEvidence{
				AttemptNo:  0,
				UsageState: ledger.UsageNoneDefinitive,
				Outcome:    "success",
				StatusCode: 200,
			}
		}
		g.finalizeDetached(reqID, ev)
	}
}

func (g *LoopbackGateway) finalizeDetached(reqID string, ev ledger.AttemptEvidence) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = g.Ledger.Finalize(ctx, ledger.FinalizeRequest{
		ReservationID: reqID,
		Attempts:      []ledger.AttemptEvidence{ev},
	})
}

func extractNonStreamEvidence(protocol string, status int, body []byte, readErr error) ledger.AttemptEvidence {
	if readErr != nil || status != http.StatusOK {
		return ledger.AttemptEvidence{
			AttemptNo:  0,
			UsageState: ledger.UsageNoneDefinitive,
			Outcome:    "error",
			StatusCode: status,
		}
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return ledger.AttemptEvidence{AttemptNo: 0, UsageState: ledger.UsageNoneDefinitive, Outcome: "success", StatusCode: status}
	}
	u, ok := obj["usage"].(map[string]any)
	if !ok {
		return ledger.AttemptEvidence{AttemptNo: 0, UsageState: ledger.UsageNoneDefinitive, Outcome: "success", StatusCode: status}
	}
	var pToks, cToks int64
	if protocol == mockllm.ProtocolAnthropic {
		pToks, _ = asInt64(u["input_tokens"])
		cToks, _ = asInt64(u["output_tokens"])
	} else {
		pToks, _ = asInt64(u["prompt_tokens"])
		cToks, _ = asInt64(u["completion_tokens"])
	}
	return ledger.AttemptEvidence{
		AttemptNo:        0,
		UsageState:       ledger.UsageReported,
		Outcome:          "success",
		StatusCode:       status,
		PromptTokens:     pToks,
		CompletionTokens: cToks,
	}
}

func extractCredentialFromRequest(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("x-api-key")); v != "" {
		return v
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return auth
}

func defaultBenchConfig(path string) config.Config {
	if path != "" {
		if loaded, err := config.Load(path); err == nil {
			return *loaded
		}
	}
	if loaded, err := config.Load("config/jev.example.yaml"); err == nil {
		return *loaded
	}
	cfg := config.Defaults()
	hasToolsTrue := true
	cfg.Router.StaticRules = []config.StaticRule{
		{Name: "tools", HasTools: &hasToolsTrue, Tier: "std"},
		{Name: "code", KeywordsAny: []string{"```", "func ", "def ", "class ", "select ", "stack trace", "报错", "代码"}, Tier: "std"},
		{Name: "long_prompt", MinPromptTokens: 6000, Tier: "strong"},
		{Name: "reasoning", KeywordsAny: []string{"证明", "推导", "prove", "derive", "step by step"}, Tier: "strong"},
	}
	return cfg
}

func extractLastUserFromBody(body map[string]any) string {
	msgs, ok := body["messages"].([]any)
	if !ok {
		return ""
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			if s, ok := m["content"].(string); ok {
				return s
			}
		}
	}
	return ""
}

func asInt64(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	return int64(f), true
}
