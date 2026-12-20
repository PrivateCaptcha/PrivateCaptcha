-- Issuance days cannot be converted back to expiration days
DROP VIEW IF EXISTS privatecaptcha.puzzle_stats_fingerprint_daily_mv;
DROP TABLE IF EXISTS privatecaptcha.puzzle_stats_fingerprint_issued_daily;

CREATE MATERIALIZED VIEW privatecaptcha.puzzle_stats_fingerprint_daily_mv
TO privatecaptcha.puzzle_stats_fingerprint_daily AS
SELECT
    expires_on,
    fingerprint,
    uniqState(toInt32(property_id)) AS property_uniq
FROM privatecaptcha.puzzle_stats_finalized
GROUP BY expires_on, fingerprint;
