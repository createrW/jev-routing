package controlplane

import "jevrouting/internal/store"

// 角色矩阵（集中定义，U13）：
//
//	申请：engineer / manager（须属于部门）
//	审批与拒绝：仅同部门 manager，且不能审批自己的申请；ops 与 admin 不参与审批
//	撤销：ops / admin
//	领取：仅申请人本人
//	申请、grant、请求追踪的可见性：本人（engineer）/ 本部门（manager）/ 全部（ops、admin）；finance 不可见
//	bifrost 日志链接：ops / admin
//	部门成本：finance / admin
//
// 不可见的资源一律返回 404（不泄露跨部门资源是否存在）。
const (
	roleEngineer = "engineer"
	roleManager  = "manager"
	roleOps      = "ops"
	roleFinance  = "finance"
	roleAdmin    = "admin"
)

func canApply(p store.Principal) bool {
	return (p.Role == roleEngineer || p.Role == roleManager) && p.DepartmentID != ""
}

func isOperator(p store.Principal) bool { return p.Role == roleOps || p.Role == roleAdmin }

func canDecide(p store.Principal) bool { return p.Role == roleManager && p.DepartmentID != "" }

func canRevoke(p store.Principal) bool { return isOperator(p) }

func canSeeBifrostLogs(p store.Principal) bool { return isOperator(p) }

func canSeeCosts(p store.Principal) bool { return p.Role == roleFinance || p.Role == roleAdmin }

// canSee 报告 principal 是否能看到某个归属于 owner / dept 的资源（申请、grant、请求追踪）。
func canSee(p store.Principal, ownerID, deptID string) bool {
	switch p.Role {
	case roleOps, roleAdmin:
		return true
	case roleManager:
		return deptID != "" && deptID == p.DepartmentID
	case roleEngineer:
		return ownerID == p.ID
	default:
		return false
	}
}

// scope 把可见性规则转换为列表查询条件；ok=false 表示该角色完全不可见（403）。
func scope(p store.Principal, w *where, ownerCol, deptCol string) bool {
	switch p.Role {
	case roleOps, roleAdmin:
	case roleManager:
		if p.DepartmentID == "" {
			return false
		}
		w.add(deptCol+" = ?", p.DepartmentID)
	case roleEngineer:
		w.add(ownerCol+" = ?", p.ID)
	default:
		return false
	}
	return true
}
