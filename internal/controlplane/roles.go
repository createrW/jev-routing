package controlplane

import (
	"sort"

	"jevrouting/internal/store"
)

// 角色与权限集中定义在这里（计划 003 的 KTD3）。
//
// 两层检查：
//  1. 路由层：每条路由注册时声明允许的角色集合，未声明的角色一律 403（route 在调用处理函数之前检查）。
//  2. 处理函数：数据范围（本人、本团队、本部门、全部）与“是否是 AI 用户”（属于某个部门）。
//     不可见的资源一律返回 404，不泄露其他范围的资源是否存在。
//
// 是否是 AI 用户只看有没有部门，与角色无关：AI 用户拥有 Key、每日额度与个人页面。
const (
	roleEmployee  = "employee"
	roleTeamLead  = "team_lead"
	roleDeptHead  = "dept_head"
	roleExecutive = "executive"
	roleAIAdmin   = "ai_admin"
	roleDeveloper = "developer"
	roleFinance   = "finance"
	roleAdmin     = "admin"
)

// allRoles 是全部角色，顺序用于测试与文档。
var allRoles = []string{roleEmployee, roleTeamLead, roleDeptHead, roleExecutive, roleAIAdmin, roleDeveloper, roleFinance, roleAdmin}

// roleSet 是一条路由允许的角色集合。
type roleSet map[string]bool

func rolesOf(rs ...string) roleSet {
	out := roleSet{}
	for _, r := range rs {
		out[r] = true
	}
	return out
}

// without 返回去掉若干角色后的集合。
func (s roleSet) without(rs ...string) roleSet {
	out := roleSet{}
	for r := range s {
		out[r] = true
	}
	for _, r := range rs {
		delete(out, r)
	}
	return out
}

// sorted 按 allRoles 的顺序返回集合中的角色。
func (s roleSet) sorted() []string {
	var out []string
	for _, r := range allRoles {
		if s[r] {
			out = append(out, r)
		}
	}
	return out
}

// 路由声明使用的角色集合。
var (
	// everyone：所有已登录角色；数据范围由处理函数决定。
	everyone = rolesOf(allRoles...)
	// aiUserRoles：个人页面（我的 AI、我的申请、智能助手）。企业管理层不属于部门（配置校验保证），
	// 因此不是 AI 用户；其余角色是否是 AI 用户还要看有没有部门，由处理函数检查。
	aiUserRoles = everyone.without(roleExecutive)
	// approverRoles：三级审批人；能处理哪些申请由审批范围决定。
	approverRoles = rolesOf(roleTeamLead, roleDeptHead, roleExecutive)
	// teamUsageRoles：管理层的用量看板（团队负责人看本团队、部门负责人看本部门、企业管理层看全部）。
	teamUsageRoles = rolesOf(roleTeamLead, roleDeptHead, roleExecutive)
	// opsRoles：企业 AI 管理员的工作（Key 分配、异常、对账、问答运营、审计）；平台管理员看到全部页面。
	opsRoles = rolesOf(roleAIAdmin, roleAdmin)
	// devRoles：开发者看板。
	devRoles = rolesOf(roleDeveloper, roleAdmin)
	// costRoles：部门成本汇总。
	costRoles = rolesOf(roleFinance, roleAdmin)
)

// 能力名，由 /me 返回，控制台据此生成导航（不在前端写死角色名）。
const (
	capPersonal      = "personal"       // 我的 AI、我的申请、我的请求、智能助手（AI 用户）
	capApprove       = "approve"        // 审批看板
	capTeamUsage     = "team_usage"     // 用量看板
	capRequests      = "requests"       // 本人之外的请求列表（按数据范围）
	capKeyAdmin      = "key_admin"      // Key 分配、停用与重新开通
	capAnomalies     = "anomalies"      // 请求异常
	capReconcile     = "reconcile"      // 对账
	capSupportOps    = "support_ops"    // 问答运营与转人工队列
	capAudit         = "audit"          // 审计
	capDevOverview   = "dev_overview"   // 开发者看板
	capRoutingDetail = "routing_detail" // 请求的路由与 Jev 细节
	capBifrostLogs   = "bifrost_logs"   // Bifrost 日志链接与 VK id
	capCosts         = "costs"          // 部门成本
)

// capabilities 返回人员的能力集合（按名字排序）。
func capabilities(p store.Principal) []string {
	var out []string
	add := func(ok bool, c string) {
		if ok {
			out = append(out, c)
		}
	}
	add(isAIUser(p), capPersonal)
	add(approverRoles[p.Role], capApprove)
	add(teamUsageRoles[p.Role], capTeamUsage)
	add(requestScopeOf(p).broaderThanSelf(), capRequests)
	add(opsRoles[p.Role], capKeyAdmin)
	add(opsRoles[p.Role], capAnomalies)
	add(opsRoles[p.Role], capReconcile)
	add(opsRoles[p.Role], capSupportOps)
	add(opsRoles[p.Role], capAudit)
	add(devRoles[p.Role], capDevOverview)
	add(canSeeRouting(p), capRoutingDetail)
	add(canSeeBifrostLogs(p), capBifrostLogs)
	add(costRoles[p.Role], capCosts)
	sort.Strings(out)
	return out
}

// isAIUser 报告人员是否是 AI 用户：有效且属于某个部门。
func isAIUser(p store.Principal) bool { return p.IsAIUser() }

// canSeeRouting 报告人员能否看到请求的路由细节（策略、原因、期望档位、候选、Jev 分类与外发、路由费用，KTD10）。
func canSeeRouting(p store.Principal) bool { return p.Role == roleDeveloper || p.Role == roleAdmin }

// canSeeBifrostLogs 报告人员能否看到 Bifrost 日志链接与 VK id（KTD10）。
func canSeeBifrostLogs(p store.Principal) bool {
	return p.Role == roleAIAdmin || p.Role == roleDeveloper || p.Role == roleAdmin
}

// requestScope 是人员能看到的请求与 Key 的范围（R4）。AI 用户总能看到自己的。
type requestScope struct {
	all          bool
	departmentID string
	teamID       string
	selfID       string
}

func requestScopeOf(p store.Principal) requestScope {
	sc := requestScope{}
	if isAIUser(p) {
		sc.selfID = p.ID
	}
	switch p.Role {
	case roleExecutive, roleAIAdmin, roleDeveloper, roleAdmin:
		sc.all = true
	case roleDeptHead:
		sc.departmentID = p.DepartmentID
	case roleTeamLead:
		sc.teamID = p.TeamID
	}
	return sc
}

// broaderThanSelf 报告范围是否超出本人（决定控制台是否显示“请求”页面）。
func (sc requestScope) broaderThanSelf() bool {
	return sc.all || sc.departmentID != "" || sc.teamID != ""
}

// none 报告范围是否为空（例如不属于部门的财务）。
func (sc requestScope) none() bool { return !sc.broaderThanSelf() && sc.selfID == "" }

// contains 报告范围是否包含归属于 owner / team / dept 的资源。
func (sc requestScope) contains(ownerID, teamID, deptID string) bool {
	switch {
	case sc.all:
		return true
	case sc.selfID != "" && ownerID == sc.selfID:
		return true
	case sc.departmentID != "" && deptID == sc.departmentID:
		return true
	case sc.teamID != "" && teamID == sc.teamID:
		return true
	}
	return false
}

// apply 把范围转换为查询条件；ownerCol、teamCol、deptCol 是对应的列表达式（teamCol 可为空，表示该表没有团队快照）。
// 返回 false 表示范围为空（调用方返回 403）。
func (sc requestScope) apply(w *where, ownerCol, teamCol, deptCol string) bool {
	if sc.all {
		return true
	}
	if sc.none() {
		return false
	}
	var conds []string
	var args []any
	if sc.selfID != "" {
		conds = append(conds, ownerCol+" = ?")
		args = append(args, sc.selfID)
	}
	if sc.departmentID != "" {
		conds = append(conds, deptCol+" = ?")
		args = append(args, sc.departmentID)
	}
	if sc.teamID != "" {
		if teamCol == "" {
			// 没有团队快照的表按人员当前的团队归属过滤。
			teamCol = "(SELECT team_id FROM principals WHERE principals.id = " + ownerCol + ")"
		}
		conds = append(conds, teamCol+" = ?")
		args = append(args, sc.teamID)
	}
	cond := "(" + conds[0]
	for _, c := range conds[1:] {
		cond += " OR " + c
	}
	w.add(cond+")", args...)
	return true
}
