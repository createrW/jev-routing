// 登录：输入 principal token（由 scripts/dev/up.sh 生成在 .devenv/run/secrets.env 中）。token 只放 sessionStorage。
import { h } from "../dom.js";
import { setToken, clearToken } from "../api.js";
import { isEn, setLang, t } from "../i18n.js";
import { field, inlineError, page, submitGuard } from "./common.js";

export async function render(root, ctx) {
  const body = page(root, t("登录", "Sign in"), t("使用你的 principal token 登录。token 只保存在本标签页的会话存储中，关闭标签页即失效。", "Sign in with your principal bearer token. Stored in sessionStorage for this tab only."));
  const token = h("input", { type: "password", autocomplete: "off", required: true, spellcheck: "false" });
  const err = inlineError();
  if (ctx.params.reason === "expired") err.textContent = t("登录已失效，请重新输入 token。", "Session expired; enter your token again.");
  const submit = h("button", { type: "submit", class: "primary" }, t("登录", "Sign in"));
  const langToggle = h("button", { type: "button", class: "link", on: {
    click: () => {
      setLang(isEn() ? "zh-CN" : "en");
      render(root, ctx);
    },
  } }, isEn() ? "Lang: EN" : "Switch to English");
  const form = h("form", { class: "card narrow" },
    field("Principal token", token, t("本地演示时是 .devenv/run/secrets.env 中 JEV_TOKEN_<人员 id 大写> 的值，例如员工 alice 用 JEV_TOKEN_ALICE", "In local demos use JEV_TOKEN_<ID> from secrets.env (e.g. JEV_TOKEN_ALICE)")),
    err, h("div", { class: "actions" }, submit, langToggle));
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    submitGuard(submit, async () => {
      const value = token.value.trim();
      if (!value) {
        err.textContent = t("请输入 token。", "Enter a bearer token.");
        return;
      }
      setToken(value);
      try {
        const me = await ctx.api("GET", "/me");
        token.value = "";
        ctx.loggedIn(me);
      } catch (e) {
        clearToken();
        err.textContent = e.status === 401 ? t("token 无效。", "Invalid token.") : e.message;
      }
    });
  });
  body.appendChild(form);
  token.focus();
}
