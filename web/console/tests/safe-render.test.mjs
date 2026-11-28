import test from "node:test";
import assert from "node:assert/strict";
import { installFakeDocument, walk } from "./fakedom.mjs";

installFakeDocument();
const { h, SAFE_URL } = await import("../dom.js");
const { requestSummary } = await import("../views/my-requests.js");

const hostile = '<img src=x onerror="alert(1)"><script>alert(document.cookie)</script>';

test("hostile approval reasons and purposes stay plain text", () => {
  const req = { kind: "new_key", payload: { models: ["m"], validity_days: 7, budget_policy: "downgrade", purpose: hostile }, reason: hostile };
  const summary = requestSummary(req);
  assert.ok(summary.includes(hostile));
  const cell = h("td", null, h("span", { class: "pre" }, req.reason), summary);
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

test("protocol-relative and backslash URLs are refused (they leave the site)", () => {
  for (const bad of ["//evil.example/x", "/\\evil.example", "data:text/html,x", "vbscript:x", ""]) {
    assert.equal(SAFE_URL.test(bad), false, bad);
    assert.throws(() => h("a", { href: bad }), /unsafe URL/, bad);
  }
  for (const ok of ["/jev/", "#/me", "https://example.com/a", "http://127.0.0.1:8080/"]) assert.equal(SAFE_URL.test(ok), true, ok);
});
