-- Replace 12345 with the property ID. Times are UTC. Daily and snapshot rows are context, not hourly attribution.
-- Requires migration 25. Base includes rules, property includes verification imbalance, user includes amplification.
-- Difficulty is the sum of the four unrounded averages. Buckets without measurements show NULL.
-- Hour: req/try is raw. dev applies +10 smoothing to hourly totals instead of each server's two live 5-minute buckets.
-- Rules: only the last recorded positive ID per request. Both built-in detection rules use ID 0.
-- Expires: property totals by expiration date. UA flags count Bot devices or an empty OS, not confirmed rule hits.
-- FP now: top 10 fingerprints by share of the property's retained, unfinalized puzzles with a fingerprint.
-- T/Y/3d = today / yesterday / distinct across the previous 3 days by UTC issuance, across all properties.
-- 97 networks means >96. Score estimates FingerprintDifficulty now, before cache limits or live network updates.
WITH
    12345 AS pid,
    now('UTC') AS t,
    toDate(t) AS d,
    toStartOfHour(t) AS stop,
    stop - INTERVAL 24 HOUR AS start,
    (cnt, value) -> if(cnt > 0 AND isFinite(value), round(value, 2), NULL) AS measured,
    hours AS
    (
        SELECT start + toIntervalHour(number) AS ts FROM numbers(24)
    ),
    requests AS
    (
        SELECT timestamp AS ts, sum(count) AS n,
               avgMerge(avg_difficulty_base) AS base, avgMerge(avg_difficulty_property) AS prop,
               avgMerge(avg_difficulty_user) AS usr, avgMerge(avg_difficulty_fingerprint) AS hist
        FROM privatecaptcha.request_logs_1h
        WHERE property_id = pid AND timestamp >= start AND timestamp < stop
        GROUP BY ts
    ),
    verifies AS
    (
        SELECT timestamp AS ts, sum(success_count) AS ok, sum(failure_count) AS failed,
               sumMapMerge(status_counts) AS codes,
               arraySum((k, v) -> if(k IN (7, 12), v, 0), codes.1, codes.2) AS excluded,
               ok + failed - excluded AS attempts
        FROM privatecaptcha.verify_logs_1h
        WHERE property_id = pid AND timestamp >= start AND timestamp < stop
        GROUP BY ts
    ),
    hourly AS
    (
        SELECT ts, n, base, prop, usr, hist, attempts, failed - excluded AS eligible_failed, excluded,
               (n + 10.) / (attempts + 10.) AS smoothed_ratio,
               least(8., greatest(smoothed_ratio, 1. / smoothed_ratio)) - 1 AS dev
        FROM hours
        LEFT JOIN requests USING (ts)
        LEFT JOIN verifies USING (ts)
    ),
    rules AS
    (
        SELECT timestamp AS ts, sum(count) AS hits, sumMap([rule_id], [count]) AS by_id
        FROM privatecaptcha.rules_logs_1d
        WHERE property_id = pid AND timestamp >= toStartOfDay(start) AND timestamp < t AND rule_id > 0
        GROUP BY ts
    ),
    -- Recent outcomes retain the fingerprint, but only the expiration date survives.
    puzzles AS
    (
        SELECT expires_on, puzzle_id, maxMerge(fingerprint) AS fp,
               maxMerge(ip_family) AS family, maxMerge(ip_prefix) AS prefix,
               maxMerge(device) = 'Bot' OR empty(maxMerge(os)) AS ua_flag
        FROM privatecaptcha.puzzle_outcomes_recent
        WHERE property_id = pid AND expires_on BETWEEN toDate(start) AND d + 2
        GROUP BY expires_on, puzzle_id
        HAVING maxMerge(issued) = 1
    ),
    network_sources AS
    (
        SELECT expires_on, 'recent' AS source, count() AS issued, countIf(family IN (4, 6)) AS known,
               uniqExactIf(family, prefix, family IN (4, 6)) AS nets,
               uniqExactIf(fp, fp != 0) AS fps, countIf(ua_flag) AS flags
        FROM puzzles GROUP BY expires_on
        UNION ALL
        SELECT expires_on, 'final', issued, known, nets, NULL, flags
        FROM
        (
            SELECT expires_on, sum(issued_puzzles) AS issued,
                   sumIf(issued_puzzles, device = 'Bot' OR empty(os)) AS flags
            FROM privatecaptcha.puzzle_stats_user_agent_daily
            WHERE property_id = pid AND expires_on BETWEEN toDate(start) AND d
            GROUP BY expires_on
        ) AS ua
        LEFT JOIN
        (
            SELECT expires_on, sum(issued_puzzles) AS known, uniqExact(ip_family, ip_prefix) AS nets
            FROM privatecaptcha.puzzle_stats_ip_daily
            WHERE property_id = pid AND expires_on BETWEEN toDate(start) AND d AND ip_family IN (4, 6)
            GROUP BY expires_on
        ) AS ips USING (expires_on)
    ),
    networks AS
    (
        SELECT * FROM network_sources
        ORDER BY expires_on, source = 'recent' DESC LIMIT 1 BY expires_on
    ),
    profiles AS
    (
        SELECT fp, count() AS hits, sum(count()) OVER () AS sample,
               uniqExactIf(family, prefix, family IN (4, 6)) AS local_nets
        FROM puzzles WHERE fp != 0
        GROUP BY fp ORDER BY hits DESC, fp LIMIT 10
    ),
    -- As in RetrieveFingerprintStats: merge each day before testing the eight-network threshold.
    spread AS
    (
        SELECT fingerprint AS fp,
               uniqUpToMergeIf(96)(ip_uniq, issued_on = d) AS today_nets,
               uniqUpToMergeIf(96)(ip_uniq, issued_on = d - 1) AS yesterday_nets,
               uniqUpToMergeIf(96)(ip_uniq, issued_on < d) AS history_nets,
               countIf(issued_on < d AND finalizeAggregation(ip_uniq) >= 8) AS days8,
               uniqMergeIf(property_uniq, issued_on = d) AS props,
               uniqMergeIf(property_uniq, issued_on < d) AS history_props
        FROM privatecaptcha.puzzle_stats_fingerprint_issued_daily FINAL
        WHERE issued_on BETWEEN d - 3 AND d AND fingerprint IN (SELECT fp FROM profiles)
        GROUP BY fingerprint
    ),
    scores AS
    (
        SELECT *,
               least(16., 4 * log2(greatest(1., today_nets / 2))) AS daily,
               least(16., 4 * log2(greatest(1., history_nets / 6))) AS historical,
               least(4., 0.5 * log2(greatest(1., toFloat64(props), history_props / 3))) AS sites,
               least(20., greatest(daily, historical) + days8 * daily / 16 + sites) AS score
        FROM spread
    )
SELECT scope, utc_or_fp, nullIf(n, 0) AS volume, measured(n, base + prop + usr + hist) AS difficulty,
       measured(n, base) AS effective_base, measured(n, prop) AS property_add,
       measured(n, usr) AS user_add, measured(n, hist) AS fingerprint_add,
       if(isNull(difficulty), '', bar(ifNull(difficulty, 0), 135, 255, 24)) AS chart, details
FROM
(
    SELECT 1 AS section, 'hour' AS scope, formatDateTime(ts, '%F %H:%i', 'UTC') AS utc_or_fp,
           n, base, prop, usr, hist,
           multiIf(n = 0, format('No request bucket; attempts={}', attempts),
                   ts < t - INTERVAL 24 HOUR AND attempts + excluded = 0, 'Verification bucket possibly expired',
                   format('attempts={} failed={} excluded={} req/try={} dev~{}',
                           attempts, eligible_failed, excluded, if(attempts = 0, 'n/a', toString(round(n / attempts, 2))), round(dev, 2))) AS details
    FROM hourly
    UNION ALL
    SELECT 2, '5m', formatDateTime(timestamp, '%F %H:%i', 'UTC'), sum(count),
           avgMerge(avg_difficulty_base), avgMerge(avg_difficulty_property),
           avgMerge(avg_difficulty_user), avgMerge(avg_difficulty_fingerprint), ''
    FROM privatecaptcha.request_logs_5m
    WHERE property_id = pid AND timestamp >= t - INTERVAL 1 HOUR AND timestamp < toStartOfFiveMinutes(t)
    GROUP BY timestamp
    UNION ALL
    SELECT 3, 'rules', toString(toDate(ts, 'UTC')), total, NULL, NULL, NULL, NULL,
           format('hits={} ({}%) IDs:counts={}', hits, round(100 * hits / total, 2), toString(mapFromArrays(by_id.1, by_id.2)))
    FROM
    (
        SELECT timestamp AS ts, sum(count) AS total FROM privatecaptcha.request_logs_1d
        WHERE property_id = pid AND timestamp >= toStartOfDay(start) AND timestamp < t
        GROUP BY ts HAVING total > 0
    ) AS totals
    LEFT JOIN rules USING (ts)
    UNION ALL
    SELECT 4, 'expires', toString(expires_on), issued, NULL, NULL, NULL, NULL,
           format('{}: networks={} knownIP={} fingerprints={} UAflags={} ({}%)',
                  source, nets, known, ifNull(toString(fps), 'n/a'), flags, round(100 * flags / issued, 1))
    FROM networks
    UNION ALL
    SELECT 5, 'fp now', hex(fp), hits, NULL, NULL, NULL, NULL,
           format('{}% localN={} globalN(T/Y/3d)={}/{}/{} sites(T/3d)={}/{} days8={} score~{}',
                  round(100 * hits / sample, 1), local_nets, today_nets, yesterday_nets, history_nets,
                  props, history_props, days8, if(props + history_props = 0, 'n/a', toString(round(score, 2))))
    FROM profiles LEFT JOIN scores USING (fp)
)
ORDER BY section, if(section = 5, n, 0) DESC, utc_or_fp
SETTINGS max_threads = 2, join_use_nulls = 0
FORMAT PrettyCompactMonoBlock;
