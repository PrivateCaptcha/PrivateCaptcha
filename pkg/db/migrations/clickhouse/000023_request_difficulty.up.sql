ALTER TABLE privatecaptcha.request_logs
    ADD COLUMN IF NOT EXISTS difficulty UInt8 DEFAULT 0;

ALTER TABLE privatecaptcha.request_logs_5m
    ADD COLUMN IF NOT EXISTS avg_difficulty AggregateFunction(avg, UInt8);

ALTER TABLE privatecaptcha.request_logs_1h
    ADD COLUMN IF NOT EXISTS avg_difficulty AggregateFunction(avg, UInt8);

ALTER TABLE privatecaptcha.request_logs_1h_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfHour(timestamp) AS timestamp,
    sum(count) AS count,
    avgMergeState(avg_difficulty) AS avg_difficulty
FROM privatecaptcha.request_logs_5m
GROUP BY user_id, org_id, property_id, timestamp;

ALTER TABLE privatecaptcha.request_logs_5m_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfFiveMinute(timestamp) AS timestamp,
    count() AS count,
    avgStateIf(difficulty, difficulty != 0) AS avg_difficulty
FROM privatecaptcha.request_logs
GROUP BY user_id, org_id, property_id, timestamp;
