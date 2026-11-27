import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const css = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "..", "styles.css"), "utf8");

function luminance(hex) {
  const v = hex.replace("#", "");
  const [r, g, b] = [0, 2, 4].map((i) => parseInt(v.slice(i, i + 2), 16) / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4));
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast(a, b) {
  const [l1, l2] = [luminance(a), luminance(b)].sort((x, y) => y - x);
  return (l1 + 0.05) / (l2 + 0.05);
}

test("every declared text/background pair has contrast >= 4.5:1", () => {
  const vars = Object.fromEntries([...css.matchAll(/(--[a-z-]+):\s*(#[0-9a-fA-F]{6})\s*;/g)].map((m) => [m[1], m[2]]));
  const decl = /contrast-pairs:([\s\S]*?)\*\//.exec(css);
  assert.ok(decl, "styles.css must declare contrast-pairs");
  const pairs = decl[1].replace(/\*/g, "").split(",").map((s) => s.trim()).filter(Boolean);
  assert.ok(pairs.length >= 10);
  for (const pair of pairs) {
    const [fg, bg] = pair.split("/");
    assert.ok(vars[fg] && vars[bg], `unknown variable in ${pair}`);
    const ratio = contrast(vars[fg], vars[bg]);
    assert.ok(ratio >= 4.5, `${pair} contrast ${ratio.toFixed(2)} < 4.5`);
  }
});

test("focus ring pairs have non-text contrast >= 3:1", () => {
  const vars = Object.fromEntries([...css.matchAll(/(--[a-z-]+):\s*(#[0-9a-fA-F]{6})\s*;/g)].map((m) => [m[1], m[2]]));
  const decl = /focus-pairs:([^\n]*)/.exec(css);
  assert.ok(decl, "styles.css must declare focus-pairs");
  const pairs = decl[1].split(",").map((s) => s.trim()).filter(Boolean);
  assert.deepEqual(pairs, ["--focus-ring/--bg", "--focus-ring/--surface", "--focus/--topbar"]);
  for (const pair of pairs) {
    const [fg, bg] = pair.split("/");
    assert.ok(vars[fg] && vars[bg], `unknown variable in ${pair}`);
    const ratio = contrast(vars[fg], vars[bg]);
    assert.ok(ratio >= 3, `${pair} contrast ${ratio.toFixed(2)} < 3`);
  }
  assert.match(css, /:focus-visible \{ outline: 3px solid var\(--focus-ring\); outline-offset: 2px; \}/);
  assert.match(css, /\.topbar :focus-visible \{ outline-color: var\(--focus\); \}/);
});
