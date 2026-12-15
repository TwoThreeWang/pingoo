-- 简化 AI 计费为按月次数配额，增加 failed 标记以准确统计有效调用次数。
ALTER TABLE ledger ADD COLUMN IF NOT EXISTS failed boolean NOT NULL DEFAULT false;
