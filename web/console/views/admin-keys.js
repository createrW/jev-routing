// “Key 分配”（企业 AI 管理员）：每个人的默认 Key 与申请所得 Key、今天的额度使用、停用 / 重新开通、撤销 Key，
// 以及签发中或失败的机器人任务（计划 003 的 U11，R5、R18）。
import { h, replace } from "../dom.js";
import { datetime, label, ratio, tzNote, usdBrief as usd } from "../format.js";
import { badge, conflictText, empty, field, page, reasonDialog, section, table, toneFor, withStates } from "./common.js";

// principalViewModel 生成一行人员的展示数据与可用操作（纯函数）。
export function principalViewModel(p) {
  const q = p.quota_today;
  const usedMicros = q ? (Number(q.settled_micros) || 0) + (Number(q.held_micros) || 0) : 0;
  const live = (p.keys || []).filter((k) => k.effective_status === "active" || k.effective_status === "issuing");
  const hasDefault = live.some((k) => k.kind === "default");
  const vm = {
    id: p.id,
    name: p.name || p.id,
    role: label("role", p.role),
    where: [p.department_id, p.team_id].filter(Boolean).join(" / ") || "—",
    quota: q ? usd(usedMicros) + " / " + usd(q.limit_micros) : "—",
    pct: q ? ratio(usedMicros, q.limit_micros) : 0,
    status: "",
    tone: "muted",
    hint: "",
    actions: [],
    keys: (p.keys || []).map((k) => ({
      id: k.id,
      text: (k.key_prefix ? k.key_prefix + "…" : "签发中") + " · " + label("grantKind", k.kind),
      status: label("grant", k.effective_status),
      tone: { active: "ok", issuing: "info", revoked: "danger" }[k.effective_status] || "muted",
      revocable: k.effective_status === "active" || k.effective_status === "issuing",
    })),
  };
  if (!p.active) {
    vm.status = "已离开";
    vm.hint = "目录中已移除，名下 Key 已回收。";
  } else if (!p.ai_user) {
    vm.status = "非 AI 用户";
    vm.hint = "不属于任何部门，没有 Key 与额度。";
  } else if (p.ai_suspended) {
    vm.status = "已停用";
    vm.tone = "danger";
    vm.hint = (p.suspended_reason ? "原因：" + p.suspended_reason : "") + (p.suspended_by ? "（" + p.suspended_by + "，" + datetime(p.suspended_at) + "）" : "");
    vm.actions.push("reprovision");
  } else {
    vm.status = hasDefault ? "正常" : "缺少默认 Key";
    vm.tone = hasDefault ? "ok" : "warn";
    if (!hasDefault) vm.hint = "机器人会在下一轮自动开通；也可以手动重新开通。";
    vm.actions.push("suspend");
    if (!hasDefault) vm.actions.push("reprovision");
  }
  return vm;
}

// matches 按姓名、id、部门或团队过滤。
export function matches(p, text) {
  const t = String(text || "").trim().toLowerCase();
  if (!t) return true;
  return [p.id, p.name, p.department_id, p.team_id].some((v) => String(v || "").toLowerCase().includes(t));
}

// refreshOnConflict 在 409（状态已被别人改变）时刷新背景列表再把错误交给对话框：
// 对话框的提示写着“已为你刷新”，列表必须真的刷新（评审 #13，与“我的申请”“审批”的做法一致）。
async function refreshOnConflict(pending, reload) {
  try {
    return await pending;
  } catch (e) {
    if (e && e.status === 409) reload();
    throw e;
  }
}

function principalAction(ctx, vm, action, reload) {
  const path = "/admin/principals/" + encodeURIComponent(vm.id) + "/" + action;
  const suspend = action === "suspend";
  reasonDialog(suspend ? "停用 " + vm.name + " 的 AI" : "重新开通 " + vm.name,
    suspend ? "停用后立即撤销该员工名下所有 Key，也不再自动开通；可以随时重新开通。" : "解除停用并立即开通新的默认 Key（已撤销的旧 Key 不会恢复）。",
    suspend ? "确认停用" : "确认开通",
    async (reason, dlg) => {
      await refreshOnConflict(ctx.api("POST", path, { reason }), reload);
      dlg.close();
      ctx.announce(suspend ? "已停用" : "已重新开通");
      reload();
    },
    { tone: suspend ? "danger" : "primary", errorText: conflictText });
}

function revokeKey(ctx, key, vm, reload) {
  reasonDialog("撤销 Key", "撤销立即生效，网关拒绝这个 Key 的后续调用。撤销的若是默认 Key，系统会立即为 " + vm.name + " 换发新的默认 Key（已停用的除外）。",
    "确认撤销",
    async (reason, dlg) => {
      await refreshOnConflict(ctx.api("POST", "/grants/" + encodeURIComponent(key.id) + "/revoke", { reason }), reload);
      dlg.close();
      ctx.announce("已撤销该 Key");
      reload();
    },
    { errorText: conflictText });
}

const SUMMARY = [
  ["principals", "人员"],
  ["ai_users", "AI 用户"],
  ["suspended", "已停用"],
  ["keys_active", "有效 Key"],
  ["keys_issuing", "签发中"],
  ["pending_tasks", "待处理任务"],
  ["failing_tasks", "失败过的任务"],
];

function overview(data, ctx, filterText, reload) {
  const items = data.items.filter((p) => matches(p, filterText));
  const rows = items.map((p) => {
    const vm = principalViewModel(p);
    return [
      h("span", { class: "nowrap" }, vm.name, h("br"), h("span", { class: "hint mono" }, vm.id)),
      h("span", { class: "nowrap" }, vm.role),
      vm.where,
      h("span", null, vm.quota, vm.quota !== "—" ? badge(vm.pct + "%", toneFor(vm.pct)) : null),
      vm.keys.length
        ? h("ul", { class: "plain" }, vm.keys.map((k) => h("li", { class: "nowrap" }, h("span", { class: "mono" }, k.text), " ", badge(k.status, k.tone),
          k.revocable ? h("button", { type: "button", class: "link", on: { click: () => revokeKey(ctx, k, vm, reload) } }, "撤销") : null)))
        : "—",
      h("span", null, badge(vm.status, vm.tone), vm.hint ? h("span", { class: "hint" }, " " + vm.hint) : null),
      h("div", { class: "actions" }, vm.actions.map((a) =>
        // 列表里的“停用”用普通按钮，避免满屏红色；确认对话框里的按钮才是危险色。
        h("button", { type: "button", class: a === "suspend" ? null : "primary", on: { click: () => principalAction(ctx, vm, a, reload) } },
          a === "suspend" ? "停用" : "重新开通"))),
    ];
  });
  return h("div", null,
    h("ul", { class: "stats" }, SUMMARY.map(([k, t]) => h("li", { class: "stat" }, h("span", { class: "stat-value" }, String((data.summary || {})[k] || 0)), h("span", { class: "stat-label" }, t)))),
    rows.length
      ? table("人员与 Key（今天 " + data.quota_day + tzNote() + "）", ["人员", "角色", "部门 / 团队", "今天已用 / 上限", "Key", "状态", "操作"], rows)
      : empty("没有符合条件的人员。"));
}

function tasksNode(data) {
  if (!data.tasks.length) return empty("没有签发中或失败的任务。");
  return table("机器人任务", ["任务", "类型", "Key", "人员", "尝试次数", "最近错误", "下次尝试" + tzNote()],
    data.tasks.map((t) => [h("span", { class: "mono" }, t.id), t.kind, h("span", { class: "mono" }, t.grant_id), t.principal_id,
      String(t.attempts), t.last_error ? h("span", { class: "pre" }, t.last_error) : "—", datetime(t.next_attempt_at)]));
}

export async function render(root, ctx) {
  const body = page(root, "Key 分配",
    "每个属于部门的员工自动拥有一个默认 Key；申请所得的 Key 由审批流签发。停用会撤销其名下全部 Key，撤销与停用都要填写原因并记入审计。");
  const filter = h("input", { type: "search", placeholder: "姓名、id、部门或团队" });
  const people = section("people-h", "人员与 Key");
  const tasks = section("tasks-h", "签发中与失败的任务");
  // last 是最近一次加载的数据；loadSeq 让乱序返回的旧加载既不覆盖 last，也不重绘任务表（评审 #12）。
  let last = null;
  let loadSeq = 0;
  let loading = false;
  const load = () => {
    const seq = ++loadSeq;
    loading = true;
    return withStates(people.box, async () => {
      try {
        const data = await ctx.api("GET", "/admin/keys");
        if (seq !== loadSeq) return null; // 已有更新的加载，丢弃（withStates 也不会渲染它）
        last = data;
        withStates(tasks.box, async () => tasksNode(data));
        return overview(data, ctx, filter.value, load);
      } finally {
        if (seq === loadSeq) loading = false;
      }
    });
  };
  // 筛选只在本地重绘人员表，不经 withStates，因此不会打断在途的加载；加载中不重绘，数据到达时按当时的筛选条件渲染。
  filter.addEventListener("input", () => {
    if (last && !loading) replace(people.box, overview(last, ctx, filter.value, load));
  });
  body.append(h("div", { class: "toolbar" }, field("筛选", filter), h("button", { type: "button", on: { click: () => load() } }, "刷新")), people.el, tasks.el);
  await load();
}
