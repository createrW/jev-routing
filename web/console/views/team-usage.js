// “团队用量”：团队负责人看本团队、部门负责人看本部门、企业管理层看全部；每个成员今天与最近 N 天的用量（计划 003 的 U11，R17）。
import { h } from "../dom.js";
import { label, ratio, tzNote, usdBrief as usd } from "../format.js";
import { badge, empty, field, page, table, toneFor, withStates } from "./common.js";

const used = (d) => (Number(d.settled_micros) || 0) + (Number(d.held_micros) || 0);

// teamViewModel 汇总一个团队：区间合计、今天合计与按区间用量降序的成员（纯函数）。
export function teamViewModel(team) {
  const members = (team.members || []).map((m) => {
    const days = m.days || [];
    const today = days.length ? days[days.length - 1] : { limit_micros: 0 };
    const sum = days.reduce((s, d) => s + used(d), 0);
    const peak = days.reduce((best, d) => (used(d) > best.micros ? { micros: used(d), day: d.day } : best), { micros: 0, day: "" });
    const todayUsed = used(today);
    return {
      id: m.principal_id,
      name: m.name || m.principal_id,
      todayUsed,
      todayLimit: Number(today.limit_micros) || 0,
      pct: ratio(todayUsed, today.limit_micros),
      sum,
      avg: days.length ? Math.round(sum / days.length) : 0,
      peak,
    };
  });
  members.sort((a, b) => b.sum - a.sum || String(a.id).localeCompare(String(b.id)));
  const days = team.days || [];
  return {
    id: team.team_id,
    name: team.team_id ? team.team_name || team.team_id : "未分配团队的成员",
    departmentId: team.department_id,
    sum: days.reduce((s, d) => s + used(d), 0),
    today: days.length ? used(days[days.length - 1]) : 0,
    members,
  };
}

function teamNode(team, n) {
  const vm = teamViewModel(team);
  const rows = vm.members.map((m) => [
    m.name,
    h("span", null, usd(m.todayUsed) + " / " + usd(m.todayLimit), " ", badge(m.pct + "%", toneFor(m.pct))),
    usd(m.sum),
    usd(m.avg),
    m.peak.day ? usd(m.peak.micros) + "（" + m.peak.day + "）" : "—",
  ]);
  return h("section", { class: "card", "aria-label": vm.name },
    h("h2", null, vm.name, h("span", { class: "hint" }, "  部门 " + (vm.departmentId || "—"))),
    h("p", null, "今天合计 " + usd(vm.today) + "，近 " + n + " 天合计 " + usd(vm.sum)),
    rows.length ? table(vm.name + " 的成员", ["成员", "今天已用 / 上限", "近 " + n + " 天合计", "日均", "最高的一天"], rows) : empty("没有成员。"));
}

export async function render(root, ctx) {
  const scope = { team_lead: "本团队", dept_head: "本部门", executive: "全企业" }[ctx.me.role] || "";
  const body = page(root, "团队用量", (scope ? scope + "成员" : "成员") + "每天的 AI 用量（已用 = 已结算 + 在途冻结），按企业时区的自然日统计。");
  const days = h("select", null, [7, 14, 30].map((d) => h("option", { value: String(d), selected: d === 14 }, "最近 " + d + " 天")));
  const out = h("div");
  const load = () =>
    withStates(out, async () => {
      const n = Number(days.value) || 14;
      const data = await ctx.api("GET", "/usage/teams?days=" + n);
      if (!data.teams.length) return empty("没有可以显示的团队。");
      // 正式团队在前，部门里不属于任何团队的成员（team_id 为空）排在最后。
      const teams = [...data.teams].sort((a, b) => (a.team_id === "") - (b.team_id === ""));
      return h("div", null,
        h("p", { class: "hint" }, data.from + " 至 " + data.to + tzNote() + "，角色：" + label("role", ctx.me.role)),
        teams.map((t) => teamNode(t, n)));
    });
  days.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, field("时间范围", days), h("button", { type: "button", on: { click: () => load() } }, "刷新")), out);
  await load();
}
