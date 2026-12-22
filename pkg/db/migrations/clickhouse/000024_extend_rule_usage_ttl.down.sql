ALTER TABLE privatecaptcha.rules_logs_1d
    MODIFY TTL timestamp + INTERVAL 3 MONTH;
