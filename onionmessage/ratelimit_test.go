package onionmessage

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// msgBytes is the byte count used as the per-Allow token charge across the
// tests. It is intentionally close to the spec-max onion message size so
// that burst budgets in tests closely match real-world worst-case behavior.
const msgBytes = 32 * 1024

// TestGlobalLimiterDisabled verifies that constructing a global limiter with
// a zero rate or zero burst yields a noop limiter that always allows
// traffic regardless of the requested byte count.
func TestGlobalLimiterDisabled(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		kbps       uint64
		burstBytes uint64
	}{
		{"zero kbps", 0, 1024},
		{"zero burst", 1024, 0},
		{"both zero", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lim := NewGlobalLimiter(tc.kbps, tc.burstBytes)
			for range 1000 {
				require.True(t, lim.AllowN(msgBytes))
			}
			// Disabled limiters must be noopLimiters, not
			// countingLimiters, so the disabled sentinel is
			// observable at the type level.
			_, isNoop := lim.(noopLimiter)
			require.True(t, isNoop)
		})
	}
}

// TestGlobalLimiterBurstExhaustion verifies that the global limiter permits
// exactly the configured burst worth of immediate bytes and rejects
// subsequent calls until the bucket refills.
func TestGlobalLimiterBurstExhaustion(t *testing.T) {
	t.Parallel()

	// Burst just large enough for five max-size messages; a very low rate
	// ensures the bucket does not refill within the test window so the
	// burst boundary is observable.
	const burstMessages = 5
	lim := NewGlobalLimiter(1, burstMessages*msgBytes)

	for i := range burstMessages {
		require.True(t, lim.AllowN(msgBytes),
			"burst slot %d should pass", i)
	}
	require.False(t, lim.AllowN(msgBytes), "post-burst call should drop")

	cl, ok := lim.(*countingLimiter)
	require.True(t, ok)
	require.Equal(t, uint64(1), cl.Dropped())
}

// TestPeerRateLimiterDisabled verifies that a per-peer limiter constructed
// with a zero rate or zero burst permits all traffic and never allocates
// per-peer state.
func TestPeerRateLimiterDisabled(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		kbps       uint64
		burstBytes uint64
	}{
		{"zero kbps", 0, 1024},
		{"zero burst", 1024, 0},
		{"both zero", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NewPeerRateLimiter(tc.kbps, tc.burstBytes)
			var peer [33]byte
			peer[0] = 0x02

			for range 1000 {
				require.True(t, p.AllowN(peer, msgBytes))
			}
			require.Equal(t, uint64(0), p.Dropped())
			// No state should have been recorded for the peer.
			require.Equal(t, 0, peerMapLen(p))
		})
	}
}

// TestPeerRateLimiterIsolation verifies that exhausting one peer's bucket
// does not affect a different peer's allowance.
func TestPeerRateLimiterIsolation(t *testing.T) {
	t.Parallel()

	const burstMessages = 3
	p := NewPeerRateLimiter(1, burstMessages*msgBytes)

	var peerA, peerB [33]byte
	peerA[0] = 0x02
	peerB[0] = 0x03

	// Drain peer A's bucket.
	for range burstMessages {
		require.True(t, p.AllowN(peerA, msgBytes))
	}
	require.False(t, p.AllowN(peerA, msgBytes),
		"peer A should be exhausted")

	// Peer B should still have its full burst.
	for i := range burstMessages {
		require.True(t, p.AllowN(peerB, msgBytes),
			"peer B slot %d", i)
	}
	require.False(t, p.AllowN(peerB, msgBytes))

	require.Equal(t, uint64(2), p.Dropped())
}

// TestCountingLimiterFirstDropClaimOnce verifies that FirstDropClaim on a
// countingLimiter returns true exactly once and false on every subsequent
// call, across concurrent goroutines, so that the first-drop info log is
// emitted at most once.
func TestCountingLimiterFirstDropClaimOnce(t *testing.T) {
	t.Parallel()

	// A tiny bucket so that repeated AllowN calls quickly produce drops.
	lim, ok := NewGlobalLimiter(1, msgBytes).(*countingLimiter)
	require.True(t, ok)

	// Drain the bucket.
	require.True(t, lim.AllowN(msgBytes))
	require.False(t, lim.AllowN(msgBytes))

	const workers = 32
	var wins atomic.Uint64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if lim.FirstDropClaim() {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, uint64(1), wins.Load(),
		"FirstDropClaim must be winnable exactly once")

	// A subsequent serial call must also return false.
	require.False(t, lim.FirstDropClaim())
}

// TestPeerRateLimiterFirstDropClaimOnce verifies the same single-win
// guarantee for the per-peer limiter's FirstDropClaim.
func TestPeerRateLimiterFirstDropClaimOnce(t *testing.T) {
	t.Parallel()

	p := NewPeerRateLimiter(1, msgBytes)

	const workers = 32
	var wins atomic.Uint64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.FirstDropClaim() {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, uint64(1), wins.Load())
	require.False(t, p.FirstDropClaim())
}

// TestFirstGlobalDropClaimNoopLimiter verifies that
// IngressLimiter.FirstGlobalDropClaim returns false when the composed
// global limiter is a noop (disabled) limiter: a disabled limiter never
// produces drops and must not claim the first-drop flag.
func TestFirstGlobalDropClaimNoopLimiter(t *testing.T) {
	t.Parallel()

	ingress := NewIngressLimiter(nil, NewGlobalLimiter(0, 0), nil)
	require.False(t, ingress.FirstGlobalDropClaim())
}

// TestPeerRateLimiterConcurrentAllowN exercises concurrent AllowN calls
// across many distinct peers to give the race detector an opportunity to
// observe any missing synchronization around the per-peer registry's
// Load / LoadOrStore path. With the registry now retained for the
// process lifetime, the final entry count should equal the number of
// distinct peers exactly.
func TestPeerRateLimiterConcurrentAllowN(t *testing.T) {
	t.Parallel()

	p := NewPeerRateLimiter(100_000, 8*msgBytes)

	const workers = 8
	const iters = 200

	var wg sync.WaitGroup
	var ops atomic.Uint64
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var key [33]byte
			key[0] = byte(w)
			for range iters {
				p.AllowN(key, msgBytes)
				ops.Add(1)
			}
		}()
	}
	wg.Wait()

	require.Equal(t, uint64(workers*iters), ops.Load())
	// Each worker uses a distinct peer key and entries are never
	// removed, so the registry must contain exactly one entry per
	// worker.
	require.Equal(t, workers, peerMapLen(p))
}

// peerMapLen returns the number of entries in the per-peer registry. It
// exists solely for tests; production code has no need for the registry
// size since each per-peer bucket's own AllowN call already tracks the
// accounting it cares about.
func peerMapLen(p *PeerRateLimiter) int {
	return p.peers.Len()
}

// TestAllowFreebieNilReturnsFreebieErr verifies that when the freebie
// limiter is nil the AllowFreebie lane is closed: every call returns
// ErrFreebieRateLimit regardless of the state of the global bucket,
// because no-channel peers have no other admission path at this layer.
func TestAllowFreebieNilReturnsFreebieErr(t *testing.T) {
	t.Parallel()

	ingress := NewIngressLimiter(
		nil, NewGlobalLimiter(1_000_000, 100*msgBytes), nil,
	)
	var peer [33]byte
	peer[0] = 0x02

	result := ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())
	require.True(t,
		errors.Is(result.Err(), ErrFreebieRateLimit),
	)
}

// TestAllowFreebieEnabledDebitsGlobal verifies that a successful
// freebie pass also debits the global bucket, so the freebie lane is
// a sub-cap of the global cap rather than a parallel pipeline.
func TestAllowFreebieEnabledDebitsGlobal(t *testing.T) {
	t.Parallel()

	// Plenty of freebie budget so only global accounting is observable.
	freebie := NewGlobalLimiter(1_000_000, 100*msgBytes)
	global, ok := NewGlobalLimiter(
		1, 2*msgBytes,
	).(*countingLimiter)
	require.True(t, ok)

	ingress := NewIngressLimiter(nil, global, freebie)
	var peer [33]byte
	peer[0] = 0x02

	// Two successful freebies should consume two messages of global
	// budget.
	result := ingress.AllowFreebie(peer, msgBytes)
	require.NoError(t, result.Err())
	result = ingress.AllowFreebie(peer, msgBytes)
	require.NoError(t, result.Err())

	// A third call must now fail on the global bucket, not the
	// freebie bucket, because the freebie side still has tokens but
	// the global side is drained.
	result = ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())
	require.True(t,
		errors.Is(result.Err(), ErrGlobalRateLimit),
	)
	require.Equal(t, uint64(1), global.Dropped())
}

// TestAllowFreebieDrained verifies that once the freebie bucket is
// exhausted AllowFreebie returns ErrFreebieRateLimit and does not
// touch the global bucket (the freebie side is consulted first).
func TestAllowFreebieDrained(t *testing.T) {
	t.Parallel()

	const burstMessages = 3
	freebie, ok := NewGlobalLimiter(
		1, burstMessages*msgBytes,
	).(*countingLimiter)
	require.True(t, ok)

	// Large global budget so any global drop would be obviously
	// wrong.
	global, ok := NewGlobalLimiter(
		1_000_000, 100*msgBytes,
	).(*countingLimiter)
	require.True(t, ok)

	ingress := NewIngressLimiter(nil, global, freebie)
	var peer [33]byte
	peer[0] = 0x02

	// Drain the freebie bucket.
	for i := range burstMessages {
		result := ingress.AllowFreebie(peer, msgBytes)
		require.NoError(t, result.Err(), "slot %d", i)
	}

	// The next call must fail on the freebie side.
	result := ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())
	require.True(t,
		errors.Is(result.Err(), ErrFreebieRateLimit),
	)
	require.Equal(t, uint64(1), freebie.Dropped())

	// The global bucket must NOT have recorded a drop; it was never
	// consulted on the rejected call.
	require.Equal(t, uint64(0), global.Dropped())
}

// TestAllowFreebieGlobalDrained verifies that when the freebie bucket
// has tokens but the global bucket is drained, AllowFreebie surfaces
// ErrGlobalRateLimit.
func TestAllowFreebieGlobalDrained(t *testing.T) {
	t.Parallel()

	freebie := NewGlobalLimiter(1_000_000, 100*msgBytes)
	global, ok := NewGlobalLimiter(
		1, msgBytes,
	).(*countingLimiter)
	require.True(t, ok)

	ingress := NewIngressLimiter(nil, global, freebie)
	var peer [33]byte
	peer[0] = 0x02

	// First call drains the single-message global bucket.
	result := ingress.AllowFreebie(peer, msgBytes)
	require.NoError(t, result.Err())

	// Second call has freebie budget but no global budget.
	result = ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())
	require.True(t,
		errors.Is(result.Err(), ErrGlobalRateLimit),
	)
	require.Equal(t, uint64(1), global.Dropped())
}

// TestAllowFreebieByteAccounting verifies that each call debits the
// requested byte count from the freebie bucket rather than a
// per-message fixed charge. A bucket exactly sized for one msgBytes
// must refuse a msgBytes+1 call on the first attempt.
func TestAllowFreebieByteAccounting(t *testing.T) {
	t.Parallel()

	freebie, ok := NewGlobalLimiter(1, msgBytes).(*countingLimiter)
	require.True(t, ok)
	global := NewGlobalLimiter(1_000_000, 100*msgBytes)

	ingress := NewIngressLimiter(nil, global, freebie)
	var peer [33]byte
	peer[0] = 0x02

	// A request one byte larger than the burst must fail.
	result := ingress.AllowFreebie(peer, msgBytes+1)
	require.Error(t, result.Err())
	require.True(t,
		errors.Is(result.Err(), ErrFreebieRateLimit),
	)

	// A request of exactly the burst size must pass, and a
	// subsequent 1-byte request must then fail — the first call
	// debited all tokens.
	result = ingress.AllowFreebie(peer, msgBytes)
	require.NoError(t, result.Err())
	result = ingress.AllowFreebie(peer, 1)
	require.Error(t, result.Err())
	require.True(t,
		errors.Is(result.Err(), ErrFreebieRateLimit),
	)
}

// TestFirstFreebieDropClaimNil verifies that FirstFreebieDropClaim
// returns false when the freebie limiter is nil.
func TestFirstFreebieDropClaimNil(t *testing.T) {
	t.Parallel()

	ingress := NewIngressLimiter(nil, nil, nil)
	require.False(t, ingress.FirstFreebieDropClaim())
}

// TestFirstFreebieDropClaimNoopLimiter verifies that
// FirstFreebieDropClaim returns false when the freebie limiter is a
// disabled noopLimiter: a disabled limiter never produces drops and
// must not claim the first-drop flag.
func TestFirstFreebieDropClaimNoopLimiter(t *testing.T) {
	t.Parallel()

	ingress := NewIngressLimiter(nil, nil, NewGlobalLimiter(0, 0))
	require.False(t, ingress.FirstFreebieDropClaim())
}

// TestFirstFreebieDropClaimOnce verifies that once the freebie bucket
// has dropped a message the first-drop flag is claimable exactly once
// and subsequent calls return false.
func TestFirstFreebieDropClaimOnce(t *testing.T) {
	t.Parallel()

	freebie := NewGlobalLimiter(1, msgBytes)
	ingress := NewIngressLimiter(nil, nil, freebie)
	var peer [33]byte
	peer[0] = 0x02

	// Drain the freebie bucket and trigger a drop.
	result := ingress.AllowFreebie(peer, msgBytes)
	require.NoError(t, result.Err())
	result = ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())

	// First claim wins, subsequent claims return false.
	require.True(t, ingress.FirstFreebieDropClaim())
	require.False(t, ingress.FirstFreebieDropClaim())
	require.False(t, ingress.FirstFreebieDropClaim())
}

// TestAllowFreebieNoopLimiterFailsClosed verifies that passing a
// disabled noopLimiter (returned by NewGlobalLimiter(0, 0)) as the
// freebie bucket fails closed with ErrFreebieRateLimit and never
// consults or debits the global limiter.
func TestAllowFreebieNoopLimiterFailsClosed(t *testing.T) {
	t.Parallel()

	global, ok := NewGlobalLimiter(1, msgBytes).(*countingLimiter)
	require.True(t, ok)

	ingress := NewIngressLimiter(nil, global, NewGlobalLimiter(0, 0))
	var peer [33]byte
	peer[0] = 0x02

	result := ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())
	require.True(t, errors.Is(result.Err(), ErrFreebieRateLimit))

	// The global bucket must remain untouched so a channel peer can
	// still consume its single message burst.
	require.Equal(t, uint64(0), global.Dropped())
	require.NoError(t, ingress.AllowN(peer, msgBytes).Err())
}

// TestAllowFreebieSharedAcrossPeers verifies that two distinct
// no-channel peers share the single freebie bucket: tokens consumed by
// peer A are unavailable to peer B.
func TestAllowFreebieSharedAcrossPeers(t *testing.T) {
	t.Parallel()

	freebie, ok := NewGlobalLimiter(1, 2*msgBytes).(*countingLimiter)
	require.True(t, ok)
	global := NewGlobalLimiter(1_000_000, 100*msgBytes)
	ingress := NewIngressLimiter(nil, global, freebie)

	var peerA, peerB [33]byte
	peerA[0] = 0x02
	peerB[0] = 0x03

	// Peer A consumes one slot and peer B consumes the second slot.
	require.NoError(t, ingress.AllowFreebie(peerA, msgBytes).Err())
	require.NoError(t, ingress.AllowFreebie(peerB, msgBytes).Err())

	// The shared bucket is now drained for both peers.
	for _, peer := range [][33]byte{peerA, peerB} {
		result := ingress.AllowFreebie(peer, msgBytes)
		require.Error(t, result.Err())
		require.True(t,
			errors.Is(result.Err(), ErrFreebieRateLimit),
		)
	}
	require.Equal(t, uint64(2), freebie.Dropped())
}

// TestAllowFreebieConcurrent exercises concurrent AllowFreebie calls
// from multiple goroutines with distinct peer keys to verify thread
// safety under -race and exact accept/drop accounting.
func TestAllowFreebieConcurrent(t *testing.T) {
	t.Parallel()

	const burstMessages = 32
	freebie, ok := NewGlobalLimiter(
		1, burstMessages*msgBytes,
	).(*countingLimiter)
	require.True(t, ok)
	global, ok := NewGlobalLimiter(
		1_000_000, 1000*msgBytes,
	).(*countingLimiter)
	require.True(t, ok)
	ingress := NewIngressLimiter(nil, global, freebie)

	const workers = 16
	const perWorker = 64
	var wg sync.WaitGroup
	var accepted atomic.Uint64

	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var key [33]byte
			key[0] = byte(w)
			for range perWorker {
				result := ingress.AllowFreebie(key, msgBytes)
				if result.Err() == nil {
					accepted.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	total := uint64(workers * perWorker)
	require.Equal(t, total, accepted.Load()+freebie.Dropped())
	require.Equal(t, uint64(burstMessages), accepted.Load())
	require.Equal(t, uint64(0), global.Dropped())
}

// TestAllowFreebieNilGlobal verifies that an enabled freebie bucket
// works when the global limiter is nil: messages within the freebie
// burst pass and excess messages return ErrFreebieRateLimit.
func TestAllowFreebieNilGlobal(t *testing.T) {
	t.Parallel()

	freebie, ok := NewGlobalLimiter(1, 2*msgBytes).(*countingLimiter)
	require.True(t, ok)
	ingress := NewIngressLimiter(nil, nil, freebie)

	var peer [33]byte
	peer[0] = 0x04

	require.NoError(t, ingress.AllowFreebie(peer, msgBytes).Err())
	require.NoError(t, ingress.AllowFreebie(peer, msgBytes).Err())

	result := ingress.AllowFreebie(peer, msgBytes)
	require.Error(t, result.Err())
	require.True(t, errors.Is(result.Err(), ErrFreebieRateLimit))
	require.Equal(t, uint64(1), freebie.Dropped())
}
