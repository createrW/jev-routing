import test from "node:test";
import assert from "node:assert/strict";
import { installFakeDocument, walk } from "./fakedom.mjs";

installFakeDocument();
const { h } = await import("../dom.js");
const { applicationRow } = await import("../views/applications.js");
const { NAV, homeFor } = await import("../app.js");

const hostile = '<img src=x onerror="alert(1)"><script>alert(document.cookie)</script>';

test("hostile application reason stays plain text", () => {
  const row = applicationRow({ id: "a", models: ["m"], budget_micros: 1, validity_seconds: 3600, budget_policy: "downgrade", reason: hostile,
    status: "rejected", decision: { decision: "rejected", comment: hostile, approver_id: "bob" }, created_at: null });
  assert.equal(row.reason, hostile);
  const cell = h("td", null, h("span", { class: "pre" }, row.reason), row.decision);
  let elements = 0;
  walk(cell, (n) => {
    if (n.nodeType === 1) {
      elements++;
      for (const k of Object.keys(n.attributes)) assert.ok(!/^on/i.test(k), "no event handler attributes");
      assert.notEqual(n.tagName, "SCRIPT");
      assert.notEqual(n.tagName, "IMG");
    }
  });
  assert.equal(elements, 2, "only the td and span elements are created");
  assert.equal(cell.childNodes[0].childNodes[0].nodeType, 3);
  assert.equal(cell.childNodes[0].childNodes[0].data, hostile);
  assert.equal(cell.childNodes[1].nodeType, 3);
});

test("h refuses event handler attributes and unsafe URLs", () => {
  assert.throws(() => h("img", { onerror: "alert(1)" }), /not allowed/);
  assert.throws(() => h("a", { href: "javascript:alert(1)" }), /unsafe URL/);
  assert.throws(() => h("a", { href: " JaVaScRiPt:alert(1)" }), /unsafe URL/);
  assert.equal(h("a", { href: "#/requests/x" }).getAttribute("href"), "#/requests/x");
  assert.equal(h("a", { href: "/api/logs/x" }).getAttribute("href"), "/api/logs/x");
});

test("role navigation and home pages", () => {
  assert.equal(homeFor("engineer"), "keys");
  assert.equal(homeFor("manager"), "approvals");
  assert.equal(homeFor("ops"), "requests");
  assert.equal(homeFor("finance"), "costs");
  assert.deepEqual(NAV.finance.map(([r]) => r), ["costs"]);
  assert.ok(!NAV.admin.some(([r]) => r === "approvals"), "admin does not see approvals");
  assert.ok(NAV.engineer.some(([r]) => r === "requests"), "engineers can trace their own requests");
  assert.ok(!NAV.engineer.some(([r]) => r === "costs" || r === "audit" || r === "reconciliation"));
});
