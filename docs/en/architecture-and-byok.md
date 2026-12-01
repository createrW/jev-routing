# End-to-End Architecture, Multi-Tenant BYOK & Ledger Tradeoffs (v0.4)

This document specifies the English technical architecture of **Jev Routing**: multi-tenant credential isolation, SSRF-hardened outbound routing, end-to-end SSE request & dual-path cancellation flows, the two-phase worst-case reservation ledger state machine, and core engineering tradeoffs (`D1`–`D13`).

---

## 1. Multi-Tenant BYOK Isolation & Security Boundaries

1. **Identity & Credential Encryption:**
   - Every principal authenticates via an independent Bearer token (`Authorization: Bearer <token>`), hashed with SHA-256 in server memory and cross-checked against a persistent revocation store (supporting rotation and immediate revocation).
   - Upstream provider secrets submitted in `#/me/connections` are encrypted using **AES-256-GCM** with key derivation via **HKDF-SHA256** and bound via Additional Authenticated Data (**AAD**: `principal_id | connection_id | kind`). API responses and listings return only short-secret-safe masked previews (`sk-•••0001`) and never expose plaintext after write.
   - Official Anthropic connections strictly enforce `claude-sonnet-4-6` / `claude-opus-4-6` selection and actively block consumer subscription OAuth/session credentials (`sk-ant-oat*`, `sessionKey`, `sk-ant-sid*`).
2. **Cross-Tenant Namespace Isolation:**
   - Identically named self-hosted or provider models across tenants are disambiguated by `<connection_id>/<model>`. Every read, update, toggle, usage rollup, and inference invocation filters strictly by authenticated `principal_id`—cross-user lookups return `404`.
3. **DNS-Rebinding-Safe SSRF Defense:**
   - `internal/ssrf` disables HTTP redirects and environment proxies, validates resolved A/AAAA addresses on both connection registration and every dial inside `DialContext`, blocks cloud metadata ranges (`169.254.0.0/16`) unconditionally, blocks private/loopback CIDRs unless explicitly allowlisted (`security.allowed_private_cidrs`), and dials verified literal IPs directly to prevent TOCTOU DNS rebinding.
4. **Honest Unknown Pricing & Pre-Egress Scrubbing:**
   - Connections without explicit token prices mark `pricing_known=0`, `attempts.cost_micros=NULL`, and `request_traces.cost_unknown=1`, rendering `"Cost unknown (unconfigured pricing)"` across APIs and console views rather than fabricating `$0.00`.
   - Before invoking TypeSafe Jev (`jev.mode=real`), a deterministic pre-filter strips or skips requests containing attachments, oversized prompts, or credential patterns (`sk-*`, AWS/GitHub/Slack/JWT keys, private keys), automatically falling back to static rules.

---

## 2. System Component Topology

```mermaid
flowchart LR
    User["User Browser (#/me/connections & #/me/playground)"]
    SDK["API Client (OpenAI SDK / Bearer Token)"]

    subgraph GW["jevgw Single-Process Modular Monolith (127.0.0.1:8080)"]
        HostGuard["Host Allowlist & Same-Origin CSP Guard"]
        CP["Control Plane /jev/api/v1 (CRUD, Quotas, Approvals, Cancel)"]
        Console["Zero-Build Console (web/console)"]
        Gate["Gate & Attempt Guard (Auth, Policy, Atomic Reserve, Settle)"]
        BYOK["BYOK Engine (AEAD Decrypt & Per-Connection Routing)"]
        JevClient["Router (Mock / Static Rules / TypeSafe Jev Classifier)"]
        SSRF["SSRF Validator & Literal-IP DialContext Transport"]
        Ledger[("SQLite WAL Ledger (jev.db: Accounts, Reservations, Entries)")]
        Reconciler["Grace-Period Reconciler & Startup Crash Sweep"]
    end

    Anthropic(["Anthropic API (anthropic_messages)"])
    SelfHosted(["Self-Hosted Endpoint (openai_chat_completions)"])
    JevAPI(["TypeSafe Jev Service (jev-1.14.0)"])

    User -->|"Same-Origin HTTPS / Loopback HTTP"| HostGuard
    SDK -->|"POST /v1/chat/completions"| HostGuard
    HostGuard --> Console
    HostGuard --> CP
    HostGuard --> Gate
    CP -->|"Encrypted Writes & Masked Reads"| Ledger
    Gate -->|"Verify Token & Filter Active Connections"| BYOK
    BYOK -->|"Load Ciphertext + AAD Verify"| Ledger
    Gate -->|"model=auto Intent & Complexity"| JevClient
    JevClient -.->|"jev.mode=real & Pre-Filter Pass"| JevAPI
    Gate -->|"BEGIN IMMEDIATE Reserve & Settle"| Ledger
    Gate -->|"Execute Upstream Call"| SSRF
    SSRF -->|"Verified Public HTTPS"| Anthropic
    SSRF -->|"Allowlisted CIDR Only"| SelfHosted
    Reconciler -->|"Resolve usage_unknown & Drift Checks"| Ledger
```

---

## 3. End-to-End Request, Reservation & Dual-Path SSE Cancellation Flow

```mermaid
sequenceDiagram
    autonumber
    actor U as User (Playground / SDK Client)
    participant G as Inference Gate & Router
    participant J as TypeSafe Jev Classifier
    participant L as SQLite WAL Ledger
    participant S as AEAD Decrypt & SSRF Dialer
    participant Up as Upstream (Anthropic / Self-Hosted)
    participant CP as Control Plane (/cancel)

    U->>G: POST /v1/chat/completions (Bearer Token, model=auto or conn/model, stream=true)
    G->>G: Generate server UUIDv7 request_id & check token hash/revocation
    alt Explicit conn_id/model
        G->>L: Verify ownership (principal_id) and active connection status
    else Auto Intent Routing
        G->>J: Classify scrubbed last user message (task_type + complexity)
        J-->>G: Return probabilities & tier (fallback to static rules on timeout/error)
        G->>L: Filter user-owned, active, allow_auto=1 candidates within capability floor
    end
    G->>L: Atomic BEGIN IMMEDIATE reserve W (status=held, pricing_known flag)
    G->>S: Decrypt api_key (AAD check) & verify resolved IP in DialContext
    S->>Up: Dispatch upstream call bound to request ctx
    G-->>U: Emit x-jev-request-id headers & SSE stream
    loop Per SSE Frame
        Up-->>G: Upstream delta chunk (filtering heartbeats for TTFT)
        G-->>U: Flush SSE data chunk
    end
    alt Client Triggers Cancel
        U--xG: AbortController.abort() closes client socket
        U->>CP: POST /jev/api/v1/requests/{id}/cancel
        CP->>G: Trigger registered cancel() on upstream ctx
        G--xUp: Terminate upstream connection & free concurrency slot
        G->>L: Settle reported usage or transition to usage_unknown
    else Normal Completion
        Up-->>G: Final usage frame & [DONE]
        G->>L: Settle exact cost_micros (or NULL + cost_unknown=1 if unpriced)
    end
    U->>CP: GET /jev/api/v1/requests/{id} (Inspect trace & stage_timings_json)
```

---

## 4. Two-Phase Reservation & Self-Healing Reconciliation State Machine

```mermaid
stateDiagram-v2
    [*] --> held: Atomic admission freezes worst-case W (records pricing_known)
    held --> settled: All valid attempts report definitive usage
    held --> released: Pre-dispatch reject or pre-first-byte failure
    held --> usage_unknown: SSE cancel, mid-stream drop, timeout, or missing usage
    held --> usage_unknown: Startup sweep recovers interrupted process with active attempt
    held --> released: Startup sweep finds zero dispatched attempts
    usage_unknown --> settled: Late usage recovered before grace period expires
    usage_unknown --> provisional: Grace period expires (estimate delivered + tail allowance)
    provisional --> reconciled: Late multi-attempt AllocateRounded adjustment or admin resolve
    released --> reconciled: Audit detects unrecorded provider completion
    settled --> [*]: Terminal state (cost_unknown=1 preserved when pricing_known=0)
    reconciled --> [*]: Terminal state (verified via jevctl ledger verify drifts=0)
```

---

## 5. Key Architectural Decisions & Tradeoffs

| ID | Choice Made | Alternative Rejected | Explicit Cost / Tradeoff Accepted |
|---|---|---|---|
| **D1–D2** | Embed unmodified Bifrost `transports/v2.6.0` with in-process Gate + Attempt Guard hooks | Reverse proxy outside gateway or full custom provider matrix | Coupled to pinned Bifrost hook ordering (verified via `internal/gateway` semantics probes); proxy alone cannot enforce per-attempt fallback budget invariants. |
| **D3–D5** | Self-owned SQLite WAL two-phase worst-case reserve ledger + `usage_unknown -> provisional -> reconciled` state machine | Post-hoc provider log billing or trusting client usage | Rejects borderline requests when worst-case $W$ exceeds remaining balance (prioritizes zero-overdraft safety over peak utilization); single-writer lock limits concurrency-10 write tail latency (`auth+admit` p95 `15–150 ms`). |
| **D6–D7** | Classifier-only Jev (`probabilities[choice]` threshold `>= 0.6` + complexity threshold + capability floor, never upgrading above desired tier except for capability compliance) | Allowing router/LLM to override user cost ceiling arbitrarily | Requires empirical threshold calibration on target traffic (default `complexity >= 3` proved uncalibrated on real `jev-1.14.0` scores `[0, 2.96]`). |
| **D8–D10** | Same-origin embedded static console (`CSP` + text-only DOM rendering), masked-only secrets, and `disable_content_logging=true` | Session cookies + third-party SPA + storing raw prompts | Eliminates prompt-leak surface; admin debugging relies on structured routing/attempt metadata rather than raw prompt replay. |
| **D11–D13** | Single-process container / hermetic local deployment + explicit graceful shutdown deadline (`20s + 5s < 30s` stop timeout) | Premature microservices / Kubernetes / unverified free-tier cloud DBs | Horizontal multi-node scaling requires swapping `internal/store` from SQLite WAL to PostgreSQL row locks (`SELECT ... FOR UPDATE`). |
