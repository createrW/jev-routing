-- v0.2（schema 版本 3）的样例数据，供 migrate_v02_test.go 验证 0004 迁移。
-- 覆盖：五种旧角色与一名已停用人员；已批准、待审批、已驳回的申请；有效与已撤销的授权及其 outbox 任务；
-- 一个已结算与一个冻结中的预留（账户余额与分录一致，ledger verify 零漂移）；以人员为 actor 的审计与追踪。
INSERT INTO departments (id, name, active, created_at, updated_at) VALUES
  ('platform', '平台工程部', 1, 1000, 1000),
  ('research', '算法研究部', 1, 1000, 1000);

INSERT INTO principals (id, name, role, department_id, active, created_at, updated_at) VALUES
  ('alice', 'Alice', 'engineer', 'platform', 1, 1000, 1000),
  ('bob', 'Bob', 'manager', 'platform', 1, 1000, 1000),
  ('olivia', 'Olivia', 'ops', NULL, 1, 1000, 1000),
  ('frank', 'Frank', 'finance', NULL, 1, 1000, 1000),
  ('root', 'Root', 'admin', NULL, 1, 1000, 1000),
  ('carol', 'Carol', 'engineer', 'research', 0, 1000, 2000);

INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at, allow_strategy_override) VALUES
  ('app-approved', 'alice', 'platform', '["mockllm/cheap-mini"]', 5000000, 86400, 'downgrade', '日常开发', 'approved', 1100, 1200, 0),
  ('app-revoked', 'alice', 'platform', '["mockllm/cheap-mini","mockllm/strong-max"]', 2000000, 86400, 'reject', '评测', 'approved', 1100, 1200, 1),
  ('app-pending', 'carol', 'research', '["mockllm/cheap-mini"]', 1000000, 3600, 'downgrade', '等待审批', 'pending', 1300, 1300, 0),
  ('app-rejected', 'carol', 'research', '["mockllm/cheap-mini"]', 1000000, 3600, 'downgrade', '被驳回', 'rejected', 1300, 1400, 0);

INSERT INTO approvals (id, application_id, approver_id, decision, comment, decided_at) VALUES
  ('apv-1', 'app-approved', 'bob', 'approved', NULL, 1200),
  ('apv-2', 'app-revoked', 'bob', 'approved', NULL, 1200),
  ('apv-3', 'app-rejected', 'bob', 'rejected', '预算不足', 1400);

INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, allow_strategy_override, status, expires_at,
  vk_name, vk_id, key_prefix, key_sha256, reveal_state, revealed_at, revoked_at, revoked_by_kind, revoked_by_id, revoke_reason, created_at, updated_at) VALUES
  ('g-active', 'app-approved', 'alice', 'platform', '["mockllm/cheap-mini"]', 'downgrade', 0, 'active', 4102444800000,
   'jev-g-active', 'vk-1', 'sk-bf-abc', 'hash-active', 'revealed', 1250, NULL, NULL, NULL, NULL, 1200, 1250),
  ('g-revoked', 'app-revoked', 'alice', 'platform', '["mockllm/cheap-mini","mockllm/strong-max"]', 'reject', 1, 'revoked', 4102444800000,
   'jev-g-revoked', 'vk-2', 'sk-bf-def', 'hash-revoked', 'unrevealed', NULL, 1500, 'principal', 'olivia', '离职', 1200, 1500);

INSERT INTO outbox (id, kind, grant_id, status, attempts, next_attempt_at, last_error, created_at, updated_at) VALUES
  ('ob-1', 'issue_vk', 'g-active', 'done', 1, 1200, NULL, 1200, 1210),
  ('ob-2', 'issue_vk', 'g-revoked', 'done', 1, 1200, NULL, 1200, 1210),
  ('ob-3', 'revoke_vk', 'g-revoked', 'pending', 2, 1600, 'bifrost unavailable', 1500, 1600);

INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, held_micros, settled_micros, excess_micros, created_at, updated_at) VALUES
  ('acct-g-active', 'grant', 'g-active', 5000000, 5000, 1200, 0, 1200, 2000),
  ('acct-g-revoked', 'grant', 'g-revoked', 2000000, 0, 0, 0, 1200, 1200),
  ('acct-dept-platform', 'department', 'platform', 100000000, 5000, 1200, 0, 1000, 2000),
  ('acct-dept-research', 'department', 'research', NULL, 0, 0, 0, 1000, 1000);

INSERT INTO reservations (id, grant_id, department_id, accounts_json, state, reserve_micros, settled_micros, route_json,
  prompt_tokens_est, max_output_tokens, tail_allowance_tokens, created_at, finalized_at, updated_at) VALUES
  ('r-settled', 'g-active', 'platform', '["acct-g-active","acct-dept-platform"]', 'settled', 4000, 1200, '{}', 10, 100, 0, 1800, 1900, 1900),
  ('r-held', 'g-active', 'platform', '["acct-g-active","acct-dept-platform"]', 'held', 5000, 0, '{}', 10, 100, 0, 1950, NULL, 1950);

INSERT INTO attempts (reservation_id, attempt_no, model, dispatched_at, completed_at, usage_state, outcome, status_code, prompt_tokens, completion_tokens, cost_micros) VALUES
  ('r-settled', 0, 'mockllm/cheap-mini', 1810, 1890, 'reported', 'success', 200, 10, 20, 1200);

INSERT INTO ledger_entries (idem_key, account_id, reservation_id, attempt_no, kind, amount_micros, held_delta_micros, settled_delta_micros,
  excess_delta_micros, actor_kind, actor_id, department_id, grant_id, model, created_at) VALUES
  ('res:r-settled:hold:acct-g-active', 'acct-g-active', 'r-settled', NULL, 'hold', 4000, 4000, 0, 0, 'system', 'gateway', 'platform', 'g-active', NULL, 1800),
  ('res:r-settled:hold:acct-dept-platform', 'acct-dept-platform', 'r-settled', NULL, 'hold', 4000, 4000, 0, 0, 'system', 'gateway', 'platform', 'g-active', NULL, 1800),
  ('res:r-settled:release:acct-g-active', 'acct-g-active', 'r-settled', NULL, 'release', 4000, -4000, 0, 0, 'system', 'gateway', 'platform', 'g-active', NULL, 1900),
  ('res:r-settled:release:acct-dept-platform', 'acct-dept-platform', 'r-settled', NULL, 'release', 4000, -4000, 0, 0, 'system', 'gateway', 'platform', 'g-active', NULL, 1900),
  ('res:r-settled:a0:settle:acct-g-active', 'acct-g-active', 'r-settled', 0, 'settle', 1200, 0, 1200, 0, 'system', 'gateway', 'platform', 'g-active', 'mockllm/cheap-mini', 1900),
  ('res:r-settled:a0:settle:acct-dept-platform', 'acct-dept-platform', 'r-settled', 0, 'settle', 1200, 0, 1200, 0, 'system', 'gateway', 'platform', 'g-active', 'mockllm/cheap-mini', 1900),
  ('res:r-held:hold:acct-g-active', 'acct-g-active', 'r-held', NULL, 'hold', 5000, 5000, 0, 0, 'system', 'gateway', 'platform', 'g-active', NULL, 1950),
  ('res:r-held:hold:acct-dept-platform', 'acct-dept-platform', 'r-held', NULL, 'hold', 5000, 5000, 0, 0, 'system', 'gateway', 'platform', 'g-active', NULL, 1950);

INSERT INTO request_traces (jev_request_id, grant_id, principal_id, department_id, received_at, endpoint, stream, decision, cost_micros, settlement_state) VALUES
  ('r-settled', 'g-active', 'alice', 'platform', 1800, '/v1/chat/completions', 0, 'admitted', 1200, 'settled'),
  ('r-held', 'g-active', 'alice', 'platform', 1950, '/v1/chat/completions', 1, 'admitted', NULL, NULL);

INSERT INTO audit_log (at, actor_kind, actor_id, action, object_type, object_id, result, before_state, after_state, reason) VALUES
  (1200, 'principal', 'bob', 'application.approve', 'application', 'app-approved', 'ok', 'pending', 'approved', NULL),
  (1500, 'principal', 'olivia', 'grant.revoke', 'grant', 'g-revoked', 'ok', 'active', 'revoked', '离职');
