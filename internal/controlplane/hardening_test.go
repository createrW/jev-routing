package controlplane

import (
	"context"
	"testing"

	"jevrouting/internal/reconcile"
)

// 请求体尾随数据：{"a":1}} 与 [1]] 这类 dec.More() 识别不出的尾随字符也必须拒绝（计划 003 的 KTD15）。
func TestTrailingClosingBracketsAreRejected(t *testing.T) {
	c := newCP(t)
	for _, body := range []string{`{"reason":"x"}}`, `{"reason":"x"}]`, `[1]]`, `{"reason":"x"} {"reason":"y"}`} {
		code, out, _ := c.call("olivia", "POST", "/grants/does-not-exist/revoke", body)
		if code != 400 || errCode(out) != "invalid_request" {
			t.Errorf("body %s: %d %v, want 400 invalid_request", body, code, out)
		}
	}
}

func TestAdjustmentAmountIsBounded(t *testing.T) {
	c := newCP(t)
	for _, amount := range []int64{10_000_000_001, -10_000_000_001, 1 << 62} {
		code, out, _ := c.call("olivia", "POST", "/reconciliation/does-not-exist/adjust", map[string]any{"reason": "核对账单", "amount_micros": amount})
		if code != 400 || errCode(out) != "invalid_request" {
			t.Errorf("amount %d: %d %v, want 400", amount, code, out)
		}
	}
}

type busyReconciler struct{}

func (busyReconciler) TryRunOnce(context.Context) (reconcile.Report, error) {
	return reconcile.Report{}, reconcile.ErrRunning
}

func TestManualReconciliationReportsARunningRun(t *testing.T) {
	c := newCP(t)
	c.srv.d.Reconciler = busyReconciler{}
	code, out, h := c.call("olivia", "POST", "/reconciliation/run", nil)
	if code != 409 || errCode(out) != "reconcile_running" || h.Get("Retry-After") == "" {
		t.Fatalf("run while running: %d %v %v", code, out, h)
	}
}
