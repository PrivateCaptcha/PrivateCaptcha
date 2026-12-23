ALTER TABLE privatecaptcha.request_logs
    ADD COLUMN IF NOT EXISTS difficulty UInt8 DEFAULT 0;

ALTER TABLE privatecaptcha.request_logs_5m
    ADD COLUMN IF NOT EXISTS avg_difficulty AggregateFunction(avg, UInt8);

ALTER TABLE privatecaptcha.request_logs_1h
    ADD COLUMN IF NOT EXISTS avg_difficulty AggregateFunction(avg, UInt8);
