package approval

import (
	"context"
	"database/sql"
)

// 审批层级（KTD7）：一级是申请人所在团队的团队负责人，二级是申请人所在部门的部门负责人，三级是企业管理层。
const (
	LevelTeam       = 1
	LevelDepartment = 2
	LevelEnterprise = 3
)

// 审批范围的种类，与 approval_steps.scope_kind 一致。
const (
	ScopeTeam       = "team"
	ScopeDepartment = "department"
	ScopeEnterprise = "enterprise"
)

// levelRole 是每一级的审批人角色。
var levelRole = map[int]string{LevelTeam: "team_lead", LevelDepartment: "dept_head", LevelEnterprise: "executive"}

// Step 是审批链中的一步。
type Step struct {
	No        int    `json:"step_no"`
	Level     int    `json:"level"`
	ScopeKind string `json:"scope_kind"`
	ScopeID   string `json:"scope_id,omitempty"`
}

// requester 是解析审批链需要的申请人信息。
type requester struct {
	ID, DepartmentID, TeamID string
}

// scopeOf 返回申请人在某一级的审批范围；ok=false 表示这一级没有范围（例如申请人不属于团队）。
func scopeOf(level int, r requester) (kind, id string, ok bool) {
	switch level {
	case LevelTeam:
		return ScopeTeam, r.TeamID, r.TeamID != ""
	case LevelDepartment:
		return ScopeDepartment, r.DepartmentID, r.DepartmentID != ""
	case LevelEnterprise:
		return ScopeEnterprise, "", true
	}
	return "", "", false
}

// hasApprover 报告某一级、某个范围里是否有排除申请人本人之后仍可审批的人（有效、角色匹配）。
func hasApprover(ctx context.Context, q queryer, level int, scopeKind, scopeID, requesterID string) (bool, error) {
	var n int
	var err error
	switch scopeKind {
	case ScopeTeam:
		err = q.QueryRowContext(ctx, `SELECT count(*) FROM principals WHERE active = 1 AND role = ? AND team_id = ? AND id <> ?`,
			levelRole[level], scopeID, requesterID).Scan(&n)
	case ScopeDepartment:
		err = q.QueryRowContext(ctx, `SELECT count(*) FROM principals WHERE active = 1 AND role = ? AND department_id = ? AND id <> ?`,
			levelRole[level], scopeID, requesterID).Scan(&n)
	default:
		err = q.QueryRowContext(ctx, `SELECT count(*) FROM principals WHERE active = 1 AND role = ? AND id <> ?`, levelRole[level], requesterID).Scan(&n)
	}
	return n > 0, err
}

// resolveChain 把“需要 levels 级审批”解析为步骤（KTD7）：第 i 级（i = 1..levels）取申请人在这一级的范围，
// 排除申请人本人后没有可用审批人的层级上移到更高一级，去重后得到按层级升序的步骤。总能达到所需的最高层级或更高；
// 申请人自己处于较高层级时，步骤可能少于层级数（例如团队负责人的两级申请只需部门负责人一步）。
// 三级都没有可用审批人时返回 ErrNoApprover。
func resolveChain(ctx context.Context, q queryer, r requester, levels int) ([]Step, error) {
	var steps []Step
	seen := map[int]bool{}
	for want := 1; want <= levels; want++ {
		placed := false
		for lv := want; lv <= LevelEnterprise; lv++ {
			kind, id, ok := scopeOf(lv, r)
			if !ok {
				continue
			}
			found, err := hasApprover(ctx, q, lv, kind, id, r.ID)
			if err != nil {
				return nil, err
			}
			if !found {
				continue
			}
			if !seen[lv] {
				seen[lv] = true
				steps = append(steps, Step{No: len(steps), Level: lv, ScopeKind: kind, ScopeID: id})
			}
			placed = true
			break
		}
		if !placed {
			return nil, ErrNoApprover
		}
	}
	return steps, nil
}

// queryer 是 *sql.Tx 与 *sql.DB 共有的查询方法。
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}
