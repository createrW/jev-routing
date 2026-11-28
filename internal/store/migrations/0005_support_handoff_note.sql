-- 0005：转人工记录的转交备注单独保存（计划 003 的 U10 修正）。
-- 0004 把 AI 管理员登记转交时的备注写进了 note，会覆盖员工转人工时写的补充说明；改为写入 handoff_note。
ALTER TABLE support_escalations ADD COLUMN handoff_note TEXT CHECK (handoff_note IS NULL OR length(handoff_note) <= 2000);
