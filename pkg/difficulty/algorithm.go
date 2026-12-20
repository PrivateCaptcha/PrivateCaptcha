package difficulty

import (
	"math"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
)

type Algorithm interface {
	// Pass counts so other algorithms can combine this history with their own signals, such as network classification
	Difficulty(
		propertyData *leakybucket.AddResult,
		userData *leakybucket.AddResult,
		property Property,
		traffic leakybucket.PropertyTraffic,
		history common.FingerprintStats,
	) uint8
}

// Unlike SaaS version, self-hosting installation has no privilege of having enriched (or even aggregated) global
// data on requesters at large, so we weight property patterns more than users. SaaS version is waay more nuanced.
type SelfHostingAlgorithm struct {
	propertyRefMin float64
}

func NewDifficultyAlgorithm(propertyBucketSize time.Duration) *SelfHostingAlgorithm {
	// TODO: Make a self-hosting env config for algorithm tuning
	const propertyMinRPS = 0.25 /*average rps for self-hosting?*/
	return &SelfHostingAlgorithm{
		propertyRefMin: propertyMinRPS * propertyBucketSize.Seconds(),
	}
}

func (a *SelfHostingAlgorithm) Difficulty(
	propertyData *leakybucket.AddResult,
	userData *leakybucket.AddResult,
	property Property,
	traffic leakybucket.PropertyTraffic,
	history common.FingerprintStats,
) uint8 {
	minDifficulty := float64(max(int16(common.MinDifficultyLevel), min(property.Level(), int16(common.MaxDifficultyLevel))))

	growth := growthMultiplier(property.Growth())
	if growth <= 0 {
		return uint8(min(minDifficulty, 255.0))
	}

	return a.requestsToDifficulty(userData.CurrLevel,
		propertyData.CurrLevel,
		propertyData.LeakRate,
		traffic.VerificationRate,
		minDifficulty,
		growth,
		FingerprintDifficulty(history),
	)
}

// Both stores use the same cutoffs as the scorer. Once a count earns the maximum score, returning a larger
// number adds no information. Weekly counts need seven times the daily limits because we divide them by seven.
const (
	FingerprintHistoryDays       = 7
	FingerprintPrefixAllowance   = 2
	FingerprintPropertyAllowance = 1
	fingerprintPrefixDoublings   = 4
	fingerprintPropertyDoublings = 8
	FingerprintDailyPrefixCap    = FingerprintPrefixAllowance << fingerprintPrefixDoublings
	FingerprintDailyPropertyCap  = FingerprintPropertyAllowance << fingerprintPropertyDoublings
)

// FingerprintDifficulty adds work when a client profile rotates through many networks. An attacker can spread
// requests across IPs and stay below live rate limits, yet keep using the same profile. We count the distinct
// IPv4 /24 and IPv6 /48 prefixes that requested puzzles with that fingerprint.
//
// This gives us extra difficulty levels, not a probability of abuse. Many unrelated browsers can share a JA4,
// while a fallback based on an IP usually covers just one prefix. Neither tells us how often one person moves.
//
// People switch networks in normal use. Fukuda, Asai and Nagami (IMC 2015, section 3.4, table 5) found that
// about 40% of WiFi users in their Tokyo sample connected to at least two access points in a day. On 3.2% of
// user-days they used four or more. Several access points can share a public IP, and one device can use IPv4,
// IPv6, a VPN or a mobile carrier. The study supports allowing some movement but gives no exact prefix cutoff.
// https://conferences2.sigcomm.org/imc/2015/papers/p253.pdf
//
// In one day, six profiles we independently identified as abusive used 43-352 prefixes and visited 2-21
// properties. We used those numbers to check the scale, not to fit the thresholds. Solving a puzzle successfully
// does not tell us whether the client is legitimate.
//
// For adaptive properties, requestsToDifficulty scales live traffic with growth but adds these levels directly.
// This gives network rotation the same cost on slow and fast settings. Constant difficulty ignores both signals.
func FingerprintDifficulty(stats common.FingerprintStats) float64 {
	const (
		// Allow two networks for free, for example home and mobile. Each doubling after that adds four levels:
		// 4, 8, 16 and 32 networks add 4, 8, 12 and 16 levels. Eight levels double the work, so even an attack
		// on a single property can cost 4x as much from network rotation alone.
		networkCap   = 16.0
		networkSlope = networkCap / fingerprintPrefixDoublings

		// Visiting several properties is a weaker signal because one operator can run several sites for the same
		// audience. Each doubling above one property adds half a level, so 16 add just two levels. We stop at
		// four levels to limit the cost of visiting many sites to sqrt(2) times the work.
		propertyCap   = 4.0
		propertySlope = propertyCap / fingerprintPropertyDoublings

		// Repeated rotation can add up to four levels, just like visiting many sites. Together they can only
		// raise the total from 16 to 20 levels. That limits the cost for shared profiles to 2^(20/8) ~ 5.66x.
		persistenceCap = 4
		totalCap       = networkCap + propertyCap
	)

	// Use the last week so rotation still costs work on the first request today. Count each network or property
	// once across the week and divide by seven, including quiet days. A past burst then needs seven times today's
	// spread to have the same effect. Take the larger score so revisiting the same networks does not pay twice.
	weeklyPrefixes := float64(stats.WeeklyPrefixes) / FingerprintHistoryDays
	daily := spreadLevels(float64(stats.DailyPrefixes), FingerprintPrefixAllowance, networkSlope, networkCap)
	weekly := spreadLevels(weeklyPrefixes, FingerprintPrefixAllowance, networkSlope, networkCap)

	// Reusing the same eight networks on five days looks like a single day in the weekly count. So count days
	// with at least eight networks separately: that is where the work doubles, well above ordinary movement.
	// Each such day adds one level at 32 networks today, half a level at eight and nothing at two. This only
	// increases the cost of rotation seen today. Stop at four days because that already covers most of the week.
	persistence := float64(min(stats.SuspiciousDays, persistenceCap)) * daily / networkCap

	properties := max(float64(stats.DailyProperties), float64(stats.WeeklyProperties)/FingerprintHistoryDays)
	propertyLevels := spreadLevels(properties, FingerprintPropertyAllowance, propertySlope, propertyCap)
	return min(totalCap, max(daily, weekly)+persistence+propertyLevels)
}

func spreadLevels(count, allowance, levelsPerDoubling, maxLevels float64) float64 {
	if count <= allowance {
		return 0
	}
	return min(maxLevels, levelsPerDoubling*math.Log2(count/allowance))
}

/*
* On the client side, difficulty is the logarithmic encoding of work. So work(d) = 2^(d/8)
* (1 step of difficulty change incurrs 2^(1/8) jump in computations => for +100% computations we do +8 difficulty)
* Generally, work multiplier = 2^(delta_D / 8), where (delta_D is change in difficulty) => (solving for delta_D)
* delta_D = 8 * log2(work multiplier)
*
* So to generalize, we will have
* final_difficulty = base_difficulty + 8 * log2(extra work multiplier)
*
* In our calculations:
* - user bucket level (u) is "requests above the leak target (that have not yet decayed)"
* - property bucket level (p) is "accumulated deviation" from the running mean
*
* To add `u + p` directly for our calculation we need to normalize them. (u/U8) and (p/P8), where
* U8/P8 - how many user/property requests (over the limit) produce +100% computations.
* e.g. If (u == U8), then each user request contributs one "doubling" unit of difficulty
*
* Finally, "The Model" for `work multiplier` (simplified) is:
* F(u, p, v) = (1 + u/U8)^(g * wu) * (1 + p/P8 + v)^(g * wp)
* where v = min(max(verificationRate, 1/verificationRate), 8) - 1 measures bounded verification imbalance
* and `wp` and `wu` are respective weights of how much user and property levels measure.
* Both components are multiplied to make user and property levels cross-dependent (e.g. a suspicious user during a property-wide spike affects more).
*
* Also we don't simply "weight" them. To make sure we don't exceed 255, we calculate actual available "headspace"
* (255 - minDifficulty) and fit it in.
*
* In terms of "slow" growth, we currently select y=log2(1+x) function.
*
* Knobs:
* P8 is kind of the most imporant one - how to scale property level. We define P8 = K * LeakRate, where
* LeakRate is expected number of requests per interval, K is the "model" constant - number of normal bucket equivalents
* that our var leaky bucket "anomaly" level accumulates. So K*LeakRate is kind of "accumulated excess measured in normal property buckets".
* e.g. 4*LeakRate => "property has accumulated excess equal to about 4 normal buckets of traffic during leak interval"
* Also: we have to cap P8 from below because fresh properties don't yet have good learned data (leak rate), but choosing
* good lower cap is not obvious either. We ground it with "expected" minimal RPS for the property (x property bucket size).
 */

func (a *SelfHostingAlgorithm) requestsToDifficulty(
	userLevel leakybucket.TLevel,
	propertyLevel leakybucket.TLevel,
	propertyLeakRate float64,
	verificationRate float64,
	baseDifficulty float64,
	growth float64,
	historyLevels float64,
) uint8 {
	if baseDifficulty >= 255.0 {
		return 255
	}

	headroomDifficulty := 255.0 - baseDifficulty
	if headroomDifficulty <= 0 {
		return 255
	}

	const (
		userRef            = 8.0 // U8
		propertyRefBuckets = 4.0 // K
		wu                 = 1.0 // weight of user component
		wp                 = 1.0 // weight of property component
		totalWeight        = wu + wp
	)

	propertyRefLeak := propertyRefBuckets * propertyLeakRate
	propertyRef := max(a.propertyRefMin, propertyRefLeak)

	u := float64(userLevel)
	p := float64(propertyLevel)

	// Raw pressure is measured in "work doubling units" (e.g. userRawPressure == 1 means "user component asks +100 work")
	userRawPressure := log2p(u/userRef) * wu / totalWeight
	propertyRawPressure := log2p(p/propertyRef+VerificationRateDeviation(verificationRate)) * wp / totalWeight
	rawPressure := userRawPressure + propertyRawPressure

	headroom := headroomDifficulty / 8.0
	// Growth scales only live traffic. Applying it to history would weaken rotation detection on slow settings
	// and exceed the 20-level cap on fast ones. Convert history to work doublings, then clamp and round once.
	effectivePressure := math.Min(headroom, growth*rawPressure+historyLevels/8.0)
	difficulty := baseDifficulty + math.Round(8.0*effectivePressure)
	if difficulty >= 255.0 {
		return 255
	}

	return uint8(difficulty)
}

func VerificationRateDeviation(rate float64) float64 {
	const maxVerificationRateRatio = 8.0

	if math.IsNaN(rate) || rate == 1.0 {
		return 0
	}
	if rate <= 0 {
		return maxVerificationRateRatio - 1.0
	}
	if rate < 1.0 {
		rate = 1.0 / rate
	}
	return min(rate, maxVerificationRateRatio) - 1.0
}

func log2p(x float64) float64 {
	if x <= 0 {
		return 0
	}
	return math.Log1p(x) / math.Ln2
}

func growthMultiplier(level dbgen.DifficultyGrowth) float64 {
	switch level {
	case dbgen.DifficultyGrowthSlow:
		return 0.5
	case dbgen.DifficultyGrowthMedium:
		return 1.0
	case dbgen.DifficultyGrowthFast:
		return 1.5
	case dbgen.DifficultyGrowthConstant:
		return 0.0
	default:
		return 1.0
	}
}
