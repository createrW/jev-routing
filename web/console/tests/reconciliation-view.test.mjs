import test from "node:test";
import assert from "node:assert/strict";
import { adjustmentPreview, itemErrorMessage, reconViewModel } from "../views/reconciliation.js";

const item = (over) => ({
  id: "i1", reservation_id: "r1", attempt_no: 0, kind: "usage_unknown", reason: "crash_no_evidence", status: "open",
  resolution: null, details: { provisional_micros: 21000 }, reservation_state: "provisional", settled_micros: 21000, reserve_micros: 21000, ...over,
});

test("labels for each item kind and reason", () => {
  assert.equal(reconViewModel(item()).kind, "usage 未知");
  assert.equal(reconViewModel(item()).reason, "崩溃且无证据");
  assert.equal(reconViewModel(item({ kind: "cost_mismatch", reason: "ledger cost differs" })).kind, "费用不一致");
  const mm = reconViewModel(item({ kind: "evidence_mismatch", details: { log_id: "x", field: "virtual_key_id" } }));
  assert.equal(mm.kind, "日志证据不匹配");
  assert.equal(mm.mismatch, "不匹配字段：virtual_key_id");
});

test("estimated flag, amounts and adjustability", () => {
  const vm = reconViewModel(item());
  assert.equal(vm.estimated, true);
  assert.equal(vm.provisional, "$0.021");
  assert.equal(vm.reserve, "$0.021");
  assert.equal(vm.canAdjust, true);
  assert.equal(reconViewModel(item({ reservation_state: "usage_unknown" })).canAdjust, false);
  assert.equal(reconViewModel(item({ status: "resolved", resolution: "accepted" })).open, false);
});

test("USD input converts to micro-USD and previews the delta", () => {
  const p = adjustmentPreview(21000, "-0.0125");
  assert.equal(p.delta, -12500);
  assert.equal(p.after, 8500);
  assert.equal(p.text, "调整 -$0.0125：$0.021 → $0.0085");
  assert.throws(() => adjustmentPreview(21000, "0"), /不能为 0/);
  assert.throws(() => adjustmentPreview(21000, "-1"), /不能为负数/);
  assert.throws(() => adjustmentPreview(21000, "abc"), /金额格式/);
});

test("400 and 403 map to inline guidance", () => {
  assert.match(itemErrorMessage({ status: 400 }), /原因（必填）/);
  assert.match(itemErrorMessage({ status: 403 }), /申请人不能调整自己的费用/);
  assert.match(itemErrorMessage({ status: 409, message: "x" }), /已处理/);
});
