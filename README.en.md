<div align="center">

# Jev Routing

**English** · [简体中文](README.md) · [Architecture & Resume Resources](resources.md)

**Multi-Tenant BYOK & Enterprise LLM Gateway: Two-Phase Worst-Case Reservation Ledger, Intent-Aware Model Routing, Dual-Path SSE Cancellation, and Full-Stack Observability**

[![Version][badge-version]](CHANGELOG.md)&nbsp;[![CI][badge-ci]](https://github.com/createrW/jev-routing/actions/workflows/ci.yml)&nbsp;[![Go][badge-go]](https://go.dev/)&nbsp;[![Node.js][badge-node]](https://nodejs.org/)&nbsp;[![Bifrost][badge-bifrost]](https://github.com/maximhq/bifrost)&nbsp;[![Runtime][badge-platform]](#system-requirements)&nbsp;[![Status][badge-status]](#known-limitations)&nbsp;[![License][badge-license]](LICENSE)

[Quick Start](#quick-start) · [Architecture](#architecture) · [Installation](#installation) · [Usage](#usage) · [Console Walkthrough](#console-walkthrough) · [Benchmarks & Evals](#benchmarks--evaluations) · [Resume Resources](resources.md) · [Documentation](#documentation) · [Known Limitations](#known-limitations)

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

**Platform Developer (Devin)** · Live concurrency, DB health & routing traces

![Developer home view: Developer Overview][role-developer]

</td>
</tr>
</table>

<sub>Real live UI captures from the single-process console (`127.0.0.1:8080/jev/`), showing strict server-enforced RBAC visibility across four roles on one instance.</sub>

</div>

## Overview

**What it does.** Jev Routing is a production-grade, modular-monolith LLM gateway built in Go (`48,831` LoC) and zero-dependency ES Modules (`8,126` LoC across JS/tests) supporting both **enterprise managed quotas** and **per-user Bring Your Own Key (BYOK)** workflows:

- **Two-Phase Worst-Case Ledger & Self-Healing Reconciler:** Before forwarding any inference call, the admission transaction atomically freezes worst-case spend $W$ across key grant, daily principal quota, and department ceiling accounts (`settled + held + W <= limit`), then settles actual usage into an append-only ledger (`jevctl ledger verify` asserts `drifts=0`). Stream drops, cancellations, and process crashes (`kill -9`) transition deterministically through `usage_unknown -> provisional -> reconciled`.
- **Multi-Tenant BYOK Isolation & SSRF Defense:** Authenticated users connect their own official Anthropic (`claude-sonnet-4-6`, `claude-opus-4-6`) or OpenAI-compatible self-hosted endpoints via `<connection_id>/<model>` namespacing. Credentials are encrypted with **AES-256-GCM + AAD** (`principal_id|connection_id|kind`) derived via HKDF-SHA256, masked in all responses, and stripped of Claude subscription OAuth/session tokens. Outbound requests run through a custom `DialContext` SSRF dialer that validates all resolved IPs against private/loopback/cloud-metadata CIDRs and connects directly to verified literal IPs to defeat DNS rebinding.
- **Intent-Aware Routing & Capability Floor Guard:** For `model: auto`, the gateway calls [TypeSafe Jev](https://docs.typesafe.ai) (`jev-1.14.0`, with pre-egress credential scrubbing and deterministic static-rule fallback) to classify `task_type` and `complexity`, selects candidates within budget and capability bounds, enforces the capability floor, and handles fallbacks safely (disabling retries after first SSE byte or client cancellation).
- **Dual-Path SSE Cancellation & Transparent Unknown Pricing:** Browser `AbortController.abort()` + `POST /jev/api/v1/requests/{id}/cancel` immediately cancels upstream contexts and releases concurrency slots. Unpriced self-hosted models persist `pricing_known=0`, `attempts.cost_micros=NULL`, and `request_traces.cost_unknown=1`—never fabricating `$0.00`.
- **8-Role RBAC & 1–3 Tier Approvals:** Scopes every endpoint and console navigation view by role (`employee`, `team_lead`, `dept_head`, `executive`, `ai_admin`, `developer`, `finance`, `root_admin`) with transactional multi-tier quota raises, audit logging, and same-origin strict CSP.

Built cleanly atop embedded [maximhq/bifrost](https://github.com/maximhq/bifrost) `transports/v2.6.0` (`172617bb`) without modifying upstream Go sources (see [Contribution Boundary](docs/contribution-boundary.md)).

### v0.4 Verified Metrics At-a-Glance

| Dimension | Verified Result (Reproducible via CLI / CI) | Report |
|---|---|---|
| **Codebase & CI** | `48,831` Go LoC + `8,126` JS/MJS LoC (`57,672` total), 6 SQLite WAL migrations, `go vet` + `-race` + integration + `103` Node console unit tests + Linux Docker E2E CI green | [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md) |
| **BYOK Engineering Benchmark** | `18` cells (`2,160` closed-loop reqs) + `360` open-loop (`30 req/s`) reqs: **100.0%** protocol completion; `0.28–0.58 ms` p50 routing decision overhead; `10` concurrent SSE cancels released in `< 5s` (`in_flight=0, drifts=0`) | [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md#1-engineering-benchmark-byok-gateway) |
| **Real `jev-1.14.0` 210-Item Ablation** | Locked `test` split (`134` common / `140` full): intent accuracy **`22.4% -> 81.3%`** (`Macro-F1 0.819`), task accuracy **`79.1% -> 88.1%`**, **`57.8%`** cost savings vs always-Opus (candidate generations modeled via deterministic `model_eval_profiles.json`) | [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md#2-four-layer-algorithm-evaluation--real-type-safe-jev-ablations) |
| **Controlled Real-API Verification** | Verified `claude-sonnet-4-6` (non-stream + SSE), `claude-opus-4-6`, self-hosted `deepseek-v4-1-flash-261017` (non-stream + SSE), and real `jev-1.14.0` `auto` split routing (`simple_qa -> self-hosted`, `complex_reasoning -> claude-opus-4-6`) with `$0.008972` total spend & `drifts=0` | [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) |

> [!NOTE]
> By default (`config/jev.example.yaml`), zero external credentials are required—built-in deterministic `mockllm` and mock Jev validate full engineering invariants offline at `$0`. Real external provider/Jev verification is strictly opt-in behind a two-gate spend lock (`scripts/dev/real-verify.sh` + gitignored `config/*.local.yaml`, `<= $0.50` cap). See [Known Limitations](#known-limitations) for explicit production scope boundaries.

### v0.4 BYOK Console Gallery

<table>
<tr>
<td width="33%" valign="top">

**BYOK Connections (`#/me/connections`)**<br/>
Write-only secret storage (`sk-•••0001`), per-connection model/protocol isolation, explicit `unknown pricing` badge.

![v0.4 BYOK connections view][shot-byok-connections]

</td>
<td width="33%" valign="top">

**SSE Playground (`#/me/playground`)**<br/>
Live token streaming, explicit `<conn>/<model>` vs `auto` routing, dual-path `AbortController` + server `/cancel`.

![v0.4 BYOK SSE playground][shot-byok-playground]

</td>
<td width="33%" valign="top">

**Stage-Timing Trace (`#/requests/{id}`)**<br/>
Millisecond breakdown across `auth`, `route`, `admit`, `ttft`, and `total` plus attempt-level ledger settlement state.

![v0.4 BYOK request trace detail][shot-byok-trace-detail]

</td>
</tr>
</table>

---

## Quick Start

Zero local Go/Node toolchain needed—just Docker with Compose v2:

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build                # Build runtime image & wait for /jev/readyz healthy
docker compose exec jevgw jev-e2e           # Run 13-step E2E loop + ledger verification (drifts=0)
docker compose exec jevgw jev-token alice   # Fetch alice's bearer token for console login
docker compose down                         # Stop stack (add -v to wipe /data volume)
```

- **OpenAI-Compatible Inference Endpoint:** `http://127.0.0.1:8080/v1/chat/completions`
- **Web Console:** <http://127.0.0.1:8080/jev/> (log in with any provisioned persona token via `jev-token <id>`)
- For development, benchmarks, and testing on macOS Apple Silicon (`darwin/arm64`), use the self-contained `.devenv/` toolchain under [Installation](#installation).

---

## Architecture

A single static-linked Go process (`jevgw`, bound to `127.0.0.1:8080` by default) hosts the Host-header firewall, `/jev/api/v1` control plane, embedded static console (`web/console`), BYOK inference engine, Gate & Attempt Guard hooks atop Bifrost, background key provisioning robot, reconciler, and single-writer SQLite WAL ledger (`jev.db`).

```mermaid
flowchart LR
    Client["API Client / OpenAI SDK"]
    Browser["Web Browser (/jev/)"]

    subgraph GW["jevgw Single-Process Gateway (127.0.0.1:8080)"]
        HostGuard["Host Allowlist & Same-Origin CSP Guard"]
        CP["Control Plane (/jev/api/v1): Connections, Quotas, Approvals, Cancel"]
        Console["Zero-Build Console (web/console)"]
        Gate["Inference Gate & Attempt Guard"]
        BYOK["BYOK Engine (AES-256-GCM + AAD Decrypt)"]
        Router["Router & Capability Floor + TypeSafe Jev Client"]
        SSRF["DialContext SSRF & DNS-Rebinding Dialer"]
        Ledger[("SQLite WAL Ledger (jev.db): Accounts, Reservations, Entries")]
        Reconciler["Async Reconciler & Startup Sweep"]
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
    Gate -->|"Auth Hash & Active Connection Lookup"| BYOK
    BYOK --> Ledger
    Gate -->|"model=auto Intent Classification"| Router
    Router -.->|"jev.mode=real & Scrubbed"| JevAPI
    Gate -->|"Atomic Worst-Case Reserve & Finalize"| Ledger
    Gate -->|"Validated Outbound Calls"| SSRF
    SSRF -->|"Public HTTPS Only"| Anthropic
    SSRF -->|"Private CIDR Allowlist"| SelfHosted
    Reconciler -->|"Grace-Period Settlement & Drift Check"| Ledger
```

Deep-dive diagrams (BYOK multi-tenant isolation, SSE request sequence diagram, reservation-reconciliation state machine, and D1–D13 architectural tradeoffs) are documented in [`docs/en/architecture-and-byok.md`](docs/en/architecture-and-byok.md).

### Core Module Map

| Component | Package / Path |
|---|---|
| Gateway Daemon & Lifecycle (`SIGINT/SIGTERM` bounded drain) | `cmd/jevgw`, `internal/app`, `internal/bifrostboot` |
| BYOK Multi-Tenant Engine, Adapters & Dual-Path Cancellation | `internal/byok`, `internal/ssrf` |
| Inference Gate & Attempt Guard (`Bifrost` hook seam) | `internal/gateway` |
| Two-Phase Ledger, Daily Quotas, Rounding Allocation & Verification | `internal/ledger`, `internal/pricing`, `internal/store` |
| Intent Router, TypeSafe Jev HTTP Adapter & Policy Floor | `internal/router`, `internal/jev`, `internal/policy` |
| Multi-Tier Approvals, Reconciler, Key Robot, Control Plane & Console | `internal/approval`, `internal/reconcile`, `internal/robot`, `internal/controlplane`, `web/console` |
| Deterministic Benchmarks, 25 IFEval Verifiers & Real-Jev Replay | `internal/bench`, `internal/eval`, `cmd/jevctl`, `cmd/mockllm` |

---

## Installation

### System Requirements

| Mode | Prerequisites |
|---|---|
| **Docker (Recommended)** | Docker with Compose v2 (`docker build --target runtime .` builds a non-root Debian bookworm-slim image ~540 MB; verified on Linux CI `ubuntu-latest` & macOS Colima `linux/arm64`) |
| **Local Hermetic Env** | macOS Apple Silicon (`darwin-arm64`), Xcode Command Line Tools (`CGO_ENABLED=1` for `go-sqlite3`), ~4–15 GB disk for isolated `.devenv/` (`Go 1.27.4`, `Node.js 24.22.3`, `Python 3.12.16`) |

### Local Dev Setup

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

scripts/devenv/bootstrap.sh   # Download & SHA-256 verify hermetic toolchain into .devenv/
scripts/devenv/doctor.sh      # Verify paths resolve strictly inside .devenv/
scripts/dev/build.sh          # Compile ./bin/{jevgw,jevctl,mockllm,jevbench}
```

> All scripts under `scripts/dev/` must be invoked with host API keys unset in dev/test runs (`env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY`) to ensure strict test isolation.

---

## Usage

### Running & Testing

```bash
# Start & run 13-step enterprise closed-loop verification
scripts/dev/up.sh && scripts/dev/e2e.sh && scripts/dev/down.sh

# Run full test suite (go vet + go test -race + integration + 103 Node console unit tests)
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/test.sh

# Run 3-minute BYOK multi-user demo (isolation 404, SSE stream, cancel, unknown pricing, drifts=0)
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/byok-demo.sh

# Run consistent backup/restore drill across directories
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/backup-restore-drill.sh

# Verify controlled real-API connectivity via YAML config (authorize_real_spend defaults to false)
cp config/real-verify.example.yaml config/real-verify.local.yaml && chmod 600 config/real-verify.local.yaml
./scripts/dev/real-verify.sh
```

### Inference Headers & CLI Ledger Verification

Every `/v1/chat/completions` response exposes routing observability headers:

| Header | Meaning |
|---|---|
| `x-jev-request-id` | Server-generated UUIDv7 trace identifier |
| `x-jev-route-source` | `jev`, `static`, `static_fallback`, `fixed`, or `explicit` |
| `x-jev-target-model` / `x-jev-served-model` | Admitted primary candidate vs actual serving candidate |
| `x-jev-fallbacks` | Approved downgrade chain bounded by worst-case reserve |
| `x-jev-reject-code` | Explicit rejection code (`daily_quota_exhausted`, `model_not_permitted`, etc.) |

```bash
./bin/jevctl ledger verify -db .devenv/run/jev.db    # Asserts zero reservation/entry drift
./bin/jevctl backup -db .devenv/run/jev.db           # Consistent online SQLite VACUUM INTO snapshot
```

---

## Console Walkthrough

The zero-build vanilla ES-module console (`web/console/`) enforces strict CSP (zero inline scripts, zero unsafe DOM sinks) and server-driven capability navigation across **8 roles** (`19` views, verified by `103` Node unit tests).

<details>
<summary>Expand full console screenshot gallery across employee, manager, admin, developer, and finance views</summary>

1. **Employee views:** quota breakdown + reveal auditing (`My AI`), exhausted `402` guardrails, multi-tier approval status (`My Requests`), plain-language call history (`My Calls`), and deterministic quota assistant:

![My AI quota view][shot-my-ai]
![Quota exhausted view][shot-my-ai-exhausted]
![My requests view][shot-my-requests]
![My calls list][shot-my-calls]
![Employee trace detail][shot-request-employee]
![Deterministic quota assistant][shot-assistant]

2. **Manager & Enterprise AI Admin views:** skip-level multi-tier approvals (`Approvals`), team/department rollups (`Team Usage`), key lifecycle & revocation (`Key Admin`), anomaly triage, support escalations, `usage_unknown` reconciliation (`Reconciliation`), and append-only audit log (`Audit`):

![Manager approvals][shot-approvals]
![Executive skip-level approval][shot-approvals-executive]
![Team usage rollup][shot-team-usage]
![Key lifecycle management][shot-key-admin]
![Anomaly categorization][shot-anomalies]
![Support triage queue][shot-support-admin]
![Ledger reconciliation][shot-reconciliation]
![Audit trail][shot-audit]

3. **Developer & Finance views:** full trace waterfall with fallback & excluded candidate reasons, Jev timeout fallback behavior, and UTC department cost ledger aggregation:

![Developer platform overview][shot-dev-overview]
![Developer trace list][shot-requests]
![Developer fallback trace detail][shot-request-detail]
![Developer Jev timeout fallback][shot-request-jev-timeout]
![Finance department cost ledger][shot-costs]

</details>

---

## Benchmarks & Evaluations

Full tables, 6×6 confusion matrices, and methodology notes live in [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md).

### Reproducing Benchmarks & Evals Locally

```bash
# BYOK Closed-Loop Benchmark (concurrency 1/5/10, 30 RPS open-loop, 10 concurrent SSE cancels)
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl bench -target byok -rounds 3 -samples 40 -warmup 5 \
  -concurrency 1,5,10 -rps 30 -rps-duration 4s -cancel-n 10 \
  -ttft-ms 10 -stream-interval-ms 3 -out eval/out/bench-byok

# Offline Zero-Cost Replay of Real TypeSafe Jev (jev-1.14.0) 210-Item Dataset
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test
```

---

## Documentation

| Document | Focus |
|---|---|
| [`README.md`](README.md) | 简体中文主门面（与本文档完整对等） |
| [`resources.md`](resources.md) | Architecture diagrams, verified metrics matrix, North American Backend/Full-Stack JD links, audited resume bullets & VO Q&A |
| [`docs/en/architecture-and-byok.md`](docs/en/architecture-and-byok.md) | English architecture specs, BYOK isolation, Mermaid sequence/state diagrams & D1–D13 tradeoffs |
| [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md) | Engineering load-test tables, real `jev-1.14.0` 5-baseline / 4-layer eval, ablations & real-API logs |
| [`docs/validation/final-delivery-index.md`](docs/validation/final-delivery-index.md) | Full v0.4 reproduction & artifact index (Chinese) |
| [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) | Controlled real Anthropic, self-hosted & `jev-1.14.0` trace evidence |
| [`docs/api/inference.md`](docs/api/inference.md) & [`api/openapi.yaml`](api/openapi.yaml) | Inference API & OpenAPI v1 specification |
| [`docs/unverified.md`](docs/unverified.md) & [`CHANGELOG.md`](CHANGELOG.md) | Explicit unverified scope boundaries & version changelog |

---

## Known Limitations

Full disclosures reside in [`docs/unverified.md`](docs/unverified.md). Key architectural trade-offs:

- **Single-process SQLite WAL write serialization:** Engineering benchmarks measure `auth`/`admit` p95 latency rising to `15–150 ms` at concurrency 10 (while `route` stays `0.28–0.58 ms` p50), trading multi-region horizontal write scaling for zero external DB dependencies and strict zero-drift ledger accounting.
- **210-item model answer simulation:** Layer A/B/D routing decisions and timings in the 210-item benchmark use live recorded responses from real `jev-1.14.0` (`eval/datasets/jev_real_classifications_v1.json`, `$0.005299` routing spend), whereas candidate LLM responses (`gpt-4o-mini`, `claude-sonnet-4-6`, `claude-opus-4-6`, `local-8b`) use deterministic `model_eval_profiles.json` snapshots evaluated by 25 Go IFEval verifiers and exact-match assertions to keep runs deterministic and cost-bounded. Real end-to-end inference against Anthropic and self-hosted endpoints was verified separately under `scripts/dev/real-verify.sh`.
- **Complexity threshold calibration:** Real `jev-1.14.0` weighted complexity scores across the 210 items fell in `[0.000, 2.960]`, meaning the default `complexity_strong_threshold: 3` never fired in Ablation 2 without empirical calibration on `dev`.
- **Built-in OpenAI template & public multi-tenant deployment:** Built-in `openai/gpt-4o-mini` pricing in `config/models.yaml` was not verified with an OpenAI key; default HTTP deployment targets loopback/Docker hosts behind external TLS termination.

---

## Contributing & License

Pull requests require passing `./scripts/dev/test.sh` and preserving all upstream Bifrost boundaries (`docs/contribution-boundary.md`) and secret-exclusion rules (`.gitignore` / `.dockerignore`).

- **Repository Code & Docs:** [MIT License](LICENSE)
- **Embedded Upstream Dependency:** [maximhq/bifrost](https://github.com/maximhq/bifrost) under Apache License 2.0 (see [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md)).

[badge-version]: https://img.shields.io/badge/version-v0.4.0-blue
[badge-ci]: https://github.com/createrW/jev-routing/actions/workflows/ci.yml/badge.svg
[badge-go]: https://img.shields.io/badge/Go-1.27.4-00ADD8?logo=go&logoColor=white
[badge-node]: https://img.shields.io/badge/Node.js-24.22.3-339933?logo=nodedotjs&logoColor=white
[badge-bifrost]: https://img.shields.io/badge/Bifrost-v2.6.0-6E56CF
[badge-platform]: https://img.shields.io/badge/Runtime-Docker%20%7C%20macOS%20arm64-2496ED?logo=docker&logoColor=white
[badge-status]: https://img.shields.io/badge/Status-Production--Ready%20Core-brightgreen
[badge-license]: https://img.shields.io/badge/License-MIT-green

[role-employee]: docs/img/role-employee.png "Employee Alice home view: My AI"
[role-manager]: docs/img/role-manager.png "Manager Dan home view: Approvals"
[role-ai-admin]: docs/img/role-ai-admin.png "Enterprise AI Admin Olivia home view: Key Management"
[role-developer]: docs/img/role-developer.png "Platform Developer Devin home view: Developer Overview"
[shot-my-ai]: docs/img/console-my-ai.png "Employee My AI quota breakdown"
[shot-my-ai-exhausted]: docs/img/console-my-ai-exhausted.png "Exhausted daily quota enforcement"
[shot-my-requests]: docs/img/console-my-requests.png "Approval status and pending quota raise"
[shot-my-calls]: docs/img/console-my-calls.png "Employee call list with plain explanations"
[shot-request-employee]: docs/img/console-request-employee.png "Employee request trace view"
[shot-assistant]: docs/img/console-assistant.png "Deterministic rule-based quota assistant"
[shot-approvals]: docs/img/console-approvals.png "Department manager quota approval"
[shot-approvals-executive]: docs/img/console-approvals-executive.png "Executive skip-level quota approval"
[shot-team-usage]: docs/img/console-team-usage.png "Team usage rollup"
[shot-key-admin]: docs/img/console-key-admin.png "Key provisioning and revocation admin view"
[shot-anomalies]: docs/img/console-anomalies.png "Anomaly categorization and fallback visibility"
[shot-support-admin]: docs/img/console-support-admin.png "Support escalation triage queue"
[shot-reconciliation]: docs/img/console-reconciliation.png "Provisional settlement and reconciliation view"
[shot-audit]: docs/img/console-audit.png "Append-only security audit trail"
[shot-dev-overview]: docs/img/console-dev-overview.png "Developer live runtime & database telemetry"
[shot-requests]: docs/img/console-requests.png "Developer full routing trace table"
[shot-request-detail]: docs/img/console-request-detail.png "Developer fallback chain & candidate exclusion trace"
[shot-request-jev-timeout]: docs/img/console-request-jev-timeout.png "Jev timeout automatic fallback to static rules"
[shot-costs]: docs/img/console-costs.png "Finance department cost ledger aggregation"
[shot-byok-connections]: docs/img/byok-connections.png "v0.4 BYOK connection isolation and masked secrets"
[shot-byok-playground]: docs/img/byok-playground.png "v0.4 Live SSE streaming playground and cancellation"
[shot-byok-trace-detail]: docs/img/byok-trace-detail.png "v0.4 Stage-timing breakdown and unknown pricing state"
