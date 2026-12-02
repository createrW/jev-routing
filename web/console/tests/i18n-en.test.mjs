import test from "node:test";
import assert from "node:assert/strict";
import { installRichDocument } from "./fakedom.mjs";

const doc = installRichDocument();
const { setLang, getLang } = await import("../i18n.js");
const { navFor, requestsTitle } = await import("../app.js");
const { costText, exclusionReason, label, settlement, setTimeZone, tzNote } = await import("../format.js");
const { quotaViewModel, keyViewModel } = await import("../views/my-ai.js");
const { connectionViewModel, usageSummaryViewModel } = await import("../views/connections.js");
const { modelOptions, resultCostText } = await import("../views/playground.js");
const { traceViewModel } = await import("../views/request-detail.js");
const { usageText } = await import("../views/approvals.js");
const { requestSummary, waitingText } = await import("../views/my-requests.js");
const { overviewNode } = await import("../views/dev-overview.js");

const HAN_RE = /\p{Script=Han}/u;

test("English mode produces zero Han characters across navigation, formatters, and view models", (t) => {
  setLang("en");
  t.after(() => {
    setLang("zh-CN");
    setTimeZone("");
  });
  assert.equal(getLang(), "en");
  setTimeZone("America/Los_Angeles");
  assert.equal(tzNote(), " (America/Los_Angeles)");

  const dev = { id: "devin", role: "developer", capabilities: ["dev_overview", "personal", "requests", "routing_detail"] };
  const nav = navFor(dev);
  assert.deepEqual(nav.work, [["dev", "Dev Overview"], ["requests", "Request Traces"]]);
  assert.deepEqual(nav.mine, [["me", "My AI"], ["me/requests", "My Requests"], ["me/calls", "My Calls"], ["assistant", "Assistant"]]);
  assert.deepEqual(nav.byok, [["me/connections", "Connections"], ["me/playground", "Playground"]]);
  assert.equal(requestsTitle({ role: "team_lead" }), "Team Traces");
  assert.equal(requestsTitle({ role: "dept_head" }), "Dept Traces");

  for (const state of ["held", "settled", "released", "usage_unknown", "provisional", "reconciled", "cancelled"]) {
    const s = settlement(state);
    assert.ok(!HAN_RE.test(s.text), state + " text has Han");
    assert.ok(!HAN_RE.test(s.hint), state + " hint has Han");
  }
  assert.equal(costText(0, true), "Cost unknown");
  assert.equal(exclusionReason("capability/tools"), "Tool calling unsupported");
  assert.equal(label("role", "ai_admin"), "AI Admin");

  const qvm = quotaViewModel({
    day: "2026-12-01", settled_micros: 12500000, held_micros: 0, limit_micros: 30000000,
    base_micros: 25000000, extra_micros: 5000000, remaining_micros: 17500000,
    reset_at: "2026-12-02T08:00:00Z",
    overrides: [{ extra_micros_per_day: 5000000, start_day: "2026-12-01", end_day: "2026-12-02" }],
  });
  const kvm = keyViewModel({ id: "g1", kind: "default", key_prefix: "sk-bf-1234", models: ["mockllm/std-plus"], effective_status: "active", expires_at: "2027-12-01T00:00:00Z", reveals: {} });
  const cvm = connectionViewModel({ id: "c1", name: "Self-Hosted Qwen", kind: "self_hosted", protocol: "openai_chat_completions", models: ["std-plus"], model_tiers: { "std-plus": "std" }, pricing_known: false, allow_auto: true, status: "active" });
  const uvm = usageSummaryViewModel({ total_requests: 3, unknown_cost_requests: 1, known_cost_micros: 1500, total_tokens: 120 });
  const opts = modelOptions([{ id: "c1", name: "Self-Hosted", status: "active", models: ["std-plus"], model_tiers: { "std-plus": "std" } }]);
  const costTxt = resultCostText({ cost_unknown: true, cost_micros: null });
  const trVm = traceViewModel({
    trace: { jev_request_id: "r1", decision: "admitted", route_source: "jev", desired_tier: "std", target_model: "mockllm/std-plus", served_model: "mockllm/cheap-mini", settlement_state: "settled", cost_micros: 124, received_at: "2026-12-01T20:00:00Z", latency_ms: 12, ttft_ms: 5, stream: true, explanation: { title: "Completed via fallback", text: "Switched cleanly." } },
    candidates: { capability_floor: { from_tier: "cheap", to_tier: "std", capabilities: ["capability/tools"] }, candidates: [{ model: "mockllm/std-plus", tier: "std", reserve_micros: 5000, fallbacks: ["mockllm/cheap-mini"] }], excluded: [{ model: "mockllm/strong-pro", reason: "cost_ceiling/above_desired_tier" }] },
    jev: { mode: "real", task_type: "coding", task_probability: 0.92, threshold: 0.6, complexity_score: 2.1, mapped_tier: "std", latency_ms: 82 },
    attempts: [{ attempt_no: 0, model: "mockllm/std-plus", usage_state: "reported", outcome: "success", status_code: 200, prompt_tokens: 10, completion_tokens: 20, cost_micros: 124, pricing_known: true }],
    stage_timings: { auth_ms: 1, route_ms: 0.3, admit_ms: 1.2, ttft_ms: 5, total_ms: 12 },
  }, dev);
  const aprUsage = usageText({ today: { settled_micros: 24990000, held_micros: 0, limit_micros: 25000000 }, last_7_days: [{ settled_micros: 24990000, held_micros: 0 }] });
  const reqSum = requestSummary({ kind: "quota_increase", amount_micros: 200000000, payload: { extra_micros_per_day: 50000000, days: 4 } });
  const waitTxt = waitingText({ status: "pending", current_step: 1, total_steps: 2, steps: [{ step_no: 0, level: 1 }, { step_no: 1, level: 2 }] });
  const ovNode = overviewNode({
    generated_at: "2026-12-01T20:00:00Z",
    server: { version: "0.4.0", go_version: "go1.27.4", os: "darwin", arch: "arm64", cpus: 10, uptime_seconds: 125, goroutines: 42, memory: { heap_alloc_bytes: 1048576, sys_bytes: 4194304, num_gc: 3 } },
    concurrency: { gateway: { in_flight: 0, capacity: 64 }, per_key_limit: 16, jev: { state: "closed", in_flight: 0, max_concurrency: 8, consecutive_failures: 0, failure_threshold: 5 } },
    database: { path: "/tmp/jev.db", stats: { file_bytes: 65536, wal_bytes: 4096, journal_mode: "wal", page_count: 16, page_size: 4096, freelist_count: 0, schema_version: 6, rows: { grants: 9 } } },
    evals: { routing: { status: "ok", disclaimer: "mock provider 结果，只证明工程行为，不代表回答质量。", strategies: [] }, support_intents: { status: "ok", total: 10, correct: 9, accuracy: 0.9, handoff_total: 2, handoff_missed: 0, misses: [{ text: "能不能临时加点额度", want: "how_raise", got: "quota_today" }], note: "规则识别，数据集随二进制内嵌；只说明意图识别，不代表回答内容的质量" } },
  });

  const serialized = JSON.stringify([qvm, kvm, cvm, uvm, opts, costTxt, trVm, aprUsage, reqSum, waitTxt]) + ovNode.textContent;
  assert.ok(!HAN_RE.test(serialized), "English output still contains Han characters: " + serialized);
  assert.ok(doc);
});
