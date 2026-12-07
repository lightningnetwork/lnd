package reputation

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/lightningnetwork/lnd/lnwire"
	"golang.org/x/crypto/chacha20"
)

const (
	// minPairAllocation is the smallest number of general bucket slots a
	// pair of channels is assigned: max(5, 5% of the general slots).
	minPairAllocation = 5

	// pairAllocationPercent is the share of the general bucket's slots a
	// pair of channels is assigned.
	pairAllocationPercent = 5
)

// ChannelLimits are the limits the local node places on the HTLCs a peer may
// add to a channel: its max_accepted_htlcs and max_htlc_value_in_flight_msat
// for the channel. They size the channel's resource buckets.
type ChannelLimits struct {
	// MaxAcceptedHTLCs is the number of HTLCs the peer may have in flight
	// on the channel.
	MaxAcceptedHTLCs uint16

	// MaxInFlight is the value the peer may have in flight on the
	// channel.
	MaxInFlight lnwire.MilliSatoshi
}

// bucket names the resource bucket an HTLC occupies on its incoming channel.
type bucket uint8

const (
	// bucketNone is used when the HTLC occupies no bucket: the channel's
	// limits are unknown, or a replayed HTLC did not fit anywhere.
	bucketNone bucket = iota

	// bucketGeneral is the bucket open to all traffic, where each pair of
	// channels is restricted to a few slots.
	bucketGeneral

	// bucketCongestion is the bucket for peers without reputation once
	// the general bucket is full.
	bucketCongestion

	// bucketProtected is the bucket reserved for peers with sufficient
	// reputation.
	bucketProtected
)

// String returns the bucket's name.
func (b bucket) String() string {
	switch b {
	case bucketNone:
		return "none"
	case bucketGeneral:
		return "general"
	case bucketCongestion:
		return "congestion"
	case bucketProtected:
		return "protected"
	default:
		return fmt.Sprintf("bucket(%d)", b)
	}
}

// resourceBuckets splits an incoming channel's slots and liquidity into the
// general, congestion and protected buckets of BOLT #1280. All three are
// sized from the channel's limits so that together they never exceed them.
type resourceBuckets struct {
	general    generalBucket
	congestion simpleBucket
	protected  simpleBucket
}

// newResourceBuckets sizes the buckets of the incoming channel chanID from
// its limits. generalPercent and congestionPercent are the shares of the
// limits given to those buckets; the protected bucket takes the rest. A
// channel too small for the general bucket to give each pair its minimum
// allocation puts everything in the general bucket, as the spec recommends.
func newResourceBuckets(chanID lnwire.ChannelID, limits ChannelLimits,
	generalPercent, congestionPercent uint8,
	salt [32]byte) *resourceBuckets {

	slots := uint32(limits.MaxAcceptedHTLCs)
	liquidity := uint64(limits.MaxInFlight)

	generalSlots := slots * uint32(generalPercent) / 100
	generalLiquidity := liquidity * uint64(generalPercent) / 100

	congestionSlots := slots * uint32(congestionPercent) / 100
	congestionLiquidity := liquidity * uint64(congestionPercent) / 100

	if generalSlots < minPairAllocation {
		generalSlots, generalLiquidity = slots, liquidity
		congestionSlots, congestionLiquidity = 0, 0
	}

	protectedSlots := slots - generalSlots - congestionSlots
	protectedLiquidity := liquidity - generalLiquidity -
		congestionLiquidity

	return &resourceBuckets{
		general: newGeneralBucket(
			chanID, uint16(generalSlots),
			lnwire.MilliSatoshi(generalLiquidity), salt,
		),
		congestion: simpleBucket{
			slots:     uint16(congestionSlots),
			liquidity: lnwire.MilliSatoshi(congestionLiquidity),
		},
		protected: simpleBucket{
			slots:     uint16(protectedSlots),
			liquidity: lnwire.MilliSatoshi(protectedLiquidity),
		},
	}
}

// simpleBucket counts the HTLCs and liquidity in flight in a bucket where
// each HTLC takes one slot.
type simpleBucket struct {
	slots         uint16
	used          uint16
	liquidity     lnwire.MilliSatoshi
	usedLiquidity lnwire.MilliSatoshi
}

// fits reports whether an HTLC of the given amount has room in the bucket.
func (b *simpleBucket) fits(amt lnwire.MilliSatoshi) bool {
	return b.used < b.slots && b.usedLiquidity+amt <= b.liquidity
}

// add takes a slot and the amount from the bucket.
func (b *simpleBucket) add(amt lnwire.MilliSatoshi) {
	b.used++
	b.usedLiquidity += amt
}

// remove returns a slot and the amount to the bucket.
func (b *simpleBucket) remove(amt lnwire.MilliSatoshi) {
	b.used--
	b.usedLiquidity -= amt
}

// slotLiquidity is the bucket's liquidity per slot, which bounds the amount
// of an HTLC that may use the congestion bucket.
func (b *simpleBucket) slotLiquidity() lnwire.MilliSatoshi {
	if b.slots == 0 {
		return 0
	}

	return b.liquidity / lnwire.MilliSatoshi(b.slots)
}

// generalBucket is the bucket open to all traffic. Each pair of incoming and
// outgoing channels is assigned a small, salted subset of its slots, so that
// one outgoing channel cannot fill the whole bucket.
type generalBucket struct {
	// chanID is the incoming channel the bucket belongs to.
	chanID lnwire.ChannelID

	// salt keys the slot assignment, so a peer cannot predict its slots.
	salt [32]byte

	// slots and liquidity are the bucket's totals.
	slots     uint16
	liquidity lnwire.MilliSatoshi

	// slotLiquidity is liquidity / slots. An HTLC occupies as many slots
	// as its amount covers of it, at least one.
	slotLiquidity lnwire.MilliSatoshi

	// allocation is the number of slots each pair is assigned.
	allocation uint16

	// occupied marks the slots holding an HTLC. free counts the rest.
	occupied []bool
	free     uint16

	// assigned caches the slots assigned to each outgoing channel.
	assigned map[lnwire.ChannelID][]uint16
}

// newGeneralBucket sizes a general bucket with the given slots and liquidity.
func newGeneralBucket(chanID lnwire.ChannelID, slots uint16,
	liquidity lnwire.MilliSatoshi, salt [32]byte) generalBucket {

	allocation := uint32(slots) * pairAllocationPercent / 100
	if allocation < minPairAllocation {
		allocation = minPairAllocation
	}
	if allocation > uint32(slots) {
		allocation = uint32(slots)
	}

	var slotLiquidity lnwire.MilliSatoshi
	if slots > 0 {
		slotLiquidity = liquidity / lnwire.MilliSatoshi(slots)
	}

	return generalBucket{
		chanID:        chanID,
		salt:          salt,
		slots:         slots,
		liquidity:     liquidity,
		slotLiquidity: slotLiquidity,
		allocation:    uint16(allocation),
		occupied:      make([]bool, slots),
		free:          slots,
		assigned:      make(map[lnwire.ChannelID][]uint16),
	}
}

// htlcSlots returns the number of slots an HTLC of the given amount occupies:
// max(1, ceil(amt / slotLiquidity)). The result is capped just above the
// pair allocation, since more can never fit anyway.
func (g *generalBucket) htlcSlots(amt lnwire.MilliSatoshi) uint16 {
	if g.slotLiquidity == 0 {
		return 1
	}

	slots := (uint64(amt) + uint64(g.slotLiquidity) - 1) /
		uint64(g.slotLiquidity)
	if slots < 1 {
		return 1
	}
	if slots > uint64(g.allocation) {
		return g.allocation + 1
	}

	return uint16(slots)
}

// pairSlots returns the slots assigned to the pair of this bucket's channel
// and the outgoing channel. The assignment is deterministic for a salt: a
// ChaCha20 stream keyed with the salt and a nonce derived from both channel
// ids is read four bytes at a time, each read taken modulo the slot count,
// until the allocation is filled with distinct slots.
func (g *generalBucket) pairSlots(outgoing lnwire.ChannelID) []uint16 {
	if slots, ok := g.assigned[outgoing]; ok {
		return slots
	}

	slots := assignSlots(g.salt, g.chanID, outgoing, g.slots, g.allocation)
	g.assigned[outgoing] = slots

	return slots
}

// assignSlots implements the BOLT #1280 slot assignment for a pair of
// channels.
func assignSlots(salt [32]byte, incoming, outgoing lnwire.ChannelID,
	total, allocation uint16) []uint16 {

	if allocation >= total {
		slots := make([]uint16, total)
		for i := range slots {
			slots[i] = uint16(i)
		}

		return slots
	}

	nonceHash := sha256.Sum256(append(incoming[:], outgoing[:]...))

	// The salt and nonce have the sizes the cipher requires, so this
	// cannot fail.
	stream, err := chacha20.NewUnauthenticatedCipher(
		salt[:], nonceHash[:chacha20.NonceSize],
	)
	if err != nil {
		panic(fmt.Sprintf("chacha20 stream: %v", err))
	}

	var (
		zero  [4]byte
		buf   [4]byte
		seen  = make(map[uint16]struct{}, allocation)
		slots = make([]uint16, 0, allocation)
	)
	for len(slots) < int(allocation) {
		stream.XORKeyStream(buf[:], zero[:])

		slot := uint16(binary.LittleEndian.Uint32(buf[:]) %
			uint32(total))
		if _, ok := seen[slot]; ok {
			continue
		}

		seen[slot] = struct{}{}
		slots = append(slots, slot)
	}

	return slots
}

// reserve takes the slots an HTLC of the given amount needs from the pair's
// assigned slots. It returns the slots taken, or false if the pair does not
// have enough free ones.
func (g *generalBucket) reserve(outgoing lnwire.ChannelID,
	amt lnwire.MilliSatoshi) ([]uint16, bool) {

	need := g.htlcSlots(amt)

	var free []uint16
	for _, slot := range g.pairSlots(outgoing) {
		if g.occupied[slot] {
			continue
		}

		free = append(free, slot)
		if len(free) == int(need) {
			break
		}
	}

	if len(free) < int(need) {
		return nil, false
	}

	for _, slot := range free {
		g.occupied[slot] = true
	}
	g.free -= need

	return free, true
}

// release returns the given slots to the bucket.
func (g *generalBucket) release(slots []uint16) {
	for _, slot := range slots {
		if !g.occupied[slot] {
			continue
		}

		g.occupied[slot] = false
		g.free++
	}
}

// saturated reports whether every slot of the bucket is occupied.
func (g *generalBucket) saturated() bool {
	return g.free == 0
}

// forget drops the cached slot assignment of an outgoing channel.
func (g *generalBucket) forget(outgoing lnwire.ChannelID) {
	delete(g.assigned, outgoing)
}
