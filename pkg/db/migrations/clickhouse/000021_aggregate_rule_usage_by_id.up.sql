ALTER TABLE privatecaptcha.rules_logs_1d
    ADD COLUMN rule_id UInt32,
    MODIFY ORDER BY (user_id, org_id, property_id, timestamp, rule_id);

ALTER TABLE privatecaptcha.rules_logs_1d_mv MODIFY QUERY
SELECT
    user_id,
    org_id,
    property_id,
    toStartOfDay(timestamp) AS timestamp,
    rule_id,
    count(*) AS count
FROM privatecaptcha.request_logs
WHERE rule_id > 0
GROUP BY user_id, org_id, property_id, timestamp, rule_id;
