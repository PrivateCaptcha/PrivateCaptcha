package difficulty

import (
	"hash/maphash"
	"math/bits"
)

// Keep the seed stable so repeated visits from the same network always set the same bits
var networkSeed = maphash.MakeSeed()

// Each masked network sets one bit in each 32-bit half. We care most about detecting the third network.
// With uniform hashes, at least one half sees all three networks 99.16% of the time, versus 95.36% for a
// single 64-bit bitmap. We trade accuracy at higher counts for eight bytes per profile and no per-network allocations.
type networkBitmap uint64

func prefixMask(family uint8, prefix uint64) networkBitmap {
	// MaskedIPPrefix uses at most 48 bits, leaving room to distinguish IPv4 and IPv6 with equal prefix values
	network := uint64(family)<<48 | prefix
	return networkMask(maphash.Comparable(networkSeed, network))
}

func networkMask(hash uint64) networkBitmap {
	return networkBitmap(1)<<(hash&31) | networkBitmap(1)<<(32+((hash>>5)&31))
}

func (b networkBitmap) count() uint32 {
	// Both halves see the same traffic, so even the larger count is a lower bound. The score saturates at 32.
	return uint32(max(bits.OnesCount32(uint32(b)), bits.OnesCount32(uint32(b>>32))))
}
