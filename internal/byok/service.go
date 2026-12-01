package byok

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/pricing"
	"jevrouting/internal/ssrf"
	"jevrouting/internal/store"
)

const (
	KindAnthropic  = "anthropic"
	KindSelfHosted = "self_hosted"

	ProtocolAnthropicMessages     = "anthropic_messages"
	ProtocolOpenAIChatCompletions = "openai_chat_completions"

	StatusActive   = "active"
	StatusDisabled = "disabled"

	DefaultAnthropicBaseURL = "https://api.anthropic.com"
)

var allowedAnthropicModels = map[string]models.Tier{
	"claude-sonnet-4-6": models.TierStd,
	"claude-opus-4-6":   models.TierStrong,
}

// ValidationError 表示业务或参数校验失败，控制面据此映射到对应 HTTP 状态码。
type ValidationError struct {
	Status  int
	Code    string
	Message string
}

func (e *ValidationError) Error() string { return e.Code + ": " + e.Message }

// Supports 描述连接暴露模型的能力声明。
type Supports struct {
	Stream bool `json:"stream"`
	Tools  bool `json:"tools"`
	Vision bool `json:"vision"`
	JSON   bool `json:"json"`
}

// ConnectionView 是对外展示的 BYOK 连接元数据（绝不包含明文或密文凭据）。
type ConnectionView struct {
	ID                    string            `json:"id"`
	PrincipalID           string            `json:"principal_id"`
	Name                  string            `json:"name"`
	Kind                  string            `json:"kind"`
	Protocol              string            `json:"protocol"`
	BaseURL               string            `json:"base_url"`
	SecretMasked          string            `json:"secret_masked"`
	Models                []string          `json:"models"`
	ModelTiers            map[string]string `json:"model_tiers"`
	Supports              Supports          `json:"supports"`
	ContextWindow         int               `json:"context_window"`
	MaxOutputTokens       int               `json:"max_output_tokens"`
	PricingKnown          bool              `json:"pricing_known"`
	InputMicroUSDPerMTok  *int64            `json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok *int64            `json:"output_micro_usd_per_mtok"`
	AllowAuto             bool              `json:"allow_auto"`
	Status                string            `json:"status"`
	Version               int               `json:"version"`
	CreatedAt             string            `json:"created_at"`
	UpdatedAt             string            `json:"updated_at"`
}

// RuntimeConnection 包含供网关注入与解密上游凭据的密文信息（仅内部使用）。
type RuntimeConnection struct {
	ConnectionView
	Ciphertext []byte
	Nonce      []byte
	KeyID      string
}

// CreateInput 是创建 BYOK 连接的输入。
type CreateInput struct {
	Name                  string            `json:"name"`
	Kind                  string            `json:"kind"`
	Protocol              string            `json:"protocol"`
	BaseURL               string            `json:"base_url"`
	Secret                string            `json:"secret"`
	APIKey                string            `json:"api_key"`
	Models                []string          `json:"models"`
	ModelTiers            map[string]string `json:"model_tiers"`
	Supports              *Supports         `json:"supports"`
	ContextWindow         *int              `json:"context_window"`
	MaxOutputTokens       *int              `json:"max_output_tokens"`
	PricingKnown          *bool             `json:"pricing_known"`
	InputMicroUSDPerMTok  *int64            `json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok *int64            `json:"output_micro_usd_per_mtok"`
	AllowAuto             *bool             `json:"allow_auto"`
}

// UpdateInput 是局部更新 BYOK 连接的输入。
type UpdateInput struct {
	Name                  *string           `json:"name"`
	Protocol              *string           `json:"protocol"`
	BaseURL               *string           `json:"base_url"`
	Secret                *string           `json:"secret"`
	APIKey                *string           `json:"api_key"`
	Models                []string          `json:"models"`
	ModelTiers            map[string]string `json:"model_tiers"`
	Supports              *Supports         `json:"supports"`
	ContextWindow         *int              `json:"context_window"`
	MaxOutputTokens       *int              `json:"max_output_tokens"`
	PricingKnown          *bool             `json:"pricing_known"`
	InputMicroUSDPerMTok  *int64            `json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok *int64            `json:"output_micro_usd_per_mtok"`
	AllowAuto             *bool             `json:"allow_auto"`
}

// ServiceConfig 配置 BYOK 连接管理服务。
type ServiceConfig struct {
	Store                      *store.Store
	MasterKey                  [32]byte
	KeyID                      string
	AllowedPrivate             []netip.Prefix
	AllowHTTPForAllowedPrivate bool
	Now                        func() time.Time
}

// Service 管理每用户的 BYOK 连接与内部账本 grant。
type Service struct {
	st                         *store.Store
	masterKey                  [32]byte
	keyID                      string
	allowedPrivate             []netip.Prefix
	allowHTTPForAllowedPrivate bool
	now                        func() time.Time
}

// NewService 创建 BYOK 连接服务。
func NewService(cfg ServiceConfig) *Service {
	now := cfg.Now
	if now == nil {
		if cfg.Store != nil {
			now = cfg.Store.Now
		} else {
			now = time.Now
		}
	}
	keyID := cfg.KeyID
	if keyID == "" {
		keyID = "v1"
	}
	return &Service{
		st:                         cfg.Store,
		masterKey:                  cfg.MasterKey,
		keyID:                      keyID,
		allowedPrivate:             append([]netip.Prefix(nil), cfg.AllowedPrivate...),
		allowHTTPForAllowedPrivate: cfg.AllowHTTPForAllowedPrivate,
		now:                        now,
	}
}

// EnsureByokGrant 为指定人员幂等创建 kind='byok' 的内部 grant 与无上限 budget_account。
// 确保 BYOK 流量同样走真实的 ledger.Admit / RegisterAttempt / Finalize / Verify 闭环且保持零漂移。
func (s *Service) EnsureByokGrant(ctx context.Context, principalID string) (string, error) {
	var grantID string
	err := s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var active, suspended int
		var dept sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT active, ai_suspended, department_id FROM principals WHERE id = ?`, principalID).
			Scan(&active, &suspended, &dept)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if active != 1 || suspended != 0 {
			return &ValidationError{Status: 403, Code: "ai_suspended", Message: "principal is inactive or suspended"}
		}

		now := s.now()
		nowMs := store.Millis(now)
		var existingID, status string
		err = tx.QueryRowContext(ctx, `SELECT id, status FROM grants WHERE principal_id = ? AND kind = 'byok'`, principalID).
			Scan(&existingID, &status)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			grantID = store.NewID()
			expiresAt := store.Millis(now.AddDate(50, 0, 0))
			var deptVal any
			if dept.Valid && dept.String != "" {
				deptVal = dept.String
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO grants
				(id, kind, principal_id, department_id, models_json, budget_policy, allow_strategy_override, status, expires_at, vk_name, created_at, updated_at)
				VALUES (?, 'byok', ?, ?, '[]', 'downgrade', 1, 'active', ?, ?, ?, ?)`,
				grantID, principalID, deptVal, expiresAt, "byok:"+principalID, nowMs, nowMs); err != nil {
				return err
			}
			return ledger.CreateGrantAccount(ctx, tx, grantID, nil, nowMs)
		case err != nil:
			return err
		default:
			grantID = existingID
			if status != "active" {
				if _, err := tx.ExecContext(ctx, `UPDATE grants SET status = 'active', updated_at = ? WHERE id = ?`, nowMs, grantID); err != nil {
					return err
				}
			}
			var hasAcct int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM budget_accounts WHERE id = ?`, ledger.GrantAccountID(grantID)).Scan(&hasAcct); err != nil {
				return err
			}
			if hasAcct == 0 {
				return ledger.CreateGrantAccount(ctx, tx, grantID, nil, nowMs)
			}
			return nil
		}
	})
	return grantID, err
}

// CreateConnection 校验、加密并保存一条新的 BYOK 连接。
func (s *Service) CreateConnection(ctx context.Context, principalID string, in CreateInput) (ConnectionView, error) {
	spec, secret, err := s.normalizeCreate(in)
	if err != nil {
		return ConnectionView{}, err
	}
	id := store.NewID()
	ct, nonce, err := EncryptSecret(s.masterKey, principalID, id, spec.Kind, secret)
	if err != nil {
		return ConnectionView{}, err
	}
	masked := MaskSecret(secret)
	modelsJSON, _ := json.Marshal(spec.Models)
	tiersJSON, _ := json.Marshal(spec.ModelTiers)
	supportsJSON, _ := json.Marshal(spec.Supports)
	now := s.now()
	nowMs := store.Millis(now)

	var out ConnectionView
	err = s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_connections
			(id, principal_id, name, kind, protocol, base_url, secret_ciphertext, secret_nonce, secret_key_id, secret_masked,
			 models_json, model_tiers_json, supports_json, context_window, max_output_tokens, pricing_known,
			 input_micro_usd_per_mtok, output_micro_usd_per_mtok, allow_auto, status, version, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			id, principalID, spec.Name, spec.Kind, spec.Protocol, spec.BaseURL, ct, nonce, s.keyID, masked,
			string(modelsJSON), string(tiersJSON), string(supportsJSON), spec.ContextWindow, spec.MaxOutputTokens,
			boolToInt(spec.PricingKnown), nullInt64Ptr(spec.InputMicroUSDPerMTok), nullInt64Ptr(spec.OutputMicroUSDPerMTok),
			boolToInt(spec.AllowAuto), StatusActive, nowMs, nowMs); err != nil {
			if store.IsUnique(err) {
				return &ValidationError{Status: 409, Code: "conflict", Message: fmt.Sprintf("connection name %q already exists", spec.Name)}
			}
			return err
		}
		if err := store.InsertAudit(ctx, tx, now, store.AuditEntry{
			ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "byok.connection.create",
			ObjectType: "user_connection", ObjectID: id, AfterState: StatusActive,
			Details: map[string]any{"kind": spec.Kind, "protocol": spec.Protocol, "name": spec.Name, "models": spec.Models},
		}); err != nil {
			return err
		}
		var scanErr error
		out, scanErr = scanConnectionView(tx.QueryRowContext(ctx, connViewSelect+` WHERE id = ? AND principal_id = ?`, id, principalID))
		return scanErr
	})
	return out, err
}

// ListConnections 返回本人名下的全部 BYOK 连接（严格按 principal_id 隔离）。
func (s *Service) ListConnections(ctx context.Context, principalID string) ([]ConnectionView, error) {
	rows, err := s.st.R.QueryContext(ctx, connViewSelect+` WHERE principal_id = ? ORDER BY created_at ASC, id ASC`, principalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConnectionView{}
	for rows.Next() {
		v, err := scanConnectionView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetConnection 按 id 读取本人连接；跨用户或不存在返回 store.ErrNotFound。
func (s *Service) GetConnection(ctx context.Context, principalID, connID string) (ConnectionView, error) {
	v, err := scanConnectionView(s.st.R.QueryRowContext(ctx, connViewSelect+` WHERE id = ? AND principal_id = ?`, connID, principalID))
	if errors.Is(err, sql.ErrNoRows) {
		return v, store.ErrNotFound
	}
	return v, err
}

// UpdateConnection 局部更新本人连接配置，校验通过后递增 version 并落库审计。
func (s *Service) UpdateConnection(ctx context.Context, principalID, connID string, in UpdateInput) (ConnectionView, error) {
	var out ConnectionView
	err := s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := scanRuntimeConnection(tx.QueryRowContext(ctx, connRuntimeSelect+` WHERE id = ? AND principal_id = ?`, connID, principalID))
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		merged, newSecret, hasNewSecret, err := s.mergeUpdate(cur.ConnectionView, in)
		if err != nil {
			return err
		}
		ct, nonce, keyID, masked := cur.Ciphertext, cur.Nonce, cur.KeyID, cur.SecretMasked
		if hasNewSecret {
			ct, nonce, err = EncryptSecret(s.masterKey, principalID, connID, merged.Kind, newSecret)
			if err != nil {
				return err
			}
			keyID = s.keyID
			masked = MaskSecret(newSecret)
		}
		modelsJSON, _ := json.Marshal(merged.Models)
		tiersJSON, _ := json.Marshal(merged.ModelTiers)
		supportsJSON, _ := json.Marshal(merged.Supports)
		now := s.now()
		nowMs := store.Millis(now)

		if _, err := tx.ExecContext(ctx, `UPDATE user_connections SET
			name = ?, protocol = ?, base_url = ?, secret_ciphertext = ?, secret_nonce = ?, secret_key_id = ?, secret_masked = ?,
			models_json = ?, model_tiers_json = ?, supports_json = ?, context_window = ?, max_output_tokens = ?,
			pricing_known = ?, input_micro_usd_per_mtok = ?, output_micro_usd_per_mtok = ?, allow_auto = ?,
			version = version + 1, updated_at = ?
			WHERE id = ? AND principal_id = ?`,
			merged.Name, merged.Protocol, merged.BaseURL, ct, nonce, keyID, masked,
			string(modelsJSON), string(tiersJSON), string(supportsJSON), merged.ContextWindow, merged.MaxOutputTokens,
			boolToInt(merged.PricingKnown), nullInt64Ptr(merged.InputMicroUSDPerMTok), nullInt64Ptr(merged.OutputMicroUSDPerMTok),
			boolToInt(merged.AllowAuto), nowMs, connID, principalID); err != nil {
			if store.IsUnique(err) {
				return &ValidationError{Status: 409, Code: "conflict", Message: fmt.Sprintf("connection name %q already exists", merged.Name)}
			}
			return err
		}
		if err := store.InsertAudit(ctx, tx, now, store.AuditEntry{
			ActorKind: store.ActorPrincipal, ActorID: principalID, Action: "byok.connection.update",
			ObjectType: "user_connection", ObjectID: connID,
			Details: map[string]any{"name": merged.Name, "models": merged.Models, "secret_rotated": hasNewSecret, "version": cur.Version + 1},
		}); err != nil {
			return err
		}
		out, err = scanConnectionView(tx.QueryRowContext(ctx, connViewSelect+` WHERE id = ? AND principal_id = ?`, connID, principalID))
		return err
	})
	return out, err
}

// SetConnectionStatus 启用或停用本人连接，状态变更时递增 version 并落库审计。
func (s *Service) SetConnectionStatus(ctx context.Context, principalID, connID, status string) (ConnectionView, error) {
	if status != StatusActive && status != StatusDisabled {
		return ConnectionView{}, &ValidationError{Status: 400, Code: "invalid_request", Message: "status must be active or disabled"}
	}
	var out ConnectionView
	err := s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var before string
		err := tx.QueryRowContext(ctx, `SELECT status FROM user_connections WHERE id = ? AND principal_id = ?`, connID, principalID).Scan(&before)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		now := s.now()
		nowMs := store.Millis(now)
		if before != status {
			if _, err := tx.ExecContext(ctx, `UPDATE user_connections SET status = ?, version = version + 1, updated_at = ? WHERE id = ? AND principal_id = ?`,
				status, nowMs, connID, principalID); err != nil {
				return err
			}
			action := "byok.connection.disable"
			if status == StatusActive {
				action = "byok.connection.enable"
			}
			if err := store.InsertAudit(ctx, tx, now, store.AuditEntry{
				ActorKind: store.ActorPrincipal, ActorID: principalID, Action: action,
				ObjectType: "user_connection", ObjectID: connID, BeforeState: before, AfterState: status,
			}); err != nil {
				return err
			}
		}
		out, err = scanConnectionView(tx.QueryRowContext(ctx, connViewSelect+` WHERE id = ? AND principal_id = ?`, connID, principalID))
		return err
	})
	return out, err
}

// LoadActiveConnections 加载指定用户当前全部处于 active 状态的连接（按创建时间升序）。
func (s *Service) LoadActiveConnections(ctx context.Context, principalID string) ([]RuntimeConnection, error) {
	rows, err := s.st.R.QueryContext(ctx, connRuntimeSelect+` WHERE principal_id = ? AND status = 'active' ORDER BY created_at ASC, id ASC`, principalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RuntimeConnection
	for rows.Next() {
		rc, err := scanRuntimeConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rc)
	}
	return out, rows.Err()
}

// LoadActiveConnection 在每次发起 attempt 前重新查库确认连接仍属于本人且处于 active 状态。
func (s *Service) LoadActiveConnection(ctx context.Context, principalID, connID string) (RuntimeConnection, error) {
	rc, err := scanRuntimeConnection(s.st.R.QueryRowContext(ctx, connRuntimeSelect+` WHERE id = ? AND principal_id = ? AND status = 'active'`, connID, principalID))
	if errors.Is(err, sql.ErrNoRows) {
		return rc, store.ErrNotFound
	}
	return rc, err
}

// DecryptSecret 解密连接凭据（使用 principal_id + connection_id + kind 作为 AAD）。
func (s *Service) DecryptSecret(rc RuntimeConnection) (string, error) {
	return DecryptSecret(s.masterKey, rc.PrincipalID, rc.ID, rc.Kind, rc.Ciphertext, rc.Nonce)
}

func (s *Service) normalizeCreate(in CreateInput) (ConnectionView, string, error) {
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 80 {
		return ConnectionView{}, "", &ValidationError{Status: 400, Code: "invalid_request", Message: "name must be 1 to 80 characters"}
	}
	kind := strings.TrimSpace(in.Kind)
	if kind != KindAnthropic && kind != KindSelfHosted {
		return ConnectionView{}, "", &ValidationError{Status: 400, Code: "invalid_request", Message: "kind must be anthropic or self_hosted"}
	}

	proto := strings.TrimSpace(in.Protocol)
	switch kind {
	case KindAnthropic:
		if proto == "" {
			proto = ProtocolAnthropicMessages
		}
		if proto != ProtocolAnthropicMessages {
			return ConnectionView{}, "", &ValidationError{Status: 400, Code: "unsupported_protocol", Message: "anthropic connections only support anthropic_messages"}
		}
	case KindSelfHosted:
		if proto == "" {
			proto = ProtocolOpenAIChatCompletions
		}
		if proto != ProtocolOpenAIChatCompletions {
			return ConnectionView{}, "", &ValidationError{Status: 400, Code: "unsupported_protocol", Message: "self_hosted connections only support openai_chat_completions"}
		}
	}

	baseURL := strings.TrimSpace(in.BaseURL)
	if kind == KindAnthropic && baseURL == "" {
		baseURL = DefaultAnthropicBaseURL
	}
	if baseURL == "" {
		return ConnectionView{}, "", &ValidationError{Status: 400, Code: "invalid_url", Message: "base_url is required"}
	}
	if _, err := ssrf.ValidateURL(baseURL, s.allowedPrivate, s.allowHTTPForAllowedPrivate); err != nil {
		return ConnectionView{}, "", &ValidationError{Status: 400, Code: "invalid_url", Message: err.Error()}
	}
	baseURL = strings.TrimRight(baseURL, "/")

	rawSecret := in.Secret
	if in.Secret != "" && in.APIKey != "" && in.Secret != in.APIKey {
		return ConnectionView{}, "", &ValidationError{Status: 400, Code: "invalid_request", Message: "secret and api_key cannot conflict"}
	}
	if rawSecret == "" {
		rawSecret = in.APIKey
	}

	if kind == KindAnthropic {
		if err := ValidateAnthropicSecret(rawSecret); err != nil {
			return ConnectionView{}, "", err
		}
	} else {
		if err := ValidateSelfHostedSecret(rawSecret); err != nil {
			return ConnectionView{}, "", err
		}
	}

	modelsList, tiers, err := validateModelsAndTiers(kind, in.Models, in.ModelTiers)
	if err != nil {
		return ConnectionView{}, "", err
	}

	sup := defaultSupports(kind)
	if in.Supports != nil {
		sup = *in.Supports
	}

	ctxWin, maxOut := defaultLimits(kind)
	if in.ContextWindow != nil {
		ctxWin = *in.ContextWindow
	}
	if in.MaxOutputTokens != nil {
		maxOut = *in.MaxOutputTokens
	}
	if ctxWin <= 0 || maxOut <= 0 || ctxWin < maxOut {
		return ConnectionView{}, "", &ValidationError{Status: 400, Code: "invalid_request",
			Message: "context_window and max_output_tokens must be positive and context_window >= max_output_tokens"}
	}

	pricingKnown, inPrice, outPrice, err := normalizePricing(kind, modelsList, in.PricingKnown, in.InputMicroUSDPerMTok, in.OutputMicroUSDPerMTok)
	if err != nil {
		return ConnectionView{}, "", err
	}

	allowAuto := true
	if in.AllowAuto != nil {
		allowAuto = *in.AllowAuto
	}

	return ConnectionView{
		Name:                  name,
		Kind:                  kind,
		Protocol:              proto,
		BaseURL:               baseURL,
		Models:                modelsList,
		ModelTiers:            tiers,
		Supports:              sup,
		ContextWindow:         ctxWin,
		MaxOutputTokens:       maxOut,
		PricingKnown:          pricingKnown,
		InputMicroUSDPerMTok:  inPrice,
		OutputMicroUSDPerMTok: outPrice,
		AllowAuto:             allowAuto,
	}, rawSecret, nil
}

func (s *Service) mergeUpdate(cur ConnectionView, in UpdateInput) (ConnectionView, string, bool, error) {
	next := cur
	if in.Name != nil {
		next.Name = strings.TrimSpace(*in.Name)
		if n := utf8.RuneCountInString(next.Name); n < 1 || n > 80 {
			return next, "", false, &ValidationError{Status: 400, Code: "invalid_request", Message: "name must be 1 to 80 characters"}
		}
	}
	if in.Protocol != nil {
		p := strings.TrimSpace(*in.Protocol)
		if (next.Kind == KindAnthropic && p != ProtocolAnthropicMessages) ||
			(next.Kind == KindSelfHosted && p != ProtocolOpenAIChatCompletions) {
			return next, "", false, &ValidationError{Status: 400, Code: "unsupported_protocol", Message: fmt.Sprintf("protocol %q is not supported for %s", p, next.Kind)}
		}
		next.Protocol = p
	}
	if in.BaseURL != nil {
		u := strings.TrimSpace(*in.BaseURL)
		if _, err := ssrf.ValidateURL(u, s.allowedPrivate, s.allowHTTPForAllowedPrivate); err != nil {
			return next, "", false, &ValidationError{Status: 400, Code: "invalid_url", Message: err.Error()}
		}
		next.BaseURL = strings.TrimRight(u, "/")
	}

	hasNewSecret := false
	newSecret := ""
	if in.Secret != nil && in.APIKey != nil && *in.Secret != *in.APIKey {
		return next, "", false, &ValidationError{Status: 400, Code: "invalid_request", Message: "secret and api_key cannot conflict"}
	}
	secretPtr := in.Secret
	if secretPtr == nil {
		secretPtr = in.APIKey
	}
	if secretPtr != nil {
		hasNewSecret = true
		newSecret = *secretPtr
		if next.Kind == KindAnthropic {
			if err := ValidateAnthropicSecret(newSecret); err != nil {
				return next, "", false, err
			}
		} else {
			if err := ValidateSelfHostedSecret(newSecret); err != nil {
				return next, "", false, err
			}
		}
	}

	rawModels := next.Models
	if in.Models != nil {
		rawModels = in.Models
	}
	rawTiers := next.ModelTiers
	if in.ModelTiers != nil {
		rawTiers = in.ModelTiers
	}
	modelsList, tiers, err := validateModelsAndTiers(next.Kind, rawModels, rawTiers)
	if err != nil {
		return next, "", false, err
	}
	next.Models = modelsList
	next.ModelTiers = tiers

	if in.Supports != nil {
		next.Supports = *in.Supports
	}
	if in.ContextWindow != nil {
		next.ContextWindow = *in.ContextWindow
	}
	if in.MaxOutputTokens != nil {
		next.MaxOutputTokens = *in.MaxOutputTokens
	}
	if next.ContextWindow <= 0 || next.MaxOutputTokens <= 0 || next.ContextWindow < next.MaxOutputTokens {
		return next, "", false, &ValidationError{Status: 400, Code: "invalid_request",
			Message: "context_window and max_output_tokens must be positive and context_window >= max_output_tokens"}
	}

	pk := &next.PricingKnown
	if in.PricingKnown != nil {
		pk = in.PricingKnown
	}
	inP := next.InputMicroUSDPerMTok
	if in.InputMicroUSDPerMTok != nil {
		inP = in.InputMicroUSDPerMTok
	}
	outP := next.OutputMicroUSDPerMTok
	if in.OutputMicroUSDPerMTok != nil {
		outP = in.OutputMicroUSDPerMTok
	}
	if in.PricingKnown != nil && !*in.PricingKnown && in.InputMicroUSDPerMTok == nil && in.OutputMicroUSDPerMTok == nil {
		inP, outP = nil, nil
	}
	pricingKnown, normIn, normOut, err := normalizePricing(next.Kind, next.Models, pk, inP, outP)
	if err != nil {
		return next, "", false, err
	}
	next.PricingKnown = pricingKnown
	next.InputMicroUSDPerMTok = normIn
	next.OutputMicroUSDPerMTok = normOut

	if in.AllowAuto != nil {
		next.AllowAuto = *in.AllowAuto
	}
	return next, newSecret, hasNewSecret, nil
}

func validateModelsAndTiers(kind string, rawModels []string, rawTiers map[string]string) ([]string, map[string]string, error) {
	if len(rawModels) == 0 {
		return nil, nil, &ValidationError{Status: 400, Code: "invalid_model", Message: "models must be a non-empty array"}
	}
	seen := map[string]bool{}
	modelsList := make([]string, 0, len(rawModels))
	tiers := make(map[string]string, len(rawModels))
	for _, raw := range rawModels {
		m := strings.TrimSpace(raw)
		if m == "" || len(m) > 128 {
			return nil, nil, &ValidationError{Status: 400, Code: "invalid_model", Message: "model name must be 1 to 128 characters"}
		}
		if seen[m] {
			return nil, nil, &ValidationError{Status: 400, Code: "invalid_model", Message: fmt.Sprintf("duplicate model %q", m)}
		}
		seen[m] = true
		var defaultTier models.Tier
		if kind == KindAnthropic {
			t, ok := allowedAnthropicModels[m]
			if !ok {
				return nil, nil, &ValidationError{Status: 400, Code: "invalid_model",
					Message: fmt.Sprintf("anthropic connections only allow claude-sonnet-4-6 and claude-opus-4-6, got %q", m)}
			}
			defaultTier = t
		} else {
			// 自部署模型默认 std，不预设其等于弱模型或免费模型。
			defaultTier = models.TierStd
		}
		tier := defaultTier
		if rawTiers != nil {
			if override, ok := rawTiers[m]; ok && override != "" {
				parsed, err := models.ParseTier(override)
				if err != nil {
					return nil, nil, &ValidationError{Status: 400, Code: "invalid_request", Message: err.Error()}
				}
				tier = parsed
			}
		}
		modelsList = append(modelsList, m)
		tiers[m] = string(tier)
	}
	for k := range rawTiers {
		if !seen[k] {
			return nil, nil, &ValidationError{Status: 400, Code: "invalid_model", Message: fmt.Sprintf("model_tiers references unknown model %q", k)}
		}
	}
	return modelsList, tiers, nil
}

func defaultSupports(kind string) Supports {
	if kind == KindAnthropic {
		return Supports{Stream: true, Tools: true, Vision: true, JSON: true}
	}
	return Supports{Stream: true}
}

func defaultLimits(kind string) (ctxWin, maxOut int) {
	if kind == KindAnthropic {
		return 200000, 8192
	}
	return 32768, 4096
}

func normalizePricing(kind string, modelsList []string, pk *bool, inP, outP *int64) (bool, *int64, *int64, error) {
	// 若显式给了 pricing_known=false，必须按未定价处理，不能把未知单价填 0 冒充免费。
	if pk != nil && !*pk {
		return false, nil, nil, nil
	}
	if inP != nil || outP != nil {
		if inP == nil || outP == nil || *inP <= 0 || *outP <= 0 {
			return false, nil, nil, &ValidationError{Status: 400, Code: "invalid_request",
				Message: "both input_micro_usd_per_mtok and output_micro_usd_per_mtok must be positive integers when pricing is configured (otherwise set pricing_known=false)"}
		}
		v1, v2 := *inP, *outP
		return true, &v1, &v2, nil
	}
	if pk != nil && *pk {
		if kind == KindAnthropic {
			inDef, outDef := defaultAnthropicPrice(modelsList)
			return true, &inDef, &outDef, nil
		}
		return false, nil, nil, &ValidationError{Status: 400, Code: "invalid_request",
			Message: "pricing_known=true requires input_micro_usd_per_mtok and output_micro_usd_per_mtok"}
	}
	if kind == KindAnthropic {
		inDef, outDef := defaultAnthropicPrice(modelsList)
		return true, &inDef, &outDef, nil
	}
	// 自部署连接未配置单价时，明确标记 pricing_known=false。
	return false, nil, nil, nil
}

func defaultAnthropicPrice(modelsList []string) (int64, int64) {
	if len(modelsList) == 1 && modelsList[0] == "claude-opus-4-6" {
		return 15_000_000, 75_000_000
	}
	return 3_000_000, 15_000_000
}

// priceForModel 返回连接中指定模型的定价快照。
func (rc RuntimeConnection) priceForModel(modelName string) pricing.Price {
	if !rc.PricingKnown || rc.InputMicroUSDPerMTok == nil || rc.OutputMicroUSDPerMTok == nil {
		return pricing.Price{Unpriced: true}
	}
	// 若 Anthropic 连接同时包含 sonnet 与 opus 且使用默认 sonnet 单价，在未显式改价时不低估 opus。
	inP, outP := *rc.InputMicroUSDPerMTok, *rc.OutputMicroUSDPerMTok
	if rc.Kind == KindAnthropic && modelName == "claude-opus-4-6" && inP == 3_000_000 && outP == 15_000_000 {
		inP, outP = 15_000_000, 75_000_000
	}
	return pricing.Price{InputMicroUSDPerMTok: inP, OutputMicroUSDPerMTok: outP}
}

const connViewSelect = `SELECT id, principal_id, name, kind, protocol, base_url, secret_masked,
	models_json, model_tiers_json, supports_json, context_window, max_output_tokens,
	pricing_known, input_micro_usd_per_mtok, output_micro_usd_per_mtok, allow_auto, status, version, created_at, updated_at
	FROM user_connections`

const connRuntimeSelect = `SELECT id, principal_id, name, kind, protocol, base_url, secret_masked,
	models_json, model_tiers_json, supports_json, context_window, max_output_tokens,
	pricing_known, input_micro_usd_per_mtok, output_micro_usd_per_mtok, allow_auto, status, version, created_at, updated_at,
	secret_ciphertext, secret_nonce, secret_key_id
	FROM user_connections`

type rowScanner interface{ Scan(...any) error }

func scanConnectionView(row rowScanner) (ConnectionView, error) {
	var v ConnectionView
	var modelsJSON, tiersJSON, supportsJSON string
	var pricingKnown, allowAuto int
	var inPrice, outPrice sql.NullInt64
	var createdMs, updatedMs int64
	if err := row.Scan(&v.ID, &v.PrincipalID, &v.Name, &v.Kind, &v.Protocol, &v.BaseURL, &v.SecretMasked,
		&modelsJSON, &tiersJSON, &supportsJSON, &v.ContextWindow, &v.MaxOutputTokens,
		&pricingKnown, &inPrice, &outPrice, &allowAuto, &v.Status, &v.Version, &createdMs, &updatedMs); err != nil {
		return v, err
	}
	if err := hydrateConnectionJSON(&v, modelsJSON, tiersJSON, supportsJSON, pricingKnown, allowAuto, inPrice, outPrice, createdMs, updatedMs); err != nil {
		return v, err
	}
	return v, nil
}

func scanRuntimeConnection(row rowScanner) (RuntimeConnection, error) {
	var rc RuntimeConnection
	var modelsJSON, tiersJSON, supportsJSON string
	var pricingKnown, allowAuto int
	var inPrice, outPrice sql.NullInt64
	var createdMs, updatedMs int64
	if err := row.Scan(&rc.ID, &rc.PrincipalID, &rc.Name, &rc.Kind, &rc.Protocol, &rc.BaseURL, &rc.SecretMasked,
		&modelsJSON, &tiersJSON, &supportsJSON, &rc.ContextWindow, &rc.MaxOutputTokens,
		&pricingKnown, &inPrice, &outPrice, &allowAuto, &rc.Status, &rc.Version, &createdMs, &updatedMs,
		&rc.Ciphertext, &rc.Nonce, &rc.KeyID); err != nil {
		return rc, err
	}
	if err := hydrateConnectionJSON(&rc.ConnectionView, modelsJSON, tiersJSON, supportsJSON, pricingKnown, allowAuto, inPrice, outPrice, createdMs, updatedMs); err != nil {
		return rc, err
	}
	return rc, nil
}

func hydrateConnectionJSON(v *ConnectionView, modelsJSON, tiersJSON, supportsJSON string, pricingKnown, allowAuto int, inPrice, outPrice sql.NullInt64, createdMs, updatedMs int64) error {
	if err := json.Unmarshal([]byte(modelsJSON), &v.Models); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(tiersJSON), &v.ModelTiers); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(supportsJSON), &v.Supports); err != nil {
		return err
	}
	v.PricingKnown = pricingKnown == 1
	v.AllowAuto = allowAuto == 1
	if inPrice.Valid {
		val := inPrice.Int64
		v.InputMicroUSDPerMTok = &val
	}
	if outPrice.Valid {
		val := outPrice.Int64
		v.OutputMicroUSDPerMTok = &val
	}
	v.CreatedAt = store.FromMillis(createdMs).UTC().Format(time.RFC3339Nano)
	v.UpdatedAt = store.FromMillis(updatedMs).UTC().Format(time.RFC3339Nano)
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
