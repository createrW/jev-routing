# Benchmarks, 4-Layer Real-Jev Evaluation & External API Verification

This report consolidates all verified quantitative results for **Jev Routing v0.4** across:
1. **Closed-loop & Open-loop BYOK engineering benchmarks** (`./bin/jevctl bench -target byok`);
2. **4-layer offline + live-recorded TypeSafe Jev (`jev-1.14.0`) routing evaluations and ablations** (`./bin/jevctl algo-eval`);
3. **Controlled live external verification** against real Anthropic (`claude-sonnet-4-6`, `claude-opus-4-6`), a real OpenAI-compatible self-hosted deployment, and real TypeSafe Jev (`scripts/dev/real-verify.sh`).

---

## 1. Engineering Benchmark (`builtin_byok` Gateway)

- **Environment:** `darwin/arm64`, Go `1.27.4` (`-tags sqlite_static`, non-`-race` release build), `10` CPUs, uniform `mockllm` (`MockTTFT=10.0 ms`, `MockStreamInterval=3.0 ms`, `8` output tokens).
- **Workload:** `18` cells (`3` strategies × `2` modes × `3` concurrencies `[1, 5, 10]`), each running `5` warmup + `3` rounds × `40` samples = **`120` samples/cell (`2,160` closed-loop requests total)**, plus `30.0 req/s` open-loop (`4s`, `120` requests/strategy = `360` requests) and `10` simultaneous mid-stream SSE cancellations.

### Closed-Loop Concurrency & Stage-Timing Breakdown (Representative Cells)

| Strategy | Mode | Conc | Samples | Terminal Success | Pooled E2E p50 / p95 / p99 (ms) | Pooled TTFT p50 / p95 (ms) | `auth` p50/p95 (ms) | `route` p50/p95 (ms) | `admit` p50/p95 (ms) |
|---|---|---:|---:|---:|---|---|---|---|---|
| `fixed_cheap` | non-stream | 1 | 120 | 100.0% | 31.25 / 61.93 / 82.82 | — | 0.645 / 3.206 | 0.309 / 1.635 | 1.060 / 6.010 |
| `fixed_cheap` | SSE | 10 | 120 | 100.0% | 89.58 / 484.30 / 526.43 | 45.92 / 321.23 | 13.028 / 136.228 | 0.197 / 2.086 | 13.597 / 149.860 |
| `static` | non-stream | 1 | 120 | 100.0% | 37.05 / 116.11 / 226.58 | — | 0.622 / 2.673 | 0.246 / 6.399 | 1.830 / 12.554 |
| `static` | SSE | 10 | 120 | 100.0% | 191.64 / 448.80 / 489.08 | 99.59 / 298.80 | 7.724 / 52.125 | 0.241 / 6.073 | 9.716 / 46.255 |
| `jev` | non-stream | 1 | 120 | 100.0% | 40.72 / 91.46 / 152.35 | — | 0.839 / 7.169 | 0.326 / 4.112 | 1.486 / 9.983 |
| `jev` | non-stream | 10 | 120 | 100.0% | 210.73 / 465.59 / 693.90 | — | 13.152 / 138.094 | 0.579 / 8.100 | 23.854 / 94.180 |
| `jev` | SSE | 1 | 120 | 100.0% | 96.78 / 177.75 / 221.97 | 37.09 / 89.34 | 0.716 / 7.805 | 0.393 / 9.451 | 2.664 / 17.388 |
| `jev` | SSE | 10 | 120 | 100.0% | 227.23 / 366.91 / 417.85 | 114.55 / 247.19 | 10.705 / 104.308 | 0.284 / 8.154 | 6.935 / 53.803 |

### Open-Loop (`30.0 req/s`) & Concurrent SSE Cancellation Invariants

- **Open-Loop Throughput:** `fixed_cheap` `29.61 req/s` (`120/120` ok, p99 `727.28 ms`), `static` `29.74 req/s` (`120/120` ok, p99 `273.30 ms`), `jev` `29.55 req/s` (`120/120` ok, p99 `258.26 ms`) — **0 dropped, 0 incomplete**.
- **10 Simultaneous Mid-Stream Cancellations:** Cancelled after first non-empty content delta -> within `5s`, `in_flight=0`, goroutines `97 -> 47`, stuck `held` reservations `0`, `jevctl ledger verify` **`drifts=0` (PASSED)**.
- **Identified Bottleneck:** `route` stays `0.20–0.58 ms` p50 across all concurrency levels, whereas single-writer SQLite WAL locking causes `auth`/`admit` p95 tail latency to climb to `53–150 ms` at concurrency 10 (motivating PostgreSQL migration for clustered deployments).

---

## 2. Four-Layer Algorithm Evaluation & Real TypeSafe Jev Ablations

- **Dataset (`210` items total, `seed=42` split `70 dev / 140 test`):** `eval/datasets/business_v1.jsonl` (`150` items) + `eval/datasets/ifeval_subset_v1.jsonl` (`60` items evaluated by `25` native Go deterministic constraint verifiers in `internal/eval/ifeval.go`, preventing circular LLM-as-a-judge evaluation).
- **Pool Fairness:** Reports both the **common-supported subset** (`134/140` test, `204/210` all, excluding `needs_tools=true` unsupported by `local-8b`) and the **full dataset** (`140` / `210`).
- **Live Jev Fixture (`eval/datasets/jev_real_classifications_v1.json`):** All `210` prompts were classified live against `POST https://api.typesafe.ai/v1/systemone` (`jev-1.14.0`, `123,566` input tokens, **`$0.005299`** routing cost, HTTP latency **`p50=79.3 ms / p95=137.6 ms / max=168.0 ms`**, `0` failures). Candidate LLM outputs remain anchored to `model_eval_profiles.json` for deterministic low-cost reproducibility.

### Locked Test Split (`134` Common Supported / `140` Full): Offline Mock vs Live `jev-1.14.0`

| Baseline (Test Split) | Layer A: Acc / Macro-F1 | Layer B: Policy Guard | Layer C: EM / JSON / IFEval | Layer D: Task Acc | Total Cost (incl. Jev) | Cost / Correct | Latency p50 / p95 (ms) | Full-Set Acc / Cost |
|---|---:|---:|---|---:|---:|---:|---|---|
| `fixed_self_hosted` (`local-8b`) | 18.7% / 0.052 | 100.0% | 77.5% / 57.1% / 55.0% | 68.7% | **unknown** | **unknown** | 238.0 / 427.0 | 65.7% / unknown |
| `fixed_sonnet` | 13.4% / 0.040 | 100.0% | 96.2% / 100.0% / 87.5% | 94.0% | \$0.117054 | \$0.000929 | 574.0 / 756.0 | 94.3% / \$0.125178 |
| `fixed_opus` | 17.2% / 0.049 | 100.0% | 98.8% / 100.0% / 97.5% | 98.5% | \$0.196215 | \$0.001486 | 1037.0 / 1226.0 | 98.6% / \$0.209755 |
| `static` | 22.4% / 0.119 | 100.0% | 83.8% / 85.7% / 67.5% | 79.1% | \$0.020048 | \$0.000189 | 331.0 / 588.0 | 80.0% / \$0.028172 |
| `jev` (Offline Heuristic Mock) | 48.5% / 0.479 | 100.0% | 85.0% / 100.0% / 75.0% | 83.6% | \$0.048213 | \$0.000430 | 334.0 / 1081.0 | 82.9% / \$0.049715 |
| **`jev` (Real `jev-1.14.0`)** | **81.3% / 0.819** | **100.0%** | **92.5% / 100.0% / 75.0%** | **88.1%** | **\$0.082733** | **\$0.000701** | **418.0 / 1328.0** | **88.6% / \$0.093143** |

- **Full-Dataset (`all`, `204` common / `210` full) Real `jev-1.14.0`:** Single-label Acc `80.9%` (`Macro-F1 0.819`), Task Acc **`88.2%`** (vs `static` `79.4%`), Total Cost `\$0.133083` (full 210: `88.6% / \$0.143493`).

### Single-Factor Ablations Under Real `jev-1.14.0`

| Ablation | Factor Toggled | `test` (134) Acc / Cost Delta | `all` (204) Acc / Cost Delta | Strong Share Delta (`test` / `all`) | Verified Insight |
|---|---|---|---|---|---|
| **Ablation 1: Full Jev vs Static** | Classifier (`jev-1.14.0` -> static rules) | **-8.96%** / **-\$0.062685** | **-8.83%** / **-\$0.097202** | -10.45% / -10.30% | Live Jev classification improves test accuracy by `+8.96 pp` (`EM 83.8% -> 92.5%`) while cutting total spend **`29.3%`** vs always-Sonnet and **`57.8%`** vs always-Opus. |
| **Ablation 2: Disable Complexity Upgrade** | `disable_complexity_upgrade` (`false -> true`) | +0.00% / +\$0.000000 | +0.00% / +\$0.000000 | +0.00% / +0.00% | Measured `jev-1.14.0` complexity scores span `[0.000, 2.960]` (`18/210 >= 2.0`, `0/210 >= 3.0`), proving default `threshold=3` needs calibration down toward `~2.0`. |
| **Ablation 3: Disable Low-Prob Fallback** | `probability_threshold` (`0.6 -> 0`) | **+0.00% / +\$0.007655** | **+1.47% / +\$0.009942** | **+2.24% / +1.96%** | `30/210` (`14.3%`) live items scored `< 0.6` top probability; on `test`, gating on `0.6` blocked uncertain upgrades at zero accuracy loss while saving `$0.007655`. |

Reproduce anytime offline at zero cost:

```bash
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test
```

---

## 3. Controlled Live External Verification Summary (`scripts/dev/real-verify.sh`)

All 7 end-to-end live requests executed within an isolated gateway instance (`127.0.0.1:18980`) under explicit spend limits (`budget_usd: 0.50`, total consumed **`$0.008972`**) and verified zero ledger drift (`accounts=8 reservations=7 entries=22 drifts=0`):

1. **Anthropic `claude-sonnet-4-6` Non-Stream & SSE Stream:** Both HTTP `200`, `594 ms` (non-stream, `96µ$`) and `422 ms / 332 ms TTFT` (SSE, `108µ$`).
2. **Anthropic `claude-opus-4-6` Non-Stream:** HTTP `200`, `1402 ms`, `480µ$`.
3. **Self-Hosted OpenAI-Compatible (`deepseek-v4-1-flash-261017`):** Both non-stream (`1245 ms`, `60µ$`) and SSE (`918 ms / 643 ms TTFT`, `59µ$`) HTTP `200`.
4. **Live `model=auto` Routing Split via `jev-1.14.0`:**
   - Chinese simple QA prompt -> Jev `simple_qa (p=1.0, cx=0.56, 150 ms, routing_cost=25µ$)` -> routed to lower-cost `deepseek-v4-1-flash-261017` (`99µ$`).
   - Mathematical proof prompt -> Jev `complex_reasoning (p=1.0, cx=1.62, 82 ms, routing_cost=25µ$)` -> routed to **`claude-opus-4-6`** (`8070µ$`).
