// BYOK 控制台页面与格式化逻辑测试：导航分组、连接管理、SSE 在线调用与双路径取消、未知单价展示。
import test from "node:test";
import assert from "node:assert/strict";
import { button, click, find, findAll, flush, installRichDocument } from "./fakedom.mjs";

const doc = installRichDocument();
const app = await import("../app.js");
const format = await import("../format.js");
const connections = await import("../views/connections.js");
const playground = await import("../views/playground.js");
const requestsView = await import("../views/requests.js");
const requestDetail = await import("../views/request-detail.js");

format.setTimeZone("Asia/Shanghai");

const ctxWith = (responses, me = { id: "alice", role: "employee", capabilities: ["personal"] }) => {
  const calls = [];
  return {
    calls,
    ctx: {
      api: async (method, path, body) => {
        calls.push([method, path, body]);
        const r = typeof responses === "function" ? responses(method, path, body) : responses[path];
        if (r instanceof Error) throw r;
        return r;
      },
      params: {},
      me,
      announce() {},
    },
  };
};

test("BYOK 导航与无能力隔离：employee 看到模型连接与在线调用，无能力者导航仍为空", () => {
  const empNav = app.navFor({ id: "alice", role: "employee", capabilities: ["personal"] });
  assert.deepEqual(empNav.work, []);
  assert.deepEqual(empNav.mine.map(([r]) => r), ["me", "me/requests", "me/calls", "assistant"]);
  assert.deepEqual(empNav.byok, [["me/connections", "模型连接"], ["me/playground", "在线调用"]]);

  const nobodyNav = app.navFor({ id: "nobody", capabilities: [] });
  assert.deepEqual(nobodyNav.byok, []);
  assert.equal(app.canOpen({ id: "alice", capabilities: ["personal"] }, "me/connections"), true);
  assert.equal(app.canOpen({ id: "alice", capabilities: ["personal"] }, "me/playground"), true);
});

test("costText 与请求列表/详情在 cost_unknown 时绝不渲染为 $0.00", () => {
  assert.equal(format.costText(0, true), "成本未知");
  assert.equal(format.costText(null, true), "成本未知");
  assert.equal(format.costText(null, false), "—");
  assert.equal(format.costText(1500, false), "$0.0015");

  const nestedSummary = connections.usageSummaryViewModel({
    principal_id: "alice",
    summary: { requests: 4, prompt_tokens: 100, completion_tokens: 50, known_cost_micros: 2500, unknown_cost_requests: 1 },
    items: [],
  });
  assert.equal(nestedSummary.totalRequests, 4);
  assert.equal(nestedSummary.unknownCostRequests, 1);
  assert.equal(nestedSummary.knownCostText, "$0.0025");
  assert.equal(nestedSummary.totalTokensText, "150 tokens");

  const row = requestsView.requestRow({
    jev_request_id: "r-byok-1",
    received_at: "2026-12-01T02:00:00Z",
    principal_id: "alice",
    decision: "admitted",
    target_model: "c1/qwen-72b",
    served_model: "c1/qwen-72b",
    connection_id: "c1",
    cost_micros: null,
    cost_unknown: true,
    settlement_state: "settled",
    latency_ms: 420,
  });
  assert.equal(row.cost, "成本未知");
  assert.equal(row.connectionId, "c1");
  assert.doesNotMatch(row.cost, /\$0\.00/);

  const detailVM = requestDetail.traceViewModel({
    trace: {
      jev_request_id: "r-byok-2",
      decision: "admitted",
      connection_id: "conn-abc",
      cost_unknown: true,
      cost_micros: null,
      stage_timings_json: JSON.stringify({ auth_ms: 2, route_ms: 5, admit_ms: 3, upstream_ms: 310 }),
      received_at: "2026-12-01T02:00:00Z",
      latency_ms: 320,
      ttft_ms: 80,
      settlement_state: "settled",
    },
    attempts: [
      { attempt_no: 0, model: "qwen-72b", connection_id: "conn-abc", usage_state: "reported", pricing_known: 0, cost_micros: null, prompt_tokens: 100, completion_tokens: 50 },
    ],
  }, { id: "alice", role: "employee", capabilities: ["personal"] });
  assert.equal(detailVM.connectionId, "conn-abc");
  assert.equal(detailVM.costUnknown, true);
  assert.equal(detailVM.cost, "成本未知");
  assert.equal(detailVM.attempts[0].cost, "成本未知");
  assert.equal(detailVM.stageTimings.length, 4);
  assert.equal(detailVM.stageTimings[0].label, "鉴权");
});

test("模型连接页：创建 Anthropic 与自部署连接，密码框提交后清空、掩码不回显、未知单价明确提示", async () => {
  const secretAnth = "sk-ant-api-super-secret-value";
  const secretSelf = "sk-self-hosted-super-secret";
  const listData = {
    items: [
      {
        id: "conn-1",
        name: "现有自部署",
        kind: "self_hosted",
        protocol: "openai_chat_completions",
        base_url: "https://vllm.example.com/v1",
        secret_masked: "sk-s***cret",
        models: ["qwen2.5-72b"],
        model_tiers: { "qwen2.5-72b": "strong" },
        pricing_known: false,
        allow_auto: true,
        status: "active",
      },
    ],
  };
  const { ctx, calls } = ctxWith((method, path) => {
    if (method === "GET" && path === "/me/byok-usage") {
      return { total_requests: 5, known_cost_micros: 12000, unknown_cost_requests: 2, total_tokens: 3450 };
    }
    if (method === "GET" && path === "/me/connections") return listData;
    if (method === "POST" && path === "/me/connections") return { id: "conn-new", secret_masked: "sk-a***alue" };
    return { ok: true };
  });

  const root = doc.createElement("div");
  await connections.render(root, ctx);

  // 用量汇总与现有掩码列表
  assert.match(root.textContent, /未知成本请求数/);
  assert.match(root.textContent, /sk-s\*\*\*cret/);
  assert.match(root.textContent, /未知单价（成本显示未知，不填 \$0）/);
  assert.match(root.textContent, /切勿混用 Claude 网页版/);

  // 1) 提交 Anthropic 官方连接
  const anthForm = find(root, (n) => n.tagName === "FORM");
  const anthInputs = findAll(anthForm, (n) => n.tagName === "INPUT");
  const anthName = anthInputs.find((i) => i.getAttribute("type") === "text");
  const anthKey = anthInputs.find((i) => i.getAttribute("type") === "password");
  anthName.value = "我的 Anthropic";
  anthKey.value = secretAnth;
  await Promise.all((anthForm.listeners.submit || []).map((f) => f({ preventDefault() {} })));
  await flush();

  const postAnth = calls.find(([m, p]) => m === "POST" && p === "/me/connections");
  assert.ok(postAnth, "should submit POST /me/connections for Anthropic");
  assert.equal(postAnth[2].kind, "anthropic");
  assert.equal(postAnth[2].api_key, secretAnth);
  assert.deepEqual(postAnth[2].models, ["claude-sonnet-4-6", "claude-opus-4-6"]);
  assert.deepEqual(postAnth[2].model_tiers, { "claude-sonnet-4-6": "std", "claude-opus-4-6": "strong" });
  assert.equal(anthKey.value, "", "api_key password input must be cleared after submit");
  assert.ok(!root.textContent.includes(secretAnth), "plaintext api_key must never appear in rendered DOM");

  // 2) 切换到自部署表单：校验协议说明、不预设弱模型、未知单价不填 0
  await click(button(root, "自部署连接"));
  const selfForm = find(root, (n) => n.tagName === "FORM");
  assert.match(selfForm.textContent, /第一版仅支持 openai_chat_completions/);
  assert.match(selfForm.textContent, /不预设自部署等于弱模型/);
  assert.match(selfForm.textContent, /未知单价：账本记录 token 用量且成本显示未知，不填 \$0/);

  const selfInputs = findAll(selfForm, (n) => n.tagName === "INPUT");
  const selfSelects = findAll(selfForm, (n) => n.tagName === "SELECT");
  assert.equal(selfSelects[1].value, "std", "self-hosted tier must not default to cheap/weak");
  selfSelects[1].value = "strong";
  selfInputs.find((i) => i.getAttribute("placeholder") === "例如 部门私有 vLLM").value = "私有强模型";
  selfInputs.find((i) => i.getAttribute("type") === "url").value = "https://self.example.com/v1";
  const selfKeyInput = selfInputs.find((i) => i.getAttribute("type") === "password");
  selfKeyInput.value = secretSelf;
  selfInputs.find((i) => i.getAttribute("placeholder") === "例如 qwen2.5-72b-instruct").value = "qwen3-235b";

  await Promise.all((selfForm.listeners.submit || []).map((f) => f({ preventDefault() {} })));
  await flush();

  const postCalls = calls.filter(([m, p]) => m === "POST" && p === "/me/connections");
  assert.equal(postCalls.length, 2);
  const selfPayload = postCalls[1][2];
  assert.equal(selfPayload.kind, "self_hosted");
  assert.equal(selfPayload.protocol, "openai_chat_completions");
  assert.equal(selfPayload.model_tiers["qwen3-235b"], "strong");
  assert.equal(selfPayload.pricing_known, false);
  assert.equal(selfPayload.input_micro_usd_per_mtok, undefined);
  assert.equal(selfKeyInput.value, "", "self-hosted api_key input must be cleared after submit");
});

test("模型连接页：编辑弹窗密钥留空不覆盖、启用停用切换", async () => {
  const connItem = {
    id: "conn-edit",
    name: "测试连接",
    kind: "self_hosted",
    protocol: "openai_chat_completions",
    base_url: "https://llm.example.com/v1",
    secret_masked: "sk-e***1234",
    models: ["m1"],
    model_tiers: { m1: "std" },
    supports: { stream: true, tools: true, vision: false, json: true },
    context_window: 32768,
    max_output_tokens: 4096,
    pricing_known: false,
    allow_auto: true,
    status: "active",
  };
  const { ctx, calls } = ctxWith((method, path) => {
    if (method === "GET" && path === "/me/byok-usage") return { total_requests: 0, known_cost_micros: 0, unknown_cost_requests: 0, total_tokens: 0 };
    if (method === "GET" && path === "/me/connections") return { items: [connItem] };
    return { ok: true };
  });

  const root = doc.createElement("div");
  await connections.render(root, ctx);

  await click(button(root, "停用"));
  assert.ok(calls.some(([m, p]) => m === "POST" && p === "/me/connections/conn-edit/disable"));

  await click(button(root, "编辑"));
  const dlg = find(doc.body, (n) => n.tagName === "DIALOG" && n.open);
  assert.ok(dlg, "edit dialog should open");
  const nameInput = find(dlg, (n) => n.tagName === "INPUT" && n.getAttribute("type") === "text");
  nameInput.value = "测试连接-改名";
  await click(button(dlg, "保存修改"));
  await flush();

  const patchCall = calls.find(([m, p]) => m === "PATCH" && p === "/me/connections/conn-edit");
  assert.ok(patchCall, "should call PATCH /me/connections/{id}");
  assert.equal(patchCall[2].name, "测试连接-改名");
  assert.equal("api_key" in patchCall[2], false, "blank api_key must not be sent in PATCH payload");
});

test("在线调用：同名模型区分、SSE 逐帧解析、双路径取消与未知成本提示", async () => {
  const opts = playground.modelOptions({
    items: [
      { id: "c-a", name: "线路 A", status: "active", models: ["shared-model"], model_tiers: { "shared-model": "std" } },
      { id: "c-b", name: "线路 B", status: "active", models: ["shared-model"], model_tiers: { "shared-model": "strong" } },
      { id: "c-off", name: "已停用线路", status: "disabled", models: ["hidden"], model_tiers: { hidden: "cheap" } },
    ],
  });
  assert.deepEqual(opts.map((o) => o.value), ["auto", "c-a/shared-model", "c-b/shared-model"]);
  assert.match(opts[1].label, /线路 A/);
  assert.match(opts[2].label, /线路 B/);

  // 准备 sessionStorage / fetch mock 进行 SSE + 取消 + 未知成本追踪测试
  const store = new Map([["jev.principalToken", "tok-alice"]]);
  globalThis.sessionStorage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) };

  const enc = new TextEncoder();
  const { ctx, calls } = ctxWith((method, path) => {
    if (method === "GET" && path === "/me/connections") return { items: opts.slice(1).map((o) => ({ id: o.value.split("/")[0], name: o.label.split(" — ")[0], status: "active", models: ["shared-model"] })) };
    if (method === "POST" && path === "/requests/req-sse-1/cancel") return { cancelled: true };
    if (method === "GET" && path === "/requests/req-sse-1") {
      return {
        trace: {
          jev_request_id: "req-sse-1",
          served_model: "c-a/shared-model",
          route_source: "explicit",
          ttft_ms: 45,
          latency_ms: 180,
          cost_unknown: true,
          cost_micros: null,
          settlement_state: "cancelled",
        },
        attempts: [{ attempt_no: 0, prompt_tokens: 12, completion_tokens: 4 }],
      };
    }
    return {};
  });

  // 构造可控的 SSE 流，先发第一帧，再等取消信号中断第二帧
  let aborted = false;
  let rejectPendingRead = null;
  globalThis.fetch = async (url, init) => {
    assert.equal(url, "/v1/chat/completions");
    assert.equal(init.headers.Authorization, "Bearer tok-alice");
    if (init.signal) {
      init.signal.addEventListener("abort", () => {
        aborted = true;
        if (rejectPendingRead) {
          const err = new Error("Aborted");
          err.name = "AbortError";
          rejectPendingRead(err);
        }
      });
    }
    let step = 0;
    return {
      ok: true,
      status: 200,
      headers: {
        get: (name) => ({
          "x-jev-request-id": "req-sse-1",
          "x-jev-served-model": "c-a/shared-model",
          "x-jev-route-source": "explicit",
        }[name.toLowerCase()] || null),
      },
      body: {
        getReader: () => ({
          read: () => {
            step++;
            if (step === 1) {
              return Promise.resolve({
                done: false,
                value: enc.encode('data: {"choices":[{"delta":{"content":"你好，"}}]}\n\n'),
              });
            }
            return new Promise((_, rej) => { rejectPendingRead = rej; });
          },
          releaseLock() {},
        }),
      },
    };
  };

  const root = doc.createElement("div");
  await playground.render(root, ctx);
  assert.match(root.textContent, /\$0\.042\/MTok/);

  const ta = find(root, (n) => n.tagName === "TEXTAREA");
  ta.value = "请用流式方式回复";
  const form = find(root, (n) => n.tagName === "FORM");
  const submitPromise = Promise.all((form.listeners.submit || []).map((f) => f({ preventDefault() {} })));
  await flush();

  // 第一帧到达且展示了 X-Jev-Request-Id
  assert.match(root.textContent, /X-Jev-Request-Id：req-sse-1/);
  assert.match(root.textContent, /你好，/);

  // 点击“取消请求”：同时 abort 与 POST /requests/{id}/cancel
  const cancelBtn = button(root, "取消请求");
  assert.equal(cancelBtn.disabled, false);
  await click(cancelBtn);
  await submitPromise;
  await flush();

  assert.equal(aborted, true, "AbortController.abort() must be invoked");
  assert.ok(calls.some(([m, p]) => m === "POST" && p === "/requests/req-sse-1/cancel"), "cancel API must be invoked");
  assert.ok(calls.some(([m, p]) => m === "GET" && p === "/requests/req-sse-1"), "trace detail must be fetched after completion/cancel");
  assert.match(root.textContent, /成本未知（未配置单价）/);
  assert.doesNotMatch(root.textContent, /\$0\.00(?!42)/);
});

test("readSSEStream 完整读取分片帧与 [DONE]", async () => {
  const enc = new TextEncoder();
  const chunks = [
    enc.encode('data: {"choices":[{"delta":{"content":"第1段"}}]}\n'),
    enc.encode('data: {"choices":[{"delta":{"content":"第2段"}}],"usage":{"prompt_tokens":5,"completion_tokens":8}}\n'),
    enc.encode("data: [DONE]\n"),
  ];
  let idx = 0;
  const fakeBody = {
    getReader: () => ({
      read: async () => (idx < chunks.length ? { done: false, value: chunks[idx++] } : { done: true }),
      releaseLock() {},
    }),
  };
  let text = "";
  let gotUsage = null;
  await playground.readSSEStream(fakeBody, (d) => { text += d; }, (u) => { gotUsage = u; });
  assert.equal(text, "第1段第2段");
  assert.deepEqual(gotUsage, { prompt_tokens: 5, completion_tokens: 8 });
});
