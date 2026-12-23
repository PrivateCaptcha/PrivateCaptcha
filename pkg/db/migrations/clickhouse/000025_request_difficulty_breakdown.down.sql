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

ALTER TABLE privatecaptcha.request_logs_1h
    DROP COLUMN IF EXISTS avg_difficulty_base,
    DROP COLUMN IF EXISTS avg_difficulty_property,
    DROP COLUMN IF EXISTS avg_difficulty_user,
    DROP COLUMN IF EXISTS avg_difficulty_fingerprint;

ALTER TABLE privatecaptcha.request_logs_5m
    DROP COLUMN IF EXISTS avg_difficulty_base,
    DROP COLUMN IF EXISTS avg_difficulty_property,
    DROP COLUMN IF EXISTS avg_difficulty_user,
    DROP COLUMN IF EXISTS avg_difficulty_fingerprint;

ALTER TABLE privatecaptcha.request_logs
    DROP COLUMN IF EXISTS difficulty_base,
    DROP COLUMN IF EXISTS difficulty_property,
    DROP COLUMN IF EXISTS difficulty_user,
    DROP COLUMN IF EXISTS difficulty_fingerprint;
