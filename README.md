<div align="center">

# Jev Routing

**English** · [简体中文](README.zh-CN.md) · [Architecture & Resume Pack (`resources.md`)](resources.md)

**Multi-Tenant BYOK & Enterprise LLM Gateway in Go — Two-Phase Worst-Case Reservation Ledger, Intent-Aware Routing, Dual-Path SSE Cancellation, and Sub-Millisecond Telemetry**

[![Version][badge-version]](CHANGELOG.md)&nbsp;[![CI][badge-ci]](https://github.com/createrW/jev-routing/actions/workflows/ci.yml)&nbsp;[![Go][badge-go]](https://go.dev/)&nbsp;[![Node.js][badge-node]](https://nodejs.org/)&nbsp;[![Bifrost][badge-bifrost]](https://github.com/maximhq/bifrost)&nbsp;[![Race][badge-race]](#installation--operations)&nbsp;[![Ledger][badge-drifts]](#benchmarks--evaluations)&nbsp;[![License][badge-license]](LICENSE)

[Why Jev Routing](#why-jev-routing) · [60-Second Quick Start](#quick-start) · [Architecture & State Machine](#architecture) · [Invariants & ADRs](#system-invariants--architectural-tradeoffs) · [Benchmarks & Evals](#benchmarks--evaluations) · [Console Walkthrough](#console-walkthrough) · [Docs](#documentation) · [Known Limitations](#known-limitations)

<table>
<tr>
<td width="33%" valign="top">

**BYOK Connections (`#/me/connections`)**<br/>
Write-only secrets (`sk-•••0001`), per-tenant model isolation, explicit `unknown pricing` guards.

![v0.4 BYOK connections view][shot-byok-connections]

</td>
<td width="33%" valign="top">

**SSE Playground (`#/me/playground`)**<br/>
Real-time token streaming, `<conn>/<model>` vs `model: auto`, dual-path `AbortController` + `/cancel`.

![v0.4 BYOK SSE playground][shot-byok-playground]

</td>
<td width="33%" valign="top">

**Stage-Timing Trace (`#/requests/{id}`)**<br/>
Millisecond telemetry across `auth`, `route`, `admit`, `ttft`, and `total` plus attempt-level ledger state.

![v0.4 BYOK request trace detail][shot-byok-trace-detail]

</td>
</tr>
</table>

<table>
<tr>
<td width="50%" valign="top">

**Employee (Alice)** · Daily quota, personal keys & BYOK controls

![Employee home view: My AI][role-employee]

</td>
<td width="50%" valign="top">

**Department Manager (Dan)** · Multi-tier quota & key approvals

![Department manager home view: Approvals][role-manager]

</td>
</tr>
<tr>
<td width="50%" valign="top">

**Enterprise AI Admin (Olivia)** · Key provisioning, revocation & audit

![AI admin home view: Key Management][role-ai-admin]

</td>
<td width="50%" valign="top">

**Platform Developer (Devin)** · Concurrency, WAL health & traces

![Developer home view: Developer Overview][role-developer]

</td>
</tr>
</table>

<sub>Live screenshots captured from a single running `jevgw` instance (`127.0.0.1:8080/jev/`) demonstrating server-enforced 8-role RBAC data scoping; enterprise views use deterministic `mockllm` fault injection, while BYOK views reflect controlled live verification runs.</sub>

</div>

## Why Jev Routing

Naive LLM proxies break under real multi-tenant production pressure: shared provider keys leak across teams, post-hoc usage logging lets concurrent bursts overrun daily budgets, blind upstream retries after SSE start double-bill streams, and static heuristics send hard reasoning prompts to weak models.

**Jev Routing** is a `57,672`-LoC modular-monolith LLM gateway (`48,831` LoC Go + `8,126` LoC zero-dependency ES Modules) embedded cleanly atop unmodified [maximhq/bifrost](https://github.com/maximhq/bifrost) `transports/v2.6.0` (`172617bb`). It replaces best-effort proxying with verifiable invariants:

- **Pre-Dispatch Two-Phase Spend Admission (`internal/ledger`, `internal/reconcile`):** Before any upstream dial, a single `BEGIN IMMEDIATE` transaction computes worst-case spend $W$ (bounded by `default_max_output_tokens`) and freezes headroom simultaneously across grant, daily principal quota, and department accounts (`settled + held + W <= limit`). Crashes (`kill -9`), aborted SSE streams, and late multi-attempt usage converge deterministically (`usage_unknown -> provisional -> reconciled`), verified by `jevctl ledger verify` (`drifts=0`).
- **Tenant-Isolated BYOK & DNS-Rebinding-Safe SSRF Dialer (`internal/byok`, `internal/ssrf`):** Secrets submitted at `#/me/connections` are encrypted with **HKDF-SHA256 + AES-256-GCM + AAD** (`principal_id|connection_id|kind`), masked on all reads, and scrubbed of consumer OAuth tokens (`sk-ant-oat*`, `sessionKey`). Outbound HTTP disables redirects and environment proxies, validates every resolved A/AAAA IP at registration and dial time, rejects cloud metadata (`169.254.0.0/16`) and un-allowlisted private CIDRs, and connects directly to verified literal IPs inside `DialContext` to eliminate TOCTOU DNS rebinding.
- **Intent-Aware Routing with Bounded Degradation (`internal/router`, `internal/jev`, `internal/policy`):** `model: "auto"` scrubs credentials before classifying intent/complexity via [TypeSafe Jev](https://docs.typesafe.ai) (`jev-1.14.0`) inside a semaphore-limited, half-open circuit breaker (`jev.Guarded`, `800ms` deadline). Fallbacks obey `capability_floor` bounds and are strictly suppressed after the first emitted SSE chunk or explicit client cancellation.
- **Honest Unpriced Telemetry & 8-Role RBAC (`internal/controlplane`, `web/console`):** Self-hosted models without configured prices persist `pricing_known=0`, `attempts.cost_micros=NULL`, and `request_traces.cost_unknown=1`—never fabricating `$0.00`. Eight RBAC roles scope every route, approval workflow (1–3 skip-level tiers), audit trail, and console view with zero-build vanilla ES modules (`103` unit tests, zero `unsafe-inline` scripts).

> [!NOTE]
> Out of the box (`config/jev.example.yaml`), zero external credentials are needed: deterministic `mockllm` and mock Jev validate every concurrency, SSE, SSRF, and ledger invariant locally at `$0`. Real external Anthropic (`claude-sonnet-4-6`, `claude-opus-4-6`), self-hosted OpenAI-compatible, and live `jev-1.14.0` verification (`210`-item classification + end-to-end streaming split) are also verified behind an opt-in `$0.50` budget lock (`scripts/dev/real-verify.sh`). Looking for the Chinese engineering edition? Read [简体中文版 `README.zh-CN.md`](README.zh-CN.md).

### v0.4 Verified Metrics At-a-Glance

| Dimension | Verified Result (Reproducible via CLI / CI) | Evidence |
|---|---|---|
| **Codebase & CI Gate** | `48,831` Go LoC + `8,126` JS/MJS LoC (`57,672` total), `6` SQLite WAL migrations, `go vet` + `-race` + integration + `103/103` Node console tests + Linux Docker E2E green | [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md) |
| **BYOK Engineering Benchmark** | `18` closed-loop cells (`2,160` reqs) + `360` open-loop (`30 req/s`) reqs: **100.0%** protocol completion; `0.28–0.58 ms` p50 `route` overhead; `10` concurrent SSE cancels freed `< 5s` (`in_flight=0`, goroutines `97 -> 47`, `drifts=0`) | [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md#1-engineering-benchmark-byok-gateway) |
| **Real `jev-1.14.0` 210-Item Eval** | Locked `test` split (`134` common / `140` full): Layer A intent Acc **`22.4% -> 81.3%`** (`Macro-F1 0.819`, `95.7%` complex recall); Layer D task Acc **`79.1% -> 88.1%`**; **`-57.8%`** spend vs always-Opus (`-29.3%` vs Sonnet) | [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md#2-four-layer-algorithm-evaluation--real-type-safe-jev-ablations) |
| **Controlled Live API Runs** | `7/7` HTTP `200` across `claude-sonnet-4-6` (non-stream + SSE), `claude-opus-4-6`, self-hosted `deepseek-v4-1-flash-261017`, and live `jev-1.14.0` dual-tier `auto` routing; `$0.008972` spent, `drifts=0` | [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) |

---

## Quick Start

Zero local Go or Node setup required—run the full stack with Docker Compose v2:

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build                # Build @sha256-pinned image & wait for /jev/readyz
docker compose exec jevgw jev-e2e           # Execute 13-step E2E loop + ledger verify (drifts=0)
docker compose exec jevgw jev-token alice   # Fetch alice's bearer token for console login
docker compose down                         # Stop stack (add -v to wipe /data volume)
```

Once `/jev/readyz` is healthy:

- **Console UI:** <http://127.0.0.1:8080/jev/> (sign in using `jev-token <id>`, e.g. `alice`, `dan`, `olivia`, `devin`, `frank`)
- **OpenAI-Compatible Endpoint:** `http://127.0.0.1:8080/v1/chat/completions`

### Drop-In OpenAI SDK & Routing Telemetry

Any OpenAI-compatible SDK or `curl` client works unchanged with your provisioned virtual key (use `model="auto"` for intent-aware routing or `<connection_id>/<model>` for pinned BYOK execution):

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="<virtual-or-byok-key>")
raw = client.chat.completions.with_raw_response.create(
    model="auto",  # or "<connection_id>/claude-sonnet-4-6"
    messages=[{"role": "user", "content": "Summarize Raft leader election in one sentence."}],
)
print(raw.headers.get("x-jev-request-id"), raw.headers.get("x-jev-route-source"), raw.headers.get("x-jev-served-model"))
print(raw.parse().choices[0].message.content)
```

| Response Header | Contract Meaning |
|---|---|
| `x-jev-request-id` | Server-assigned `UUIDv7` trace ID (correlates with `GET /jev/api/v1/requests/{id}`) |
| `x-jev-route-source` | Decision provenance: `jev`, `static`, `static_fallback`, `fixed`, or `explicit` |
| `x-jev-target-model` / `x-jev-served-model` | Admitted primary candidate vs final serving candidate |
| `x-jev-fallbacks` | Approved fallback chain bounded within the admitted worst-case reserve |
| `x-jev-reject-code` | Deterministic admission error code (e.g., `daily_quota_exhausted`, `model_not_permitted`) |

---

## Architecture

A single static-linked binary (`jevgw`, bound to `127.0.0.1:8080` by default) encapsulates ingress security, control plane, embedded zero-build console, Bifrost hook execution, BYOK adapter isolation, async reconciliation, and a single-writer SQLite WAL ledger (`jev.db`).

```mermaid
flowchart LR
    Client["API Client / OpenAI SDK"]
    Browser["Web Browser (/jev/)"]

    subgraph GW["jevgw Single-Process Gateway (127.0.0.1:8080)"]
        HostGuard["Host Allowlist & Same-Origin CSP Guard"]
        CP["Control Plane (/jev/api/v1): Connections, Quotas, Approvals, Cancel"]
        Console["Zero-Build Console (web/console)"]
        Gate["Inference Gate & Attempt Guard"]
        BYOK["BYOK Engine (HKDF + AES-256-GCM AAD Decrypt)"]
        Router["Router & Guarded Jev Client (Circuit Breaker + Scrubbing)"]
        SSRF["DialContext SSRF & Literal-IP Dialer"]
        Ledger[("SQLite WAL Ledger (jev.db): Accounts, Reservations, Entries")]
        Reconciler["Async Reconciler & Startup Crash Sweep"]
    end

    Anthropic(["Anthropic API (/v1/messages)"])
    SelfHosted(["Self-Hosted Endpoint (OpenAI Chat Completions)"])
    JevAPI(["TypeSafe Jev Classifier (jev-1.14.0)"])

    Client -->|"POST /v1/chat/completions"| HostGuard
    Browser -->|"Same-Origin HTTPS / Loopback HTTP"| HostGuard
    HostGuard --> Console
    HostGuard --> CP
    HostGuard --> Gate
    CP -->|"Encrypted CRUD / Audit / Cancel"| Ledger
    Gate -->|"Token Hash & Active Connection Lookup"| BYOK
    BYOK --> Ledger
    Gate -->|"model=auto Intent & Complexity"| Router
    Router -.->|"jev.mode=real & Pre-Filtered"| JevAPI
    Gate -->|"BEGIN IMMEDIATE Reserve & Finalize"| Ledger
    Gate -->|"Validated Outbound Calls"| SSRF
    SSRF -->|"Public HTTPS Only"| Anthropic
    SSRF -->|"Allowlisted Private CIDR"| SelfHosted
    Reconciler -->|"Grace-Period Settlement & Drift Check"| Ledger
```

### Crash-Safe Two-Phase Reservation Lifecycle

Every request transitions deterministically through a single state machine so concurrent traffic, stream aborts, and hard process kills never leak held quota or drift from ledger entries:

```mermaid
stateDiagram-v2
    [*] --> held: Atomic admission freezes worst-case W (captures pricing_known)
    held --> settled: All valid attempts return usage (AllocateRounded settlement)
    held --> released: Pre-dispatch reject or pre-first-byte failure ($0 unfreeze)
    held --> usage_unknown: Mid-stream SSE cancel, disconnect, or missing usage
    held --> usage_unknown: Startup crash sweep detects interrupted active attempt
    held --> released: Startup crash sweep confirms zero dispatched attempts
    usage_unknown --> settled: Late usage reconciled before grace period expires
    usage_unknown --> provisional: Grace period expires (estimate delivered + tail; unpriced stays NULL)
    provisional --> settled: Admin reconciliation or late multi-attempt usage adjustment
    provisional --> reconciled: Admin finalizes provisional reservation
```

Further sequence diagrams (SSE cancellation paths, `D1`–`D13` design records) live in [`docs/en/architecture-and-byok.md`](docs/en/architecture-and-byok.md).

### Core Module Map

| Component | Package / Path |
|---|---|
| Gateway Daemon & Bounded `tini` Shutdown (`SIGINT/SIGTERM`) | `cmd/jevgw`, `internal/app`, `internal/bifrostboot` |
| Multi-Tenant BYOK Engine, Crypto, Cancellation Tracker & Adapters | `internal/byok`, `internal/store/migrations/0006_*.sql` |
| DNS-Rebinding-Safe SSRF Validator & Literal-IP `DialContext` | `internal/ssrf` |
| Inference Gate & Attempt Guard (`Bifrost` hook seam + stage timings) | `internal/gateway` |
| Two-Phase Ledger, `AllocateRounded` Precision & Drift Verifier | `internal/ledger`, `internal/pricing`, `internal/store` |
| Intent Router, `jev.Guarded` Circuit Breaker & `capability_floor` | `internal/router`, `internal/jev`, `internal/policy` |
| 8-Role RBAC Control Plane, Approvals, Reconciler, Robot & Console | `internal/controlplane`, `internal/approval`, `internal/reconcile`, `internal/robot`, `web/console` |
| Benchmarks, 25 Native Go IFEval Verifiers & Real-Jev Replay | `internal/bench`, `internal/eval`, `cmd/jevctl`, `cmd/mockllm` |

---

## System Invariants & Architectural Tradeoffs

### Verified System Invariants & Fault Matrix

| Failure Mode / Threat | Enforced System Invariant | Package / Verification |
|---|---|---|
| **`kill -9` mid-flight gateway crash** | Held worst-case reservations never vanish or double-charge; startup sweep marks zero-attempt reserves `released` and interrupted active attempts `usage_unknown` for grace-period settlement (`drifts=0`). | `internal/reconcile`, `internal/ledger`, `TestReconcileStartupSweep` |
| **TOCTOU DNS rebinding (`TTL=0`) & metadata SSRF** | HTTP redirects and env proxies disabled; all resolved IPs verified at registration and dial time; `DialContext` dials only verified literal IPs, rejecting `169.254.0.0/16` and un-allowlisted private CIDRs. | `internal/ssrf/ssrf.go`, SSRF dialer tests |
| **Concurrent SSE aborts / leaked goroutines** | Dual-path `AbortController.abort()` + `POST /jev/api/v1/requests/{id}/cancel` cancels upstream contexts, prevents post-first-byte retries, and frees concurrency slots (`10` concurrent cancels: `in_flight=0`, goroutines `97 -> 47`). | `internal/byok/tracker.go`, `internal/bench/eng_bench.go` |
| **Multi-attempt late usage rounding skew** | `pricing.AllocateRounded` applies deterministic largest-remainder allocation in integer micro-USD across all reported attempts in one order—preventing `±1 µ$` drift or spurious overruns. | `internal/ledger/reconcile.go`, `TestReconcileLateMultiAttempt` |
| **Unpriced self-hosted models masquerading as `$0`** | Connections missing token tariffs persist `pricing_known=0`, `attempts.cost_micros=NULL`, and `request_traces.cost_unknown=1` even across `provisional` settlement; UI renders `"Cost unknown"`. | `internal/reconcile/reconciler.go`, `syncTrace` |
| **Consumer OAuth tokens in BYOK (`sk-ant-oat*`)** | Official Anthropic adapter actively rejects subscription/cookie credentials before storage or dial; `HKDF-SHA256` + `AES-256-GCM` binds ciphertext to `principal_id\|connection_id\|kind` AAD. | `internal/byok/crypto.go`, `internal/byok/adapters.go` |
| **Privilege escalation & plaintext secret reveal abuse** | 8-role RBAC denies cross-tenant lookups (`404`); `POST /grants/{id}/reveal` is rate-limited (`10/min`) and **fail-closed** on audit write failure. | `internal/controlplane`, `byok-demo.sh` |

### Architectural Tradeoffs & Explicit Non-Goals (ADRs)

- **ADR-1: Modular Monolith + Single-Writer SQLite WAL vs Distributed Microservices.** Chosen to guarantee strict ACID `drifts=0` ledger accounting with zero external database dependencies for teams up to ~30 req/s. **Measured trade-off:** `route` decisions stay `0.20–0.58 ms` p50 across concurrency 1–10, whereas SQLite WAL write serialization raises `auth`/`admit` p95 tail latency to `15–150 ms` at concurrency 10. **Cloud migration path:** Per-platform YAML configs (`config/cloud/`) are already prepared to evolve the state plane to **Cloudflare Workers/R2 + Supabase PostgreSQL (`SELECT ... FOR UPDATE` row locks) + Upstash Redis** when horizontal write scaling is needed (see [`config/cloud/README.md`](config/cloud/README.md)).
- **ADR-2: Embedded Unmodified Upstream (`Bifrost v2.6.0`) vs Forking.** Embedding Bifrost via Go interfaces and Gate/Attempt Guard hooks avoids fork drift while isolating all quota, BYOK encryption, routing, and UI logic inside `internal/`.
- **ADR-3: Zero-Build Vanilla ES Modules (`8,126` LoC) vs Bundled SPA.** Eliminates npm runtime supply-chain risk and bundler build steps, enforces strict CSP (zero `unsafe-inline`), embeds directly into the single Go binary, and maintains `103` fast Node unit tests.
- **Explicit Non-Goals (Current Scope):** Java control-plane rewrite, Kafka event buses, or active-active multi-region write replication.

---

## Installation & Operations

### Prerequisites & Hermetic Supply Chain

| Mode | Prerequisites | Verification Notes |
|---|---|---|
| **Docker (Recommended)** | Docker with Compose v2 (~`540 MB` slim runtime image, ~`5 GB` build cache) | Digest-pinned (`@sha256`) `golang:1.27.4-bookworm` + `debian:bookworm-slim`, non-root `UID 10001`, `tini` PID 1 (`20s+5s` graceful drain). Verified on GitHub Actions `ubuntu-latest` (`linux/amd64`) & macOS Colima (`linux/arm64`). |
| **Local Hermetic Dev** | macOS Apple Silicon (`darwin/arm64`), Xcode CLT (`CGO_ENABLED=1` for SQLite), `4–15 GB` disk | Downloads SHA-256 pinned **Go `1.27.4`**, **Node.js `24.22.3`**, **Python `3.12.16`**, and **spec-first `1.16.0`** into gitignored `.devenv/` with zero global toolchain mutation. |

### Local Dev Setup & Daily Verification Commands

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

scripts/devenv/bootstrap.sh   # Fetch & SHA-256 verify pinned toolchain into .devenv/
scripts/devenv/doctor.sh      # Assert all binaries resolve strictly inside .devenv/
scripts/dev/build.sh          # Compile ./bin/{jevgw,jevctl,mockllm,jevbench}

# Full local test gate: go vet + go test -race + integration pass + 103 Node console unit tests
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/test.sh

# 3-minute BYOK E2E verification (cross-user 404 isolation, SSE, cancel, unknown pricing, drifts=0)
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/byok-demo.sh

# Consistent online SQLite backup (VACUUM INTO, 0600 perms) + cross-directory restore drill
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/backup-restore-drill.sh

# Controlled live external API verification (opt-in spend lock; authorize_real_spend defaults to false)
cp config/real-verify.example.yaml config/real-verify.local.yaml && chmod 600 config/real-verify.local.yaml
./scripts/dev/real-verify.sh
```

> Why two Go test passes in `test.sh`? The pinned upstream Bifrost dependency exhibits two pre-existing `-race` warnings outside repository code, so `test.sh` runs `-race` across unit/ledger/crypto/SSRF packages and runs Bifrost-integrated tests cleanly in pass two.

### Operational CLI (`jevctl`)

```bash
./bin/jevctl ledger verify -db .devenv/run/jev.db                  # Exit 0 iff accounts, holds & entries yield drifts=0
./bin/jevctl backup -db .devenv/run/jev.db                         # Consistent online VACUUM INTO snapshot
./bin/jevctl migrate status -db .devenv/run/jev.db                 # Inspect migrations 0001-0006
./bin/jevctl real-verify-config -check config/real-verify.local.yaml # Validate opt-in live verify YAML without spending quota
```

---

## Benchmarks & Evaluations

Full closed-loop/open-loop tables, `6×6` confusion matrices, and methodology disclosures reside in [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md).

### 1. Coordinated-Omission-Aware Engineering Benchmarks (`builtin_byok`)

Measured with release-mode binaries (`darwin/arm64`, 10 CPUs, uniform `mockllm` `TTFT=10 ms`, `stream_interval=3 ms`):

- **Closed-Loop (`18` cells, `2,160` requests across concurrency `1 / 5 / 10` × non-stream / SSE):** **100.0%** protocol completion; per-round p99 reported independently without cross-round averaging. Routing decision latency (`route_ms`) remains **`0.20–0.58 ms` p50**, while single-writer SQLite WAL contention raises `auth`/`admit` p95 from `3–17 ms` (conc 1) to `53–150 ms` (conc 10).
- **Open-Loop Fixed Arrival (`30.0 req/s × 4s`):** Achieves `29.55–29.74 req/s` with **0 dropped and 0 incomplete** across `fixed_cheap`, `static`, and `jev` strategies (`258.26 ms` p99 on `jev`).
- **Simultaneous 10-Stream Cancellation:** Cancelling 10 live SSE streams after the first content delta cleanly drives `in_flight=0`, goroutines `97 -> 47`, stuck `held=0`, and **`drifts=0` within `5s`**.

### 2. Zero-Circularity 4-Layer Algorithm Eval & Real `jev-1.14.0` Ablations

Evaluated on `210` prompts (`150` business routing prompts + `60` IFEval prompts checked deterministically by `25` native Go verifiers in `internal/eval/ifeval.go`, `seed=42`, locked `70 dev / 140 test` split). Live classification labels and latencies come from real `POST https://api.typesafe.ai/v1/systemone` (`jev-1.14.0`, `p50=79.3 ms / p95=137.6 ms`, `$0.005299` total routing cost across `210` items); candidate completions use fixed `model_eval_profiles.json` snapshots for deterministic zero-cost replay (`-classifier real-replay`):

| Locked `test` Split (`134` Common / `140` Full) | Layer A: Intent Acc / Macro-F1 | Layer C: EM / JSON / IFEval | Layer D: Task Acc | Total Cost (incl. Jev) | Cost vs Always-Opus |
|---|---:|---|---:|---:|---:|
| `fixed_sonnet` (`claude-sonnet-4-6`) | 13.4% / 0.040 | 96.2% / 100.0% / 87.5% | 94.0% | `$0.117054` | -40.3% |
| `fixed_opus` (`claude-opus-4-6`) | 17.2% / 0.049 | 98.8% / 100.0% / 97.5% | 98.5% | `$0.196215` | Baseline |
| `static` (Static Rules) | 22.4% / 0.119 | 83.8% / 85.7% / 67.5% | 79.1% | `$0.020048` | -89.8% |
| `jev` (Offline Heuristic Mock) | 48.5% / 0.479 | 85.0% / 100.0% / 75.0% | 83.6% | `$0.048213` | -75.4% |
| **`jev` (Real `jev-1.14.0`)** | **81.3% / 0.819** | **92.5% / 100.0% / 75.0%** | **88.1%** | **`$0.082733`** | **`-57.8%`** (`-29.3%` vs Sonnet) |

- **Ablation 3 (`probability_threshold` `0.6 -> 0`):** `30/210` items (`14.3%`) scored `< 0.6`; gating uncertain low-confidence upgrades saved `$0.007655` (`-2.24%` strong-tier share) on `test` with **0.00% accuracy loss**.

```bash
# Reproduce engineering benchmark (closed-loop + 30 req/s open-loop + 10-stream cancel)
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl bench -target byok -rounds 3 -samples 40 -warmup 5 \
  -concurrency 1,5,10 -rps 30 -rps-duration 4s -cancel-n 10 \
  -ttft-ms 10 -stream-interval-ms 3 -out eval/out/bench-byok

# Reproduce 210-item real-Jev evaluation offline at $0
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test
```

---

## Console Walkthrough

Access the zero-build console at <http://127.0.0.1:8080/jev/> using any bearer token from `.devenv/run/secrets.env` or `docker compose exec jevgw jev-token <id>`:

| Persona (Example Config) | Workspaces Rendered | Server-Enforced Data Scope |
|---|---|---|
| **Employee** (`alice`, `carol`) | Personal views (`My AI`, `BYOK Connections`, `SSE Playground`, `My Requests`, `My Calls`, `Assistant`) | Own quotas, keys & plain-language traces only |
| **Team Lead** (`erin`, `hank`) | Tier-1 `Approvals`, `Team Usage`, team traces + personal views | Direct team members |
| **Dept Head** (`bob`, `dan`) | Tier-2 `Approvals`, `Team Usage`, department traces + personal views | Entire department |
| **Executive** (`grace`) | Tier-3 skip-level `Approvals`, `Team Usage`, org traces | Org-wide (no personal quota/keys) |
| **Enterprise AI Admin** (`olivia`) | `Key Admin`, `Anomalies`, `Reconciliation`, `Support Admin`, `Audit`, org traces | Org-wide operations & fail-closed audit |
| **Developer** (`devin`) | `Developer Overview`, full trace waterfall (candidates, exclusions, Jev fallback, Bifrost link) | Org-wide runtime telemetry |
| **Finance** (`frank`) | `Department Costs` (settled + provisional + adjustments ledger rollup) | Department financial totals only |
| **Root Admin** (`root`) | Union of AI Admin + Developer + Finance surfaces | Org-wide platform views (no approvals) |

<details>
<summary>Expand complete 19-screen RBAC & BYOK console walkthrough gallery</summary>

1. **Employee & BYOK Self-Service Views:** daily headroom breakdown (`My AI`), `402 daily_quota_exhausted` guardrail, multi-tier approval status (`My Requests`), BYOK management & SSE streaming (`Connections`, `Playground`, `BYOK Trace`), plain-language call history (`My Calls`), and zero-LLM-cost deterministic assistant:

![My AI quota view][shot-my-ai]
![Quota exhausted view][shot-my-ai-exhausted]
![My requests view][shot-my-requests]
![v0.4 BYOK connections view][shot-byok-connections]
![v0.4 BYOK SSE playground][shot-byok-playground]
![v0.4 BYOK request trace detail][shot-byok-trace-detail]
![My calls list][shot-my-calls]
![Employee trace detail][shot-request-employee]
![Deterministic quota assistant][shot-assistant]

2. **Manager & Enterprise AI Admin Views:** multi-tier & skip-level approvals, department usage rollups, key provisioning & instant revocation, anomaly categorization, escalation queue, `usage_unknown` settlement reconciliation, and append-only audit logs:

![Manager approvals][shot-approvals]
![Executive skip-level approval][shot-approvals-executive]
![Team usage rollup][shot-team-usage]
![Key lifecycle management][shot-key-admin]
![Anomaly categorization][shot-anomalies]
![Support triage queue][shot-support-admin]
![Ledger reconciliation][shot-reconciliation]
![Audit trail][shot-audit]

3. **Developer & Finance Views:** live WAL/concurrency/circuit-breaker overview, trace waterfall with candidate exclusions, automatic Jev timeout static fallback, and department cost ledger aggregation:

![Developer platform overview][shot-dev-overview]
![Developer trace list][shot-requests]
![Developer fallback trace detail][shot-request-detail]
![Developer Jev timeout fallback][shot-request-jev-timeout]
![Finance department cost ledger][shot-costs]

</details>

---

## Documentation

| Document | Audience & Focus |
|---|---|
| [`README.zh-CN.md`](README.zh-CN.md) | Simplified Chinese engineering edition (aligned with China Big-Tech AI Infra architecture & deployment standards) |
| [`resources.md`](resources.md) | Architecture summary, metrics verification matrix, North American Backend/Full-Stack JD links, audited resume bullets & VO deep-dive Q&A |
| [`docs/en/architecture-and-byok.md`](docs/en/architecture-and-byok.md) | Multi-tenant BYOK security boundaries, Mermaid sequence/state diagrams & `D1`–`D13` tradeoffs |
| [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md) | Full closed-loop/open-loop latency tables, `jev-1.14.0` ablations & controlled live API run logs |
| [`config/cloud/README.md`](config/cloud/README.md) | Per-platform YAML configuration blueprints for Cloudflare + Supabase Postgres + Upstash + BetterAuth + Resend cloud evolution |
| [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) | Controlled live Anthropic, self-hosted & `jev-1.14.0` execution ledger evidence (`drifts=0`) |
| [`docs/validation/final-delivery-index.md`](docs/validation/final-delivery-index.md) | Complete reproduction index & module cross-reference |
| [`docs/api/inference.md`](docs/api/inference.md) & [`api/openapi.yaml`](api/openapi.yaml) | Inference API behavior & OpenAPI v1 control-plane specification |
| [`docs/unverified.md`](docs/unverified.md) & [`CHANGELOG.md`](CHANGELOG.md) | Explicit unverified scope boundaries & version history |

---

## Known Limitations

Every unverified boundary is disclosed candidly in [`docs/unverified.md`](docs/unverified.md):

- **Single-process SQLite WAL write serialization:** Engineering benchmarks confirm `route` stays `0.20–0.58 ms` p50 across concurrency 1–10 while `auth`/`admit` p95 climbs to `15–150 ms` at concurrency 10 under single-writer SQLite WAL locking (motivating the documented [`config/cloud/README.md`](config/cloud/README.md) Postgres evolution).
- **Candidate answer snapshots in the 210-item benchmark:** Live routing intents and latencies in the 210-item benchmark are authentic recordings from `jev-1.14.0` (`eval/datasets/jev_real_classifications_v1.json`, `$0.005299`), whereas candidate model completions (`gpt-4o-mini`, `claude-sonnet-4-6`, `claude-opus-4-6`, `local-8b`) use deterministic `model_eval_profiles.json` snapshots evaluated by 25 Go IFEval verifiers to keep sweeps deterministic and low-cost. Real end-to-end Anthropic & self-hosted streaming/non-streaming execution is verified separately via `scripts/dev/real-verify.sh`.
- **Complexity threshold calibration & OpenAI template:** Measured `jev-1.14.0` weighted complexity spans `[0.000, 2.960]`, meaning the default `complexity_strong_threshold: 3` never fires in Ablation 2 until calibrated downward toward `~2.0`; built-in `openai/gpt-4o-mini` pricing in `config/models.yaml` was not verified with a live OpenAI key.
- **Static bearer tokens & local scope:** Built-in auth uses non-expiring static bearer tokens (auditable, rate-limited on secret reveal, and immediately revocable by `ai_admin`). Public SaaS deployments should front `jevgw` with external TLS termination and short-lived OAuth/BetterAuth sessions; monthly finance rollups aggregate in UTC while daily quotas reset in `org.timezone`.

---

## Contributing & License

Contributions must pass `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/test.sh`, respect the unmodified [Bifrost boundary](docs/contribution-boundary.md), and uphold strict secret exclusion (`.gitignore` / `.dockerignore`, enforced by `packaging_test.go`). Please report security vulnerabilities privately via GitHub Security Advisories rather than public issues.

- **Repository Code & Docs:** [MIT License](LICENSE)
- **Embedded Upstream Dependency:** [maximhq/bifrost](https://github.com/maximhq/bifrost) under Apache License 2.0 (see [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md)).

[badge-version]: https://img.shields.io/badge/version-v0.4.0-blue
[badge-ci]: https://github.com/createrW/jev-routing/actions/workflows/ci.yml/badge.svg
[badge-go]: https://img.shields.io/badge/Go-1.27.4-00ADD8?logo=go&logoColor=white
[badge-node]: https://img.shields.io/badge/Node.js-24.22.3-339933?logo=nodedotjs&logoColor=white
[badge-bifrost]: https://img.shields.io/badge/Bifrost-v2.6.0-6E56CF
[badge-race]: https://img.shields.io/badge/go%20test-race%20clean-success
[badge-drifts]: https://img.shields.io/badge/Ledger-drifts%3D0-brightgreen
[badge-license]: https://img.shields.io/badge/License-MIT-green

[role-employee]: docs/img/en/role-employee.png "Employee Alice home view: My AI"
[role-manager]: docs/img/en/role-manager.png "Manager Dan home view: Approvals"
[role-ai-admin]: docs/img/en/role-ai-admin.png "Enterprise AI Admin Olivia home view: Key Management"
[role-developer]: docs/img/en/role-developer.png "Platform Developer Devin home view: Developer Overview"
[shot-my-ai]: docs/img/en/console-my-ai.png "Employee My AI quota breakdown"
[shot-my-ai-exhausted]: docs/img/en/console-my-ai-exhausted.png "Exhausted daily quota enforcement"
[shot-my-requests]: docs/img/en/console-my-requests.png "Approval status and pending quota raise"
[shot-my-calls]: docs/img/en/console-my-calls.png "Employee call list with plain explanations"
[shot-request-employee]: docs/img/en/console-request-employee.png "Employee request trace view"
[shot-assistant]: docs/img/en/console-assistant.png "Deterministic rule-based quota assistant"
[shot-approvals]: docs/img/en/console-approvals.png "Department manager quota approval"
[shot-approvals-executive]: docs/img/en/console-approvals-executive.png "Executive skip-level quota approval"
[shot-team-usage]: docs/img/en/console-team-usage.png "Team usage rollup"
[shot-key-admin]: docs/img/en/console-key-admin.png "Key provisioning and revocation admin view"
[shot-anomalies]: docs/img/en/console-anomalies.png "Anomaly categorization and fallback visibility"
[shot-support-admin]: docs/img/en/console-support-admin.png "Support escalation triage queue"
[shot-reconciliation]: docs/img/en/console-reconciliation.png "Provisional settlement and reconciliation view"
[shot-audit]: docs/img/en/console-audit.png "Append-only security audit trail"
[shot-dev-overview]: docs/img/en/console-dev-overview.png "Developer live runtime & database telemetry"
[shot-requests]: docs/img/en/console-requests.png "Developer full routing trace table"
[shot-request-detail]: docs/img/en/console-request-detail.png "Developer fallback chain & candidate exclusion trace"
[shot-request-jev-timeout]: docs/img/en/console-request-jev-timeout.png "Jev timeout automatic fallback to static rules"
[shot-costs]: docs/img/en/console-costs.png "Finance department cost ledger aggregation"
[shot-byok-connections]: docs/img/en/byok-connections.png "v0.4 BYOK connection isolation and masked secrets"
[shot-byok-playground]: docs/img/en/byok-playground.png "v0.4 Live SSE streaming playground and cancellation"
[shot-byok-trace-detail]: docs/img/en/byok-trace-detail.png "v0.4 Stage-timing breakdown and unknown pricing state"
