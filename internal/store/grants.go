package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// GrantInfo 是推理路径需要的 grant 属性（不含 Key 明文）。
type GrantInfo struct {
	ID                    string
	ApplicationID         string
	PrincipalID           string
	DepartmentID          string
	Models                []string
	BudgetPolicy          string
	AllowStrategyOverride bool
	Status                string
	ExpiresAt             time.Time
	VKID                  string
	VKName                string
	KeyPrefix             string
}

const grantCols = `id, application_id, principal_id, department_id, models_json, budget_policy, allow_strategy_override, status,
	expires_at, coalesce(vk_id, ''), vk_name, coalesce(key_prefix, '')`

func scanGrant(row interface{ Scan(...any) error }) (GrantInfo, error) {
	var g GrantInfo
	var models string
	var override int
	var exp int64
	if err := row.Scan(&g.ID, &g.ApplicationID, &g.PrincipalID, &g.DepartmentID, &models, &g.BudgetPolicy, &override, &g.Status,
		&exp, &g.VKID, &g.VKName, &g.KeyPrefix); err != nil {
		return g, err
	}
	if err := json.Unmarshal([]byte(models), &g.Models); err != nil {
		return g, fmt.Errorf("grant %s models_json: %w", g.ID, err)
	}
	g.AllowStrategyOverride, g.ExpiresAt = override == 1, FromMillis(exp)
	return g, nil
}

// GrantByKeyHash 按 Key 的 sha256（hex）查找 grant；网关据此识别员工凭证。
func (s *Store) GrantByKeyHash(ctx context.Context, sha256Hex string) (GrantInfo, error) {
	g, err := scanGrant(s.R.QueryRowContext(ctx, `SELECT `+grantCols+` FROM grants WHERE key_sha256 = ?`, sha256Hex))
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

// GrantByID 按 id 读取 grant。
func (s *Store) GrantByID(ctx context.Context, id string) (GrantInfo, error) {
	g, err := scanGrant(s.R.QueryRowContext(ctx, `SELECT `+grantCols+` FROM grants WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}
