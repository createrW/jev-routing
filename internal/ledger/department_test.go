package ledger

import (
	"errors"
	"strings"
	"testing"
)

func lim(v int64) *int64 { return &v }

func TestDepartmentLimitBlocksAdmission(t *testing.T) {
	f := newFixture(t, 1_000_000)
	// 部门上限不存在时从不阻塞。
	f.mustAdmit("r0", strongCand(3000))
	f.register("r0", 0, "mockllm/strong-pro")
	f.finalize("r0", reported(0, 100, 100)) // 2500
	warnings, err := f.l.SyncDepartmentAccounts(f.ctx, map[string]*int64{"platform": lim(6000), "research": nil})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("sync: %v %v", warnings, err)
	}
	if f.count(`SELECT count(*) FROM budget_accounts WHERE owner_kind = 'department'`) != 1 {
		t.Fatal("only departments with a limit get an account")
	}
	// grant 还有很多余量，但部门上限只剩 6000：第一笔 3000 可以，第二、三笔累计超过 6000 被拒。
	f.mustAdmit("r1", strongCand(3000))
	f.mustAdmit("r2", strongCand(3000))
	_, err = f.admit("r3", "strong", strongCand(3000))
	var be *BudgetInsufficientError
	if !errors.As(err, &be) || be.AccountID != DepartmentAccountID("platform") {
		t.Fatalf("department cap must reject when the grant still has room: %v", err)
	}
	f.register("r1", 0, "mockllm/strong-pro")
	f.finalize("r1", reported(0, 100, 100))
	f.verifyClean()
	// 把上限降到已用额度以下：按已用额度钳制并警告（数据库约束不允许上限低于已用）。
	warnings, err = f.l.SyncDepartmentAccounts(f.ctx, map[string]*int64{"platform": lim(10)})
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "below its current usage") {
		t.Fatalf("clamp: %v %v", warnings, err)
	}
	// 上限置空：账户保留，不再阻塞。
	if _, err := f.l.SyncDepartmentAccounts(f.ctx, map[string]*int64{"platform": nil}); err != nil {
		t.Fatal(err)
	}
	f.mustAdmit("r4", strongCand(3000))
	f.verifyClean()
}
