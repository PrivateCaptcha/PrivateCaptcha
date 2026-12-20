ALTER TABLE privatecaptcha.request_logs_5m_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfFiveMinute(timestamp) AS timestamp,
    count() AS count
FROM privatecaptcha.request_logs
GROUP BY user_id, org_id, property_id, timestamp;

ALTER TABLE privatecaptcha.request_logs_1h_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfHour(timestamp) AS timestamp,
    sum(count) AS count
FROM privatecaptcha.request_logs_5m
GROUP BY user_id, org_id, property_id, timestamp;

ALTER TABLE privatecaptcha.request_logs_1h DROP COLUMN IF EXISTS avg_difficulty;
ALTER TABLE privatecaptcha.request_logs_5m DROP COLUMN IF EXISTS avg_difficulty;
ALTER TABLE privatecaptcha.request_logs DROP COLUMN IF EXISTS difficulty;
