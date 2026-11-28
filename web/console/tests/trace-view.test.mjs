import test from "node:test";
import assert from "node:assert/strict";
import { traceViewModel, JEV_DISCLAIMER } from "../views/request-detail.js";

const detail = {
  trace: {
    jev_request_id: "r1", decision: "admitted", route_source: "jev", route_reason: "jev_task_type=complex_reasoning", desired_tier: "strong",
    requested_model: "auto", target_model: "mockllm/std-plus", served_model: "mockllm/cheap-mini", fallbacks: ["mockllm/cheap-mini"],
    latency_ms: 1530, ttft_ms: 210, cost_micros: 109, settlement_state: "settled", received_at: "2026-11-27T12:00:00Z", stream: true,
  },
  candidates: {
    candidates: [{ model: "mockllm/std-plus", tier: "std", reserve_micros: 9000, fallbacks: ["mockllm/cheap-mini"] }],
    excluded: [
      { model: "mockllm/strong-pro", reason: "permission/scope_limited" },
      { model: "openai/gpt-4o-mini", reason: "permission/scope_limited" },
      { model: "mockllm/x", reason: "capability/tools", detail: "request uses tools" },
    ],
    budget_downgrade: true,
  },
  jev: { mode: "mock", task_type: "complex_reasoning", task_probability: 0.82, threshold: 0.6, complexity_score: 3, mapped_tier: "strong", latency_ms: 3 },
  routing_cost_micros: 0,
  reservation: { state: "settled", reserve_micros: 9000 },
  attempts: [
    { attempt_no: 0, model: "mockllm/std-plus", usage_state: "none_definitive", outcome: "provider_error", status_code: 500, cost_micros: null },
    { attempt_no: 1, model: "mockllm/cheap-mini", usage_state: "reported", outcome: "success", status_code: 200, prompt_tokens: 12, completion_tokens: 5,
      cost_micros: 109, bifrost_log_url: "/api/logs/x" },
  ],
};

test("route text, fallback chain and served model", () => {
  const vm = traceViewModel(detail, { role: "engineer" });
  assert.equal(vm.routeText, "Jev 分类 · jev_task_type=complex_reasoning · 期望档位 强档 · 已降到低于期望的档位（原因见排除列表）");
  assert.deepEqual(vm.fallbacks, ["mockllm/cheap-mini"]);
  assert.equal(vm.target, "mockllm/std-plus");
  assert.equal(vm.served, "mockllm/cheap-mini");
  assert.equal(vm.latency, "1.53 s");
  assert.equal(vm.cost, "$0.000109");
});

test("excluded candidates are grouped by reason", () => {
  const vm = traceViewModel(detail, { role: "engineer" });
  assert.deepEqual(vm.excludedByReason["不在 Key 的模型范围内"], ["mockllm/strong-pro", "openai/gpt-4o-mini"]);
  assert.deepEqual(vm.excludedByReason["不支持工具调用"], ["mockllm/x（request uses tools）"]);
});

// v0.3 起 Bifrost 日志链接由服务端按角色决定是否返回（计划 003 的 KTD10，Go 侧见 traces_filter_test.go）；
// 控制台只显示服务端给出的链接，不再自己按角色判断。
test("attempts carry usage_state labels and show the Bifrost link only when the server returns it", () => {
  const withLink = traceViewModel(detail, { role: "ai_admin" });
  assert.deepEqual(withLink.attempts.map((a) => a.usage), ["确定未计费", "provider 回报"]);
  assert.equal(withLink.attempts[1].logUrl, "/api/logs/x");
  const stripped = structuredClone(detail);
  delete stripped.attempts[1].bifrost_log_url;
  assert.equal(traceViewModel(stripped, { role: "employee" }).attempts[1].logUrl, null);
});

test("routing details are shown only when the server returns them; the explanation always is", () => {
  const full = traceViewModel({ ...detail, trace: { ...detail.trace, explanation: { category: "served_by_fallback", title: "由备用模型完成", text: "首选模型失败，已由备用模型完成。" } } },
    { role: "developer", capabilities: ["requests", "routing_detail"] });
  assert.equal(full.showRouting, true);
  assert.equal(full.canListAll, true);
  assert.equal(full.explanation.title, "由备用模型完成");
  const t = { ...detail.trace, explanation: { category: "normal", title: "正常完成", text: "按正常流程完成。" } };
  for (const k of ["route_source", "route_reason", "desired_tier", "fallbacks", "strategy"]) delete t[k];
  const plain = traceViewModel({ trace: t, reservation: detail.reservation, attempts: detail.attempts }, { role: "employee", capabilities: ["personal"] });
  assert.equal(plain.showRouting, false);
  assert.equal(plain.canListAll, false);
  assert.equal(plain.explanation.text, "按正常流程完成。");
});

test("Jev answer and disclaimer", () => {
  const vm = traceViewModel(detail, { role: "engineer" });
  assert.equal(vm.jev.taskType, "complex_reasoning");
  assert.equal(vm.jev.probability, "82.0%");
  assert.equal(vm.jev.threshold, "60.0%");
  assert.equal(vm.disclaimer, JEV_DISCLAIMER);
  assert.match(vm.disclaimer, /不等于“便宜模型能答对”的概率/);
  assert.match(vm.disclaimer, /mock 结果只证明工程行为/);
});

test("rejected and unknown-usage requests", () => {
  const rejected = traceViewModel({ ...detail, trace: { ...detail.trace, decision: "rejected", reject_code: "budget_insufficient" }, reservation: null, attempts: [] }, { role: "ops" });
  assert.equal(rejected.routeText, "已拒绝：budget_insufficient");
  const unknown = traceViewModel({ ...detail, reservation: { state: "usage_unknown", reserve_micros: 9000 },
    attempts: [{ attempt_no: 0, model: "m", usage_state: "ambiguous", delivered_output_tokens_est: 20 }] }, { role: "ops" });
  assert.equal(unknown.settlement.estimated, true);
  assert.equal(unknown.attempts[0].estimated, true);
  assert.equal(unknown.attempts[0].delivered, "已交付约 20 tokens");
});

// ---- 能力下限（计划 2026-11-27-002 U3） ----

function floorDetail(floor, overrides = {}) {
  const d = structuredClone(detail);
  d.trace = { ...d.trace, route_source: "fixed", route_reason: "fixed_cheap", desired_tier: "cheap", target_model: "mockllm/std-plus", ...overrides };
  d.candidates = {
    candidates: [{ model: "mockllm/std-plus", tier: "std", reserve_micros: 9000 }],
    excluded: [
      { model: "mockllm/cheap-mini", reason: "capability/tools", detail: "model does not support tools" },
      { model: "mockllm/strong-pro", reason: "cost_ceiling/above_desired_tier", detail: "never upgrade above the desired tier" },
    ],
    budget_downgrade: false,
    capability_floor: floor,
  };
  return d;
}

test("capability floor is explained next to the desired tier", () => {
  const vm = traceViewModel(floorDetail({ from_tier: "cheap", to_tier: "std", capabilities: ["capability/tools"] }), { role: "engineer" });
  assert.equal(vm.routeText, "固定策略 · fixed_cheap · 期望档位 便宜档 · 能力下限：便宜档及以下没有满足要求的模型（不支持工具调用），已提高到标准档");
  assert.deepEqual(vm.excludedByReason["高于能力下限档位（不再升档）"], ["mockllm/strong-pro（never upgrade above the desired tier）"]);
  assert.equal(vm.excludedByReason["比期望档位更贵（禁止升级）"], undefined, "a raised request must not also say upgrades are forbidden");
});

test("capability floor joins several capabilities and covers tiers without scoped models", () => {
  const two = traceViewModel(floorDetail({ from_tier: "cheap", to_tier: "strong", capabilities: ["capability/tools", "capability/vision"] }), { role: "engineer" });
  assert.match(two.routeText, /能力下限：便宜档及以下没有满足要求的模型（不支持工具调用、不支持图像输入），已提高到强档$/);
  const none = traceViewModel(floorDetail({ from_tier: "cheap", to_tier: "std", capabilities: [] }), { role: "engineer" });
  assert.match(none.routeText, /能力下限：期望档位及以下没有 Key 范围内的模型，已提高到标准档$/);
});

test("a rejected request still shows the floor it went through", () => {
  const vm = traceViewModel(floorDetail({ from_tier: "cheap", to_tier: "std", capabilities: ["capability/tools"] },
    { decision: "rejected", reject_code: "budget_insufficient", target_model: null }), { role: "engineer" });
  assert.equal(vm.routeText, "已拒绝：budget_insufficient · 能力下限：便宜档及以下没有满足要求的模型（不支持工具调用），已提高到标准档");
});

test("without a floor record the old wording stays", () => {
  for (const floor of [null, undefined]) {
    const d = floorDetail(floor);
    if (floor === undefined) delete d.candidates.capability_floor;
    const vm = traceViewModel(d, { role: "engineer" });
    assert.doesNotMatch(vm.routeText, /能力下限/);
    assert.deepEqual(vm.excludedByReason["比期望档位更贵（禁止升级）"], ["mockllm/strong-pro（never upgrade above the desired tier）"]);
  }
  const rejected = traceViewModel(floorDetail(null, { decision: "rejected", reject_code: "no_capable_model" }), { role: "engineer" });
  assert.equal(rejected.routeText, "已拒绝：no_capable_model");
});
