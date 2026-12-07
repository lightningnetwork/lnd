package reputation

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/chacha20"
)

var testSalt = [32]byte{1, 2, 3}

// testLimits are the limits of a default lnd channel: 483 slots and 1 BTC in
// flight.
var testLimits = ChannelLimits{
	MaxAcceptedHTLCs: 483,
	MaxInFlight:      100_000_000_000,
}

// TestBucketSizes checks how the channel limits are split between the
// buckets, including the small channel case where everything is general.
func TestBucketSizes(t *testing.T) {
	t.Parallel()

	t.Run("default split", func(t *testing.T) {
		t.Parallel()

		b := newResourceBuckets(chanID(1), testLimits, 40, 20, testSalt)

		require.EqualValues(t, 193, b.general.slots)
		require.EqualValues(t, 40_000_000_000, b.general.liquidity)
		require.EqualValues(t, 96, b.congestion.slots)
		require.EqualValues(t, 20_000_000_000, b.congestion.liquidity)
		require.EqualValues(t, 194, b.protected.slots)
		require.EqualValues(t, 40_000_000_000, b.protected.liquidity)

		// max(5, 5% of 193) pair slots, each worth liquidity / slots.
		require.EqualValues(t, 9, b.general.allocation)
		require.EqualValues(
			t, 40_000_000_000/193, b.general.slotLiquidity,
		)
	})

	t.Run("never exceeds the limits", func(t *testing.T) {
		t.Parallel()

		limits := ChannelLimits{MaxAcceptedHTLCs: 7, MaxInFlight: 1001}
		b := newResourceBuckets(chanID(1), limits, 60, 30, testSalt)

		slots := b.general.slots + b.congestion.slots +
			b.protected.slots
		require.Equal(t, limits.MaxAcceptedHTLCs, slots)

		liquidity := b.general.liquidity + b.congestion.liquidity +
			b.protected.liquidity
		require.Equal(t, limits.MaxInFlight, liquidity)
	})

	t.Run("small channel is all general", func(t *testing.T) {
		t.Parallel()

		// 40% of 12 slots is 4, below the minimum pair allocation.
		limits := ChannelLimits{MaxAcceptedHTLCs: 12, MaxInFlight: 1200}
		b := newResourceBuckets(chanID(1), limits, 40, 20, testSalt)

		require.EqualValues(t, 12, b.general.slots)
		require.EqualValues(t, 1200, b.general.liquidity)
		require.Zero(t, b.congestion.slots)
		require.Zero(t, b.protected.slots)
		require.EqualValues(t, 5, b.general.allocation)
	})

	t.Run("allocation capped at the slots", func(t *testing.T) {
		t.Parallel()

		limits := ChannelLimits{MaxAcceptedHTLCs: 3, MaxInFlight: 300}
		b := newResourceBuckets(chanID(1), limits, 40, 20, testSalt)

		require.EqualValues(t, 3, b.general.allocation)
		require.Equal(
			t, []uint16{0, 1, 2}, b.general.pairSlots(chanID(2)),
		)
	})
}

// TestSlotAssignment pins the slot assignment to the construction BOLT #1280
// describes and checks its properties: distinct slots in range, stable for a
// salt and pair, different across salts and pairs.
func TestSlotAssignment(t *testing.T) {
	t.Parallel()

	const total, allocation = 193, 9

	slots := assignSlots(testSalt, chanID(1), chanID(2), total, allocation)
	require.Len(t, slots, allocation)

	// Recompute the assignment directly from the spec's description.
	in, out := chanID(1), chanID(2)
	nonce := sha256.Sum256(append(in[:], out[:]...))
	stream, err := chacha20.NewUnauthenticatedCipher(
		testSalt[:], nonce[:12],
	)
	require.NoError(t, err)

	var want []uint16
	seen := make(map[uint16]bool)
	for len(want) < allocation {
		var buf [4]byte
		stream.XORKeyStream(buf[:], buf[:])
		slot := uint16(binary.LittleEndian.Uint32(buf[:]) % total)
		if seen[slot] {
			continue
		}

		seen[slot] = true
		want = append(want, slot)
	}
	require.Equal(t, want, slots)

	for _, slot := range slots {
		require.Less(t, slot, uint16(total))
	}

	require.Equal(
		t, slots,
		assignSlots(testSalt, chanID(1), chanID(2), total, allocation),
		"assignment not stable",
	)

	otherSalt := [32]byte{9}
	require.NotEqual(
		t, slots,
		assignSlots(otherSalt, chanID(1), chanID(2), total, allocation),
		"salt has no effect",
	)

	require.NotEqual(
		t, slots,
		assignSlots(testSalt, chanID(1), chanID(3), total, allocation),
		"pair has no effect",
	)

	require.NotEqual(
		t, slots,
		assignSlots(testSalt, chanID(2), chanID(1), total, allocation),
		"direction has no effect",
	)
}

// TestHTLCSlots checks how many general slots an HTLC takes for its amount.
func TestHTLCSlots(t *testing.T) {
	t.Parallel()

	g := newGeneralBucket(chanID(1), 100, 100_000, testSalt)
	require.EqualValues(t, 1000, g.slotLiquidity)

	require.EqualValues(t, 1, g.htlcSlots(0))
	require.EqualValues(t, 1, g.htlcSlots(1))
	require.EqualValues(t, 1, g.htlcSlots(1000))
	require.EqualValues(t, 2, g.htlcSlots(1001))
	require.EqualValues(t, 5, g.htlcSlots(5000))

	// Anything beyond the allocation is capped just above it.
	require.EqualValues(t, g.allocation+1, g.htlcSlots(100_000))

	// Without liquidity per slot every HTLC takes one slot.
	g = newGeneralBucket(chanID(1), 100, 50, testSalt)
	require.EqualValues(t, 1, g.htlcSlots(1_000_000))
}

// TestGeneralBucketReserve checks that a pair can only fill its own slots,
// that slots shared between pairs hold one HTLC, and that released slots can
// be reused.
func TestGeneralBucketReserve(t *testing.T) {
	t.Parallel()

	g := newGeneralBucket(chanID(1), 100, 100_000, testSalt)
	require.EqualValues(t, 5, g.allocation)

	// Five single slot HTLCs fill the pair, the sixth does not fit.
	var taken [][]uint16
	for i := range 5 {
		slots, ok := g.reserve(chanID(2), 1000)
		require.True(t, ok, "htlc %d", i)
		require.Len(t, slots, 1)
		taken = append(taken, slots)
	}
	_, ok := g.reserve(chanID(2), 1)
	require.False(t, ok)
	require.EqualValues(t, 95, g.free)
	require.False(t, g.saturated())

	// Another pair with free slots is unaffected, except for any slot it
	// shares with the filled pair.
	shared := 0
	for _, slot := range g.pairSlots(chanID(3)) {
		if g.occupied[slot] {
			shared++
		}
	}
	for i := range 5 - shared {
		_, ok := g.reserve(chanID(3), 1000)
		require.True(t, ok, "htlc %d", i)
	}
	_, ok = g.reserve(chanID(3), 1000)
	require.False(t, ok)

	// Releasing one HTLC of the first pair makes room for one more.
	g.release(taken[0])
	_, ok = g.reserve(chanID(2), 1000)
	require.True(t, ok)

	// A larger HTLC needs several free slots at once.
	g.release(taken[1])
	g.release(taken[2])
	_, ok = g.reserve(chanID(2), 3000)
	require.False(t, ok)
	_, ok = g.reserve(chanID(2), 2000)
	require.True(t, ok)

	// Releasing a free slot is harmless.
	fresh := newGeneralBucket(chanID(1), 100, 100_000, testSalt)
	fresh.release([]uint16{0, 1})
	require.EqualValues(t, 100, fresh.free)
}

// TestGeneralBucketSaturated checks that the bucket reports saturation only
// once every slot, across all pairs, is occupied.
func TestGeneralBucketSaturated(t *testing.T) {
	t.Parallel()

	g := newGeneralBucket(chanID(1), 6, 600, testSalt)
	require.EqualValues(t, 5, g.allocation)

	// Fill the slots from many pairs until nothing fits anywhere.
	for pair := uint64(2); !g.saturated(); pair++ {
		require.Less(t, pair, uint64(100), "bucket never saturated")
		for {
			if _, ok := g.reserve(chanID(pair), 100); !ok {
				break
			}
		}
	}

	require.Zero(t, g.free)
	for _, occupied := range g.occupied {
		require.True(t, occupied)
	}

	g.release([]uint16{0})
	require.False(t, g.saturated())
}

// TestSimpleBucket checks the slot and liquidity accounting of the congestion
// and protected buckets.
func TestSimpleBucket(t *testing.T) {
	t.Parallel()

	b := simpleBucket{slots: 2, liquidity: 1000}
	require.EqualValues(t, 500, b.slotLiquidity())

	require.True(t, b.fits(600))
	b.add(600)

	// The second slot is free but the liquidity is not.
	require.False(t, b.fits(500))
	require.True(t, b.fits(400))
	b.add(400)

	require.False(t, b.fits(0))

	b.remove(600)
	require.True(t, b.fits(600))

	empty := simpleBucket{}
	require.False(t, empty.fits(0))
	require.Zero(t, empty.slotLiquidity())
}

// TestForgetPair checks that a forgotten pair is assigned afresh, with the
// same slots since the assignment is deterministic.
func TestForgetPair(t *testing.T) {
	t.Parallel()

	g := newGeneralBucket(chanID(1), 100, 100_000, testSalt)
	slots := g.pairSlots(chanID(2))
	require.Len(t, g.assigned, 1)

	g.forget(chanID(2))
	require.Empty(t, g.assigned)
	require.Equal(t, slots, g.pairSlots(chanID(2)))
}

// TestBucketString checks the bucket names used in log lines.
func TestBucketString(t *testing.T) {
	t.Parallel()

	require.Equal(t, "none", bucketNone.String())
	require.Equal(t, "general", bucketGeneral.String())
	require.Equal(t, "congestion", bucketCongestion.String())
	require.Equal(t, "protected", bucketProtected.String())
	require.Equal(t, "bucket(9)", bucket(9).String())
}
