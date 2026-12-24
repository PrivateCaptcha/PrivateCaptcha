package db

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
)

type MemoryTimeSeries struct {
	mu             sync.RWMutex
	accessLogs     []*common.AccessRecord
	verifyLogs     []*common.VerifyRecord
	formSubmitLogs []*common.FormSubmitRecord
}

var _ common.TimeSeriesStore = (*MemoryTimeSeries)(nil)

func NewMemoryTimeSeries() *MemoryTimeSeries {
	return &MemoryTimeSeries{
		accessLogs:     make([]*common.AccessRecord, 0),
		verifyLogs:     make([]*common.VerifyRecord, 0),
		formSubmitLogs: make([]*common.FormSubmitRecord, 0),
	}
}

func (m *MemoryTimeSeries) Ping(ctx context.Context) error {
	return nil
}

func (m *MemoryTimeSeries) DropCache(ctx context.Context, tag string) error {
	return nil
}

func (m *MemoryTimeSeries) WriteAccessLogBatch(ctx context.Context, records []*common.AccessRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accessLogs = append(m.accessLogs, records...)
	return nil
}

func (m *MemoryTimeSeries) WriteVerifyLogBatch(ctx context.Context, records []*common.VerifyRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.verifyLogs = append(m.verifyLogs, records...)
	return nil
}

func (m *MemoryTimeSeries) RetrievePropertyUserAgentStats(ctx context.Context, orgID, propertyID int32, period common.TimePeriod) (*common.PropertyUserAgentStats, error) {
	from, err := propertyPuzzleStatsStart(time.Now(), period)
	if err != nil {
		slog.ErrorContext(ctx, "Invalid property user agent stats period", "propertyID", propertyID, "period", period, common.ErrAttr(err))
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := make(map[uint64]bool)
	browsers, oses, devices := make(map[string]uint64), make(map[string]uint64), make(map[string]uint64)
	clients := make(map[requesterKey]struct{})
	for _, record := range m.accessLogs {
		if record.OrgID != orgID || record.PropertyID != propertyID || record.PuzzleID == 0 || record.ExpiresAt.Before(from) || seen[record.PuzzleID] {
			continue
		}
		seen[record.PuzzleID] = true
		clients[requesterClientKey(record)] = struct{}{}
		name := func(value string) string {
			if value == "" {
				return "Unknown"
			}
			return value
		}
		browsers[name(record.Browser)]++
		oses[name(record.OS)]++
		devices[name(record.Device)]++
	}
	return &common.PropertyUserAgentStats{
		Browsers:      topUserAgents(browsers),
		OSes:          topUserAgents(oses),
		Devices:       topUserAgents(devices),
		UniqueClients: uint64(len(clients)),
	}, nil
}

type requesterKey struct {
	os, browser string
	major       uint16
	family      uint8
	prefix      uint64
}

func requesterClientKey(record *common.AccessRecord) requesterKey {
	return requesterKey{
		os:      record.OS,
		browser: record.Browser,
		major:   record.BrowserMajor,
	}
}

type requesterGroups map[requesterKey]*common.RequesterStat

func (groups requesterGroups) add(key requesterKey, attempted, verified bool) {
	row := groups[key]
	if row == nil {
		row = &common.RequesterStat{
			OS:           key.os,
			Browser:      key.browser,
			BrowserMajor: key.major,
			Network:      requesterNetwork(key.family, key.prefix),
		}
		groups[key] = row
	}
	row.Issued++
	if verified {
		row.Verified++
	} else if attempted {
		row.Failed++
	}
}

func (m *MemoryTimeSeries) RetrievePropertyRequesterStats(ctx context.Context, userID, orgID, propertyID int32, period common.TimePeriod) ([]common.RequesterStat, error) {
	from, until, err := requesterStatsRange(time.Now(), period)
	if err != nil {
		slog.ErrorContext(ctx, "Invalid property requester stats period", "propertyID", propertyID, "period", period, common.ErrAttr(err))
		return nil, err
	}
	inScope := func(user, org, property int32, expiresAt time.Time) bool {
		return user == userID && org == orgID && property == propertyID && !expiresAt.Before(from) && expiresAt.Before(until)
	}
	type puzzle struct {
		id  uint64
		day time.Time
	}
	puzzleKey := func(id uint64, expiresAt time.Time) puzzle {
		return puzzle{
			id:  id,
			day: expiresAt.UTC().Truncate(24 * time.Hour),
		}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	outcomes := make(map[puzzle]bool)
	for _, v := range m.verifyLogs {
		if inScope(v.UserID, v.OrgID, v.PropertyID, v.ExpiresAt) {
			key := puzzleKey(v.PuzzleID, v.ExpiresAt)
			outcomes[key] = outcomes[key] || v.Status == 0
		}
	}
	seen := make(map[puzzle]bool)
	agents, networks := make(requesterGroups), make(requesterGroups)
	for _, r := range m.accessLogs {
		if r.PuzzleID == 0 || !inScope(r.UserID, r.OrgID, r.PropertyID, r.ExpiresAt) {
			continue
		}
		key := puzzleKey(r.PuzzleID, r.ExpiresAt)
		if seen[key] {
			continue
		}
		seen[key] = true
		verified, attempted := outcomes[key]
		agents.add(requesterClientKey(r), attempted, verified)
		if r.IPFamily == 4 || r.IPFamily == 6 {
			shift := 16
			if r.IPFamily == 4 {
				shift = 8
			}
			networks.add(requesterKey{
				family: r.IPFamily,
				prefix: r.IPPrefix >> shift,
			}, attempted, verified)
		}
	}
	return append(agents.top(len(seen)), networks.top(len(seen))...), nil
}

func (groups requesterGroups) top(requests int) []common.RequesterStat {
	var total common.RequesterStat
	for _, row := range groups {
		total.Issued += row.Issued
		total.Verified += row.Verified
		total.Failed += row.Failed
	}
	// Rank within each category, but display shares of all requests.
	score := func(row *common.RequesterStat) float64 {
		return max(
			float64(row.Issued)/float64(total.Issued),
			float64(row.Verified)/float64(max(1, total.Verified)),
			float64(row.Failed)/float64(max(1, total.Failed)),
		)
	}
	keys := slices.SortedFunc(maps.Keys(groups), func(a, b requesterKey) int {
		return cmp.Or(
			cmp.Compare(score(groups[b]), score(groups[a])),
			cmp.Compare(groups[b].Issued, groups[a].Issued),
			cmp.Compare(a.os, b.os), cmp.Compare(a.browser, b.browser), cmp.Compare(a.major, b.major),
			cmp.Compare(a.family, b.family), cmp.Compare(a.prefix, b.prefix),
		)
	})
	rows := make([]common.RequesterStat, min(5, len(keys)))
	for i := range rows {
		rows[i] = *groups[keys[i]]
		rows[i].GroupCount = uint64(len(groups))
		rows[i].RequestShare = float64(rows[i].Issued) / float64(requests)
	}
	return rows
}

func (m *MemoryTimeSeries) WriteFormSubmitBatch(ctx context.Context, records []*common.FormSubmitRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.formSubmitLogs = append(m.formSubmitLogs, records...)
	return nil
}

func (m *MemoryTimeSeries) RetrievePropertyStatsSince(ctx context.Context, r *common.BackfillRequest, from time.Time) ([]*common.TimeCount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	counts := make(map[time.Time]uint32)
	for _, log := range m.accessLogs {
		if log.OrgID == r.OrgID && log.UserID == r.UserID && log.PropertyID == r.PropertyID && !log.Timestamp.Before(from) {
			// Real DB uses request_logs_5m which is aggregated by 5 minutes
			ts := log.Timestamp.Truncate(5 * time.Minute)
			counts[ts]++
		}
	}

	return mapToTimeCount(counts), nil
}

func (m *MemoryTimeSeries) RetrieveAccountStats(ctx context.Context, userID int32, from time.Time) ([]*common.OrgTimeCount, error) {
	return m.retrieveAccountStats(userID, from, func(t time.Time) time.Time {
		year, month, _ := t.Date()
		return time.Date(year, month, 1, 0, 0, 0, 0, t.Location())
	})
}

func (m *MemoryTimeSeries) RetrieveAccountStatsByPeriod(ctx context.Context, userID int32, from time.Time, period common.TimePeriod) ([]*common.OrgTimeCount, error) {
	var truncate func(time.Time) time.Time
	switch period {
	case common.TimePeriodToday:
		truncate = func(t time.Time) time.Time { return t.Truncate(time.Hour) }
	case common.TimePeriodWeek, common.TimePeriodMonth:
		truncate = func(t time.Time) time.Time {
			year, month, day := t.Date()
			return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
		}
	case common.TimePeriodYear:
		truncate = func(t time.Time) time.Time {
			year, month, _ := t.Date()
			return time.Date(year, month, 1, 0, 0, 0, 0, t.Location())
		}
	default:
		return nil, ErrUnsupportedPeriod
	}

	return m.retrieveAccountStats(userID, from, truncate)
}

func (m *MemoryTimeSeries) retrieveAccountStats(userID int32, from time.Time, truncate func(time.Time) time.Time) ([]*common.OrgTimeCount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	reqCounts := make(map[int32]map[time.Time]uint32)
	for _, log := range m.accessLogs {
		if log.UserID == userID && !log.Timestamp.Before(from) {
			ts := truncate(log.Timestamp)
			if _, ok := reqCounts[log.OrgID]; !ok {
				reqCounts[log.OrgID] = make(map[time.Time]uint32)
			}
			reqCounts[log.OrgID][ts]++
		}
	}

	verCounts := make(map[int32]map[time.Time]uint32)
	for _, log := range m.verifyLogs {
		if log.UserID == userID && !log.Timestamp.Before(from) {
			ts := truncate(log.Timestamp)
			if _, ok := verCounts[log.OrgID]; !ok {
				verCounts[log.OrgID] = make(map[time.Time]uint32)
			}
			verCounts[log.OrgID][ts]++
		}
	}

	// For each organization and time bucket, use max of request and verify counts.
	counts := make(map[int32]map[time.Time]uint32)
	for orgID, orgCounts := range reqCounts {
		counts[orgID] = make(map[time.Time]uint32)
		for ts, count := range orgCounts {
			counts[orgID][ts] = count
		}
	}
	for orgID, orgCounts := range verCounts {
		if _, ok := counts[orgID]; !ok {
			counts[orgID] = make(map[time.Time]uint32)
		}
		for ts, count := range orgCounts {
			if count > counts[orgID][ts] {
				counts[orgID][ts] = count
			}
		}
	}

	results := make([]*common.OrgTimeCount, 0)
	for orgID, orgCounts := range counts {
		for ts, count := range orgCounts {
			results = append(results, &common.OrgTimeCount{OrgID: orgID, Timestamp: ts, Count: count})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].OrgID == results[j].OrgID {
			return results[i].Timestamp.Before(results[j].Timestamp)
		}
		return results[i].OrgID < results[j].OrgID
	})

	return results, nil
}

func (m *MemoryTimeSeries) memoryAccountReportStats(userIDs []int32, from, mid, to time.Time) (map[int32]*common.UserReportAccountStats, error) {
	stats, _, err := requestedAccountReportStats(userIDs)
	if err != nil || len(stats) == 0 {
		return stats, err
	}

	for _, log := range m.accessLogs {
		stat, ok := stats[log.UserID]
		if !ok || log.Timestamp.Before(from) || !log.Timestamp.Before(to) {
			continue
		}
		if log.Timestamp.Before(mid) {
			stat.PrevRequests++
		} else {
			stat.CurrentRequests++
		}
	}
	for _, log := range m.verifyLogs {
		stat, ok := stats[log.UserID]
		if !ok || log.Timestamp.Before(from) || !log.Timestamp.Before(to) {
			continue
		}
		if log.Timestamp.Before(mid) {
			stat.PrevVerifies++
		} else {
			stat.CurrentVerifies++
		}
	}
	return stats, nil
}

func (m *MemoryTimeSeries) RetrieveWeeklyAccountReportStats(ctx context.Context, userIDs []int32, from, mid, to time.Time) (map[int32]*common.UserReportAccountStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memoryAccountReportStats(userIDs, from, mid, to)
}

func (m *MemoryTimeSeries) RetrieveMonthlyAccountReportStats(ctx context.Context, userIDs []int32, from, mid, to time.Time) (map[int32]*common.UserReportAccountStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memoryAccountReportStats(userIDs, from, mid, to)
}

func (m *MemoryTimeSeries) memoryReportStats(userID int32, from, mid, to time.Time, options common.UserReportOptions) (*common.UserReportStats, error) {
	if userID <= 0 || invalidUserReportOptions(options) {
		return nil, ErrInvalidInput
	}

	type propKey struct {
		PropertyID int32
		OrgID      int32
	}

	type propCounts struct {
		CurrentRequests uint64
		PrevRequests    uint64
	}

	type candidateKey struct {
		propKey
		Timestamp time.Time
	}

	type candidateCounts struct {
		Requests       uint64
		Verifies       uint64
		FailedVerifies uint64
	}
	counts := make(map[propKey]*propCounts)
	candidates := make(map[candidateKey]*candidateCounts)
	dayStart := func(t time.Time) time.Time {
		year, month, day := t.UTC().Date()
		return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	}

	for _, log := range m.accessLogs {
		if log.UserID == userID && !log.Timestamp.Before(from) && log.Timestamp.Before(to) {
			key := propKey{PropertyID: log.PropertyID, OrgID: log.OrgID}
			if counts[key] == nil {
				counts[key] = &propCounts{}
			}
			if !log.Timestamp.Before(mid) {
				counts[key].CurrentRequests++
				candidateKey := candidateKey{propKey: key, Timestamp: dayStart(log.Timestamp)}
				if candidates[candidateKey] == nil {
					candidates[candidateKey] = &candidateCounts{}
				}
				candidates[candidateKey].Requests++
			} else {
				counts[key].PrevRequests++
			}
		}
	}

	for _, log := range m.verifyLogs {
		if log.UserID != userID || log.Timestamp.Before(mid) || !log.Timestamp.Before(to) {
			continue
		}
		key := candidateKey{
			propKey:   propKey{PropertyID: log.PropertyID, OrgID: log.OrgID},
			Timestamp: dayStart(log.Timestamp),
		}
		if candidates[key] == nil {
			candidates[key] = &candidateCounts{}
		}
		candidates[key].Verifies++
		if log.Status != 0 {
			candidates[key].FailedVerifies++
		}
	}

	stats := &common.UserReportStats{}
	for key, c := range counts {
		if c.CurrentRequests == 0 {
			continue
		}
		stats.Properties = append(stats.Properties, &common.UserReportPropertyStat{
			PropertyID:      key.PropertyID,
			OrgID:           key.OrgID,
			CurrentRequests: c.CurrentRequests,
			PrevRequests:    c.PrevRequests,
		})
	}

	sortUserReportProperties(stats.Properties)
	if len(stats.Properties) > options.TopPropertiesLimit {
		stats.Properties = stats.Properties[:options.TopPropertiesLimit]
	}
	if options.SecurityEventsLimit == 0 || options.SecurityEventsPerPropertyLimit == 0 {
		return stats, nil
	}

	qualifyingCandidates := make([]*common.UserReportSecurityEvent, 0, len(candidates))
	highRequestCandidates := make([]*common.UserReportSecurityEvent, 0, len(candidates))
	for key, counts := range candidates {
		candidate := &common.UserReportSecurityEvent{
			PropertyID:     key.PropertyID,
			OrgID:          key.OrgID,
			Timestamp:      key.Timestamp,
			Requests:       counts.Requests,
			Verifies:       counts.Verifies,
			FailedVerifies: counts.FailedVerifies,
		}
		qualified, failureQualified := reportSecurityEventQualifications(candidate, options)
		candidate.FailureQualified = failureQualified
		if qualified {
			qualifyingCandidates = append(qualifyingCandidates, candidate)
		} else if candidate.Requests > 0 {
			highRequestCandidates = append(highRequestCandidates, candidate)
		}
	}

	stats.SecurityEvents = limitReportSecurityEventsByProperty(qualifyingCandidates, options.SecurityEventsLimit, options.SecurityEventsPerPropertyLimit)
	highRequestEvents := limitReportSecurityEventsByProperty(highRequestCandidates, highRequestSecurityEventsLimit(options.SecurityEventsLimit), options.SecurityEventsPerPropertyLimit)
	stats.SecurityEvents = append(stats.SecurityEvents, highRequestEvents...)

	return stats, nil
}

func (m *MemoryTimeSeries) RetrieveWeeklyPropertiesReportStats(ctx context.Context, userID int32, from, mid, to time.Time, options common.UserReportOptions) (*common.UserReportStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memoryReportStats(userID, from, mid, to, options)
}

func (m *MemoryTimeSeries) RetrieveMonthlyPropertiesReportStats(ctx context.Context, userID int32, from, mid, to time.Time, options common.UserReportOptions) (*common.UserReportStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memoryReportStats(userID, from, mid, to, options)
}

func (m *MemoryTimeSeries) memoryFormsReportStats(userID int32, from, mid, to time.Time) *common.UserFormsReportStats {
	type formKey struct {
		FormID int32
		OrgID  int32
	}

	type formCounts struct {
		CurrentSubmissions uint64
		PrevSubmissions    uint64
		CurrentErrors      uint64
		PrevErrors         uint64
	}

	counts := make(map[formKey]*formCounts)

	for _, log := range m.formSubmitLogs {
		if log.UserID != userID || log.Timestamp.Before(from) || !log.Timestamp.Before(to) {
			continue
		}

		key := formKey{FormID: log.FormID, OrgID: log.OrgID}
		if counts[key] == nil {
			counts[key] = &formCounts{}
		}

		isCurrent := !log.Timestamp.Before(mid)
		if isCurrent {
			counts[key].CurrentSubmissions++
			if log.Status != 0 {
				counts[key].CurrentErrors++
			}
		} else {
			counts[key].PrevSubmissions++
			if log.Status != 0 {
				counts[key].PrevErrors++
			}
		}
	}

	stats := &common.UserFormsReportStats{}
	for key, c := range counts {
		stats.Forms = append(stats.Forms, &common.UserReportFormStat{
			FormID:             key.FormID,
			OrgID:              key.OrgID,
			CurrentSubmissions: c.CurrentSubmissions,
			PrevSubmissions:    c.PrevSubmissions,
			CurrentErrors:      c.CurrentErrors,
			PrevErrors:         c.PrevErrors,
		})
		stats.TotalCurrentSubmissions += c.CurrentSubmissions
		stats.TotalPrevSubmissions += c.PrevSubmissions
		stats.TotalCurrentErrors += c.CurrentErrors
		stats.TotalPrevErrors += c.PrevErrors
	}

	sort.Slice(stats.Forms, func(i, j int) bool {
		return stats.Forms[i].CurrentSubmissions > stats.Forms[j].CurrentSubmissions
	})

	return stats
}

func (m *MemoryTimeSeries) RetrieveWeeklyFormsReportStats(ctx context.Context, userID int32, from, mid, to time.Time) (*common.UserFormsReportStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memoryFormsReportStats(userID, from, mid, to), nil
}

func (m *MemoryTimeSeries) RetrieveMonthlyFormsReportStats(ctx context.Context, userID int32, from, mid, to time.Time) (*common.UserFormsReportStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memoryFormsReportStats(userID, from, mid, to), nil
}

func (m *MemoryTimeSeries) RetrieveOrgStatsByPeriod(ctx context.Context, orgID int32, period common.TimePeriod, topPropertiesLimit int) (*common.OrgTimePeriodStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if topPropertiesLimit <= 0 {
		return nil, ErrInvalidInput
	}

	from := getStartTime(period)
	var truncate func(time.Time) time.Time
	switch period {
	case common.TimePeriodToday:
		truncate = func(t time.Time) time.Time { return t.Truncate(time.Hour) }
	case common.TimePeriodWeek, common.TimePeriodMonth:
		truncate = func(t time.Time) time.Time {
			year, month, day := t.Date()
			return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
		}
	case common.TimePeriodYear:
		truncate = func(t time.Time) time.Time {
			year, month, _ := t.Date()
			return time.Date(year, month, 1, 0, 0, 0, 0, t.Location())
		}
	default:
		return nil, ErrUnsupportedPeriod
	}

	propertyVolumes := make(map[int32]int)
	for _, log := range m.accessLogs {
		if log.OrgID == orgID && !log.Timestamp.Before(from) {
			propertyVolumes[log.PropertyID]++
		}
	}
	for _, log := range m.verifyLogs {
		if log.OrgID == orgID && !log.Timestamp.Before(from) {
			propertyVolumes[log.PropertyID]++
		}
	}

	type propertyVolume struct {
		propertyID int32
		volume     int
	}
	ranked := make([]propertyVolume, 0, len(propertyVolumes))
	for propertyID, volume := range propertyVolumes {
		ranked = append(ranked, propertyVolume{propertyID: propertyID, volume: volume})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].volume != ranked[j].volume {
			return ranked[i].volume > ranked[j].volume
		}
		return ranked[i].propertyID < ranked[j].propertyID
	})

	stats := &common.OrgTimePeriodStats{
		PropertyIDs: make([]int32, 0, min(len(ranked), topPropertiesLimit)+1),
		Points:      make([]*common.OrgPropertyTimePeriodStat, 0),
	}
	topPropertyIDs := make(map[int32]struct{}, topPropertiesLimit)
	for i := 0; i < min(len(ranked), topPropertiesLimit); i++ {
		propertyID := ranked[i].propertyID
		stats.PropertyIDs = append(stats.PropertyIDs, propertyID)
		topPropertyIDs[propertyID] = struct{}{}
	}
	if len(ranked) > topPropertiesLimit {
		stats.PropertyIDs = append(stats.PropertyIDs, common.OrgStatsOtherPropertyID)
	}

	type propertyTime struct {
		propertyID int32
		timestamp  time.Time
	}
	counts := make(map[propertyTime]int)
	for _, log := range m.accessLogs {
		if log.OrgID != orgID || log.Timestamp.Before(from) {
			continue
		}
		propertyID := log.PropertyID
		if _, ok := topPropertyIDs[propertyID]; !ok {
			propertyID = common.OrgStatsOtherPropertyID
		}
		counts[propertyTime{propertyID: propertyID, timestamp: truncate(log.Timestamp)}]++
	}

	seriesOrder := make(map[int32]int, len(stats.PropertyIDs))
	for index, propertyID := range stats.PropertyIDs {
		seriesOrder[propertyID] = index
	}
	stats.Points = make([]*common.OrgPropertyTimePeriodStat, 0, len(counts))
	for key, count := range counts {
		stats.Points = append(stats.Points, &common.OrgPropertyTimePeriodStat{
			PropertyID: key.propertyID, Timestamp: key.timestamp, RequestsCount: count,
		})
	}
	sort.Slice(stats.Points, func(i, j int) bool {
		if stats.Points[i].Timestamp.Equal(stats.Points[j].Timestamp) {
			return seriesOrder[stats.Points[i].PropertyID] < seriesOrder[stats.Points[j].PropertyID]
		}
		return stats.Points[i].Timestamp.Before(stats.Points[j].Timestamp)
	})

	return stats, nil
}

func (m *MemoryTimeSeries) GetCachedPropertyStatsByPeriod(ctx context.Context, orgID, propertyID int32, period common.TimePeriod) ([]*common.TimePeriodStat, bool) {
	return nil, false
}

func (m *MemoryTimeSeries) RetrievePropertyStatsByPeriod(ctx context.Context, orgID, propertyID int32, period common.TimePeriod) ([]*common.TimePeriodStat, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	from := getStartTime(period)
	statsMap := make(map[time.Time]*common.TimePeriodStat)

	// Define truncation function based on period
	var truncate func(time.Time) time.Time
	switch period {
	case common.TimePeriodToday:
		// 1h
		truncate = func(t time.Time) time.Time { return t.Truncate(time.Hour) }
	case common.TimePeriodWeek:
		// Real DB uses request_logs_1d, so effectively daily resolution
		truncate = func(t time.Time) time.Time {
			y, m, d := t.Date()
			return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
		}
	case common.TimePeriodMonth:
		// 1d
		truncate = func(t time.Time) time.Time {
			y, m, d := t.Date()
			return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
		}
	case common.TimePeriodYear:
		// 1mo
		truncate = func(t time.Time) time.Time {
			y, m, _ := t.Date()
			return time.Date(y, m, 1, 0, 0, 0, 0, t.Location())
		}
	default:
		truncate = func(t time.Time) time.Time { return t.Truncate(time.Hour) }
	}

	getStat := func(t time.Time) *common.TimePeriodStat {
		ts := truncate(t)
		if _, ok := statsMap[ts]; !ok {
			statsMap[ts] = &common.TimePeriodStat{Timestamp: ts}
		}
		return statsMap[ts]
	}

	for _, log := range m.accessLogs {
		if log.OrgID == orgID && log.PropertyID == propertyID && !log.Timestamp.Before(from) {
			getStat(log.Timestamp).RequestsCount++
		}
	}

	for _, log := range m.verifyLogs {
		if log.OrgID == orgID && log.PropertyID == propertyID && !log.Timestamp.Before(from) {
			stat := getStat(log.Timestamp)
			if log.Status == 0 {
				stat.VerifiesCount++
			} else {
				stat.FailedVerifiesCount++
			}
		}
	}

	// Convert map to sorted slice
	result := make([]*common.TimePeriodStat, 0, len(statsMap))
	for _, v := range statsMap {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Timestamp.Before(result[j].Timestamp) })

	return result, nil
}

func (m *MemoryTimeSeries) RetrieveFormStatsByPeriod(ctx context.Context, orgID, formID int32, period common.TimePeriod) ([]*common.FormSubmitStat, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	tnow := time.Now().UTC()
	var from time.Time
	statsMap := make(map[time.Time]*common.FormSubmitStat)

	var truncate func(time.Time) time.Time
	switch period {
	case common.TimePeriodToday:
		from = tnow.AddDate(0, 0, -1).Truncate(time.Hour)
		truncate = func(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }
	case common.TimePeriodWeek:
		from = tnow.AddDate(0, 0, -7).Truncate(24 * time.Hour)
		truncate = func(t time.Time) time.Time {
			y, m, d := t.UTC().Date()
			return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		}
	case common.TimePeriodMonth:
		from = tnow.AddDate(0, -1, 0).Truncate(24 * time.Hour)
		truncate = func(t time.Time) time.Time {
			y, m, d := t.UTC().Date()
			return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		}
	case common.TimePeriodYear:
		from = tnow.AddDate(-1, 0, 0).Truncate(24 * time.Hour)
		truncate = func(t time.Time) time.Time {
			y, m, _ := t.UTC().Date()
			return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
		}
	default:
		return nil, ErrUnsupportedPeriod
	}

	for _, log := range m.formSubmitLogs {
		if log.OrgID != orgID || log.FormID != formID || log.Timestamp.UTC().Before(from) {
			continue
		}

		ts := truncate(log.Timestamp)
		if _, ok := statsMap[ts]; !ok {
			statsMap[ts] = &common.FormSubmitStat{Timestamp: ts}
		}
		if log.Status == 0 {
			statsMap[ts].SuccessCount++
		} else {
			statsMap[ts].FailureCount++
		}
	}

	result := make([]*common.FormSubmitStat, 0, len(statsMap))
	for _, stat := range statsMap {
		result = append(result, stat)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Timestamp.Before(result[j].Timestamp) })

	return result, nil
}

func (m *MemoryTimeSeries) RetrieveFailingForms(ctx context.Context, threshold, limit int) ([]*common.FailingFormCandidate, error) {
	if (threshold <= 0) || (limit <= 0) {
		return nil, ErrInvalidInput
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	type formHourKey struct {
		formID    int32
		timestamp time.Time
	}

	from := time.Now().UTC().Add(-24 * time.Hour)
	stats := make(map[formHourKey]*common.FormSubmitStat)
	for _, log := range m.formSubmitLogs {
		if log.Timestamp.UTC().Before(from) {
			continue
		}

		key := formHourKey{formID: log.FormID, timestamp: log.Timestamp.UTC().Truncate(time.Hour)}
		if stats[key] == nil {
			stats[key] = &common.FormSubmitStat{Timestamp: key.timestamp}
		}
		if log.Status == 0 {
			stats[key].SuccessCount++
		} else {
			stats[key].FailureCount++
		}
	}

	byForm := make(map[int32][]*common.FormSubmitStat)
	for key, stat := range stats {
		if (stat.SuccessCount + stat.FailureCount) == 0 {
			continue
		}
		byForm[key.formID] = append(byForm[key.formID], stat)
	}

	results := make([]*common.FailingFormCandidate, 0)
	for formID, formStats := range byForm {
		sort.Slice(formStats, func(i, j int) bool { return formStats[i].Timestamp.After(formStats[j].Timestamp) })
		if len(formStats) < threshold {
			continue
		}

		var failureCount uint32
		qualified := true
		for _, stat := range formStats[:threshold] {
			if stat.SuccessCount != 0 || stat.FailureCount == 0 {
				qualified = false
				break
			}
			failureCount += uint32(stat.FailureCount)
		}

		if qualified {
			results = append(results, &common.FailingFormCandidate{FormID: formID, FailureCount: failureCount})
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].FailureCount == results[j].FailureCount {
			return results[i].FormID < results[j].FormID
		}
		return results[i].FailureCount > results[j].FailureCount
	})

	if len(results) > limit {
		results = results[:limit]
	}

	return results, nil
}

func (m *MemoryTimeSeries) RetrievePropertyRuleStatsByPeriod(ctx context.Context, userID, orgID, propertyID int32, from time.Time) ([]common.RuleTimeCount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	type bucket struct {
		day    time.Time
		ruleID int32
	}
	counts := make(map[bucket]uint64)
	for _, log := range m.accessLogs {
		if log.RuleID > 0 && log.UserID == userID && log.OrgID == orgID && log.PropertyID == propertyID && !log.Timestamp.Before(from) {
			counts[bucket{day: log.Timestamp.UTC().Truncate(24 * time.Hour), ruleID: log.RuleID}]++
		}
	}
	points := make([]common.RuleTimeCount, 0, len(counts))
	for key, count := range counts {
		points = append(points, common.RuleTimeCount{
			Timestamp: key.day,
			RuleID:    key.ruleID,
			Count:     count,
		})
	}
	return points, nil
}

func (m *MemoryTimeSeries) RetrieveRecentTopProperties(ctx context.Context, limit int) (map[int32]uint, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	since := time.Now().Add(-24 * time.Hour)
	counts := make(map[int32]uint)

	// Real DB uses verify_logs_1d (Verifications), not access logs
	for _, log := range m.verifyLogs {
		if !log.Timestamp.Before(since) {
			counts[log.PropertyID]++
		}
	}

	// For a stub, we just return the map
	if len(counts) <= limit {
		return counts, nil
	}

	// Minimal truncation logic for the limit (optional for a simple stub)
	limitedCounts := make(map[int32]uint)
	count := 0
	for k, v := range counts {
		if count >= limit {
			break
		}
		limitedCounts[k] = v
		count++
	}

	return limitedCounts, nil
}

func (m *MemoryTimeSeries) DeletePropertiesData(ctx context.Context, propertyIDs []int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ids := make(map[int32]struct{})
	for _, id := range propertyIDs {
		ids[id] = struct{}{}
	}

	newAccess := m.accessLogs[:0]
	for _, log := range m.accessLogs {
		if _, ok := ids[log.PropertyID]; !ok {
			newAccess = append(newAccess, log)
		}
	}
	m.accessLogs = newAccess

	newVerify := m.verifyLogs[:0]
	for _, log := range m.verifyLogs {
		if _, ok := ids[log.PropertyID]; !ok {
			newVerify = append(newVerify, log)
		}
	}
	m.verifyLogs = newVerify

	return nil
}

func (m *MemoryTimeSeries) DeleteFormsData(ctx context.Context, formIDs []int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ids := make(map[int32]struct{})
	for _, id := range formIDs {
		ids[id] = struct{}{}
	}

	newFormSubmitLogs := m.formSubmitLogs[:0]
	for _, log := range m.formSubmitLogs {
		if _, ok := ids[log.FormID]; !ok {
			newFormSubmitLogs = append(newFormSubmitLogs, log)
		}
	}
	m.formSubmitLogs = newFormSubmitLogs

	return nil
}

func (m *MemoryTimeSeries) DeleteOrganizationsData(ctx context.Context, orgIDs []int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ids := make(map[int32]struct{})
	for _, id := range orgIDs {
		ids[id] = struct{}{}
	}

	newAccess := m.accessLogs[:0]
	for _, log := range m.accessLogs {
		if _, ok := ids[log.OrgID]; !ok {
			newAccess = append(newAccess, log)
		}
	}
	m.accessLogs = newAccess

	newVerify := m.verifyLogs[:0]
	for _, log := range m.verifyLogs {
		if _, ok := ids[log.OrgID]; !ok {
			newVerify = append(newVerify, log)
		}
	}
	m.verifyLogs = newVerify

	newFormSubmitLogs := m.formSubmitLogs[:0]
	for _, log := range m.formSubmitLogs {
		if _, ok := ids[log.OrgID]; !ok {
			newFormSubmitLogs = append(newFormSubmitLogs, log)
		}
	}
	m.formSubmitLogs = newFormSubmitLogs

	return nil
}

func (m *MemoryTimeSeries) DeleteUsersData(ctx context.Context, userIDs []int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ids := make(map[int32]struct{})
	for _, id := range userIDs {
		ids[id] = struct{}{}
	}

	newAccess := m.accessLogs[:0]
	for _, log := range m.accessLogs {
		if _, ok := ids[log.UserID]; !ok {
			newAccess = append(newAccess, log)
		}
	}
	m.accessLogs = newAccess

	newVerify := m.verifyLogs[:0]
	for _, log := range m.verifyLogs {
		if _, ok := ids[log.UserID]; !ok {
			newVerify = append(newVerify, log)
		}
	}
	m.verifyLogs = newVerify

	newFormSubmitLogs := m.formSubmitLogs[:0]
	for _, log := range m.formSubmitLogs {
		if _, ok := ids[log.UserID]; !ok {
			newFormSubmitLogs = append(newFormSubmitLogs, log)
		}
	}
	m.formSubmitLogs = newFormSubmitLogs

	return nil
}

func mapToTimeCount(m map[time.Time]uint32) []*common.TimeCount {
	res := make([]*common.TimeCount, 0, len(m))
	for ts, count := range m {
		res = append(res, &common.TimeCount{Timestamp: ts, Count: count})
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Timestamp.Before(res[j].Timestamp) })
	return res
}

func getStartTime(p common.TimePeriod) time.Time {
	now := time.Now()
	switch p {
	case common.TimePeriodToday:
		return now.AddDate(0, 0, -1)
	case common.TimePeriodWeek:
		return now.AddDate(0, 0, -7)
	case common.TimePeriodMonth:
		return now.AddDate(0, -1, 0)
	case common.TimePeriodYear:
		return now.AddDate(-1, 0, 0)
	default:
		return now
	}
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
		p.MedianDailyPrefixes > difficulty.FingerprintPrefixAllowance ||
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
				addCappedDistinct(dailyPrefixes, prefix, fingerprintPrefixOverflow)
			}
			continue
		}

		addCappedDistinct(historicalProperties, r.PropertyID, difficulty.FingerprintDailyPropertyCap*difficulty.FingerprintHistoryDays)
		if !knownIP {
			continue
		}
		addCappedDistinct(historicalPrefixes, prefix, fingerprintPrefixOverflow)

		// Keep daily counts for the median and recurrence even after the historical union has saturated.
		day := int(r.Timestamp.Sub(historyStart) / (24 * time.Hour))
		if prefixesByDay[day] == nil {
			prefixesByDay[day] = make(map[network]struct{})
		}
		addCappedDistinct(prefixesByDay[day], prefix, fingerprintPrefixOverflow)
	}
	stats := common.FingerprintStats{
		DailyPrefixes:        uint32(len(dailyPrefixes)),
		HistoricalPrefixes:   uint32(len(historicalPrefixes)),
		DailyProperties:      uint32(len(dailyProperties)),
		HistoricalProperties: uint32(len(historicalProperties)),
	}
	counts := make([]uint32, 0, len(prefixesByDay))
	for _, prefixes := range prefixesByDay {
		if len(prefixes) == 0 {
			continue
		}
		counts = append(counts, uint32(len(prefixes)))
		if len(prefixes) >= int(suspiciousPrefixes) {
			stats.SuspiciousDays++
		}
	}
	if len(counts) > 0 {
		slices.Sort(counts)
		stats.MedianDailyPrefixes = counts[len(counts)/2]
	}
	return stats
}
