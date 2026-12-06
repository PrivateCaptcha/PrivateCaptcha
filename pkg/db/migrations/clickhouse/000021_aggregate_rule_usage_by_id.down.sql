ALTER TABLE privatecaptcha.rules_logs_1d_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfDay(timestamp) AS timestamp,
    count(*) AS count
FROM privatecaptcha.request_logs
WHERE rule_id > 0
GROUP BY user_id, org_id, property_id, timestamp;

ALTER TABLE privatecaptcha.rules_logs_1d
    MODIFY ORDER BY (user_id, org_id, property_id, timestamp);

ALTER TABLE privatecaptcha.rules_logs_1d DROP COLUMN rule_id;
