import test from "node:test";
import assert from "node:assert/strict";
import { datetime, duration, label, settlement, tokens, usd, usdBrief, usdToMicros, exclusionReason } from "../format.js";

test("usd formats micro-USD with 2..6 decimals", () => {
  assert.equal(usd(117), "$0.000117");
  assert.equal(usd(2_000_000), "$2.00");
  assert.equal(usd(1_234_567), "$1.234567");
  assert.equal(usd(1_500_000), "$1.50");
  assert.equal(usd(0), "$0.00");
  assert.equal(usd(-9740), "-$0.00974");
  assert.equal(usd(null), "—");
  assert.equal(usd(undefined), "—");
});

test("usdToMicros parses signed dollar amounts", () => {
  assert.equal(usdToMicros("0.25"), 250000);
  assert.equal(usdToMicros("-1.5"), -1500000);
  assert.equal(usdToMicros("$2"), 2000000);
  assert.equal(usdToMicros(" 0.000001 "), 1);
  for (const bad of ["", "abc", "1.0000001", "1,5", "--1", "1e3"]) assert.throws(() => usdToMicros(bad), /金额/);
});

test("tokens, duration and datetime", () => {
  assert.equal(tokens(1234), "1,234 tokens");
  assert.equal(tokens(null), "—");
  assert.equal(duration(4), "4 ms");
  assert.equal(duration(1530), "1.53 s");
  assert.equal(duration(null), "—");
  assert.equal(datetime(null), "—");
  assert.match(datetime("2026-11-27T12:00:00Z"), /^2026-11-2\d \d\d:\d\d:\d\d$/);
});

test("settlement labels distinguish estimated, frozen and final amounts", () => {
  assert.equal(settlement("usage_unknown").text, "usage 未知（冻结中）");
  assert.equal(settlement("usage_unknown").estimated, true);
  assert.equal(settlement("provisional").text, "临时结算（估算）");
  assert.equal(settlement("provisional").estimated, true);
  assert.equal(settlement("held").text, "在途冻结");
  assert.equal(settlement("settled").estimated, false);
  assert.match(settlement("usage_unknown").hint, /不按“只算输入”结算/);
});

test("labels keep Key, tokens and budget wording distinct", () => {
  assert.equal(label("grant", "issuing"), "签发中");
  assert.equal(label("grantKind", "default"), "默认 Key");
  assert.equal(label("approval", "cancelled"), "已撤回");
  assert.equal(label("level", 3), "企业管理层");
  assert.equal(label("role", "ai_admin"), "AI 管理员");
  assert.equal(label("routeSource", "static_fallback"), "静态规则（Jev 回退）");
  assert.equal(label("reconReason", "crash_no_evidence"), "崩溃且无证据");
  assert.equal(label("grant", "unknown_state"), "unknown_state");
  assert.equal(exclusionReason("cost_ceiling/above_desired_tier"), "比期望档位更贵（禁止升级）");
});

test("times are shown in the enterprise timezone and labeled", async () => {
  const { setTimeZone, getTimeZone, tzNote, shortTime, ratio } = await import("../format.js");
  setTimeZone("Asia/Shanghai");
  assert.equal(datetime("2026-11-27T16:00:00Z"), "2026-11-28 00:00:00");
  assert.equal(shortTime("2026-11-27T16:05:00Z"), "11-28 00:05");
  assert.equal(tzNote(), "（Asia/Shanghai）");
  setTimeZone("Not/AZone");
  assert.equal(getTimeZone(), "", "an invalid timezone falls back to the browser timezone");
  assert.equal(tzNote(), "");
  setTimeZone("UTC");
  assert.equal(datetime("2026-11-27T16:00:00Z"), "2026-11-27 16:00:00");
  setTimeZone("");
  assert.equal(ratio(5, 0), 0);
  assert.equal(ratio(30, 20), 100);
  assert.equal(ratio(1, 3), 33.3);
});

test("usdBrief rounds quota amounts to cents but keeps sub-cent amounts visible", () => {
  assert.equal(usdBrief(12_191_929), "$12.19");
  assert.equal(usdBrief(17_808_071), "$17.81");
  assert.equal(usdBrief(24_995_000), "$25.00");
  assert.equal(usdBrief(414), "$0.000414", "a frozen sub-cent amount must not read as zero");
  assert.equal(usdBrief(0), "$0.00");
  assert.equal(usdBrief(-1_234_567), "-$1.23");
  assert.equal(usdBrief(null), "—");
});

test("shortId keeps the head and tail of long request ids", async () => {
  const { shortId } = await import("../format.js");
  assert.equal(shortId("01a2215e-aed8-704e-9dc6-a96a32899aad"), "01a2215e…9aad");
  assert.equal(shortId("r1"), "r1");
  assert.equal(shortId(null), "");
});
