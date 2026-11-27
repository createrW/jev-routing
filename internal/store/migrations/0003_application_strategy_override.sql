-- 评测申请（U15）：只在 dev 模式下可以申请允许 x-jev-strategy 覆盖路由策略的 grant（KTD11、KTD16）。
-- 批准时该标志带入 grants.allow_strategy_override；非 dev 模式下控制面拒绝该字段，网关也忽略覆盖头。
ALTER TABLE applications ADD COLUMN allow_strategy_override INTEGER NOT NULL DEFAULT 0 CHECK (allow_strategy_override IN (0, 1));
