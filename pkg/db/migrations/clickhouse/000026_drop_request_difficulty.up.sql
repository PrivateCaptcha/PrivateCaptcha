ALTER TABLE privatecaptcha.request_logs_1h DROP COLUMN IF EXISTS avg_difficulty;
ALTER TABLE privatecaptcha.request_logs_5m DROP COLUMN IF EXISTS avg_difficulty;
ALTER TABLE privatecaptcha.request_logs DROP COLUMN IF EXISTS difficulty;
