import test from "node:test";
import assert from "node:assert/strict";
import { keyViewModel, revealErrorMessage } from "../views/keys.js";

const base = {
  id: "g1", principal_id: "alice", models: ["mockllm/cheap-mini"], status: "active", effective_status: "active",
  reveal_state: "unrevealed", key_prefix: "sk-bf-abc123", expires_at: "2026-12-01T00:00:00Z", revoke_reason: null,
  budget: { limit_micros: 2000000, remaining_micros: 1500000, held_micros: 300000, settled_micros: 200000 },
};
const alice = { id: "alice", role: "engineer" };
const ops = { id: "olivia", role: "ops" };
const g = (over) => ({ ...base, ...over });

test("issuing shows a manual refresh and no reveal", () => {
  const vm = keyViewModel(g({ effective_status: "issuing", status: "issuing", key_prefix: null }), alice);
  assert.equal(vm.statusText, "签发中");
  assert.deepEqual(vm.actions, ["refresh"]);
  assert.equal(vm.keyPrefix, "—");
});

test("active + unrevealed lets only the applicant reveal; ops can revoke", () => {
  assert.deepEqual(keyViewModel(g({}), alice).actions, ["reveal"]);
  assert.deepEqual(keyViewModel(g({}), ops).actions, ["revoke"]);
  assert.deepEqual(keyViewModel(g({}), { id: "bob", role: "manager" }).actions, []);
});

test("revealing and revealed states", () => {
  const revealing = keyViewModel(g({ reveal_state: "revealing" }), alice);
  assert.equal(revealing.statusText, "领取处理中");
  assert.deepEqual(revealing.actions, []);
  const revealed = keyViewModel(g({ reveal_state: "revealed" }), alice);
  assert.deepEqual(revealed.actions, ["reveal-disabled"]);
  assert.match(revealed.hint, /联系运维/);
  assert.deepEqual(keyViewModel(g({ reveal_state: "revealed" }), ops).actions, ["reset-reveal", "revoke"]);
});

test("revoked and expired are read-only with reason", () => {
  const revoked = keyViewModel(g({ effective_status: "revoked", status: "revoked", revoke_reason: "项目结束" }), ops);
  assert.deepEqual(revoked.actions, []);
  assert.match(revoked.hint, /项目结束/);
  assert.deepEqual(keyViewModel(g({ effective_status: "expired" }), alice).actions, []);
});

test("budget shows remaining, held and settled in USD", () => {
  const vm = keyViewModel(g({}), alice);
  assert.deepEqual(vm.budget, { limit: "$2.00", remaining: "$1.50", held: "$0.30", settled: "$0.20" });
});

test("reveal errors map to user guidance", () => {
  assert.match(revealErrorMessage({ status: 410 }), /联系运维重置领取/);
  assert.match(revealErrorMessage({ status: 409, code: "reveal_in_progress" }), /正在进行/);
  assert.match(revealErrorMessage({ status: 409, code: "grant_not_active" }), /不可领取/);
  assert.match(revealErrorMessage({ status: 502 }), /稍后重试/);
  assert.match(revealErrorMessage({ status: 0 }), /稍后重试/);
});
