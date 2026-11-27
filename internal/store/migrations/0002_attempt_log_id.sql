-- 记录每个 attempt 对应的 Bifrost 日志行 id（主 attempt 即 jev_request_id，fallback attempt 为 Bifrost 生成的 uuid），
-- 供追踪深链与对账逐 attempt 匹配日志（U18、U12）。
ALTER TABLE attempts ADD COLUMN bifrost_log_id TEXT;
