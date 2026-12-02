// 金额、用量、耗时与状态文案（纯函数，可在 Node 中测试）。
// 文案严格区分：Key（凭证）、tokens（用量）、预算上限 / 费用（USD）（R1）。
import { isEn, t } from "./i18n.js";

const MICROS = 1_000_000n;

// usd 把 micro-USD 整数格式化为美元字符串：至少两位小数，最多六位，去掉多余的 0。
export function usd(micros) {
  if (micros === null || micros === undefined || Number.isNaN(Number(micros))) return "—";
  let v = BigInt(Math.trunc(Number(micros)));
  const neg = v < 0n;
  if (neg) v = -v;
  const whole = v / MICROS;
  let frac = (v % MICROS).toString().padStart(6, "0").replace(/0+$/, "");
  if (frac.length < 2) frac = frac.padEnd(2, "0");
  return (neg ? "-$" : "$") + whole.toString() + "." + frac;
}

// costText 格式化请求或尝试的费用：未知单价时明确返回“成本未知”/“Cost unknown”，绝不把缺失价格显示成 $0.00。
export function costText(micros, costUnknown, unknownLabel = t("成本未知", "Cost unknown")) {
  if (costUnknown) return unknownLabel;
  if (micros === null || micros === undefined || Number.isNaN(Number(micros))) return "—";
  return usd(micros);
}

// usdBrief 用于额度与用量这类“看个大概”的金额：不少于 1 美分时四舍五入到分；
// 不足 1 美分的非零金额保留原精度（例如在途冻结 $0.000414 不能显示成 $0.00）。费用与对账页面仍用 usd()。
export function usdBrief(micros) {
  if (micros === null || micros === undefined || Number.isNaN(Number(micros))) return "—";
  const v = Math.trunc(Number(micros));
  if (v !== 0 && Math.abs(v) < 10_000) return usd(v);
  return usd(Math.round(v / 10_000) * 10_000);
}

// shortId 把请求 ID 缩短为“前 8 位…后 4 位”，用于表格（完整 ID 放在链接与悬停提示里）。
export function shortId(id) {
  const s = String(id ?? "");
  return s.length > 16 ? s.slice(0, 8) + "…" + s.slice(-4) : s;
}

// usdToMicros 把用户输入的美元金额（最多六位小数，可带负号）换算为 micro-USD 整数。
export function usdToMicros(input) {
  const s = String(input ?? "").trim().replace(/^\$/, "");
  const m = /^(-)?(\d+)(?:\.(\d{1,6}))?$/.exec(s);
  if (!m) throw new Error(t("金额格式不正确：请输入美元金额，最多六位小数，例如 0.25 或 -1.5", "Invalid USD amount: enter up to 6 decimal places, e.g. 0.25 or -1.5"));
  const micros = BigInt(m[2]) * MICROS + BigInt((m[3] || "").padEnd(6, "0"));
  const value = Number(m[1] ? -micros : micros);
  if (!Number.isSafeInteger(value)) throw new Error(t("金额超出范围", "Amount out of safe range"));
  return value;
}

export function tokens(n) {
  if (n === null || n === undefined) return "—";
  return Number(n).toLocaleString("en-US") + " tokens";
}

export function duration(ms) {
  if (ms === null || ms === undefined) return "—";
  if (ms < 1000) return Math.round(ms) + " ms";
  return (ms / 1000).toFixed(2) + " s";
}

// 企业时区（IANA 名称，来自 /me）：时间统一按它显示并标注（计划 003 的 KTD2）。为空时用浏览器本地时区。
let timeZone = "";

export function setTimeZone(tz) {
  timeZone = "";
  if (!tz) return;
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: tz });
    timeZone = tz;
  } catch {
    timeZone = "";
  }
}

export function getTimeZone() {
  return timeZone;
}

function parts(d) {
  const opts = { year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" };
  if (timeZone) opts.timeZone = timeZone;
  const out = {};
  for (const p of new Intl.DateTimeFormat("en-US", opts).formatToParts(d)) out[p.type] = p.value;
  return out;
}

export function datetime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const p = parts(d);
  return `${p.year}-${p.month}-${p.day} ${p.hour}:${p.minute}:${p.second}`;
}

// shortTime 返回“MM-DD HH:mm”（企业时区）。
export function shortTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const p = parts(d);
  return `${p.month}-${p.day} ${p.hour}:${p.minute}`;
}

// tzNote 返回时区标注，例如“（Asia/Shanghai）”或“ (America/Los_Angeles)”。
export function tzNote() {
  if (!timeZone) return "";
  return isEn() ? " (" + timeZone + ")" : "（" + timeZone + "）";
}

// ratio 返回 used/limit 的百分比（0–100，limit 为 0 时为 0）。
export function ratio(used, limit) {
  const u = Number(used) || 0;
  const l = Number(limit) || 0;
  if (l <= 0) return 0;
  return Math.max(0, Math.min(100, Math.round((u / l) * 1000) / 10));
}

export function percent(p) {
  if (p === null || p === undefined) return "—";
  return (Number(p) * 100).toFixed(1) + "%";
}

const LABELS = {
  role: {
    employee: "员工", team_lead: "团队负责人", dept_head: "部门负责人", executive: "企业管理层",
    ai_admin: "AI 管理员", developer: "开发人员", finance: "财务", admin: "平台管理员",
  },
  approval: { pending: "审批中", approved: "已通过", rejected: "已驳回", cancelled: "已撤回" },
  approvalKind: { quota_increase: "提额", new_key: "新 Key" },
  level: { 1: "团队负责人", 2: "部门负责人", 3: "企业管理层" },
  grant: { issuing: "签发中", active: "有效", revoked: "已撤销", expired: "已过期" },
  grantKind: { default: "默认 Key", applied: "申请所得", byok: "BYOK 绑定" },
  connectionKind: { anthropic: "Anthropic 官方", self_hosted: "自部署" },
  connectionStatus: { active: "已启用", disabled: "已停用" },
  protocol: { anthropic_messages: "Anthropic Messages", openai_chat_completions: "OpenAI Chat Completions" },
  escalation: { pending: "待转交", handed_off: "已转交" },
  decision: { admitted: "已准入", rejected: "已拒绝" },
  routeSource: { jev: "Jev 分类", static: "静态规则", static_fallback: "静态规则（Jev 回退）", fixed: "固定策略", explicit: "显式指定模型" },
  usage: { pending: "进行中", reported: "provider 回报", none_definitive: "确定未计费", ambiguous: "usage 未知" },
  reconKind: {
    usage_unknown: "usage 未知",
    cost_mismatch: "费用不一致",
    evidence_mismatch: "日志证据不匹配",
  },
  reconReason: {
    crash_no_evidence: "崩溃且无证据",
    client_disconnect: "客户端断连",
    timeout: "超时",
    midstream_error: "输出中途出错",
    no_usage: "流结束但没有 usage",
    missing_evidence: "缺少证据",
    invalid_evidence: "证据非法",
    swept_no_attempts: "清扫释放待复核",
  },
  tier: { cheap: "便宜档", std: "标准档", strong: "强档" },
};

const LABELS_EN = {
  role: {
    employee: "Employee", team_lead: "Team Lead", dept_head: "Dept Head", executive: "Executive",
    ai_admin: "AI Admin", developer: "Developer", finance: "Finance", admin: "Platform Admin",
  },
  approval: { pending: "Pending", approved: "Approved", rejected: "Rejected", cancelled: "Cancelled" },
  approvalKind: { quota_increase: "Quota Boost", new_key: "New Key" },
  level: { 1: "Team Lead", 2: "Dept Head", 3: "Executive" },
  grant: { issuing: "Provisioning", active: "Active", revoked: "Revoked", expired: "Expired" },
  grantKind: { default: "Default Key", applied: "Requested Key", byok: "BYOK Bound" },
  connectionKind: { anthropic: "Anthropic Official", self_hosted: "Self-Hosted" },
  connectionStatus: { active: "Active", disabled: "Disabled" },
  protocol: { anthropic_messages: "Anthropic Messages", openai_chat_completions: "OpenAI Chat Completions" },
  escalation: { pending: "Pending", handed_off: "Handed Off" },
  decision: { admitted: "Admitted", rejected: "Rejected" },
  routeSource: { jev: "Jev Classifier", static: "Static Rules", static_fallback: "Static Rules (Jev Fallback)", fixed: "Fixed Policy", explicit: "Explicit Model" },
  usage: { pending: "In Flight", reported: "Provider Reported", none_definitive: "Not Billed", ambiguous: "Usage Unknown" },
  reconKind: {
    usage_unknown: "Usage Unknown",
    cost_mismatch: "Cost Mismatch",
    evidence_mismatch: "Evidence Mismatch",
  },
  reconReason: {
    crash_no_evidence: "Crash without evidence",
    client_disconnect: "Client disconnect",
    timeout: "Upstream timeout",
    midstream_error: "Mid-stream error",
    no_usage: "Stream ended without usage",
    missing_evidence: "Missing evidence",
    invalid_evidence: "Invalid evidence",
    swept_no_attempts: "Swept clean release",
  },
  tier: { cheap: "Cheap", std: "Standard", strong: "Strong" },
};

export function label(kind, value) {
  if (value === null || value === undefined || value === "") return "—";
  const dict = isEn() ? LABELS_EN : LABELS;
  return (dict[kind] && dict[kind][value]) || String(value);
}

// settlement 返回结算状态的文案与提示；estimated 表示金额是估算（临时结算或未知）。
export function settlement(state) {
  if (isEn()) {
    switch (state) {
      case "held":
        return { text: "In-Flight Hold", tone: "info", estimated: false, hint: "Request in progress; worst-case budget W held" };
      case "settled":
        return { text: "Settled", tone: "ok", estimated: false, hint: "Settled from provider-reported token usage" };
      case "released":
        return { text: "Released ($0)", tone: "muted", estimated: false, hint: "No spend incurred; admission hold released" };
      case "usage_unknown":
        return { text: "Usage Unknown (Held)", tone: "warn", estimated: true, hint: "Pending reconciliation; budget stays frozen rather than under-billing" };
      case "provisional":
        return { text: "Provisional (Est.)", tone: "warn", estimated: true, hint: "Estimated from delivered output plus tail allowance pending reconciliation" };
      case "reconciled":
        return { text: "Reconciled", tone: "ok", estimated: false, hint: "Final reconciled ledger settlement" };
      case "cancelled":
        return { text: "Cancelled", tone: "muted", estimated: false, hint: "Request cancelled by client" };
      default:
        return { text: label("x", state), tone: "muted", estimated: false, hint: "" };
    }
  }
  switch (state) {
    case "held":
      return { text: "在途冻结", tone: "info", estimated: false, hint: "请求进行中，预算按最坏情况冻结" };
    case "settled":
      return { text: "已结算", tone: "ok", estimated: false, hint: "按 provider 回报的 usage 计费" };
    case "released":
      return { text: "已释放（未计费）", tone: "muted", estimated: false, hint: "没有产生费用，冻结额已释放" };
    case "usage_unknown":
      return { text: "usage 未知（冻结中）", tone: "warn", estimated: true, hint: "等待对账；预算保持冻结，不按“只算输入”结算" };
    case "provisional":
      return { text: "临时结算（估算）", tone: "warn", estimated: true, hint: "按已交付估算加尾部余量计费，等待迟到 usage 或运维处理" };
    case "reconciled":
      return { text: "已对账", tone: "ok", estimated: false, hint: "对账后的最终金额" };
    case "cancelled":
      return { text: "已取消", tone: "muted", estimated: false, hint: "请求已被用户取消" };
    default:
      return { text: label("x", state), tone: "muted", estimated: false, hint: "" };
  }
}

export function exclusionReason(reason) {
  if (isEn()) {
    const mapEn = {
      "permission/scope_limited": "Outside key model scope",
      "capability/context": "Context window too small",
      "capability/output": "Max output tokens too low",
      "capability/tools": "Tool calling unsupported",
      "capability/vision": "Vision input unsupported",
      "capability/json": "JSON mode unsupported",
      "capability/stream": "Streaming unsupported",
      "budget/insufficient": "Insufficient remaining budget",
      "budget/budget_policy_reject": "Budget policy is reject (downgrade disabled)",
      "cost_ceiling/above_desired_tier": "Above desired tier (upgrade blocked)",
    };
    return mapEn[reason] || reason;
  }
  const map = {
    "permission/scope_limited": "不在 Key 的模型范围内",
    "capability/context": "上下文窗口不足",
    "capability/output": "输出上限不足",
    "capability/tools": "不支持工具调用",
    "capability/vision": "不支持图像输入",
    "capability/json": "不支持 JSON 输出",
    "capability/stream": "不支持流式",
    "budget/insufficient": "预算不足",
    "budget/budget_policy_reject": "预算策略为 reject，不降档",
    "cost_ceiling/above_desired_tier": "比期望档位更贵（禁止升级）",
  };
  return map[reason] || reason;
}
