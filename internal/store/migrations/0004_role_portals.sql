-- jev:foreign-keys-off
-- 角色门户、每日额度与分级审批（计划 docs/plans/2026-11-27-003-feat-role-portals-daily-quota-plan.md，KTD13）。
--
-- 本迁移需要重建被外键引用的表（principals、grants、budget_accounts），因此在首行声明 jev:foreign-keys-off：
-- 迁移程序在专用写连接上关闭外键检查后执行，提交前运行 PRAGMA foreign_key_check 必须为空，提交后恢复外键检查。
-- 重建顺序：先删除查询 principals 的两个触发器，再“建新表 → 拷贝 → 删除旧表 → 新表改名”，最后按原定义重建触发器与索引。

-- 团队：部门下设团队（KTD14）。团队从配置同步，移除时标为 inactive，永不删除。
CREATE TABLE teams (
  id             TEXT PRIMARY KEY,
  department_id  TEXT NOT NULL REFERENCES departments(id),
  name           TEXT NOT NULL,
  active         INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
) STRICT;
CREATE INDEX teams_by_department ON teams (department_id);

-- 分级审批（KTD7）：一个申请有 1 到 3 个步骤，逐级决定；最后一步通过时在同一事务内生效（KTD8）。
CREATE TABLE approval_requests (
  id             TEXT PRIMARY KEY,
  kind           TEXT NOT NULL CHECK (kind IN ('quota_increase', 'new_key')),
  requester_id   TEXT NOT NULL REFERENCES principals(id),
  department_id  TEXT NOT NULL REFERENCES departments(id),
  team_id        TEXT REFERENCES teams(id),
  payload_json   TEXT NOT NULL CHECK (json_valid(payload_json) AND json_type(payload_json) = 'object'),
  amount_micros  INTEGER NOT NULL CHECK (amount_micros >= 0),
  reason         TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 2000),
  status         TEXT NOT NULL CHECK (status IN ('pending', 'approved', 'rejected', 'cancelled')),
  current_step   INTEGER NOT NULL DEFAULT 0 CHECK (current_step >= 0),
  total_steps    INTEGER NOT NULL CHECK (total_steps BETWEEN 1 AND 3),
  result_json    TEXT CHECK (result_json IS NULL OR json_valid(result_json)),
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  decided_at     INTEGER,
  CHECK (current_step < total_steps),
  CHECK ((status = 'pending') = (decided_at IS NULL))
) STRICT;
CREATE INDEX approval_requests_by_status ON approval_requests (status, created_at);
CREATE INDEX approval_requests_by_requester ON approval_requests (requester_id, created_at);

-- 每个步骤对应一个审批层级与范围（一级：团队；二级：部门；三级：全企业）。
-- 范围内具有该层级角色、且不是申请人的人员可以决定这一步（在应用层校验）。
CREATE TABLE approval_steps (
  request_id  TEXT NOT NULL REFERENCES approval_requests(id),
  step_no     INTEGER NOT NULL CHECK (step_no BETWEEN 0 AND 2),
  level       INTEGER NOT NULL CHECK (level IN (1, 2, 3)),
  scope_kind  TEXT NOT NULL CHECK (scope_kind IN ('team', 'department', 'enterprise')),
  scope_id    TEXT,
  decision    TEXT CHECK (decision IS NULL OR decision IN ('approved', 'rejected')),
  decided_by  TEXT REFERENCES principals(id),
  comment     TEXT CHECK (comment IS NULL OR length(comment) <= 2000),
  decided_at  INTEGER,
  PRIMARY KEY (request_id, step_no),
  CHECK ((scope_kind = 'enterprise') = (scope_id IS NULL)),
  CHECK ((decision IS NULL) = (decided_by IS NULL)),
  CHECK ((decision IS NULL) = (decided_at IS NULL)),
  CHECK (decision IS NOT 'rejected' OR (comment IS NOT NULL AND length(comment) > 0))
) STRICT;
CREATE INDEX approval_steps_by_scope ON approval_steps (scope_kind, scope_id);

-- 重建 principals：新角色取值（KTD3）、团队归属、AI 使用权的停用状态（KTD5）。
-- 旧角色映射：engineer→employee，manager→dept_head，ops→ai_admin；finance 与 admin 不变。
CREATE TABLE principals_new (
  id                TEXT PRIMARY KEY,
  name              TEXT NOT NULL,
  role              TEXT NOT NULL CHECK (role IN ('employee', 'team_lead', 'dept_head', 'executive', 'ai_admin', 'developer', 'finance', 'admin')),
  department_id     TEXT REFERENCES departments(id),
  team_id           TEXT REFERENCES teams(id),
  active            INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
  ai_suspended      INTEGER NOT NULL DEFAULT 0 CHECK (ai_suspended IN (0, 1)),
  suspended_at      INTEGER,
  suspended_by      TEXT,
  suspended_reason  TEXT CHECK (suspended_reason IS NULL OR length(suspended_reason) <= 2000),
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL,
  CHECK (team_id IS NULL OR department_id IS NOT NULL),
  CHECK (ai_suspended = 0 OR (suspended_at IS NOT NULL AND suspended_by IS NOT NULL))
) STRICT;
INSERT INTO principals_new (id, name, role, department_id, team_id, active, created_at, updated_at)
SELECT id, name,
       CASE role WHEN 'engineer' THEN 'employee' WHEN 'manager' THEN 'dept_head' WHEN 'ops' THEN 'ai_admin' ELSE role END,
       department_id, NULL, active, created_at, updated_at
FROM principals;
DROP TRIGGER audit_log_principal_actor;
DROP TRIGGER ledger_entries_principal_actor;
DROP TABLE principals;
ALTER TABLE principals_new RENAME TO principals;
CREATE TRIGGER audit_log_principal_actor BEFORE INSERT ON audit_log
WHEN NEW.actor_kind = 'principal' AND NOT EXISTS (SELECT 1 FROM principals WHERE id = NEW.actor_id)
BEGIN SELECT RAISE(ABORT, 'audit_log actor_id must reference principals when actor_kind=principal'); END;
CREATE TRIGGER ledger_entries_principal_actor BEFORE INSERT ON ledger_entries
WHEN NEW.actor_kind = 'principal' AND NOT EXISTS (SELECT 1 FROM principals WHERE id = NEW.actor_id)
BEGIN SELECT RAISE(ABORT, 'ledger_entries actor_id must reference principals when actor_kind=principal'); END;

-- 重建 grants：Key 分为默认 Key（自动开通，不来自申请）与申请所得的 Key（KTD5）。
-- application_id 可为空（v0.2 的申请保留为历史）；新申请所得的 Key 引用 approval_requests；轮换产生的 Key 记录来源。
CREATE TABLE grants_new (
  id                       TEXT PRIMARY KEY,
  kind                     TEXT NOT NULL DEFAULT 'applied' CHECK (kind IN ('default', 'applied')),
  application_id           TEXT UNIQUE REFERENCES applications(id),
  approval_request_id      TEXT UNIQUE REFERENCES approval_requests(id),
  rotated_from             TEXT REFERENCES grants(id),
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
  CHECK (reveal_state <> 'revealing' OR reveal_claimed_at IS NOT NULL),
  CHECK (kind = 'default' OR application_id IS NOT NULL OR approval_request_id IS NOT NULL OR rotated_from IS NOT NULL)
) STRICT;
INSERT INTO grants_new (id, kind, application_id, approval_request_id, rotated_from, principal_id, department_id, models_json, budget_policy,
  allow_strategy_override, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, reveal_state, reveal_claimed_at, revealed_at,
  revoked_at, revoked_by_kind, revoked_by_id, revoke_reason, created_at, updated_at)
SELECT id, 'applied', application_id, NULL, NULL, principal_id, department_id, models_json, budget_policy,
  allow_strategy_override, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, reveal_state, reveal_claimed_at, revealed_at,
  revoked_at, revoked_by_kind, revoked_by_id, revoke_reason, created_at, updated_at
FROM grants;
DROP TABLE grants;
ALTER TABLE grants_new RENAME TO grants;
CREATE INDEX grants_by_principal ON grants (principal_id, created_at);
CREATE INDEX grants_by_status ON grants (status, expires_at);
-- 每人最多一个签发中或有效的默认 Key：开通程序并发运行时由它兜底（KTD5）。
CREATE UNIQUE INDEX grants_one_live_default ON grants (principal_id) WHERE kind = 'default' AND status IN ('issuing', 'active');

-- 重建 budget_accounts：新增每人每天的额度账户（owner_kind='quota'，KTD1），带人员、日期、团队与部门快照。
-- 不变量不变：settled − excess + held ≤ limit；额度账户必须有上限。
CREATE TABLE budget_accounts_new (
  id              TEXT PRIMARY KEY,
  owner_kind      TEXT NOT NULL CHECK (owner_kind IN ('grant', 'department', 'quota')),
  owner_id        TEXT NOT NULL,
  principal_id    TEXT REFERENCES principals(id),
  quota_day       TEXT CHECK (quota_day IS NULL OR quota_day GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
  team_id         TEXT REFERENCES teams(id),
  department_id   TEXT REFERENCES departments(id),
  limit_micros    INTEGER CHECK (limit_micros IS NULL OR limit_micros >= 0),
  held_micros     INTEGER NOT NULL DEFAULT 0 CHECK (held_micros >= 0),
  settled_micros  INTEGER NOT NULL DEFAULT 0 CHECK (settled_micros >= 0),
  excess_micros   INTEGER NOT NULL DEFAULT 0 CHECK (excess_micros >= 0),
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  UNIQUE (owner_kind, owner_id),
  CHECK (limit_micros IS NULL OR settled_micros - excess_micros + held_micros <= limit_micros),
  CHECK (owner_kind <> 'quota' OR (principal_id IS NOT NULL AND quota_day IS NOT NULL AND limit_micros IS NOT NULL))
) STRICT;
INSERT INTO budget_accounts_new (id, owner_kind, owner_id, limit_micros, held_micros, settled_micros, excess_micros, created_at, updated_at)
SELECT id, owner_kind, owner_id, limit_micros, held_micros, settled_micros, excess_micros, created_at, updated_at
FROM budget_accounts;
DROP TABLE budget_accounts;
ALTER TABLE budget_accounts_new RENAME TO budget_accounts;
CREATE INDEX budget_accounts_quota_by_principal ON budget_accounts (principal_id, quota_day) WHERE owner_kind = 'quota';
CREATE INDEX budget_accounts_quota_by_team ON budget_accounts (quota_day, team_id) WHERE owner_kind = 'quota';
CREATE INDEX budget_accounts_quota_by_department ON budget_accounts (quota_day, department_id) WHERE owner_kind = 'quota';

-- 预留与追踪记录准入时的人员、团队与额度日期快照（KTD2、KTD9）。
ALTER TABLE reservations ADD COLUMN principal_id TEXT;
ALTER TABLE reservations ADD COLUMN team_id TEXT;
ALTER TABLE reservations ADD COLUMN quota_day TEXT;
ALTER TABLE request_traces ADD COLUMN team_id TEXT;
CREATE INDEX request_traces_by_principal ON request_traces (principal_id, received_at);

-- outbox 任务先认领再处理：后台循环与同步调用不会同时处理同一任务（KTD15）。
ALTER TABLE outbox ADD COLUMN claim_token TEXT;
ALTER TABLE outbox ADD COLUMN claimed_at INTEGER;

-- 临时提额（KTD4）：覆盖起止日期（企业时区的日期，含两端）内的每日额度；到期后新建的日账户不再包含它。
CREATE TABLE quota_overrides (
  id                    TEXT PRIMARY KEY,
  principal_id          TEXT NOT NULL REFERENCES principals(id),
  approval_request_id   TEXT NOT NULL UNIQUE REFERENCES approval_requests(id),
  extra_micros_per_day  INTEGER NOT NULL CHECK (extra_micros_per_day > 0),
  start_day             TEXT NOT NULL CHECK (start_day GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
  end_day               TEXT NOT NULL CHECK (end_day GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
  created_at            INTEGER NOT NULL,
  CHECK (start_day <= end_day)
) STRICT;
CREATE INDEX quota_overrides_by_principal ON quota_overrides (principal_id, end_day);

-- 问答机器人（KTD12）：会话、消息与转人工记录。消息按配置的保留天数在清扫中删除。
CREATE TABLE support_threads (
  id            TEXT PRIMARY KEY,
  principal_id  TEXT NOT NULL REFERENCES principals(id),
  status        TEXT NOT NULL CHECK (status IN ('open', 'escalated')),
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
) STRICT;
CREATE INDEX support_threads_by_principal ON support_threads (principal_id, updated_at);
CREATE INDEX support_threads_by_time ON support_threads (updated_at);

CREATE TABLE support_messages (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  thread_id   TEXT NOT NULL REFERENCES support_threads(id),
  role        TEXT NOT NULL CHECK (role IN ('user', 'bot')),
  text        TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 4000),
  intent      TEXT,
  answered    INTEGER CHECK (answered IS NULL OR answered IN (0, 1)),
  created_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX support_messages_by_thread ON support_messages (thread_id, id);
CREATE INDEX support_messages_by_time ON support_messages (created_at);

CREATE TABLE support_escalations (
  id             TEXT PRIMARY KEY,
  thread_id      TEXT NOT NULL UNIQUE REFERENCES support_threads(id),
  principal_id   TEXT NOT NULL REFERENCES principals(id),
  status         TEXT NOT NULL CHECK (status IN ('pending', 'handed_off')),
  note           TEXT CHECK (note IS NULL OR length(note) <= 2000),
  external_ref   TEXT CHECK (external_ref IS NULL OR length(external_ref) <= 200),
  created_at     INTEGER NOT NULL,
  handed_off_at  INTEGER,
  handed_off_by  TEXT REFERENCES principals(id),
  CHECK ((status = 'pending') = (handed_off_at IS NULL)),
  CHECK ((status = 'pending') = (handed_off_by IS NULL))
) STRICT;
CREATE INDEX support_escalations_by_status ON support_escalations (status, created_at);

-- v0.2 的单级申请接口已删除：仍在审批中的旧申请标为已取消，需要用新的申请流程重新提交（升级说明见 CHANGELOG）。
UPDATE applications SET status = 'cancelled', updated_at = CAST(strftime('%s', 'now') AS INTEGER) * 1000 WHERE status = 'pending';
