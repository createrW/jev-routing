// “团队用量”：团队负责人看本团队、部门负责人看本部门、企业管理层看全部；每个成员今天与最近 N 天的用量（计划 003 的 U11，R17）。
import { h } from "../dom.js";
import { label, ratio, tzNote, usdBrief as usd } from "../format.js";
import { isEn, t } from "../i18n.js";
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
    name: team.team_id ? team.team_name || team.team_id : t("未分配团队的成员", "Unassigned Department Members"),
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
    m.peak.day ? (isEn() ? usd(m.peak.micros) + " (" + m.peak.day + ")" : usd(m.peak.micros) + "（" + m.peak.day + "）") : "—",
  ]);
  return h("section", { class: "card", "aria-label": vm.name },
    h("h2", null, vm.name, h("span", { class: "hint" }, t("  部门 ", "  Dept ") + (vm.departmentId || "—"))),
    h("p", null, isEn()
      ? "Today total " + usd(vm.today) + ", last " + n + "d total " + usd(vm.sum)
      : "今天合计 " + usd(vm.today) + "，近 " + n + " 天合计 " + usd(vm.sum)),
    rows.length
      ? table(isEn() ? vm.name + " Members" : vm.name + " 的成员", [t("成员", "Member"), t("今天已用 / 上限", "Today Used / Limit"), isEn() ? n + "d Total" : "近 " + n + " 天合计", t("日均", "Daily Avg"), t("最高的一天", "Peak Day")], rows)
      : empty(t("没有成员。", "No members.")));
}

export async function render(root, ctx) {
  const scope = isEn()
    ? ({ team_lead: "Team members' ", dept_head: "Department members' ", executive: "Org-wide members' " }[ctx.me.role] || "Members' ")
    : (({ team_lead: "本团队", dept_head: "本部门", executive: "全企业" }[ctx.me.role] || "") + "成员");
  const body = page(root, t("团队用量", "Team Usage"), isEn()
    ? scope + "daily AI spend (used = settled + in-flight held), bucketed by org timezone."
    : scope + "每天的 AI 用量（已用 = 已结算 + 在途冻结），按企业时区的自然日统计。");
  const days = h("select", null, [7, 14, 30].map((d) => h("option", { value: String(d), selected: d === 14 }, isEn() ? "Last " + d + " days" : "最近 " + d + " 天")));
  const out = h("div");
  const load = () =>
    withStates(out, async () => {
      const n = Number(days.value) || 14;
      const data = await ctx.api("GET", "/usage/teams?days=" + n);
      if (!data.teams.length) return empty(t("没有可以显示的团队。", "No teams available."));
      // 正式团队在前，部门里不属于任何团队的成员（team_id 为空）排在最后。
      const teams = [...data.teams].sort((a, b) => (a.team_id === "") - (b.team_id === ""));
      return h("div", null,
        h("p", { class: "hint" }, isEn()
          ? data.from + " to " + data.to + tzNote() + ", role: " + label("role", ctx.me.role)
          : data.from + " 至 " + data.to + tzNote() + "，角色：" + label("role", ctx.me.role)),
        teams.map((tm) => teamNode(tm, n)));
    });
  days.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, field(t("时间范围", "Range"), days), h("button", { type: "button", on: { click: () => load() } }, t("刷新", "Refresh"))), out);
  await load();
}
