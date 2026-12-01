package bench

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/valyala/fasthttp"

	"jevrouting/internal/byok"
	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/ssrf"
	"jevrouting/internal/store"
)

type staticTokenLookup map[string]string

func (m staticTokenLookup) Lookup(tok string) (string, bool) {
	id, ok := m[tok]
	return id, ok
}

// ByokLoopbackGateway 装配真实的 byok.Gateway + byok.Service + ledger + router + mockllm 闭环压测实例。
type ByokLoopbackGateway struct {
	BaseURL string
	MockURL string
	APIKey  string
	Store   *store.Store
	Ledger  *ledger.Ledger
	Gateway *byok.Gateway
	Mock    *mockllm.Server

	mockSrv *httptest.Server
	ln      net.Listener
	srv     *fasthttp.Server
	tmpDir  string
}

// StartByokLoopbackGateway 启动端到端 BYOK 闭环压测网关（覆盖 Bearer 鉴权、AES-GCM 解密、SSRF 校验、路由、账本结算）。
func StartByokLoopbackGateway(opts LoopbackOptions) (*ByokLoopbackGateway, error) {
	tmpDir, err := os.MkdirTemp("", "jevbench-byok-*")
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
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
		_ = st.Close()
		return nil, fmt.Errorf("sync directory: %w", err)
	}

	masterKey, _, err := byok.LoadMasterKey(func(k string) string {
		if k == byok.EnvMasterKey {
			return strings.Repeat("11", 32)
		}
		return ""
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("load master key: %w", err)
	}
	allowLoopback, _ := ssrf.ParseCIDRs([]string{"127.0.0.1/32", "::1/128"})
	svc := byok.NewService(byok.ServiceConfig{
		Store:                      st,
		MasterKey:                  masterKey,
		KeyID:                      "v1",
		AllowedPrivate:             allowLoopback,
		AllowHTTPForAllowedPrivate: true,
	})

	mock := mockllm.New(mockllm.Config{
		DefaultLatency:        opts.MockDefaultLatency,
		StreamInterval:        opts.MockStreamInterval,
		DeterministicTaskMode: true,
	})
	mockSrv := httptest.NewServer(mock.Handler())

	pricingKnown := true
	allowAuto := true
	inCheap, outCheap := int64(100_000), int64(400_000)
	inStd, outStd := int64(3_000_000), int64(15_000_000)
	inStrong, outStrong := int64(15_000_000), int64(75_000_000)
	sup := &byok.Supports{Stream: true, Tools: true, Vision: true, JSON: true}
	_, err = svc.CreateConnection(ctx, "alice", byok.CreateInput{
		Name: "bench-cheap", Kind: byok.KindSelfHosted, Protocol: byok.ProtocolOpenAIChatCompletions,
		BaseURL: mockSrv.URL + "/v1", Secret: "sk-bench-cheap-0001",
		Models: []string{"cheap-mini"}, ModelTiers: map[string]string{"cheap-mini": "cheap"},
		Supports: sup, PricingKnown: &pricingKnown,
		InputMicroUSDPerMTok: &inCheap, OutputMicroUSDPerMTok: &outCheap, AllowAuto: &allowAuto,
	})
	if err != nil {
		mockSrv.Close()
		_ = st.Close()
		return nil, fmt.Errorf("create cheap connection: %w", err)
	}
	_, err = svc.CreateConnection(ctx, "alice", byok.CreateInput{
		Name: "bench-std", Kind: byok.KindSelfHosted, Protocol: byok.ProtocolOpenAIChatCompletions,
		BaseURL: mockSrv.URL + "/v1", Secret: "sk-bench-std-0002",
		Models: []string{"std-plus"}, ModelTiers: map[string]string{"std-plus": "std"},
		Supports: sup, PricingKnown: &pricingKnown,
		InputMicroUSDPerMTok: &inStd, OutputMicroUSDPerMTok: &outStd, AllowAuto: &allowAuto,
	})
	if err != nil {
		mockSrv.Close()
		_ = st.Close()
		return nil, fmt.Errorf("create std connection: %w", err)
	}
	_, err = svc.CreateConnection(ctx, "alice", byok.CreateInput{
		Name: "bench-strong", Kind: byok.KindSelfHosted, Protocol: byok.ProtocolOpenAIChatCompletions,
		BaseURL: mockSrv.URL + "/v1", Secret: "sk-bench-strong-0003",
		Models: []string{"strong-pro"}, ModelTiers: map[string]string{"strong-pro": "strong"},
		Supports: sup, PricingKnown: &pricingKnown,
		InputMicroUSDPerMTok: &inStrong, OutputMicroUSDPerMTok: &outStrong, AllowAuto: &allowAuto,
	})
	if err != nil {
		mockSrv.Close()
		_ = st.Close()
		return nil, fmt.Errorf("create strong connection: %w", err)
	}

	cfg := defaultBenchConfig("")
	cfg.Jev.Deadline = config.Duration(800 * time.Millisecond)
	cfg.Reconcile.ProviderRequestTimeout = config.Duration(10 * time.Second)
	cfg.Reconcile.StreamIdleTimeout = config.Duration(5 * time.Second)
	cfg.Reconcile.MaxStreamDuration = config.Duration(30 * time.Second)

	apiKey := "tok-jevbench-byok-0123456789abcdef"
	led := ledger.New(st, nil).WithQuota(ledger.QuotaConfig{
		Location:             time.UTC,
		DailyBaseMicros:      10_000_000_000,
		MaxExtraPerDayMicros: 10_000_000_000,
	})
	rt := router.New(jev.NewMock(cfg.Jev.MaxStateChars), cfg.Router, cfg.Jev)
	gw := byok.NewGateway(byok.GatewayDeps{
		Service:                    svc,
		Store:                      st,
		Ledger:                     led,
		Router:                     rt,
		Policy:                     policy.Settings{MaxFallbacks: cfg.Policy.MaxFallbacks, DefaultMaxOutputTokens: int64(cfg.Policy.DefaultMaxOutputTokens), TailAllowanceTokens: cfg.Reconcile.TailAllowanceTokens, CapabilityFloor: true},
		DefaultStrategy:            router.StrategyJev,
		Tokens:                     staticTokenLookup{apiKey: "alice"},
		DevMode:                    true,
		Reconcile:                  cfg.Reconcile,
		AllowedPrivate:             allowLoopback,
		AllowHTTPForAllowedPrivate: true,
		MaxInFlightGlobal:          256,
		MaxInFlightPerConn:         128,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		mockSrv.Close()
		_ = st.Close()
		return nil, err
	}
	srv := &fasthttp.Server{Handler: gw.HandleFastHTTP}
	go func() { _ = srv.Serve(ln) }()

	cleanup = false
	return &ByokLoopbackGateway{
		BaseURL: "http://" + ln.Addr().String(),
		MockURL: mockSrv.URL,
		APIKey:  apiKey,
		Store:   st,
		Ledger:  led,
		Gateway: gw,
		Mock:    mock,
		mockSrv: mockSrv,
		ln:      ln,
		srv:     srv,
		tmpDir:  tmpDir,
	}, nil
}

// Close 排空在途请求并关闭 BYOK 网关、mockllm 与临时数据库目录。
func (g *ByokLoopbackGateway) Close() {
	if g.Gateway != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		g.Gateway.Drain(ctx)
		cancel()
	}
	if g.srv != nil {
		_ = g.srv.Shutdown()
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

// InFlight 返回 BYOK 网关当前全局在途请求数。
func (g *ByokLoopbackGateway) InFlight() int64 { return int64(g.Gateway.ActiveCount()) }

// HeldReservationsCount 查询当前仍停留在 held 状态的预留数量。
func (g *ByokLoopbackGateway) HeldReservationsCount(ctx context.Context) (int, error) {
	var n int
	err := g.Store.R.QueryRowContext(ctx, `SELECT count(*) FROM reservations WHERE state = 'held'`).Scan(&n)
	return n, err
}

// VerifyDrifts 运行账本一致性校验并返回漂移条目数。
func (g *ByokLoopbackGateway) VerifyDrifts(ctx context.Context) (int, error) {
	rep, err := g.Ledger.Verify(ctx)
	if err != nil {
		return 0, err
	}
	return len(rep.Drifts), nil
}

// TargetBaseURL 返回网关监听地址。
func (g *ByokLoopbackGateway) TargetBaseURL() string { return g.BaseURL }

// TargetAPIKey 返回网关 Bearer token。
func (g *ByokLoopbackGateway) TargetAPIKey() string { return g.APIKey }
