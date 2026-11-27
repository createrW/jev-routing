-- jev.db 初始 schema（KTD2、KTD5、KTD6、KTD22）。
-- 约定：时间列为 UTC 毫秒时间戳（INTEGER）；金额列为 micro-USD 整数（*_micros）；用量列为 token 数（*_tokens）；
-- 凭证只保存 Bifrost VK 的 id、前缀与 sha256（key_*），从不保存明文（R1）。
-- 已应用的迁移不得修改；新增结构使用新的迁移文件。

CREATE TABLE departments (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  active      INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
) STRICT;

-- principals 由运行时配置同步；从配置中移除时标为 inactive，永不删除（KTD22）。
CREATE TABLE principals (
  id             TEXT PRIMARY KEY,
  name           TEXT NOT NULL,
  role           TEXT NOT NULL CHECK (role IN ('engineer', 'manager', 'ops', 'finance', 'admin')),
  department_id  TEXT REFERENCES departments(id),
  active         INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
) STRICT;

CREATE TABLE applications (
  id                TEXT PRIMARY KEY,
  applicant_id      TEXT NOT NULL REFERENCES principals(id),
  department_id     TEXT NOT NULL REFERENCES departments(id),
  models_json       TEXT NOT NULL CHECK (json_valid(models_json) AND json_type(models_json) = 'array'),
  budget_micros     INTEGER NOT NULL CHECK (budget_micros > 0),
  validity_seconds  INTEGER NOT NULL CHECK (validity_seconds > 0),
  budget_policy     TEXT NOT NULL CHECK (budget_policy IN ('downgrade', 'reject')),
  reason            TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 2000),
  status            TEXT NOT NULL CHECK (status IN ('pending', 'approved', 'rejected', 'cancelled')),
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL
) STRICT;
CREATE INDEX applications_by_department ON applications (department_id, status, created_at);
CREATE INDEX applications_by_applicant ON applications (applicant_id, created_at);

-- 每个申请至多一次审批决定：重复审批由 UNIQUE 拒绝（R4）。
CREATE TABLE approvals (
  id              TEXT PRIMARY KEY,
  application_id  TEXT NOT NULL UNIQUE REFERENCES applications(id),
  approver_id     TEXT NOT NULL REFERENCES principals(id),
  decision        TEXT NOT NULL CHECK (decision IN ('approved', 'rejected')),
  comment         TEXT CHECK (comment IS NULL OR length(comment) <= 2000),
  decided_at      INTEGER NOT NULL
) STRICT;

-- 每个申请至多一个 grant：重复签发由 UNIQUE 拒绝（R5）。
CREATE TABLE grants (
  id                       TEXT PRIMARY KEY,
  application_id           TEXT NOT NULL UNIQUE REFERENCES applications(id),
  principal_id             TEXT NOT NULL REFERENCES principals(id),
  department_id            TEXT NOT NULL REFERENCES departments(id),
  models_json              TEXT NOT NULL CHECK (json_valid(models_json) AND json_type(models_json) = 'array'),
  budget_policy            TEXT NOT NULL CHECK (budget_policy IN ('downgrade', 'reject')),
  allow_strategy_override  INTEGER NOT NULL DEFAULT 0 CHECK (allow_strategy_override IN (0, 1)),
  status                   TEXT NOT NULL CHECK (status IN ('issuing', 'active', 'revoked', 'expired')),
  expires_at               INTEGER NOT NULL,
  vk_name                  TEXT NOT NULL UNIQUE,
  vk_id                    TEXT UNIQUE,
  key_prefix               TEXT,
  key_sha256               TEXT UNIQUE,
  reveal_state             TEXT NOT NULL DEFAULT 'unrevealed' CHECK (reveal_state IN ('unrevealed', 'revealing', 'revealed')),
  reveal_claimed_at        INTEGER,
  revealed_at              INTEGER,
  revoked_at               INTEGER,
  revoked_by_kind          TEXT CHECK (revoked_by_kind IS NULL OR revoked_by_kind IN ('principal', 'robot', 'system')),
  revoked_by_id            TEXT,
  revoke_reason            TEXT,
  created_at               INTEGER NOT NULL,
  updated_at               INTEGER NOT NULL,
  CHECK (status <> 'active' OR (vk_id IS NOT NULL AND key_sha256 IS NOT NULL)),
  CHECK (reveal_state <> 'revealing' OR reveal_claimed_at IS NOT NULL)
) STRICT;
CREATE INDEX grants_by_principal ON grants (principal_id, created_at);
CREATE INDEX grants_by_status ON grants (status, expires_at);

-- 机器人 outbox：每个 grant 至多一条签发与一条撤销任务（KTD12）。
CREATE TABLE outbox (
  id               TEXT PRIMARY KEY,
  kind             TEXT NOT NULL CHECK (kind IN ('issue_vk', 'revoke_vk')),
  grant_id         TEXT NOT NULL REFERENCES grants(id),
  status           TEXT NOT NULL CHECK (status IN ('pending', 'done')),
  attempts         INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at  INTEGER NOT NULL,
  last_error       TEXT,
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL,
  UNIQUE (kind, grant_id)
) STRICT;
CREATE INDEX outbox_due ON outbox (status, next_attempt_at);

-- 预算账户。不变量（KTD5）：settled − excess + held ≤ limit（limit 为 NULL 表示不限）。
-- excess 只累计已记录的 overrun 与正向调整，使照实入账的超支不违反约束；准入条件更严格（见 internal/ledger）。
CREATE TABLE budget_accounts (
  id              TEXT PRIMARY KEY,
  owner_kind      TEXT NOT NULL CHECK (owner_kind IN ('grant', 'department')),
  owner_id        TEXT NOT NULL,
  limit_micros    INTEGER CHECK (limit_micros IS NULL OR limit_micros >= 0),
  held_micros     INTEGER NOT NULL DEFAULT 0 CHECK (held_micros >= 0),
  settled_micros  INTEGER NOT NULL DEFAULT 0 CHECK (settled_micros >= 0),
  excess_micros   INTEGER NOT NULL DEFAULT 0 CHECK (excess_micros >= 0),
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  UNIQUE (owner_kind, owner_id),
  CHECK (limit_micros IS NULL OR settled_micros - excess_micros + held_micros <= limit_micros)
) STRICT;

-- 一次推理请求的预留；id 即服务端 jev_request_id。route_json 保存已批准链与准入时的价格快照。
CREATE TABLE reservations (
  id                     TEXT PRIMARY KEY,
  grant_id               TEXT NOT NULL REFERENCES grants(id),
  department_id          TEXT NOT NULL,
  accounts_json          TEXT NOT NULL CHECK (json_valid(accounts_json)),
  state                  TEXT NOT NULL CHECK (state IN ('held', 'settled', 'released', 'usage_unknown', 'provisional', 'reconciled')),
  reserve_micros         INTEGER NOT NULL CHECK (reserve_micros >= 0),
  settled_micros         INTEGER NOT NULL DEFAULT 0,
  route_json             TEXT NOT NULL CHECK (json_valid(route_json)),
  prompt_tokens_est      INTEGER NOT NULL CHECK (prompt_tokens_est >= 0),
  max_output_tokens      INTEGER NOT NULL CHECK (max_output_tokens >= 0),
  tail_allowance_tokens  INTEGER NOT NULL CHECK (tail_allowance_tokens >= 0),
  created_at             INTEGER NOT NULL,
  finalized_at           INTEGER,
  updated_at             INTEGER NOT NULL
) STRICT;
CREATE INDEX reservations_by_state ON reservations (state, created_at);
CREATE INDEX reservations_by_grant ON reservations (grant_id, created_at);

-- 费用的单位是 attempt（KTD6）。attempt 行在请求真正发出之前写入（Attempt Guard）。
CREATE TABLE attempts (
  reservation_id               TEXT NOT NULL REFERENCES reservations(id),
  attempt_no                   INTEGER NOT NULL CHECK (attempt_no >= 0),
  model                        TEXT NOT NULL,
  dispatched_at                INTEGER NOT NULL,
  completed_at                 INTEGER,
  usage_state                  TEXT NOT NULL DEFAULT 'pending' CHECK (usage_state IN ('pending', 'reported', 'none_definitive', 'ambiguous')),
  outcome                      TEXT,
  status_code                  INTEGER,
  error_code                   TEXT,
  prompt_tokens                INTEGER CHECK (prompt_tokens IS NULL OR prompt_tokens >= 0),
  completion_tokens            INTEGER CHECK (completion_tokens IS NULL OR completion_tokens >= 0),
  cost_micros                  INTEGER CHECK (cost_micros IS NULL OR cost_micros >= 0),
  usage_estimated              INTEGER NOT NULL DEFAULT 0 CHECK (usage_estimated IN (0, 1)),
  delivered_output_tokens_est  INTEGER CHECK (delivered_output_tokens_est IS NULL OR delivered_output_tokens_est >= 0),
  first_content_at             INTEGER,
  PRIMARY KEY (reservation_id, attempt_no)
) STRICT;

CREATE TABLE reconciliation_items (
  id                TEXT PRIMARY KEY,
  reservation_id    TEXT REFERENCES reservations(id),
  attempt_no        INTEGER,
  kind              TEXT NOT NULL CHECK (kind IN ('usage_unknown', 'cost_mismatch', 'evidence_mismatch')),
  reason            TEXT NOT NULL,
  status            TEXT NOT NULL CHECK (status IN ('open', 'resolved')),
  resolution        TEXT CHECK (resolution IS NULL OR resolution IN ('accepted', 'adjusted', 'late_usage', 'settled')),
  details_json      TEXT CHECK (details_json IS NULL OR json_valid(details_json)),
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL,
  resolved_at       INTEGER,
  resolved_by_kind  TEXT CHECK (resolved_by_kind IS NULL OR resolved_by_kind IN ('principal', 'robot', 'system')),
  resolved_by_id    TEXT,
  CHECK (status <> 'resolved' OR (resolution IS NOT NULL AND resolved_at IS NOT NULL))
) STRICT;
CREATE INDEX reconciliation_items_open ON reconciliation_items (status, created_at);
CREATE INDEX reconciliation_items_by_reservation ON reconciliation_items (reservation_id);

-- 账本分录只追加（KTD22）。账户余额 = 对应分录增量之和（jevctl ledger verify）。
-- 幂等键：res:<id>:a<attempt_no>:<kind>[:<account>] 或 res:<id>:<kind>[:<account>]（KTD6）。
CREATE TABLE ledger_entries (
  id                      INTEGER PRIMARY KEY AUTOINCREMENT,
  idem_key                TEXT NOT NULL UNIQUE,
  account_id              TEXT NOT NULL REFERENCES budget_accounts(id),
  reservation_id          TEXT REFERENCES reservations(id),
  attempt_no              INTEGER,
  kind                    TEXT NOT NULL CHECK (kind IN ('hold', 'release', 'settle', 'provisional', 'overrun', 'adjust')),
  amount_micros           INTEGER NOT NULL,
  held_delta_micros       INTEGER NOT NULL DEFAULT 0,
  settled_delta_micros    INTEGER NOT NULL DEFAULT 0,
  excess_delta_micros     INTEGER NOT NULL DEFAULT 0,
  actor_kind              TEXT NOT NULL CHECK (actor_kind IN ('principal', 'robot', 'system')),
  actor_id                TEXT NOT NULL CHECK (length(actor_id) > 0),
  reason                  TEXT,
  reconciliation_item_id  TEXT REFERENCES reconciliation_items(id),
  department_id           TEXT NOT NULL,
  grant_id                TEXT,
  model                   TEXT,
  created_at              INTEGER NOT NULL,
  CHECK (kind <> 'adjust' OR (reason IS NOT NULL AND length(reason) > 0 AND reconciliation_item_id IS NOT NULL))
) STRICT;
CREATE INDEX ledger_entries_by_account ON ledger_entries (account_id);
CREATE INDEX ledger_entries_by_reservation ON ledger_entries (reservation_id);
CREATE INDEX ledger_entries_by_department ON ledger_entries (department_id, created_at);

-- 请求追踪：只存元数据、长度与估算，不存 prompt 或输出原文（KTD13、KTD20）。
CREATE TABLE request_traces (
  jev_request_id       TEXT PRIMARY KEY,
  grant_id             TEXT REFERENCES grants(id),
  principal_id         TEXT,
  department_id        TEXT,
  received_at          INTEGER NOT NULL,
  endpoint             TEXT NOT NULL,
  stream               INTEGER NOT NULL CHECK (stream IN (0, 1)),
  requested_model      TEXT,
  strategy             TEXT,
  route_source         TEXT,
  route_reason         TEXT,
  desired_tier         TEXT,
  target_model         TEXT,
  fallbacks_json       TEXT CHECK (fallbacks_json IS NULL OR json_valid(fallbacks_json)),
  candidates_json      TEXT CHECK (candidates_json IS NULL OR json_valid(candidates_json)),
  jev_json             TEXT CHECK (jev_json IS NULL OR json_valid(jev_json)),
  jev_content_sent     INTEGER NOT NULL DEFAULT 0 CHECK (jev_content_sent IN (0, 1)),
  jev_chars_sent       INTEGER,
  routing_cost_micros  INTEGER NOT NULL DEFAULT 0,
  reserve_micros       INTEGER,
  prompt_bytes         INTEGER,
  prompt_tokens_est    INTEGER,
  max_output_tokens    INTEGER,
  decision             TEXT NOT NULL CHECK (decision IN ('admitted', 'rejected')),
  reject_status        INTEGER,
  reject_code          TEXT,
  served_model         TEXT,
  attempts_count       INTEGER,
  latency_ms           INTEGER,
  ttft_ms              INTEGER,
  cost_micros          INTEGER,
  settlement_state     TEXT,
  bifrost_request_id   TEXT,
  content_logged       INTEGER NOT NULL DEFAULT 0 CHECK (content_logged IN (0, 1)),
  completed_at         INTEGER
) STRICT;
CREATE INDEX request_traces_by_grant ON request_traces (grant_id, received_at);
CREATE INDEX request_traces_by_department ON request_traces (department_id, received_at);
CREATE INDEX request_traces_by_time ON request_traces (received_at);

-- 通用 Idempotency-Key 存储（加固阶段启用，KTD11）。
CREATE TABLE idempotency_keys (
  principal_id         TEXT NOT NULL,
  route                TEXT NOT NULL,
  idem_key             TEXT NOT NULL,
  request_fingerprint  TEXT NOT NULL,
  state                TEXT NOT NULL CHECK (state IN ('processing', 'done')),
  response_status      INTEGER,
  response_body        BLOB,
  created_at           INTEGER NOT NULL,
  updated_at           INTEGER NOT NULL,
  PRIMARY KEY (principal_id, route, idem_key)
) STRICT;

-- 审计只追加（KTD22）；严禁写入 Key 明文或哈希、prompt、Bifrost admin 凭证。
CREATE TABLE audit_log (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  at              INTEGER NOT NULL,
  actor_kind      TEXT NOT NULL CHECK (actor_kind IN ('principal', 'robot', 'system')),
  actor_id        TEXT NOT NULL CHECK (length(actor_id) > 0),
  action          TEXT NOT NULL,
  object_type     TEXT NOT NULL,
  object_id       TEXT NOT NULL,
  result          TEXT NOT NULL CHECK (result IN ('ok', 'denied', 'failed')),
  before_state    TEXT,
  after_state     TEXT,
  reason          TEXT,
  jev_request_id  TEXT,
  details_json    TEXT CHECK (details_json IS NULL OR json_valid(details_json))
) STRICT;
CREATE INDEX audit_log_by_object ON audit_log (object_type, object_id, at);
CREATE INDEX audit_log_by_time ON audit_log (at);

-- 只追加约束。
CREATE TRIGGER ledger_entries_no_update BEFORE UPDATE ON ledger_entries
BEGIN SELECT RAISE(ABORT, 'ledger_entries is append-only'); END;
CREATE TRIGGER ledger_entries_no_delete BEFORE DELETE ON ledger_entries
BEGIN SELECT RAISE(ABORT, 'ledger_entries is append-only'); END;
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit_log is append-only'); END;
CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit_log is append-only'); END;

-- actor_kind=principal 时 actor_id 必须引用 principals（其他 actor 不要求）。
CREATE TRIGGER audit_log_principal_actor BEFORE INSERT ON audit_log
WHEN NEW.actor_kind = 'principal' AND NOT EXISTS (SELECT 1 FROM principals WHERE id = NEW.actor_id)
BEGIN SELECT RAISE(ABORT, 'audit_log actor_id must reference principals when actor_kind=principal'); END;
CREATE TRIGGER ledger_entries_principal_actor BEFORE INSERT ON ledger_entries
WHEN NEW.actor_kind = 'principal' AND NOT EXISTS (SELECT 1 FROM principals WHERE id = NEW.actor_id)
BEGIN SELECT RAISE(ABORT, 'ledger_entries actor_id must reference principals when actor_kind=principal'); END;
