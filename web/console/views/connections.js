// BYOK 模型连接管理（#/me/connections）：管理 Anthropic 官方连接与自部署连接，展示个人 BYOK 用量汇总。
// 安全原则：API Key 只通过密码框输入、提交后立即清空，列表只显示服务端 secret_masked，永不回显明文。
import { h, replace } from "../dom.js";
import { label, tokens, usd } from "../format.js";
import { isEn, joinList, t } from "../i18n.js";
import { badge, conflictText, dialog, empty, field, inlineError, kv, page, section, submitGuard, table, withStates } from "./common.js";

const ANTHROPIC_MODELS = [
  { id: "claude-sonnet-4-6", label: "claude-sonnet-4-6", defaultTier: "std" },
  { id: "claude-opus-4-6", label: "claude-opus-4-6", defaultTier: "strong" },
];

function tierOptions() {
  return [
    ["std", t("标准档（std）", "Standard (std)")],
    ["strong", t("强档（strong）", "Strong (strong)")],
    ["cheap", t("便宜档（cheap）", "Cheap (cheap)")],
  ];
}

// connectionViewModel 把服务端连接对象转为展示模型（纯函数）。
export function connectionViewModel(c) {
  const models = Array.isArray(c.models) && c.models.length
    ? c.models
    : (c.model_name ? [c.model_name] : []);
  const tiers = (c.model_tiers && typeof c.model_tiers === "object") ? c.model_tiers : {};
  const modelListText = joinList(models.map((m) => {
    const tier = tiers[m] || c.tier;
    if (!tier) return m;
    return isEn() ? m + " (" + label("tier", tier) + ")" : m + "（" + label("tier", tier) + "）";
  })) || "—";
  const status = c.status || "active";
  const pricingKnown = Boolean(c.pricing_known);
  const hasPrices = pricingKnown && c.input_micro_usd_per_mtok !== null && c.input_micro_usd_per_mtok !== undefined &&
    c.output_micro_usd_per_mtok !== null && c.output_micro_usd_per_mtok !== undefined;
  return {
    id: c.id,
    name: c.name || "—",
    kind: c.kind || "self_hosted",
    kindText: label("connectionKind", c.kind),
    protocol: c.protocol || "openai_chat_completions",
    protocolText: label("protocol", c.protocol),
    baseUrl: c.base_url || "—",
    masked: c.secret_masked || "—",
    models,
    tiers,
    modelListText,
    pricingKnown,
    priceText: hasPrices
      ? usd(c.input_micro_usd_per_mtok) + " / " + usd(c.output_micro_usd_per_mtok) + t("（每 MTok 输入/输出）", " (per MTok in/out)")
      : t("未知单价（成本显示未知，不填 $0）", "Unknown pricing (shows unknown cost, never $0)"),
    allowAuto: c.allow_auto !== false && c.allow_auto !== 0,
    status,
    statusText: label("connectionStatus", status),
    tone: status === "active" ? "ok" : "muted",
    supports: c.supports || {},
    contextWindow: Number(c.context_window) || 32768,
    maxOutputTokens: Number(c.max_output_tokens) || 4096,
    inputPrice: c.input_micro_usd_per_mtok,
    outputPrice: c.output_micro_usd_per_mtok,
  };
}

// usageSummaryViewModel 归一化个人 BYOK 用量汇总（纯函数）。
export function usageSummaryViewModel(u) {
  const root = u && typeof u === "object" ? u : {};
  const data = root.summary && typeof root.summary === "object" ? root.summary : root;
  const totalRequests = Number(data.total_requests ?? data.requests ?? 0);
  const unknownCostRequests = Number(data.unknown_cost_requests ?? data.cost_unknown_requests ?? data.cost_unknown_count ?? 0);
  const knownCost = data.known_cost_micros ?? data.settled_cost_micros ?? data.cost_micros;
  const promptTokens = Number(data.prompt_tokens ?? 0);
  const completionTokens = Number(data.completion_tokens ?? 0);
  const totalTokens = Number(data.total_tokens ?? (promptTokens + completionTokens));
  return {
    totalRequests,
    unknownCostRequests,
    knownCostText: knownCost === null || knownCost === undefined ? "—" : usd(knownCost),
    totalTokensText: tokens(totalTokens),
  };
}

function parseNonNegInt(raw, fieldName) {
  const s = String(raw ?? "").trim();
  if (!/^\d+$/.test(s)) throw new Error(fieldName + t(" 必须是非负整数（单位：micro-USD / MTok）", " must be a non-negative integer (micro-USD / MTok)"));
  const n = Number(s);
  if (!Number.isSafeInteger(n)) throw new Error(fieldName + t(" 超出安全整数范围", " exceeds safe integer range"));
  return n;
}

function parsePosInt(raw, fieldName) {
  const s = String(raw ?? "").trim();
  if (!/^\d+$/.test(s) || Number(s) <= 0) throw new Error(fieldName + t(" 必须是正整数", " must be a positive integer"));
  const n = Number(s);
  if (!Number.isSafeInteger(n)) throw new Error(fieldName + t(" 超出安全整数范围", " exceeds safe integer range"));
  return n;
}

function renderUsageSummary(data) {
  const vm = usageSummaryViewModel(data);
  return h("div", { class: "card" },
    h("ul", { class: "stats" },
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, String(vm.totalRequests)), h("span", { class: "stat-label" }, t("BYOK 总请求数", "Total BYOK Requests"))),
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, vm.knownCostText), h("span", { class: "stat-label" }, t("已计价费用", "Priced Spend"))),
      h("li", { class: "stat" + (vm.unknownCostRequests === 0 ? " stat-zero" : "") },
        h("span", { class: "stat-value" }, String(vm.unknownCostRequests)),
        h("span", { class: "stat-label" }, t("未知成本请求数", "Unpriced Requests"))),
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, vm.totalTokensText), h("span", { class: "stat-label" }, t("累计 tokens", "Total Tokens")))),
    vm.unknownCostRequests > 0
      ? h("p", { class: "hint" }, t("存在未配置单价的连接请求：账本记录 token 用量且成本显示未知，不按 $0 计入已计价费用。", "Includes calls on unpriced connections: tokens are metered and cost stays marked unknown rather than $0.00."))
      : h("p", { class: "hint" }, t("统计个人 BYOK 连接的请求用量；未配置单价的请求不计入美元汇总。", "Aggregates your personal BYOK requests; unpriced requests are excluded from USD spend totals.")));
}

function tierSelect(defaultTier) {
  return h("select", null, tierOptions().map(([val, text]) =>
    h("option", { value: val, selected: val === defaultTier }, text)));
}

function openEditDialog(conn, ctx, reload) {
  const vm = connectionViewModel(conn);
  const name = h("input", { type: "text", value: vm.name, maxlength: "80", required: true });
  const apiKey = h("input", { type: "password", value: "", autocomplete: "off", spellcheck: "false", placeholder: t("留空表示不修改现有密钥", "Leave blank to keep existing key") });
  const allowAuto = h("input", { type: "checkbox", checked: vm.allowAuto });
  const pricingKnown = h("input", { type: "checkbox", checked: vm.pricingKnown });
  const inPrice = h("input", { type: "text", value: vm.inputPrice !== null && vm.inputPrice !== undefined ? String(vm.inputPrice) : "" });
  const outPrice = h("input", { type: "text", value: vm.outputPrice !== null && vm.outputPrice !== undefined ? String(vm.outputPrice) : "" });
  const priceBox = h("div", null,
    field(t("输入单价（micro-USD / MTok）", "Input Price (micro-USD / MTok)"), inPrice, t("例如 1000000 表示 $1.00/MTok", "e.g. 1000000 = $1.00/MTok")),
    field(t("输出单价（micro-USD / MTok）", "Output Price (micro-USD / MTok)"), outPrice, t("例如 4000000 表示 $4.00/MTok", "e.g. 4000000 = $4.00/MTok")));
  const unknownNote = h("p", { class: "warn-text" }, t("未知单价：账本记录 token 用量且成本显示未知，不填 $0", "Unknown pricing: ledger meters tokens and keeps cost unknown (never $0)"));

  const syncPriceState = () => {
    inPrice.disabled = !pricingKnown.checked;
    outPrice.disabled = !pricingKnown.checked;
    unknownNote.hidden = pricingKnown.checked;
  };
  pricingKnown.addEventListener("change", syncPriceState);
  syncPriceState();

  const extraFields = [];
  let baseUrl = null;
  let modelName = null;
  let tierSel = null;
  let ctxWin = null;
  let maxOut = null;
  let supChecks = null;
  let anthropicRows = null;

  if (vm.kind === "anthropic") {
    anthropicRows = ANTHROPIC_MODELS.map((m) => {
      const checked = vm.models.includes(m.id);
      const cb = h("input", { type: "checkbox", checked });
      const sel = tierSelect(vm.tiers[m.id] || m.defaultTier);
      return { id: m.id, cb, sel };
    });
    extraFields.push(h("fieldset", null, h("legend", null, t("允许的模型与路由档位", "Allowed Models & Tiers")),
      anthropicRows.map((r) => h("div", { class: "toolbar" },
        h("label", { class: "check" }, r.cb, " ", r.id),
        field(t("档位", "Tier"), r.sel)))));
  } else {
    baseUrl = h("input", { type: "url", value: vm.baseUrl === "—" ? "" : vm.baseUrl, required: true });
    modelName = h("input", { type: "text", value: vm.models[0] || "", required: true });
    tierSel = tierSelect(vm.tiers[vm.models[0]] || "std");
    ctxWin = h("input", { type: "number", min: "1", value: String(vm.contextWindow) });
    maxOut = h("input", { type: "number", min: "1", value: String(vm.maxOutputTokens) });
    supChecks = {
      stream: h("input", { type: "checkbox", checked: vm.supports.stream !== false }),
      tools: h("input", { type: "checkbox", checked: Boolean(vm.supports.tools) }),
      vision: h("input", { type: "checkbox", checked: Boolean(vm.supports.vision) }),
      json: h("input", { type: "checkbox", checked: vm.supports.json !== false }),
    };
    extraFields.push(
      field("Endpoint Base URL", baseUrl),
      field(t("模型名称", "Model Name"), modelName),
      field(t("路由档位（按模型实际能力选择，不预设弱模型）", "Routing Tier"), tierSel),
      field(t("上下文窗口（context_window）", "Context Window"), ctxWin),
      field(t("最大输出（max_output_tokens）", "Max Output Tokens"), maxOut),
      h("fieldset", null, h("legend", null, t("模型能力", "Capabilities")),
        h("label", { class: "check" }, supChecks.stream, " stream"),
        h("label", { class: "check" }, supChecks.tools, " tools"),
        h("label", { class: "check" }, supChecks.vision, " vision"),
        h("label", { class: "check" }, supChecks.json, " json")));
  }

  const err = inlineError();
  const saveBtn = h("button", { type: "button", class: "primary" }, t("保存修改", "Save Changes"));
  const cancelBtn = h("button", { type: "button" }, t("取消", "Cancel"));
  const d = dialog(t("编辑连接：", "Edit Connection: ") + vm.name,
    field(t("连接名称", "Connection Name"), name),
    field(t("更新 API Key（可选）", "Rotate API Key (optional)"), apiKey, t("留空表示不修改原有密钥；提交后自动清空。", "Leave blank to keep existing key; cleared immediately after submit.")),
    ...extraFields,
    h("label", { class: "check" }, pricingKnown, t(" 配置单价", " Configure pricing")),
    unknownNote,
    priceBox,
    h("label", { class: "check" }, allowAuto, t(" 允许参与 auto 自动路由", " Eligible for model=auto routing")),
    err,
    h("div", { class: "dialog-actions" }, cancelBtn, saveBtn));

  cancelBtn.addEventListener("click", () => {
    apiKey.value = "";
    d.close();
  });
  d.el.addEventListener("close", () => {
    apiKey.value = "";
  });

  saveBtn.addEventListener("click", () =>
    submitGuard(saveBtn, async () => {
      err.textContent = "";
      try {
        const cleanName = name.value.trim();
        if (!cleanName) throw new Error(t("请填写连接名称。", "Connection name is required."));
        const payload = {
          name: cleanName,
          allow_auto: Boolean(allowAuto.checked),
          pricing_known: Boolean(pricingKnown.checked),
        };
        const rawKey = apiKey.value.trim();
        if (rawKey) payload.api_key = rawKey;
        if (pricingKnown.checked) {
          payload.input_micro_usd_per_mtok = parseNonNegInt(inPrice.value, t("输入单价", "Input price"));
          payload.output_micro_usd_per_mtok = parseNonNegInt(outPrice.value, t("输出单价", "Output price"));
        }
        if (vm.kind === "anthropic") {
          const picked = anthropicRows.filter((r) => r.cb.checked);
          if (!picked.length) throw new Error(t("请至少选择一个 Anthropic 模型。", "Select at least one Anthropic model."));
          payload.models = picked.map((r) => r.id);
          payload.model_tiers = Object.fromEntries(picked.map((r) => [r.id, r.sel.value]));
        } else {
          const cleanUrl = baseUrl.value.trim();
          const cleanModel = modelName.value.trim();
          if (!cleanUrl) throw new Error(t("请填写 Base URL。", "Base URL is required."));
          if (!cleanModel) throw new Error(t("请填写模型名称。", "Model name is required."));
          payload.base_url = cleanUrl;
          payload.models = [cleanModel];
          payload.model_tiers = { [cleanModel]: tierSel.value };
          payload.context_window = parsePosInt(ctxWin.value, t("上下文窗口", "Context window"));
          payload.max_output_tokens = parsePosInt(maxOut.value, t("最大输出上限", "Max output tokens"));
          payload.supports = {
            stream: Boolean(supChecks.stream.checked),
            tools: Boolean(supChecks.tools.checked),
            vision: Boolean(supChecks.vision.checked),
            json: Boolean(supChecks.json.checked),
          };
        }
        await ctx.api("PATCH", "/me/connections/" + encodeURIComponent(vm.id), payload);
        apiKey.value = "";
        d.close();
        ctx.announce(t("连接已更新", "Connection updated"));
        await reload();
      } catch (e) {
        apiKey.value = "";
        err.textContent = conflictText(e);
      }
    }));
}

function buildAnthropicForm(ctx, reload) {
  const name = h("input", { type: "text", maxlength: "80", placeholder: t("例如 我的 Anthropic 连接", "e.g. My Anthropic Production Key"), required: true });
  const apiKey = h("input", { type: "password", autocomplete: "off", spellcheck: "false", placeholder: "sk-ant-api...", required: true });
  const modelRows = ANTHROPIC_MODELS.map((m) => ({
    id: m.id,
    cb: h("input", { type: "checkbox", checked: true }),
    sel: tierSelect(m.defaultTier),
  }));
  const customPrice = h("input", { type: "checkbox", checked: false });
  const inPrice = h("input", { type: "text", placeholder: t("例如 3000000", "e.g. 3000000") });
  const outPrice = h("input", { type: "text", placeholder: t("例如 15000000", "e.g. 15000000") });
  const allowAuto = h("input", { type: "checkbox", checked: true });
  const err = inlineError();
  const submit = h("button", { type: "submit", class: "primary" }, t("保存 Anthropic 连接", "Save Anthropic Connection"));

  const syncPrice = () => {
    inPrice.disabled = !customPrice.checked;
    outPrice.disabled = !customPrice.checked;
  };
  customPrice.addEventListener("change", syncPrice);
  syncPrice();

  const form = h("form", { class: "card" },
    h("h3", null, t("添加 Anthropic 官方连接", "Add Anthropic Official Connection")),
    h("p", { class: "warn-text" }, t("请仅填写 Anthropic API Key（sk-ant-api...），切勿混用 Claude 网页版 / Pro / Max 订阅凭据。", "Enter an official Anthropic API Key (sk-ant-api...) only; consumer Pro/Max OAuth session tokens are blocked.")),
    field(t("连接名称", "Connection Name"), name),
    field(t("API Key（只写不回显）", "API Key (write-only)"), apiKey, t("提交后立即清空输入框；列表仅显示服务端掩码。", "Cleared immediately on submit; table only shows masked preview.")),
    h("fieldset", null, h("legend", null, t("模型与默认档位", "Models & Default Tiers")),
      modelRows.map((r) => h("div", { class: "toolbar" },
        h("label", { class: "check" }, r.cb, " ", r.id),
        field(t("路由档位", "Tier"), r.sel)))),
    h("label", { class: "check" }, customPrice, t(" 编辑自定义单价（不勾选则沿用平台默认价或标记未知）", " Override token pricing (unchecked uses default tariff or unknown)")),
    h("div", { class: "grid" },
      field(t("输入单价（micro-USD / MTok，可选）", "Input Price (micro-USD / MTok, optional)"), inPrice),
      field(t("输出单价（micro-USD / MTok，可选）", "Output Price (micro-USD / MTok, optional)"), outPrice)),
    h("label", { class: "check" }, allowAuto, t(" 允许参与 auto 自动路由", " Eligible for model=auto routing")),
    err,
    h("div", { class: "actions" }, submit));

  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    submitGuard(submit, async () => {
      err.textContent = "";
      try {
        const cleanName = name.value.trim();
        const rawKey = apiKey.value.trim();
        if (!cleanName) throw new Error(t("请填写连接名称。", "Connection name is required."));
        if (!rawKey) throw new Error(t("请填写 API Key。", "API Key is required."));
        const picked = modelRows.filter((r) => r.cb.checked);
        if (!picked.length) throw new Error(t("请至少选择一个模型。", "Select at least one model."));
        const payload = {
          name: cleanName,
          kind: "anthropic",
          protocol: "anthropic_messages",
          api_key: rawKey,
          models: picked.map((r) => r.id),
          model_tiers: Object.fromEntries(picked.map((r) => [r.id, r.sel.value])),
          allow_auto: Boolean(allowAuto.checked),
        };
        if (customPrice.checked) {
          payload.pricing_known = true;
          payload.input_micro_usd_per_mtok = parseNonNegInt(inPrice.value, t("输入单价", "Input price"));
          payload.output_micro_usd_per_mtok = parseNonNegInt(outPrice.value, t("输出单价", "Output price"));
        }
        await ctx.api("POST", "/me/connections", payload);
        apiKey.value = "";
        name.value = "";
        ctx.announce(t("Anthropic 连接已保存", "Anthropic connection saved"));
        await reload();
      } catch (e) {
        apiKey.value = "";
        err.textContent = e && e.message ? e.message : t("保存失败，请重试。", "Save failed; retry.");
      }
    });
  });
  return form;
}

function buildSelfHostedForm(ctx, reload) {
  const name = h("input", { type: "text", maxlength: "80", placeholder: t("例如 部门私有 vLLM", "e.g. Team vLLM Endpoint"), required: true });
  const baseUrl = h("input", { type: "url", placeholder: "https://llm.example.com/v1", required: true });
  const apiKey = h("input", { type: "password", autocomplete: "off", spellcheck: "false", placeholder: t("Bearer API Key（无鉴权本地端点可留空）", "Bearer API Key (optional for unauthenticated internal endpoints)") });
  const modelName = h("input", { type: "text", placeholder: t("例如 qwen2.5-72b-instruct", "e.g. qwen2.5-72b-instruct"), required: true });
  const protocol = h("select", null, h("option", { value: "openai_chat_completions", selected: true }, "openai_chat_completions"));
  // 默认不预设自部署等于弱模型：默认选中 std，并允许自由选择 cheap / std / strong。
  const tier = tierSelect("std");
  const supStream = h("input", { type: "checkbox", checked: true });
  const supTools = h("input", { type: "checkbox", checked: true });
  const supVision = h("input", { type: "checkbox", checked: false });
  const supJson = h("input", { type: "checkbox", checked: true });
  const ctxWin = h("input", { type: "number", min: "1", value: "32768" });
  const maxOut = h("input", { type: "number", min: "1", value: "4096" });
  const pricingKnown = h("input", { type: "checkbox", checked: false });
  const inPrice = h("input", { type: "text", placeholder: t("例如 500000", "e.g. 500000") });
  const outPrice = h("input", { type: "text", placeholder: t("例如 1500000", "e.g. 1500000") });
  const unknownHint = h("p", { class: "warn-text" }, t("未知单价：账本记录 token 用量且成本显示未知，不填 $0", "Unknown pricing: ledger meters tokens and keeps cost unknown (never $0)"));
  const allowAuto = h("input", { type: "checkbox", checked: true });
  const err = inlineError();
  const submit = h("button", { type: "submit", class: "primary" }, t("保存自部署连接", "Save Self-Hosted Connection"));

  const syncPricing = () => {
    inPrice.disabled = !pricingKnown.checked;
    outPrice.disabled = !pricingKnown.checked;
    unknownHint.hidden = pricingKnown.checked;
  };
  pricingKnown.addEventListener("change", syncPricing);
  syncPricing();

  const form = h("form", { class: "card" },
    h("h3", null, t("添加自部署连接", "Add Self-Hosted Connection")),
    field(t("连接名称", "Connection Name"), name),
    field("Endpoint Base URL", baseUrl, t("需为合法 HTTP(S) 端点；生产默认禁止私有网段（仅管理员白名单网段放行）。", "Must be valid HTTP(S); private CIDRs are blocked unless explicitly allowlisted by SSRF policy.")),
    field(t("API Key（只写不回显）", "API Key (write-only)"), apiKey, t("提交后立即清空输入框；列表仅显示掩码。", "Cleared immediately on submit; table only shows masked preview.")),
    field(t("模型名称", "Model Name"), modelName),
    field(t("协议", "Protocol"), protocol, t("第一版仅支持 openai_chat_completions 协议。", "Supports openai_chat_completions endpoints.")),
    field(t("路由档位", "Routing Tier"), tier, t("请按模型实际能力选择 cheap / std / strong，系统不预设自部署等于弱模型。", "Choose cheap / std / strong based on actual capability; self-hosted is never assumed weak.")),
    h("fieldset", null, h("legend", null, t("模型能力开关", "Model Capabilities")),
      h("label", { class: "check" }, supStream, " stream"),
      h("label", { class: "check" }, supTools, " tools"),
      h("label", { class: "check" }, supVision, " vision"),
      h("label", { class: "check" }, supJson, " json")),
    h("div", { class: "grid" },
      field(t("上下文窗口（context_window）", "Context Window"), ctxWin),
      field(t("最大输出（max_output_tokens）", "Max Output Tokens"), maxOut)),
    h("label", { class: "check" }, pricingKnown, t(" 配置单价", " Configure token pricing")),
    unknownHint,
    h("div", { class: "grid" },
      field(t("输入单价（micro-USD / MTok）", "Input Price (micro-USD / MTok)"), inPrice),
      field(t("输出单价（micro-USD / MTok）", "Output Price (micro-USD / MTok)"), outPrice)),
    h("label", { class: "check" }, allowAuto, t(" 允许参与 auto 自动路由", " Eligible for model=auto routing")),
    err,
    h("div", { class: "actions" }, submit));

  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    submitGuard(submit, async () => {
      err.textContent = "";
      try {
        const cleanName = name.value.trim();
        const cleanUrl = baseUrl.value.trim();
        const rawKey = apiKey.value.trim();
        const cleanModel = modelName.value.trim();
        if (!cleanName) throw new Error(t("请填写连接名称。", "Connection name is required."));
        if (!cleanUrl) throw new Error(t("请填写 Base URL。", "Base URL is required."));
        if (!cleanModel) throw new Error(t("请填写模型名称。", "Model name is required."));
        const payload = {
          name: cleanName,
          kind: "self_hosted",
          protocol: protocol.value,
          base_url: cleanUrl,
          api_key: rawKey,
          models: [cleanModel],
          model_tiers: { [cleanModel]: tier.value },
          supports: {
            stream: Boolean(supStream.checked),
            tools: Boolean(supTools.checked),
            vision: Boolean(supVision.checked),
            json: Boolean(supJson.checked),
          },
          context_window: parsePosInt(ctxWin.value, t("上下文窗口", "Context window")),
          max_output_tokens: parsePosInt(maxOut.value, t("最大输出上限", "Max output tokens")),
          pricing_known: Boolean(pricingKnown.checked),
          allow_auto: Boolean(allowAuto.checked),
        };
        if (pricingKnown.checked) {
          payload.input_micro_usd_per_mtok = parseNonNegInt(inPrice.value, t("输入单价", "Input price"));
          payload.output_micro_usd_per_mtok = parseNonNegInt(outPrice.value, t("输出单价", "Output price"));
        }
        await ctx.api("POST", "/me/connections", payload);
        apiKey.value = "";
        name.value = "";
        baseUrl.value = "";
        modelName.value = "";
        ctx.announce(t("自部署连接已保存", "Self-hosted connection saved"));
        await reload();
      } catch (e) {
        apiKey.value = "";
        err.textContent = e && e.message ? e.message : t("保存失败，请重试。", "Save failed; retry.");
      }
    });
  });
  return form;
}

function renderConnectionsList(data, ctx, reload) {
  const items = Array.isArray(data) ? data : (data.items || data.connections || []);
  if (!items.length) return empty(t("还没有模型连接。请在上方添加 Anthropic 官方连接或自部署连接。", "No connections configured yet. Add an Anthropic or self-hosted endpoint above."));
  const rows = items.map((c) => {
    const vm = connectionViewModel(c);
    const toggleBtn = h("button", {
      type: "button",
      on: {
        click: () => submitGuard(toggleBtn, async () => {
          const action = vm.status === "active" ? "disable" : "enable";
          await ctx.api("POST", "/me/connections/" + encodeURIComponent(vm.id) + "/" + action);
          ctx.announce(vm.status === "active" ? t("连接已停用", "Connection disabled") : t("连接已启用", "Connection enabled"));
          await reload();
        }),
      },
    }, vm.status === "active" ? t("停用", "Disable") : t("启用", "Enable"));
    const editBtn = h("button", {
      type: "button",
      on: { click: () => openEditDialog(c, ctx, reload) },
    }, t("编辑", "Edit"));
    return [
      h("span", null, vm.name, h("br"), h("span", { class: "mono hint" }, vm.id)),
      h("span", { class: "nowrap" }, vm.kindText, h("br"), h("span", { class: "hint" }, vm.protocolText)),
      vm.modelListText,
      h("span", { class: "mono wrap-anywhere" }, vm.baseUrl),
      h("span", { class: "mono nowrap" }, vm.masked),
      vm.priceText,
      vm.allowAuto ? t("允许 auto", "auto enabled") : t("仅显式指定", "Explicit only"),
      badge(vm.statusText, vm.tone),
      h("div", { class: "actions" }, editBtn, toggleBtn),
    ];
  });
  return table(t("我的模型连接", "My BYOK Connections"), [t("名称 / ID", "Name / ID"), t("类型 / 协议", "Kind / Protocol"), t("模型与档位", "Models & Tier"), "Endpoint", t("凭据掩码", "Secret Mask"), t("单价", "Pricing"), t("路由策略", "Routing"), t("状态", "Status"), t("操作", "Actions")], rows);
}

export async function render(root, ctx) {
  const body = page(root, t("模型连接", "BYOK Connections"), t("配置个人 BYOK 上游凭据与模型档位；凭据加密存储且永不回显明文。", "Manage personal BYOK upstream secrets & tier mappings; secrets are AEAD-encrypted with AAD and never echoed in plaintext."));
  const usageSec = section("byok-usage-h", t("个人 BYOK 用量汇总", "Personal BYOK Usage Summary"));
  const listSec = section("connections-list-h", t("已配置的连接", "Configured Connections"));
  const formBox = h("div");
  let activeKind = "anthropic";

  const tabAnth = h("button", { type: "button", "aria-pressed": "true" }, t("Anthropic 官方连接", "Anthropic Official"));
  const tabSelf = h("button", { type: "button", "aria-pressed": "false" }, t("自部署连接", "Self-Hosted"));

  const reloadAll = () => Promise.all([
    withStates(usageSec.box, async () => renderUsageSummary(await ctx.api("GET", "/me/byok-usage"))),
    withStates(listSec.box, async () => renderConnectionsList(await ctx.api("GET", "/me/connections"), ctx, reloadAll)),
  ]);

  const showForm = (kind) => {
    activeKind = kind;
    tabAnth.setAttribute("aria-pressed", kind === "anthropic" ? "true" : "false");
    tabSelf.setAttribute("aria-pressed", kind === "self_hosted" ? "true" : "false");
    replace(formBox, kind === "anthropic" ? buildAnthropicForm(ctx, reloadAll) : buildSelfHostedForm(ctx, reloadAll));
  };

  tabAnth.addEventListener("click", () => showForm("anthropic"));
  tabSelf.addEventListener("click", () => showForm("self_hosted"));

  const createSec = h("section", { "aria-labelledby": "create-conn-h" },
    h("h2", { id: "create-conn-h" }, t("新增模型连接", "Add Model Connection")),
    h("div", { class: "tabs", role: "group", "aria-label": t("选择连接类型", "Connection kind") }, tabAnth, tabSelf),
    formBox);

  showForm(activeKind);
  body.append(usageSec.el, createSec, listSec.el);
  await reloadAll();
}
