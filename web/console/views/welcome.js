// “暂时没有可用的页面”：已登录、但没有任何能力的人员（例如还没有加入部门的员工）的终态页（评审 #11）。
// 只给说明，退出按钮在页眉；不重定向回登录页，避免用户停在已清空的登录表单上、没有任何提示。
import { h } from "../dom.js";
import { t } from "../i18n.js";
import { page } from "./common.js";

export function render(root) {
  const body = page(root, t("暂时没有可用的页面", "No Pages Available"));
  body.append(
    h("p", null, t("你已经登录，但账号目前没有可以使用的功能。最常见的原因是还没有加入任何部门：只有属于部门的员工才有每日额度和默认 Key。", "You are signed in, but your account currently has no workspace capabilities. Only department members receive managed daily quotas and default keys.")),
    h("p", null, t("请联系企业 AI 管理员核对你的部门与角色，调整生效后重新登录即可。需要离开时，点页眉右侧的“退出”。", "Contact an Enterprise AI Admin to update your department or role assignment, then sign out and sign back in.")));
}
