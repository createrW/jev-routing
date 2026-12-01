-- jev:foreign-keys-off
-- 0006：每用户 BYOK 连接、网关 token 撤销与签发、未知单价追踪与分阶段耗时记录。
--
-- 因需放宽 grants.kind 与 grants.department_id 约束（允许 kind='byok' 及无部门用户绑定内部账本 grant），
-- 首行声明 jev:foreign-keys-off，按建新表 -> 拷贝 -> 删旧表 -> 改名流程执行，并在提交前通过 foreign_key_check。

-- 1. 网关 token 撤销与签发（支持环境变量预置 token 撤销与动态签发/轮换）。
CREATE TABLE gateway_token_revocations (
  token_sha256  TEXT PRIMARY KEY,
  principal_id  TEXT NOT NULL REFERENCES principals(id),
  revoked_at    INTEGER NOT NULL,
  revoked_by    TEXT NOT NULL,
  reason        TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 500)
) STRICT;
CREATE INDEX gateway_token_revocations_by_principal ON gateway_token_revocations (principal_id, revoked_at);

CREATE TABLE issued_gateway_tokens (
  id            TEXT PRIMARY KEY,
  principal_id  TEXT NOT NULL REFERENCES principals(id),
  token_prefix  TEXT NOT NULL,
  token_sha256  TEXT NOT NULL UNIQUE,
  status        TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
  created_at    INTEGER NOT NULL,
  created_by    TEXT NOT NULL,
  revoked_at    INTEGER,
  revoked_by    TEXT,
  revoke_reason TEXT CHECK (revoke_reason IS NULL OR length(revoke_reason) <= 500),
  CHECK ((status = 'active') = (revoked_at IS NULL))
) STRICT;
CREATE INDEX issued_gateway_tokens_by_principal ON issued_gateway_tokens (principal_id, status, created_at);

-- 2. 每用户 BYOK 上游连接（密文存储，凭据带 AAD 绑定 principal_id + connection_id + kind）。
CREATE TABLE user_connections (
  id                       TEXT PRIMARY KEY,
  principal_id             TEXT NOT NULL REFERENCES principals(id),
  name                     TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
  kind                     TEXT NOT NULL CHECK (kind IN ('anthropic', 'self_hosted')),
  protocol                 TEXT NOT NULL CHECK (protocol IN ('anthropic_messages', 'openai_chat_completions')),
  base_url                 TEXT NOT NULL,
  secret_ciphertext        BLOB NOT NULL,
  secret_nonce             BLOB NOT NULL,
  secret_key_id            TEXT NOT NULL DEFAULT 'v1',
  secret_masked            TEXT NOT NULL,
  models_json              TEXT NOT NULL CHECK (json_valid(models_json) AND json_type(models_json) = 'array'),
  model_tiers_json         TEXT NOT NULL CHECK (json_valid(model_tiers_json) AND json_type(model_tiers_json) = 'object'),
  supports_json            TEXT NOT NULL CHECK (json_valid(supports_json) AND json_type(supports_json) = 'object'),
  context_window           INTEGER NOT NULL CHECK (context_window > 0),
  max_output_tokens        INTEGER NOT NULL CHECK (max_output_tokens > 0),
  pricing_known            INTEGER NOT NULL CHECK (pricing_known IN (0, 1)),
  input_micro_usd_per_mtok INTEGER CHECK (input_micro_usd_per_mtok IS NULL OR input_micro_usd_per_mtok >= 0),
  output_micro_usd_per_mtok INTEGER CHECK (output_micro_usd_per_mtok IS NULL OR output_micro_usd_per_mtok >= 0),
  allow_auto               INTEGER NOT NULL DEFAULT 1 CHECK (allow_auto IN (0, 1)),
  status                   TEXT NOT NULL CHECK (status IN ('active', 'disabled')),
  version                  INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
  created_at               INTEGER NOT NULL,
  updated_at               INTEGER NOT NULL,
  UNIQUE (principal_id, name),
  CHECK (pricing_known = 0 OR (input_micro_usd_per_mtok IS NOT NULL AND output_micro_usd_per_mtok IS NOT NULL))
) STRICT;
CREATE INDEX user_connections_by_principal ON user_connections (principal_id, status, created_at);

-- 3. 重建 grants：允许 kind='byok' 且允许 department_id 为 NULL（非部门用户的 BYOK 内部绑定 grant）。
CREATE TABLE grants_new (
  id                       TEXT PRIMARY KEY,
  kind                     TEXT NOT NULL DEFAULT 'applied' CHECK (kind IN ('default', 'applied', 'byok')),
  application_id           TEXT UNIQUE REFERENCES applications(id),
  approval_request_id      TEXT UNIQUE REFERENCES approval_requests(id),
  rotated_from             TEXT REFERENCES grants(id),
  principal_id             TEXT NOT NULL REFERENCES principals(id),
  department_id            TEXT REFERENCES departments(id),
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
  CHECK (kind = 'byok' OR department_id IS NOT NULL),
  CHECK (kind = 'byok' OR status <> 'active' OR (vk_id IS NOT NULL AND key_sha256 IS NOT NULL)),
  CHECK (reveal_state <> 'revealing' OR reveal_claimed_at IS NOT NULL),
  CHECK (kind IN ('default', 'byok') OR application_id IS NOT NULL OR approval_request_id IS NOT NULL OR rotated_from IS NOT NULL)
) STRICT;
INSERT INTO grants_new (id, kind, application_id, approval_request_id, rotated_from, principal_id, department_id, models_json, budget_policy,
  allow_strategy_override, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, reveal_state, reveal_claimed_at, revealed_at,
  revoked_at, revoked_by_kind, revoked_by_id, revoke_reason, created_at, updated_at)
SELECT id, kind, application_id, approval_request_id, rotated_from, principal_id, department_id, models_json, budget_policy,
  allow_strategy_override, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, reveal_state, reveal_claimed_at, revealed_at,
  revoked_at, revoked_by_kind, revoked_by_id, revoke_reason, created_at, updated_at
FROM grants;
DROP TABLE grants;
ALTER TABLE grants_new RENAME TO grants;
CREATE INDEX grants_by_principal ON grants (principal_id, created_at);
CREATE INDEX grants_by_status ON grants (status, expires_at);
CREATE UNIQUE INDEX grants_one_live_default ON grants (principal_id) WHERE kind = 'default' AND status IN ('issuing', 'active');
CREATE UNIQUE INDEX grants_one_byok ON grants (principal_id) WHERE kind = 'byok';

-- 4. 扩展 attempts 与 request_traces：记录连接 ID、价格是否已知与分阶段耗时。
ALTER TABLE attempts ADD COLUMN connection_id TEXT REFERENCES user_connections(id);
ALTER TABLE attempts ADD COLUMN pricing_known INTEGER NOT NULL DEFAULT 1 CHECK (pricing_known IN (0, 1));
ALTER TABLE request_traces ADD COLUMN connection_id TEXT;
ALTER TABLE request_traces ADD COLUMN cost_unknown INTEGER NOT NULL DEFAULT 0 CHECK (cost_unknown IN (0, 1));
ALTER TABLE request_traces ADD COLUMN stage_timings_json TEXT CHECK (stage_timings_json IS NULL OR json_valid(stage_timings_json));
