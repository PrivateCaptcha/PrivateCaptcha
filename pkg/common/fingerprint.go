package common

import randv2 "math/rand/v2"

type TFingerprint = uint64

func RandomFingerprint() TFingerprint {
	return randv2.Uint64()
}

// FingerprintStats counts distinct networks and properties for today's UTC issuances and the preceding week.
// A network or property seen on several days counts only once in the weekly total.
type FingerprintStats struct {
	DailyPrefixes    uint32
	WeeklyPrefixes   uint32
	DailyProperties  uint32
	WeeklyProperties uint32
	SuspiciousDays   uint32
}

// FingerprintQueryParams prioritizes the stronger daily or weekly network spread, favoring today on ties.
// A completed day counts toward SuspiciousDays if it has at least SuspiciousPrefixes distinct networks.
type FingerprintQueryParams struct {
	Limit              int
	SuspiciousPrefixes uint32
}
