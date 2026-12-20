package db

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
)

const historicalPrefixCap = difficulty.FingerprintDailyPrefixCap * difficulty.FingerprintHistoryDays

// uniqUpTo(N) reports N+1 for any larger count, so it cannot distinguish higher thresholds.
func validFingerprintQuery(ctx context.Context, q common.FingerprintQueryParams) bool {
	if q.Limit <= 0 || q.Limit > difficulty.MaxFingerprintSnapshotSize ||
		q.SuspiciousPrefixes <= difficulty.FingerprintPrefixAllowance || q.SuspiciousPrefixes > historicalPrefixCap+1 {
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

	// FINAL combines batches for each fingerprint and day before we count suspicious days.
	// Group in table order so ClickHouse can release finished groups instead of holding all profiles in memory.
	// ClickHouse 26.1 treats native parameters named "limit" and "offset" as settings
	const query = `
WITH {today:Date} AS d,
    {days:UInt32} AS history_days,
    {prefix_allowance:UInt32} AS allowed_prefixes,
    {property_allowance:UInt32} AS allowed_properties,
    {prefix_cap:UInt32} AS prefix_cap,
    prefix_cap * history_days AS historical_prefix_cap,
    {property_cap:UInt32} AS property_cap
SELECT fingerprint,
    toUInt32(least(uniqUpToMergeIf(historical_prefix_cap)(ip_uniq, issued_on = d), prefix_cap)) AS daily_prefixes,
    toUInt32(least(uniqUpToMergeIf(historical_prefix_cap)(ip_uniq, issued_on < d), historical_prefix_cap)) AS historical_prefixes,
    toUInt32(least(uniqMergeIf(property_uniq, issued_on = d), property_cap)) AS daily_properties,
    toUInt32(least(uniqMergeIf(property_uniq, issued_on < d), property_cap * history_days)) AS historical_properties,
    toUInt32(countIf(issued_on < d AND finalizeAggregation(ip_uniq) >= {suspicious:UInt32})) AS suspicious_days
FROM privatecaptcha.puzzle_stats_fingerprint_issued_daily FINAL
WHERE issued_on BETWEEN d - history_days AND d AND fingerprint != 0
GROUP BY fingerprint
HAVING daily_prefixes > allowed_prefixes OR historical_prefixes > allowed_prefixes * history_days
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
		if err := rows.Scan(&id, &stats.DailyPrefixes, &stats.HistoricalPrefixes,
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

func (m *MemoryTimeSeries) RetrieveFingerprintStats(ctx context.Context, now time.Time, q common.FingerprintQueryParams) (map[common.TFingerprint]common.FingerprintStats, error) {
	if !validFingerprintQuery(ctx, q) {
		return nil, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		slog.ErrorContext(ctx, "Cannot start in-memory fingerprint stats query", common.ErrAttr(err))
		return nil, err
	}

	today := now.UTC().Truncate(24 * time.Hour)
	historyStart := today.AddDate(0, 0, -difficulty.FingerprintHistoryDays)
	records := m.fingerprintRecords(historyStart, today.AddDate(0, 0, 1))
	if err := ctx.Err(); err != nil {
		slog.ErrorContext(ctx, "Fingerprint stats query interrupted after collecting records", common.ErrAttr(err))
		return nil, err
	}
	slices.SortFunc(records, func(a, b *common.AccessRecord) int {
		return cmp.Compare(a.Fingerprint, b.Fingerprint)
	})

	var top []fingerprintProfile
	for len(records) > 0 {
		if err := ctx.Err(); err != nil {
			slog.ErrorContext(ctx, "Fingerprint aggregation interrupted", "remaining_records", len(records), common.ErrAttr(err))
			return nil, err
		}
		id := records[0].Fingerprint
		n := 1
		for n < len(records) && records[n].Fingerprint == id {
			n++
		}
		profile := fingerprintProfile{
			id:               id,
			FingerprintStats: memoryFingerprintStats(records[:n], historyStart, today, q.SuspiciousPrefixes),
		}
		records = records[n:]
		if !profile.qualifies() {
			continue
		}

		top = append(top, profile)
		// Bound the working set without sorting after every insertion
		if len(top) == 2*q.Limit {
			top = topFingerprintProfiles(top, q.Limit)
		}
	}
	top = topFingerprintProfiles(top, q.Limit)
	result := make(map[common.TFingerprint]common.FingerprintStats, len(top))
	for _, p := range top {
		result[p.id] = p.FingerprintStats
	}
	return result, nil
}

type fingerprintProfile struct {
	id common.TFingerprint
	common.FingerprintStats
}

func (p fingerprintProfile) qualifies() bool {
	return p.DailyPrefixes > difficulty.FingerprintPrefixAllowance ||
		p.HistoricalPrefixes > difficulty.FingerprintPrefixAllowance*difficulty.FingerprintHistoryDays ||
		p.DailyProperties > difficulty.FingerprintPropertyAllowance ||
		p.HistoricalProperties > difficulty.FingerprintPropertyAllowance*difficulty.FingerprintHistoryDays ||
		p.SuspiciousDays > 0
}

// Scale today's count to the history window to compare network spread without rounding.
func (p fingerprintProfile) networkRank() uint32 {
	return max(p.DailyPrefixes*difficulty.FingerprintHistoryDays, p.HistoricalPrefixes)
}

func topFingerprintProfiles(profiles []fingerprintProfile, limit int) []fingerprintProfile {
	if len(profiles) <= limit {
		return profiles
	}
	// Match the ClickHouse ordering, including the tie-breaker
	slices.SortFunc(profiles, func(a, b fingerprintProfile) int {
		return cmp.Or(
			cmp.Compare(b.networkRank(), a.networkRank()),
			cmp.Compare(b.DailyPrefixes, a.DailyPrefixes),
			cmp.Compare(b.HistoricalPrefixes, a.HistoricalPrefixes),
			cmp.Compare(b.SuspiciousDays, a.SuspiciousDays),
			cmp.Compare(b.DailyProperties, a.DailyProperties),
			cmp.Compare(b.HistoricalProperties, a.HistoricalProperties),
			cmp.Compare(a.id, b.id),
		)
	})
	return profiles[:limit]
}

// Deletes reuse the backing array. Copy eligible pointers under the lock, then group and rank without blocking writes.
func (m *MemoryTimeSeries) fingerprintRecords(start, end time.Time) []*common.AccessRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var records []*common.AccessRecord
	for _, r := range m.accessLogs {
		if r.Fingerprint != 0 && r.PuzzleID != 0 && !r.Timestamp.Before(start) && r.Timestamp.Before(end) {
			records = append(records, r)
		}
	}
	return records
}

func addCappedDistinct[T comparable](set map[T]struct{}, value T, limit int) {
	if len(set) < limit {
		set[value] = struct{}{}
	}
}

func memoryFingerprintStats(records []*common.AccessRecord, historyStart, today time.Time, suspiciousPrefixes uint32) common.FingerprintStats {
	type network struct {
		family uint8
		prefix uint64
	}
	dailyPrefixes, historicalPrefixes := make(map[network]struct{}), make(map[network]struct{})
	dailyProperties, historicalProperties := make(map[int32]struct{}), make(map[int32]struct{})
	var prefixesByDay [difficulty.FingerprintHistoryDays]map[network]struct{}
	for _, r := range records {
		knownIP := r.IPFamily == 4 || r.IPFamily == 6
		prefix := network{
			family: r.IPFamily,
			prefix: r.IPPrefix,
		}
		if !r.Timestamp.Before(today) {
			addCappedDistinct(dailyProperties, r.PropertyID, difficulty.FingerprintDailyPropertyCap)
			if knownIP {
				addCappedDistinct(dailyPrefixes, prefix, difficulty.FingerprintDailyPrefixCap)
			}
			continue
		}

		addCappedDistinct(historicalProperties, r.PropertyID, difficulty.FingerprintDailyPropertyCap*difficulty.FingerprintHistoryDays)
		if !knownIP {
			continue
		}
		addCappedDistinct(historicalPrefixes, prefix, historicalPrefixCap)

		// Recurrence still matters after the historical union has saturated.
		day := int(r.Timestamp.Sub(historyStart) / (24 * time.Hour))
		if prefixesByDay[day] == nil {
			prefixesByDay[day] = make(map[network]struct{})
		}
		addCappedDistinct(prefixesByDay[day], prefix, int(suspiciousPrefixes))
	}
	stats := common.FingerprintStats{
		DailyPrefixes:        uint32(len(dailyPrefixes)),
		HistoricalPrefixes:   uint32(len(historicalPrefixes)),
		DailyProperties:      uint32(len(dailyProperties)),
		HistoricalProperties: uint32(len(historicalProperties)),
	}
	for _, prefixes := range prefixesByDay {
		if len(prefixes) >= int(suspiciousPrefixes) {
			stats.SuspiciousDays++
		}
	}
	return stats
}
