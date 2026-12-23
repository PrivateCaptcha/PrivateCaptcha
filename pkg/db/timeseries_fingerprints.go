package db

import (
	"context"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
)

const fingerprintPrefixOverflow = difficulty.FingerprintDailyPrefixCap + 1

// uniqUpTo(N) reports N+1 for any larger count, so it cannot distinguish higher thresholds.
func validFingerprintQuery(ctx context.Context, q common.FingerprintQueryParams) bool {
	if q.Limit <= 0 || q.Limit > difficulty.MaxFingerprintSnapshotSize ||
		q.SuspiciousPrefixes <= difficulty.FingerprintPrefixAllowance || q.SuspiciousPrefixes > fingerprintPrefixOverflow {
		slog.ErrorContext(ctx, "Invalid fingerprint stats query", "limit", q.Limit,
			"suspicious_prefixes", q.SuspiciousPrefixes, common.ErrAttr(ErrInvalidInput))
		return false
	}
	return true
}

func (ts *TimeSeriesDB) RetrieveFingerprintStats(ctx context.Context, now time.Time, q common.FingerprintQueryParams) (map[common.TFingerprint]common.FingerprintStats, error) {
	if !ts.IsAvailable() {
		slog.ErrorContext(ctx, "Cannot retrieve fingerprint stats", common.ErrAttr(ErrMaintenance))
		return nil, ErrMaintenance
	}
	if ts.Clickhouse == nil {
		slog.ErrorContext(ctx, "Cannot retrieve fingerprint stats", common.ErrAttr(ErrClickHouseNotConfigured))
		return nil, ErrClickHouseNotConfigured
	}
	if !validFingerprintQuery(ctx, q) {
		return nil, ErrInvalidInput
	}

	// FINAL gives one count per fingerprint and day. With two observed days, the upper median uses the larger count.
	// Group in table order so ClickHouse can release finished groups instead of holding all profiles in memory.
	// ClickHouse 26.1 treats native parameters named "limit" and "offset" as settings
	const query = `
WITH {today:Date} AS d,
    {days:UInt32} AS history_days,
    {prefix_allowance:UInt32} AS allowed_prefixes,
    {property_allowance:UInt32} AS allowed_properties,
    {prefix_cap:UInt32} AS prefix_cap,
    {property_cap:UInt32} AS property_cap,
    finalizeAggregation(ip_uniq_100) AS network_count
SELECT fingerprint,
    toUInt32(maxIf(network_count, issued_on = d)) AS daily_prefixes,
    toUInt32(uniqUpToMergeIf(prefix_cap)(ip_uniq_100, issued_on < d)) AS historical_prefixes,
    toUInt32(quantileExactHighIf(0.5)(network_count, issued_on < d AND network_count > 0)) AS median_daily_prefixes,
    toUInt32(least(uniqMergeIf(property_uniq, issued_on = d), property_cap)) AS daily_properties,
    toUInt32(least(uniqMergeIf(property_uniq, issued_on < d), property_cap * history_days)) AS historical_properties,
    toUInt32(countIf(issued_on < d AND network_count >= {suspicious:UInt32})) AS suspicious_days
FROM privatecaptcha.puzzle_stats_fingerprint_issued_daily FINAL
WHERE issued_on BETWEEN d - history_days AND d AND fingerprint != 0
GROUP BY fingerprint
HAVING daily_prefixes > allowed_prefixes OR median_daily_prefixes > allowed_prefixes
    OR historical_prefixes > allowed_prefixes * history_days
    OR daily_properties > allowed_properties OR historical_properties > allowed_properties * history_days
    OR suspicious_days > 0
ORDER BY greatest(daily_prefixes * history_days, historical_prefixes) DESC,
    daily_prefixes DESC, historical_prefixes DESC, suspicious_days DESC,
    daily_properties DESC, historical_properties DESC, fingerprint
LIMIT {fingerprint_limit:UInt64}
SETTINGS max_threads = 1, max_block_size = 64,
    optimize_aggregation_in_order = 1, aggregation_in_order_max_block_bytes = 1048576,
    max_bytes_before_external_group_by = 16777216, max_temporary_data_on_disk_size_for_query = 67108864,
    max_memory_usage = 67108864, max_result_bytes = 4194304, result_overflow_mode = 'throw'`
	rows, err := ts.Clickhouse.QueryContext(ctx, query,
		clickhouse.Named("today", puzzleStatsDate(now)),
		clickhouse.Named("days", uint32(difficulty.FingerprintHistoryDays)),
		clickhouse.Named("prefix_allowance", uint32(difficulty.FingerprintPrefixAllowance)),
		clickhouse.Named("property_allowance", uint32(difficulty.FingerprintPropertyAllowance)),
		clickhouse.Named("prefix_cap", uint32(difficulty.FingerprintDailyPrefixCap)),
		clickhouse.Named("property_cap", uint32(difficulty.FingerprintDailyPropertyCap)),
		clickhouse.Named("suspicious", q.SuspiciousPrefixes),
		clickhouse.Named("fingerprint_limit", uint64(q.Limit)+1))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to execute fingerprint stats query", "day", puzzleStatsDate(now), common.ErrAttr(err))
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.ErrorContext(ctx, "Failed to close fingerprint stats rows", common.ErrAttr(err))
		}
	}()
	result := make(map[common.TFingerprint]common.FingerprintStats)
	for rows.Next() {
		var id common.TFingerprint
		var stats common.FingerprintStats
		if err := rows.Scan(&id, &stats.DailyPrefixes, &stats.HistoricalPrefixes, &stats.MedianDailyPrefixes,
			&stats.DailyProperties, &stats.HistoricalProperties, &stats.SuspiciousDays); err != nil {
			slog.ErrorContext(ctx, "Failed to read row from fingerprint stats query", common.ErrAttr(err))
			return nil, err
		}
		if len(result) == q.Limit {
			slog.WarnContext(ctx, "Fingerprint snapshot truncated", "limit", q.Limit)
			continue
		}
		result[id] = stats
	}
	if err := rows.Err(); err != nil {
		slog.ErrorContext(ctx, "Row iteration error in fingerprint stats query", "rows_read", len(result), common.ErrAttr(err))
		return nil, err
	}
	return result, nil
}
