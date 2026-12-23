package common

import randv2 "math/rand/v2"

type TFingerprint = uint64

func RandomFingerprint() TFingerprint {
	return randv2.Uint64()
}

// FingerprintStats counts distinct networks and properties for today (UTC) and the preceding three complete days.
// A network or property seen on several completed days counts only once in the historical total.
type FingerprintStats struct {
	DailyPrefixes        uint32
	HistoricalPrefixes   uint32
	MedianDailyPrefixes  uint32 // Upper median of completed days with known networks.
	DailyProperties      uint32
	HistoricalProperties uint32
	SuspiciousDays       uint32
}

// FingerprintQueryParams prioritizes the stronger daily or historical network spread, favoring today on ties.
// A completed day counts toward SuspiciousDays if it has at least SuspiciousPrefixes distinct networks.
type FingerprintQueryParams struct {
	Limit              int
	SuspiciousPrefixes uint32
}
