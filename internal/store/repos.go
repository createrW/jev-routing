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

// Principal 是可登录控制面的身份目录项（不含 token）。
type Principal struct {
	ID           string
	Name         string
	Role         string
	DepartmentID string
	Active       bool
}

// SyncResult 汇总一次目录同步。
type SyncResult struct {
	Upserted    int
	Deactivated int
}

// SyncDirectory 用运行时配置覆盖部门与 principal 目录：存在的写入并标为 active，
// 配置中已移除的标为 inactive，永不删除（审计与账本的外键保持有效，KTD22）。
func (s *Store) SyncDirectory(ctx context.Context, depts []Department, principals []Principal) (SyncResult, error) {
	var res SyncResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := Millis(s.Now())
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
		keepPrincipal := map[string]bool{}
		for _, p := range principals {
			name := p.Name
			if name == "" {
				name = p.ID
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id, name, role, department_id, active, created_at, updated_at)
				VALUES (?, ?, ?, ?, 1, ?, ?)
				ON CONFLICT(id) DO UPDATE SET name = excluded.name, role = excluded.role, department_id = excluded.department_id,
					active = 1, updated_at = excluded.updated_at`,
				p.ID, name, p.Role, nullable(p.DepartmentID), now, now); err != nil {
				return fmt.Errorf("upsert principal %s: %w", p.ID, err)
			}
			keepPrincipal[p.ID] = true
			res.Upserted++
		}
		n, err := deactivateMissing(ctx, tx, "principals", keepPrincipal, now)
		if err != nil {
			return err
		}
		res.Deactivated += n
		n, err = deactivateMissing(ctx, tx, "departments", keepDept, now)
		res.Deactivated += n
		return err
	})
	return res, err
}

func deactivateMissing(ctx context.Context, tx *sql.Tx, table string, keep map[string]bool, now int64) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM `+table+` WHERE active = 1`)
	if err != nil {
		return 0, err
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	rows.Close()
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET active = 0, updated_at = ? WHERE id = ?`, now, id); err != nil {
			return 0, err
		}
	}
	return len(stale), nil
}

// GetPrincipal 按 id 读取 principal（含 inactive）。
func (s *Store) GetPrincipal(ctx context.Context, id string) (Principal, error) {
	var p Principal
	var dept sql.NullString
	var active int
	err := s.R.QueryRowContext(ctx, `SELECT id, name, role, department_id, active FROM principals WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Role, &dept, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrNotFound
	}
	if err != nil {
		return Principal{}, err
	}
	p.DepartmentID, p.Active = dept.String, active == 1
	return p, nil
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
