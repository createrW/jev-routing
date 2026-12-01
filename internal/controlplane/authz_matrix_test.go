package controlplane

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// wantRouteRoles 是独立写出的“路由 → 允许角色”期望表（计划 003 的 KTD3）。
// 新增路由时必须在这里写明允许的角色，否则测试失败：每条路由的权限都要被有意识地决定一次。
var wantRouteRoles = func() map[string][]string {
	all := allRoles
	but := func(excluded ...string) []string {
		var out []string
		for _, r := range all {
			skip := false
			for _, e := range excluded {
				skip = skip || r == e
			}
			if !skip {
				out = append(out, r)
			}
		}
		return out
	}
	ops := []string{roleAIAdmin, roleAdmin}
	approvers := []string{roleTeamLead, roleDeptHead, roleExecutive}
	return map[string][]string{
		"GET /me":                                      all,
		"GET /models":                                  all,
		"GET /me/quota":                                but(roleExecutive),
		"GET /me/usage":                                but(roleExecutive),
		"GET /me/keys":                                 but(roleExecutive),
		"POST /grants/{id}/reveal":                     but(roleExecutive),
		"GET /me/connections":                          all,
		"POST /me/connections":                         all,
		"PATCH /me/connections/{id}":                   all,
		"POST /me/connections/{id}/enable":             all,
		"POST /me/connections/{id}/disable":            all,
		"GET /me/byok-usage":                           all,
		"POST /approval-requests":                      but(roleExecutive),
		"GET /approval-requests":                       all,
		"GET /approval-requests/{id}":                  all,
		"POST /approval-requests/{id}/approve":         approvers,
		"POST /approval-requests/{id}/reject":          approvers,
		"POST /approval-requests/{id}/cancel":          but(roleExecutive),
		"GET /usage/teams":                             approvers,
		"GET /requests":                                all,
		"GET /requests/{id}":                           all,
		"POST /requests/{id}/cancel":                   all,
		"GET /grants/{id}":                             all,
		"POST /grants/{id}/revoke":                     ops,
		"GET /admin/keys":                              ops,
		"POST /admin/principals/{id}/suspend":          ops,
		"POST /admin/principals/{id}/reprovision":      ops,
		"POST /admin/principals/{id}/revoke-token":     ops,
		"POST /admin/principals/{id}/issue-token":      ops,
		"GET /admin/anomalies":                         ops,
		"GET /reconciliation":                          ops,
		"POST /reconciliation/run":                     ops,
		"POST /reconciliation/{id}/accept":             ops,
		"POST /reconciliation/{id}/adjust":             ops,
		"GET /audit":                                   ops,
		"GET /costs/departments":                       {roleFinance, roleAdmin},
		"GET /dev/overview":                            {roleDeveloper, roleAdmin},
		"POST /support/ask":                            but(roleExecutive),
		"GET /support/threads":                         but(roleExecutive),
		"POST /support/threads/{id}/escalate":          but(roleExecutive),
		"GET /admin/support":                           ops,
		"POST /admin/support/escalations/{id}/handoff": ops,
	}
}()

func TestEveryRouteDeclaresTheExpectedRoles(t *testing.T) {
	c := newCP(t)
	got := c.srv.RouteRoles()
	for route, roles := range got {
		short := strings.Replace(route, APIPrefix, "", 1)
		want, ok := wantRouteRoles[short]
		if !ok {
			t.Errorf("route %s has no entry in wantRouteRoles; decide which roles may call it", short)
			continue
		}
		if strings.Join(roles, ",") != strings.Join(want, ",") {
			t.Errorf("route %s allows %v, want %v", short, roles, want)
		}
	}
	for short := range wantRouteRoles {
		method, path, _ := strings.Cut(short, " ")
		if _, ok := got[method+" "+APIPrefix+path]; !ok {
			t.Errorf("wantRouteRoles lists %s but the server does not register it", short)
		}
	}
}

var pathParam = regexp.MustCompile(`\{[a-z_]+\}`)

// 每种角色调用每条路由：未声明的角色在处理函数之前被拒绝（403 forbidden），已声明的角色不会被路由层拒绝
// （处理函数可能因为参数、范围或资源不存在返回 400、403 no_data_scope、404 等）。
func TestRoleGateMatchesTheDeclarationForEveryRoleAndRoute(t *testing.T) {
	c := newCP(t)
	routes := c.srv.Routes()
	sort.Strings(routes)
	if len(routes) != len(wantRouteRoles) {
		t.Fatalf("registered %d routes, expected table has %d", len(routes), len(wantRouteRoles))
	}
	declared := c.srv.RouteRoles()
	for _, route := range routes {
		method, full, _ := strings.Cut(route, " ")
		path := pathParam.ReplaceAllString(strings.TrimPrefix(full, APIPrefix), "does-not-exist")
		allowed := map[string]bool{}
		for _, r := range declared[route] {
			allowed[r] = true
		}
		for _, role := range allRoles {
			code, out, _ := c.call(roleUser[role], method, path, map[string]any{})
			gateDenied := code == 403 && errCode(out) == "forbidden"
			switch {
			case allowed[role] && gateDenied:
				t.Errorf("%s as %s: rejected by the role gate although the route allows it", route, role)
			case !allowed[role] && !gateDenied:
				t.Errorf("%s as %s: got %d %s, want 403 forbidden from the role gate", route, role, code, errCode(out))
			}
		}
	}
}

func TestRouteWithoutRolesPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("registering a route without roles must panic")
		}
	}()
	c := newCP(t)
	c.srv.route("GET", "/undeclared", roleSet{}, nil)
}
