-- Older finalizers still drop expiration partitions, so keep the original table and let its rows expire
CREATE TABLE IF NOT EXISTS privatecaptcha.puzzle_stats_fingerprint_issued_daily
(
    issued_on Date,
    fingerprint UInt64,
    property_uniq AggregateFunction(uniq, Int32),
    -- The scorer saturates at 32 networks per day across three completed days.
    ip_uniq AggregateFunction(uniqUpTo(96), UInt8, UInt64)
)
ENGINE = AggregatingMergeTree
PARTITION BY issued_on
-- Stream groups by fingerprint and keep the read buffer small for each unmerged part
ORDER BY (fingerprint, issued_on)
TTL toDateTime(issued_on, 'UTC') + INTERVAL 4 DAY DELETE
SETTINGS index_granularity = 64;

DROP VIEW IF EXISTS privatecaptcha.puzzle_stats_fingerprint_daily_mv;

CREATE MATERIALIZED VIEW privatecaptcha.puzzle_stats_fingerprint_daily_mv
TO privatecaptcha.puzzle_stats_fingerprint_issued_daily AS
SELECT
    toDate(timestamp, 'UTC') AS issued_on,
    fingerprint,
    uniqState(toInt32(property_id)) AS property_uniq,
    uniqUpToStateIf(96)(ip_family, ip_prefix, ip_family IN (4, 6)) AS ip_uniq
FROM privatecaptcha.request_logs
WHERE fingerprint != 0 AND puzzle_id != 0
    AND issued_on >= toDate(nowInBlock('UTC')) - 3
    AND issued_on <= toDate(nowInBlock('UTC')) + 1
GROUP BY issued_on, fingerprint;
