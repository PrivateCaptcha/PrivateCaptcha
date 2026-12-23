-- Restore dual writes. Historical ip_uniq states cannot be recovered.
ALTER TABLE privatecaptcha.puzzle_stats_fingerprint_issued_daily
    ADD COLUMN IF NOT EXISTS ip_uniq AggregateFunction(uniqUpTo(96), UInt8, UInt64);

ALTER TABLE privatecaptcha.puzzle_stats_fingerprint_daily_mv MODIFY QUERY
SELECT
    toDate(timestamp, 'UTC') AS issued_on,
    fingerprint,
    uniqState(toInt32(property_id)) AS property_uniq,
    uniqUpToStateIf(96)(ip_family, ip_prefix, ip_family IN (4, 6)) AS ip_uniq,
    uniqUpToStateIf(100)(ip_family, ip_prefix, ip_family IN (4, 6)) AS ip_uniq_100
FROM privatecaptcha.request_logs
WHERE fingerprint != 0 AND puzzle_id != 0
    AND issued_on >= toDate(nowInBlock('UTC')) - 3
    AND issued_on <= toDate(nowInBlock('UTC')) + 1
GROUP BY issued_on, fingerprint;
