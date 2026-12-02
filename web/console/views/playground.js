// 在线调用（#/me/playground）：调用同源 POST /v1/chat/completions，支持 auto 与 BYOK 模型选择、SSE 流式读取与双路径取消。
import { getToken } from "../api.js";
import { h, replace } from "../dom.js";
import { duration, label, settlement, tokens, usd } from "../format.js";
import { isEn, t } from "../i18n.js";
import { badge, empty, field, inlineError, kv, page, section } from "./common.js";

export const JEV_REAL_NOTICE =
  "若服务端启用 Jev real 模式，最后一条 user 消息会外发至 Jev 分类并产生 $0.042/MTok 路由费用；本地演示默认 mock 模式。";

// modelOptions 由用户连接列表生成模型下拉选项（纯函数），用 <connection_id>/<model> 区分同名模型。
export function modelOptions(connectionsData) {
  const items = Array.isArray(connectionsData)
    ? connectionsData
    : ((connectionsData && (connectionsData.items || connectionsData.connections)) || []);
  const options = [{ value: "auto", label: t("auto（Jev 自动路由）", "auto (Intent Router)") }];
  for (const conn of items) {
    if ((conn.status || "active") !== "active") continue;
    const models = Array.isArray(conn.models) && conn.models.length
      ? conn.models
      : (conn.model_name ? [conn.model_name] : []);
    const tiers = (conn.model_tiers && typeof conn.model_tiers === "object") ? conn.model_tiers : {};
    for (const model of models) {
      const tier = tiers[model] || conn.tier;
      const tierText = tier ? (isEn() ? " (" + label("tier", tier) + ")" : "（" + label("tier", tier) + "）") : "";
      options.push({
        value: conn.id + "/" + model,
        label: (conn.name || conn.id) + " — " + model + tierText,
      });
    }
  }
  return options;
}

// parseSSELine 解析单行 SSE data 载荷；遇到 [DONE] 返回 { done: true }。
export function parseSSELine(line) {
  const trimmed = String(line || "").trim();
  if (!trimmed || !trimmed.startsWith("data:")) return null;
  const payload = trimmed.slice(5).trim();
  if (!payload) return null;
  if (payload === "[DONE]") return { done: true };
  try {
    const obj = JSON.parse(payload);
    const choice = Array.isArray(obj.choices) ? obj.choices[0] : null;
    const delta = choice && choice.delta ? choice.delta : (obj.delta || null);
    const text = (delta && (delta.content ?? delta.text)) ??
      (choice && choice.message && choice.message.content) ?? "";
    const usage = obj.usage || null;
    return { done: false, text: text ? String(text) : "", usage, raw: obj };
  } catch {
    return null;
  }
}

// readSSEStream 使用 ReadableStream.getReader() + TextDecoder 逐帧读取 SSE 文本流。
export async function readSSEStream(body, onDelta, onUsage) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let done = false;
  try {
    while (!done) {
      const chunk = await reader.read();
      if (chunk.done) break;
      buffer += decoder.decode(chunk.value, { stream: true });
      const lines = buffer.split(/\r?\n/);
      buffer = lines.pop() || "";
      for (const line of lines) {
        const parsed = parseSSELine(line);
        if (!parsed) continue;
        if (parsed.done) {
          done = true;
          break;
        }
        if (parsed.text && onDelta) onDelta(parsed.text);
        if (parsed.usage && onUsage) onUsage(parsed.usage);
      }
    }
    if (!done && buffer.trim()) {
      const parsed = parseSSELine(buffer);
      if (parsed && !parsed.done) {
        if (parsed.text && onDelta) onDelta(parsed.text);
        if (parsed.usage && onUsage) onUsage(parsed.usage);
      }
    }
  } finally {
    if (typeof reader.releaseLock === "function") reader.releaseLock();
  }
}

// resultCostText 格式化请求结果费用：cost_unknown 为 true 或 cost_micros == null 时明确显示“成本未知（未配置单价）”。
export function resultCostText(trace, fallbackCostUnknown) {
  const unknownText = t("成本未知（未配置单价）", "Cost unknown (unconfigured pricing)");
  if (!trace) return unknownText;
  if (trace.cost_unknown === true || fallbackCostUnknown === true) return unknownText;
  if (trace.cost_micros === null || trace.cost_micros === undefined) return unknownText;
  return usd(trace.cost_micros);
}

function summarizeUsage(detail, fallbackUsage) {
  const formatTokens = (p, c) => isEn()
    ? tokens(p) + " in / " + tokens(c) + " out"
    : tokens(p) + " 输入 / " + tokens(c) + " 输出";
  if (detail && Array.isArray(detail.attempts) && detail.attempts.length) {
    let prompt = 0;
    let completion = 0;
    let hasTokens = false;
    for (const a of detail.attempts) {
      if (a.prompt_tokens !== null && a.prompt_tokens !== undefined) {
        prompt += Number(a.prompt_tokens) || 0;
        hasTokens = true;
      }
      if (a.completion_tokens !== null && a.completion_tokens !== undefined) {
        completion += Number(a.completion_tokens) || 0;
        hasTokens = true;
      }
    }
    if (hasTokens) return formatTokens(prompt, completion);
  }
  if (fallbackUsage && (fallbackUsage.prompt_tokens !== undefined || fallbackUsage.completion_tokens !== undefined)) {
    return formatTokens(fallbackUsage.prompt_tokens || 0, fallbackUsage.completion_tokens || 0);
  }
  return "—";
}

function renderResultCard(info) {
  const trace = info.detail && info.detail.trace ? info.detail.trace : null;
  const s = trace && trace.settlement_state ? settlement(trace.settlement_state) : null;
  const served = (trace && trace.served_model) || info.headerServed || "—";
  const routeSrc = (trace && trace.route_source) || info.headerRouteSource || "";
  const costDisplay = resultCostText(trace, info.costUnknown);
  const pairs = [
    [t("执行状态", "Execution State"), h("span", null, info.statusLabel, s ? [" ", badge(s.text, s.tone)] : null)],
    ["Request ID", info.requestId
      ? h("span", null, h("a", { href: "#/requests/" + encodeURIComponent(info.requestId), class: "mono" }, info.requestId))
      : "—"],
    [t("实际服务模型", "Served Model"), h("span", { class: "mono" }, served)],
    [t("路由来源", "Route Source"), routeSrc ? label("routeSource", routeSrc) : "—"],
    [t("TTFT（首 token）", "TTFT (First Token)"), trace ? duration(trace.ttft_ms) : "—"],
    [t("总耗时", "Total Latency"), trace ? duration(trace.latency_ms) : "—"],
    [t("用量（tokens）", "Token Usage"), summarizeUsage(info.detail, info.usage)],
    [t("费用", "Cost"), costDisplay],
  ];
  return h("div", { class: "card" },
    kv(pairs),
    info.detailError ? h("p", { class: "hint" }, t("追踪明细提示：", "Trace note: ") + info.detailError) : null);
}

export async function render(root, ctx) {
  const body = page(root, t("在线调用", "SSE Playground"), t("通过同源网关接口发起聊天推理，实时观察流式响应、取消回收与请求追踪指标。", "Invoke same-origin /v1/chat/completions to observe live SSE token streaming, dual-path cancellation, and ledger telemetry."));
  const modelSel = h("select", { "aria-label": t("选择模型", "Select model") }, h("option", { value: "auto", selected: true }, t("auto（Jev 自动路由）", "auto (Intent Router)")));
  const streamCheck = h("input", { type: "checkbox", checked: true });
  const promptInput = h("textarea", { rows: "4", placeholder: t("输入发送给模型的用户消息…", "Enter a user prompt…"), required: true });
  const sendBtn = h("button", { type: "submit", class: "primary" }, t("发送请求", "Send Request"));
  const cancelBtn = h("button", { type: "button", class: "danger", disabled: true }, t("取消请求", "Cancel Stream"));
  const refreshConnBtn = h("button", { type: "button" }, t("刷新连接", "Refresh Connections"));
  const err = inlineError();

  const statusLine = h("p", { class: "hint", role: "status" }, t("就绪", "Ready"));
  const reqIdBox = h("p", { class: "mono" }, "X-Jev-Request-Id: —");
  const outputPre = h("pre", { class: "card pre playground-output", "aria-live": "polite" }, t("（尚无输出）", "(No output yet)"));
  const metaSec = section("playground-meta-h", t("请求结果与账本追踪", "Result & Ledger Trace"));
  replace(metaSec.box, empty(t("发送请求后将在此展示请求状态、耗时、tokens 与费用。", "Submit a prompt to inspect settlement state, stage latency, tokens, and cost.")));

  let activeAbort = null;
  let activeRequestId = "";
  let inFlight = false;

  async function loadConnections() {
    const prev = modelSel.value;
    try {
      const data = await ctx.api("GET", "/me/connections");
      const opts = modelOptions(data);
      replace(modelSel, opts.map((o) => h("option", { value: o.value, selected: o.value === prev }, o.label)));
    } catch {
      replace(modelSel, h("option", { value: "auto", selected: true }, t("auto（Jev 自动路由）", "auto (Intent Router)")));
    }
  }

  refreshConnBtn.addEventListener("click", () => loadConnections());

  cancelBtn.addEventListener("click", async () => {
    if (!inFlight && !activeAbort) return;
    statusLine.textContent = t("正在取消请求…", "Cancelling request…");
    cancelBtn.disabled = true;
    if (activeAbort) activeAbort.abort();
    if (activeRequestId) {
      try {
        await ctx.api("POST", "/requests/" + encodeURIComponent(activeRequestId) + "/cancel");
      } catch {
        // 客户端已主动 abort；服务端取消接口若同时竞争完成则由后续追踪查询呈现最终状态。
      }
    }
  });

  const form = h("form", { class: "card" },
    h("p", { class: "disclaimer" }, t(JEV_REAL_NOTICE, "When Jev real mode is enabled on the server, the last user message is scrubbed and classified externally ($0.042/MTok routing fee); local demos default to mock mode.")),
    h("div", { class: "toolbar" },
      field(t("模型", "Model"), modelSel),
      refreshConnBtn),
    h("label", { class: "check" }, streamCheck, t(" 启用 SSE 流式输出（关闭则使用非流式请求）", " Enable SSE streaming (uncheck for non-streaming)")),
    field(t("消息内容", "Prompt"), promptInput),
    err,
    h("div", { class: "actions" }, sendBtn, cancelBtn));

  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    if (inFlight) return;
    const text = promptInput.value.trim();
    if (!text) {
      err.textContent = t("请输入消息内容。", "Please enter a prompt.");
      promptInput.focus();
      return;
    }
    err.textContent = "";
    const stream = Boolean(streamCheck.checked);
    const controller = typeof AbortController === "function" ? new AbortController() : null;
    activeAbort = controller;
    activeRequestId = "";
    inFlight = true;
    sendBtn.disabled = true;
    cancelBtn.disabled = false;
    statusLine.textContent = t("请求发送中…", "Dispatching request…");
    reqIdBox.textContent = t("X-Jev-Request-Id：等待响应头…", "X-Jev-Request-Id: awaiting response headers…");
    outputPre.textContent = "";

    let headerServed = "";
    let headerRouteSource = "";
    let usage = null;
    let statusLabel = t("已完成", "Completed");
    let requestFailed = false;

    try {
      const resp = await fetch("/v1/chat/completions", {
        method: "POST",
        headers: {
          Authorization: "Bearer " + getToken(),
          "Content-Type": "application/json",
        },
        body: JSON.stringify({
          model: modelSel.value || "auto",
          stream,
          messages: [{ role: "user", content: text }],
        }),
        credentials: "same-origin",
        cache: "no-store",
        referrerPolicy: "no-referrer",
        signal: controller ? controller.signal : undefined,
      });

      if (resp.headers && typeof resp.headers.get === "function") {
        activeRequestId = resp.headers.get("X-Jev-Request-Id") || resp.headers.get("x-jev-request-id") || "";
        headerServed = resp.headers.get("X-Jev-Served-Model") || resp.headers.get("x-jev-served-model") || "";
        headerRouteSource = resp.headers.get("X-Jev-Route-Source") || resp.headers.get("x-jev-route-source") || "";
      }
      if (activeRequestId) {
        reqIdBox.textContent = t("X-Jev-Request-Id：", "X-Jev-Request-Id: ") + activeRequestId;
      }

      if (!resp.ok) {
        requestFailed = true;
        let msg = "HTTP " + resp.status;
        try {
          const errJson = await resp.json();
          if (errJson && errJson.error && errJson.error.message) msg = errJson.error.message;
        } catch {
          // 保留 HTTP 状态码提示
        }
        statusLabel = t("失败（HTTP " + resp.status + "）", "Failed (HTTP " + resp.status + ")");
        err.textContent = t("请求失败：", "Request failed: ") + msg;
        statusLine.textContent = statusLabel;
      } else if (stream && resp.body && typeof resp.body.getReader === "function") {
        statusLine.textContent = t("正在接收 SSE 流式响应…", "Streaming SSE deltas…");
        await readSSEStream(
          resp.body,
          (delta) => { outputPre.textContent += delta; },
          (u) => { usage = u; },
        );
        statusLine.textContent = t("流式响应完成", "SSE stream completed");
      } else {
        const json = await resp.json();
        const choice = Array.isArray(json.choices) ? json.choices[0] : null;
        const content = (choice && choice.message && choice.message.content) || "";
        outputPre.textContent = content || t("（空响应）", "(empty response)");
        usage = json.usage || null;
        statusLine.textContent = t("非流式响应完成", "Non-streaming completion finished");
      }
    } catch (e) {
      if (e && e.name === "AbortError") {
        statusLabel = t("已取消", "Cancelled");
        statusLine.textContent = t("请求已取消", "Request cancelled");
      } else {
        requestFailed = true;
        statusLabel = t("请求异常", "Request Error");
        statusLine.textContent = statusLabel;
        err.textContent = e && e.message ? e.message : t("调用异常，请重试。", "Inference call failed; retry.");
      }
    } finally {
      inFlight = false;
      activeAbort = null;
      sendBtn.disabled = false;
      cancelBtn.disabled = true;
    }

    if (activeRequestId) {
      let detail = null;
      let detailError = "";
      try {
        detail = await ctx.api("GET", "/requests/" + encodeURIComponent(activeRequestId));
      } catch (e) {
        detailError = e && e.message ? e.message : t("暂无法读取追踪详情", "Unable to load trace detail");
      }
      replace(metaSec.box, renderResultCard({
        statusLabel: requestFailed && !detail ? statusLabel : statusLabel,
        requestId: activeRequestId,
        headerServed,
        headerRouteSource,
        usage,
        detail,
        detailError,
      }));
    }
  });

  const outputSec = section("playground-out-h", t("实时输出", "Live Stream Output"), statusLine, reqIdBox, outputPre);
  body.append(form, outputSec.el, metaSec.el);
  await loadConnections();
}
