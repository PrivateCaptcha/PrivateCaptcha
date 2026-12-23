-- Keep the legacy columns until all writers have switched to the breakdown.
ALTER TABLE privatecaptcha.request_logs
    ADD COLUMN IF NOT EXISTS difficulty_base UInt8 DEFAULT 0,
    ADD COLUMN IF NOT EXISTS difficulty_property UInt8 DEFAULT 0,
    ADD COLUMN IF NOT EXISTS difficulty_user UInt8 DEFAULT 0,
    ADD COLUMN IF NOT EXISTS difficulty_fingerprint UInt8 DEFAULT 0;

ALTER TABLE privatecaptcha.request_logs_5m
    ADD COLUMN IF NOT EXISTS avg_difficulty_base AggregateFunction(avg, UInt8),
    ADD COLUMN IF NOT EXISTS avg_difficulty_property AggregateFunction(avg, UInt8),
    ADD COLUMN IF NOT EXISTS avg_difficulty_user AggregateFunction(avg, UInt8),
    ADD COLUMN IF NOT EXISTS avg_difficulty_fingerprint AggregateFunction(avg, UInt8);

ALTER TABLE privatecaptcha.request_logs_1h
    ADD COLUMN IF NOT EXISTS avg_difficulty_base AggregateFunction(avg, UInt8),
    ADD COLUMN IF NOT EXISTS avg_difficulty_property AggregateFunction(avg, UInt8),
    ADD COLUMN IF NOT EXISTS avg_difficulty_user AggregateFunction(avg, UInt8),
    ADD COLUMN IF NOT EXISTS avg_difficulty_fingerprint AggregateFunction(avg, UInt8);

ALTER TABLE privatecaptcha.request_logs_1h_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfHour(timestamp) AS timestamp,
    sum(count) AS count,
    avgMergeState(avg_difficulty_base) AS avg_difficulty_base,
    avgMergeState(avg_difficulty_property) AS avg_difficulty_property,
    avgMergeState(avg_difficulty_user) AS avg_difficulty_user,
    avgMergeState(avg_difficulty_fingerprint) AS avg_difficulty_fingerprint
FROM privatecaptcha.request_logs_5m
GROUP BY user_id, org_id, property_id, timestamp;

-- A zero base marks an unmeasured request. All other components can legitimately be zero.
ALTER TABLE privatecaptcha.request_logs_5m_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfFiveMinute(timestamp) AS timestamp,
    count() AS count,
    avgStateIf(difficulty_base, difficulty_base != 0) AS avg_difficulty_base,
    avgStateIf(difficulty_property, difficulty_base != 0) AS avg_difficulty_property,
    avgStateIf(difficulty_user, difficulty_base != 0) AS avg_difficulty_user,
    avgStateIf(difficulty_fingerprint, difficulty_base != 0) AS avg_difficulty_fingerprint
FROM privatecaptcha.request_logs
GROUP BY user_id, org_id, property_id, timestamp;
