package common

import "math"

type DifficultyLevel uint8

// DifficultyBreakdown records applied difficulty steps. A zero base means no breakdown was recorded.
type DifficultyBreakdown struct {
	Base        uint8
	Property    uint8
	User        uint8
	Fingerprint uint8
}

// Round cumulative steps so the parts add up to the once-rounded difficulty, even at the cap.
func NewDifficultyBreakdown(base, property, user, fingerprint float64) DifficultyBreakdown {
	live := property + user
	floor := uint8(min(255, base+math.Round(property)))
	withUser := uint8(min(255, base+math.Round(live)))
	total := uint8(min(255, base+math.Round(live+fingerprint)))
	return DifficultyBreakdown{
		Base:        uint8(base),
		Property:    floor - uint8(base),
		User:        withUser - floor,
		Fingerprint: total - withUser,
	}
}

func (d DifficultyBreakdown) Total() uint8 {
	return d.Base + d.Property + d.User + d.Fingerprint
}

const (
	// difficulty scales on an exponential curve defined by 2^(d/8) so 1 step of
	// difficulty change incurrs 2^(1/8) = 1.0905077 jump in computations (9.05%)
	// so to get +100% computations we use 8 difficulty steps (so +16 steps is 300%)
	DifficultyDelta                       = 16
	DifficultyLevelSmall  DifficultyLevel = 152
	DifficultyLevelMedium DifficultyLevel = DifficultyLevelSmall + DifficultyDelta
	DifficultyLevelHigh   DifficultyLevel = DifficultyLevelMedium + DifficultyDelta
	MaxDifficultyLevel    DifficultyLevel = 255
	MinDifficultyLevel    DifficultyLevel = 1
)
