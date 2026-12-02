// 请求详情：结果的白话解释、目标与实际服务模型、attempts、耗时、费用与结算状态；
// 路由来源与原因、Jev 答案、候选与排除原因、fallback 链与路由费用只对开发人员与平台管理员返回（KTD10），
// 服务端没有返回这些字段时整块不显示。Bifrost 日志链接同理由服务端按角色决定是否返回。
import { h } from "../dom.js";
import { costText, datetime, duration, exclusionReason, label, percent, settlement, tokens, tzNote, usd } from "../format.js";
import { isEn, joinList, t } from "../i18n.js";
import { badge, page, table, withStates } from "./common.js";

function stageLabel(k) {
  const mapZh = {
    auth_ms: "鉴权", auth: "鉴权", route_ms: "路由", route: "路由", jev_ms: "Jev 分类", jev: "Jev 分类",
    admit_ms: "准入预留", admit: "准入预留", upstream_ms: "上游调用", upstream: "上游调用",
    ttft_ms: "首 token", ttft: "首 token", settle_ms: "结算", settle: "结算", total_ms: "总计", total: "总计",
  };
  const mapEn = {
    auth_ms: "Auth", auth: "Auth", route_ms: "Route", route: "Route", jev_ms: "Jev", jev: "Jev",
    admit_ms: "Admit", admit: "Admit", upstream_ms: "Upstream", upstream: "Upstream",
    ttft_ms: "TTFT", ttft: "TTFT", settle_ms: "Settle", settle: "Settle", total_ms: "Total", total: "Total",
  };
  return (isEn() ? mapEn[k] : mapZh[k]) || k;
}

function parseStageTimings(detail, tr) {
  let raw = detail.stage_timings ?? tr.stage_timings ?? tr.stage_timings_json ?? null;
  if (typeof raw === "string") {
    try {
      raw = JSON.parse(raw);
    } catch {
      raw = null;
    }
  }
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return [];
  return Object.entries(raw)
    .filter(([, v]) => v !== null && v !== undefined && !Number.isNaN(Number(v)))
    .map(([k, v]) => ({ key: k, label: stageLabel(k), ms: Number(v), text: duration(Number(v)) }));
}

export const JEV_DISCLAIMER =
  "Jev 给出的是意图分类的概率，不等于“便宜模型能答对”的概率；档位映射未经离线评测校准。mock 结果只证明工程行为，不代表回答质量。";
const JEV_DISCLAIMER_EN =
  "Jev emits intent classification probabilities, not model correctness guarantees. Mock outputs validate gateway invariants only, not answer quality.";

// traceViewModel 由追踪详情 JSON 生成展示用的数据（纯函数）。
export function traceViewModel(detail, me) {
  const tr = detail.trace;
  const cand = detail.candidates || {};
  // capability_floor：期望档位及以下没有可服务的模型，生效档位被提高（计划 2026-11-27-002）。旧追踪没有该键。
  const floor = cand.capability_floor && typeof cand.capability_floor === "object" ? cand.capability_floor : null;
  const excludedByReason = {};
  for (const e of cand.excluded || []) {
    // 提高之后，高于生效档位的模型仍被排除；此时“禁止升级”与“已提高”并列会让人误读，改用相对下限档位的说法。
    const aboveFloor = floor !== null && e.reason === "cost_ceiling/above_desired_tier";
    const key = aboveFloor
      ? t("高于能力下限档位（不再升档）", "Above capability floor tier (escalation blocked)")
      : exclusionReason(e.reason);
    const det = e.detail ? (isEn() ? " (" + e.detail + ")" : "（" + e.detail + "）") : "";
    (excludedByReason[key] = excludedByReason[key] || []).push(e.model + det);
  }
  const floorText = floor
    ? (isEn()
      ? "Capability floor: " +
        (Array.isArray(floor.capabilities) && floor.capabilities.length
          ? "no model at or below " + label("tier", floor.from_tier) + " satisfies " + joinList(floor.capabilities.map((c) => exclusionReason(c)))
          : "no key-permitted model at or below desired tier") +
        "; escalated to " + label("tier", floor.to_tier)
      : "能力下限：" +
        (Array.isArray(floor.capabilities) && floor.capabilities.length
          ? label("tier", floor.from_tier) + "及以下没有满足要求的模型（" + floor.capabilities.map((c) => exclusionReason(c)).join("、") + "）"
          : "期望档位及以下没有 Key 范围内的模型") +
        "，已提高到" + label("tier", floor.to_tier))
    : "";
  const jev = detail.jev && typeof detail.jev === "object" ? detail.jev : null;
  const routeText = (() => {
    const src = label("routeSource", tr.route_source);
    if (tr.decision === "rejected") return t("已拒绝：", "Rejected: ") + (tr.reject_code || "—") + (floorText ? " · " + floorText : "");
    const parts = [src];
    if (tr.route_reason) parts.push(tr.route_reason);
    if (tr.desired_tier) parts.push(t("期望档位 ", "Desired tier ") + label("tier", tr.desired_tier));
    if (floorText) parts.push(floorText);
    // budget_downgrade 表示选中的档位低于期望档位；原因可能是范围、能力或预算，见排除列表。
    if (cand.budget_downgrade) parts.push(t("已降到低于期望的档位（原因见排除列表）", "Downgraded below desired tier (see excluded candidates)"));
    return parts.join(" · ");
  })();
  const s = settlement(detail.reservation ? detail.reservation.state : tr.settlement_state);
  const showRouting = Boolean(tr.route_source || tr.strategy || tr.route_reason || detail.candidates || detail.jev);
  return {
    id: tr.jev_request_id,
    showRouting,
    explanation: tr.explanation && typeof tr.explanation === "object" ? { title: tr.explanation.title || "", text: tr.explanation.text || "" } : null,
    canListAll: Boolean(me && Array.isArray(me.capabilities) && me.capabilities.includes("requests")),
    decision: label("decision", tr.decision),
    routeText,
    requested: tr.requested_model || "—",
    target: tr.target_model || "—",
    served: tr.served_model || "—",
    fallbacks: Array.isArray(tr.fallbacks) ? tr.fallbacks : [],
    candidates: (cand.candidates || []).map((c) => ({ model: c.model, tier: label("tier", c.tier), reserve: usd(c.reserve_micros), fallbacks: (c.fallbacks || []).join(" → ") || "—" })),
    excludedByReason,
    jev: jev
      ? {
        mode: jev.mode,
        taskType: jev.task_type || "—",
        probability: jev.task_probability !== undefined ? percent(jev.task_probability) : "—",
        threshold: jev.threshold !== undefined ? percent(jev.threshold) : "—",
        complexity: jev.complexity_score !== undefined ? String(jev.complexity_score) : "—",
        mappedTier: label("tier", jev.mapped_tier),
        error: jev.error || "",
        latency: duration(jev.latency_ms),
      }
      : null,
    disclaimer: t(JEV_DISCLAIMER, JEV_DISCLAIMER_EN),
    attempts: (detail.attempts || []).map((a) => {
      const attemptCostUnknown = Boolean(a.cost_unknown || a.pricing_known === false || a.pricing_known === 0);
      return {
        no: a.attempt_no,
        model: a.model,
        connectionId: a.connection_id || null,
        usage: label("usage", a.usage_state),
        estimated: a.usage_state === "ambiguous" || a.usage_estimated,
        outcome: a.outcome || "—",
        status: a.status_code ?? "—",
        tokens: a.prompt_tokens !== null && a.prompt_tokens !== undefined
          ? (isEn() ? tokens(a.prompt_tokens) + " in / " + tokens(a.completion_tokens) + " out" : tokens(a.prompt_tokens) + " 输入 / " + tokens(a.completion_tokens) + " 输出")
          : "—",
        delivered: a.delivered_output_tokens_est !== null && a.delivered_output_tokens_est !== undefined
          ? t("已交付约 ", "Delivered ~") + tokens(a.delivered_output_tokens_est)
          : "",
        cost: costText(a.cost_micros, attemptCostUnknown),
        costUnknown: attemptCostUnknown,
        logUrl: a.bifrost_log_url || null,
      };
    }),
    connectionId: tr.connection_id || null,
    costUnknown: Boolean(tr.cost_unknown),
    stageTimings: parseStageTimings(detail, tr),
    latency: duration(tr.latency_ms),
    ttft: duration(tr.ttft_ms),
    cost: costText(tr.cost_micros, Boolean(tr.cost_unknown)),
    reserve: usd(detail.reservation ? detail.reservation.reserve_micros : detail.reserve_micros),
    settlement: s,
    routingCost: usd(detail.routing_cost_micros),
    receivedAt: datetime(tr.received_at),
    stream: tr.stream ? t("流式", "Streaming") : t("非流式", "Non-stream"),
  };
}

// attemptsTable 列出每次实际调用；服务端只对 AI 管理员、开发人员与平台管理员返回 Bifrost 日志链接，没有链接时不显示这一列。
function attemptsTable(attempts) {
  const withLogs = attempts.some((a) => a.logUrl);
  const cols = ["#", t("模型", "Model"), "usage", t("结果", "Outcome"), t("用量（tokens）", "Tokens"), t("费用", "Cost"), ...(withLogs ? [t("Bifrost 日志", "Bifrost Log")] : [])];
  return table(t("每次实际调用", "Upstream Attempts"), cols, attempts.map((a) => [String(a.no), a.model, h("span", null, a.usage, a.estimated ? badge(t("估算", "Est."), "warn") : null),
    a.outcome + " / " + a.status, [a.tokens, a.delivered ? h("br") : null, a.delivered], a.cost,
    ...(withLogs ? [a.logUrl ? h("a", { href: a.logUrl, target: "_blank", rel: "noopener noreferrer" }, t("打开 Bifrost 日志", "Open Bifrost Log")) : "—"] : [])]));
}

export async function render(root, ctx) {
  const id = ctx.params.id;
  const body = page(root, t("请求详情", "Request Trace"), t("请求 ", "Request ") + id);
  await withStates(body, async () => {
    const vm = traceViewModel(await ctx.api("GET", "/requests/" + encodeURIComponent(id)), ctx.me);
    const dl = (pairs) => h("dl", { class: "kv" }, pairs.filter(Boolean).map(([k, v]) => [h("dt", null, k), h("dd", null, v)]));
    return h("div", null,
      h("p", null, vm.canListAll ? h("a", { href: "#/requests" }, t("← 返回请求列表", "← Back to Request Traces")) : h("a", { href: "#/me/calls" }, t("← 返回我的请求", "← Back to My Calls"))),
      vm.explanation
        ? h("section", { class: "card explain", "aria-labelledby": "explain-h" }, h("h2", { id: "explain-h" }, vm.explanation.title || t("结果说明", "Outcome")),
          h("p", { class: "pre" }, vm.explanation.text))
        : null,
      h("section", { class: "card", "aria-labelledby": "route-h" }, h("h2", { id: "route-h" }, vm.showRouting ? t("路由", "Routing") : t("请求", "Request")),
        dl([
          [t("决策", "Decision"), vm.decision],
          vm.showRouting ? [t("路由原因", "Route Reason"), vm.routeText] : null,
          [t("请求的模型", "Requested Model"), vm.requested],
          [t("目标模型", "Target Model"), vm.target],
          [t("实际服务模型", "Served Model"), vm.served],
          vm.connectionId ? [t("BYOK 连接 ID", "BYOK Connection ID"), h("span", { class: "mono" }, vm.connectionId)] : null,
          vm.showRouting ? [t("fallback 链", "Fallback Chain"), vm.fallbacks.length ? vm.fallbacks.join(" → ") : t("无", "None")] : null,
          [t("接收时间", "Received At"), vm.receivedAt + tzNote() + (isEn() ? " (" + vm.stream + ")" : "（" + vm.stream + "）")],
        ])),
      h("section", { class: "card", "aria-labelledby": "cost-h" }, h("h2", { id: "cost-h" }, t("耗时与费用", "Latency & Cost")),
        dl([
          [t("总耗时", "Total Latency"), vm.latency],
          [t("首个 token", "TTFT"), vm.ttft],
          vm.stageTimings.length
            ? [t("分阶段耗时", "Stage Timings"), h("span", { class: "mono" }, vm.stageTimings.map((st) => st.label + " " + st.text).join(" · "))]
            : null,
          [t("费用", "Cost"), h("span", null, vm.costUnknown ? t("成本未知（未配置单价）", "Cost unknown (unconfigured pricing)") : vm.cost, " ", vm.costUnknown ? badge(t("未配置单价", "Unpriced"), "warn") : null, " ", badge(vm.settlement.text, vm.settlement.tone))],
          [t("结算说明", "Settlement Note"), vm.settlement.hint || "—"],
          [t("准入时冻结（最坏情况）", "Admission Hold (Worst-Case W)"), vm.reserve],
          vm.showRouting ? [t("路由费用（平台承担）", "Router Cost (Platform)"), vm.routingCost] : null,
        ])),
      !vm.showRouting ? null : vm.jev
        ? h("section", { class: "card", "aria-labelledby": "jev-h" }, h("h2", { id: "jev-h" }, t("Jev 分类", "TypeSafe Jev Classification")),
          dl([
            [t("模式", "Mode"), vm.jev.mode],
            [t("任务类型", "Task Type"), vm.jev.taskType],
            [t("该类型的概率", "Confidence"), isEn() ? vm.jev.probability + " (threshold " + vm.jev.threshold + ")" : vm.jev.probability + "（阈值 " + vm.jev.threshold + "）"],
            [t("复杂度", "Complexity Score"), vm.jev.complexity],
            [t("映射档位", "Mapped Tier"), vm.jev.mappedTier],
            [t("Jev 耗时", "Classifier Latency"), vm.jev.latency],
            [t("错误", "Error"), vm.jev.error || t("无", "None")],
          ]),
          h("p", { class: "disclaimer" }, vm.disclaimer))
        : h("p", { class: "disclaimer" }, vm.disclaimer),
      !vm.showRouting ? null : h("section", { "aria-labelledby": "cand-h" }, h("h2", { id: "cand-h" }, t("候选与排除原因", "Candidates & Exclusions")),
        vm.candidates.length
          ? table(t("可行候选（按选择顺序）", "Eligible Candidates (Ranked)"), [t("模型", "Model"), t("档位", "Tier"), t("冻结额", "Worst-Case Reserve"), "Fallback"], vm.candidates.map((c) => [c.model, c.tier, c.reserve, c.fallbacks]))
          : h("p", { class: "hint" }, t("没有可行候选", "No eligible candidates")),
        Object.keys(vm.excludedByReason).length
          ? h("ul", { class: "excluded" }, Object.entries(vm.excludedByReason).map(([reason, models]) => h("li", null, reason + t("：", ": ") + joinList(models))))
          : null),
      h("section", { "aria-labelledby": "att-h" }, h("h2", { id: "att-h" }, "Attempts"),
        vm.attempts.length ? attemptsTable(vm.attempts) : h("p", { class: "hint" }, t("没有发生调用（例如在准入阶段被拒绝）", "No upstream attempts dispatched (rejected at admission)"))));
  });
}
