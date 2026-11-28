package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("store: not found")

// Department 是部门目录项。
type Department struct {
	ID     string
	Name   string
	Active bool
}

// Team 是团队目录项；团队属于一个部门（KTD14）。
type Team struct {
	ID           string
	DepartmentID string
	Name         string
	Active       bool
}

// Principal 是可登录控制面的身份目录项（不含 token）。
type Principal struct {
	ID           string
	Name         string
	Role         string
	DepartmentID string
	TeamID       string
	Active       bool
	// AISuspended 表示 AI 管理员停用了此人的 AI 使用权（KTD5）；目录同步不覆盖它。
	AISuspended bool
}

// IsAIUser 报告此人是否是 AI 用户：有效且属于某个部门（计划 003 的 Actors）。停用 AI 使用权的人仍算 AI 用户，只是没有可用的 Key。
func (p Principal) IsAIUser() bool { return p.Active && p.DepartmentID != "" }

// SyncResult 汇总一次目录同步。
type SyncResult struct {
	Upserted    int
	Deactivated int
	// Changed 是新增、重新启用或角色、部门、团队有变化的人员 id（已写审计）。
	Changed []string
	// Removed 是本次被标为 inactive 的人员 id（已写审计；他们的 Key 由机器人回收，KTD5）。
	Removed []string
}

// directoryActor 是目录同步写审计时的 actor id。
const directoryActor = "directory"

// SyncDirectory 用运行时配置覆盖部门、团队与人员目录：存在的写入并标为 active，
// 配置中已移除的标为 inactive，永不删除（审计与账本的外键保持有效，KTD22）。
// 人员的 AI 停用状态不受同步影响。人员的新增、移除以及角色、部门、团队变化各写一条审计（KTD14）。
func (s *Store) SyncDirectory(ctx context.Context, depts []Department, teams []Team, principals []Principal) (SyncResult, error) {
	var res SyncResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		nowT := s.Now()
		now := Millis(nowT)
		keepDept := map[string]bool{}
		for _, d := range depts {
			name := d.Name
			if name == "" {
				name = d.ID
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO departments (id, name, active, created_at, updated_at) VALUES (?, ?, 1, ?, ?)
				ON CONFLICT(id) DO UPDATE SET name = excluded.name, active = 1, updated_at = excluded.updated_at`,
				d.ID, name, now, now); err != nil {
				return fmt.Errorf("upsert department %s: %w", d.ID, err)
			}
			keepDept[d.ID] = true
			res.Upserted++
		}
		keepTeam := map[string]bool{}
		for _, t := range teams {
			name := t.Name
			if name == "" {
				name = t.ID
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO teams (id, department_id, name, active, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?)
				ON CONFLICT(id) DO UPDATE SET department_id = excluded.department_id, name = excluded.name, active = 1, updated_at = excluded.updated_at`,
				t.ID, t.DepartmentID, name, now, now); err != nil {
				return fmt.Errorf("upsert team %s: %w", t.ID, err)
			}
			keepTeam[t.ID] = true
			res.Upserted++
		}
		keepPrincipal := map[string]bool{}
		for _, p := range principals {
			name := p.Name
			if name == "" {
				name = p.ID
			}
			before, existed, err := principalForSync(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id, name, role, department_id, team_id, active, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, 1, ?, ?)
				ON CONFLICT(id) DO UPDATE SET name = excluded.name, role = excluded.role, department_id = excluded.department_id,
					team_id = excluded.team_id, active = 1, updated_at = excluded.updated_at`,
				p.ID, name, p.Role, nullable(p.DepartmentID), nullable(p.TeamID), now, now); err != nil {
				return fmt.Errorf("upsert principal %s: %w", p.ID, err)
			}
			keepPrincipal[p.ID] = true
			res.Upserted++
			after := principalSyncState{Role: p.Role, DepartmentID: p.DepartmentID, TeamID: p.TeamID, Active: true}
			action := ""
			switch {
			case !existed:
				action = "directory.principal.added"
			case before != after:
				action = "directory.principal.changed"
			}
			if action != "" {
				if err := InsertAudit(ctx, tx, nowT, AuditEntry{ActorKind: ActorSystem, ActorID: directoryActor, Action: action,
					ObjectType: "principal", ObjectID: p.ID, BeforeState: before.String(existed), AfterState: after.String(true)}); err != nil {
					return err
				}
				res.Changed = append(res.Changed, p.ID)
			}
		}
		removed, err := deactivateMissing(ctx, tx, "principals", keepPrincipal, now)
		if err != nil {
			return err
		}
		for _, id := range removed {
			if err := InsertAudit(ctx, tx, nowT, AuditEntry{ActorKind: ActorSystem, ActorID: directoryActor, Action: "directory.principal.removed",
				ObjectType: "principal", ObjectID: id, BeforeState: "active", AfterState: "inactive",
				Reason: "removed from the organisation config"}); err != nil {
				return err
			}
		}
		res.Removed = removed
		res.Deactivated += len(removed)
		n, err := deactivateMissing(ctx, tx, "teams", keepTeam, now)
		if err != nil {
			return err
		}
		res.Deactivated += len(n)
		n, err = deactivateMissing(ctx, tx, "departments", keepDept, now)
		res.Deactivated += len(n)
		return err
	})
	return res, err
}

// principalSyncState 是目录同步比较的人员字段。
type principalSyncState struct {
	Role, DepartmentID, TeamID string
	Active                     bool
}

func (p principalSyncState) String(existed bool) string {
	if !existed {
		return ""
	}
	state := "active"
	if !p.Active {
		state = "inactive"
	}
	return fmt.Sprintf("%s role=%s department=%s team=%s", state, p.Role, p.DepartmentID, p.TeamID)
}

func principalForSync(ctx context.Context, tx *sql.Tx, id string) (principalSyncState, bool, error) {
	var st principalSyncState
	var dept, team sql.NullString
	var active int
	err := tx.QueryRowContext(ctx, `SELECT role, department_id, team_id, active FROM principals WHERE id = ?`, id).
		Scan(&st.Role, &dept, &team, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return principalSyncState{}, false, nil
	}
	if err != nil {
		return principalSyncState{}, false, err
	}
	st.DepartmentID, st.TeamID, st.Active = dept.String, team.String, active == 1
	return st, true, nil
}

// deactivateMissing 把表里 active 但不在 keep 中的行标为 inactive，返回这些行的 id。
func deactivateMissing(ctx context.Context, tx *sql.Tx, table string, keep map[string]bool, now int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM `+table+` WHERE active = 1`)
	if err != nil {
		return nil, err
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET active = 0, updated_at = ? WHERE id = ?`, now, id); err != nil {
			return nil, err
		}
	}
	return stale, nil
}

const principalColumns = `id, name, role, coalesce(department_id, ''), coalesce(team_id, ''), active, ai_suspended`

func scanPrincipal(row interface{ Scan(...any) error }) (Principal, error) {
	var p Principal
	var active, suspended int
	if err := row.Scan(&p.ID, &p.Name, &p.Role, &p.DepartmentID, &p.TeamID, &active, &suspended); err != nil {
		return Principal{}, err
	}
	p.Active, p.AISuspended = active == 1, suspended == 1
	return p, nil
}

// GetPrincipal 按 id 读取 principal（含 inactive）。
func (s *Store) GetPrincipal(ctx context.Context, id string) (Principal, error) {
	p, err := scanPrincipal(s.R.QueryRowContext(ctx, `SELECT `+principalColumns+` FROM principals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrNotFound
	}
	return p, err
}

// ListPrincipals 返回全部人员（含 inactive），按 id 排序。
func (s *Store) ListPrincipals(ctx context.Context) ([]Principal, error) {
	rows, err := s.R.QueryContext(ctx, `SELECT `+principalColumns+` FROM principals ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Principal
	for rows.Next() {
		p, err := scanPrincipal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListTeams 返回全部团队（含 inactive），按部门与 id 排序。
func (s *Store) ListTeams(ctx context.Context) ([]Team, error) {
	rows, err := s.R.QueryContext(ctx, `SELECT id, department_id, name, active FROM teams ORDER BY department_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Team
	for rows.Next() {
		var t Team
		var active int
		if err := rows.Scan(&t.ID, &t.DepartmentID, &t.Name, &active); err != nil {
			return nil, err
		}
		t.Active = active == 1
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListDepartments 返回全部部门。
func (s *Store) ListDepartments(ctx context.Context) ([]Department, error) {
	rows, err := s.R.QueryContext(ctx, `SELECT id, name, active FROM departments ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Department
	for rows.Next() {
		var d Department
		var active int
		if err := rows.Scan(&d.ID, &d.Name, &active); err != nil {
			return nil, err
		}
		d.Active = active == 1
		out = append(out, d)
	}
	return out, rows.Err()
}
