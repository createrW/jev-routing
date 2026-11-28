// 登录：输入 principal token（由 scripts/dev/up.sh 生成在 .devenv/run/secrets.env 中）。token 只放 sessionStorage。
import { h } from "../dom.js";
import { setToken, clearToken } from "../api.js";
import { field, inlineError, page, submitGuard } from "./common.js";

export async function render(root, ctx) {
  const body = page(root, "登录", "使用你的 principal token 登录。token 只保存在本标签页的会话存储中，关闭标签页即失效。");
  const token = h("input", { type: "password", autocomplete: "off", required: true, spellcheck: "false" });
  const err = inlineError();
  if (ctx.params.reason === "expired") err.textContent = "登录已失效，请重新输入 token。";
  const submit = h("button", { type: "submit", class: "primary" }, "登录");
  const form = h("form", { class: "card narrow" }, field("Principal token", token, "本地演示时是 .devenv/run/secrets.env 中 JEV_TOKEN_<人员 id 大写> 的值，例如员工 alice 用 JEV_TOKEN_ALICE"), err, submit);
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    submitGuard(submit, async () => {
      const value = token.value.trim();
      if (!value) {
        err.textContent = "请输入 token。";
        return;
      }
      setToken(value);
      try {
        const me = await ctx.api("GET", "/me");
        token.value = "";
        ctx.loggedIn(me);
      } catch (e) {
        clearToken();
        err.textContent = e.status === 401 ? "token 无效。" : e.message;
      }
    });
  });
  body.appendChild(form);
  token.focus();
}
