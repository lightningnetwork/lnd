package reputation

import (
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/stretchr/testify/require"
)

// smallLimits size a channel with 20 slots: 8 general (5 per pair), 4
// congestion and 8 protected, with 1000 msat of liquidity per slot.
var smallLimits = ChannelLimits{MaxAcceptedHTLCs: 20, MaxInFlight: 20_000}

// enforcingConfig is a short window config with enforcement on.
func enforcingConfig() Config {
	cfg := shortWindowConfig()
	cfg.Enforce = true
	cfg.GeneralBucketPercent = defaultGeneralBucketPercent
	cfg.CongestionBucketPercent = defaultCongestionBucketPercent
	cfg.Salt = testSalt

	return cfg
}

// request builds a ForwardRequest for an unaccountable 100 msat HTLC from
// channel in to channel out with smallLimits on the incoming channel.
func request(in, out uint64, htlcID uint64) ForwardRequest {
	req := forward(
		circuit(in, htlcID), chanID(in), chanID(out), 100, 90, 10, 200,
		testHeight, false,
	)
	req.IncomingLimits = smallLimits

	return req
}

// giveReputation gives the outgoing channel enough reputation for any HTLC in
// these tests.
func giveReputation(m *Manager, out uint64, at time.Time) {
	m.getOrCreateChannel(chanID(out), at).outgoingReputation.add(
		1_000_000_000, at,
	)
}

// pendingOf returns the pending record of an HTLC.
func pendingOf(t *testing.T, m *Manager, in models.CircuitKey) *pendingHTLC {
	t.Helper()

	out, ok := m.htlcIndex[in]
	require.True(t, ok, "htlc %v not pending", in)

	p, ok := m.channels[out].pendingHTLCs[in]
	require.True(t, ok, "htlc %v not pending on %v", in, out)

	return p
}

// TestEnforceOff checks that without enforcement every HTLC is forwarded
// with the accountable signal it arrived with, while the decision is still
// computed and the HTLC still occupies its bucket.
func TestEnforceOff(t *testing.T) {
	t.Parallel()

	cfg := enforcingConfig()
	cfg.Enforce = false
	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, cfg, clk, nil)

	// An accountable HTLC to a channel without reputation would be
	// refused, but is forwarded unchanged.
	req := request(1, 2, 0)
	req.Accountable = true
	d := m.OnForward(req)
	require.Equal(t, ForwardDecision{Forward: true, Accountable: true}, d)
	require.Equal(t, bucketNone, pendingOf(t, m, req.Incoming).bucket)

	// An HTLC that lands in the protected bucket with the upgrade allowed
	// would be offered as accountable, but is forwarded unchanged.
	giveReputation(m, 3, clk.Now())
	for i := uint64(1); i <= 5; i++ {
		m.OnForward(request(1, 3, i))
	}
	req = request(1, 3, 6)
	req.UpgradeAccountability = true
	d = m.OnForward(req)
	require.Equal(t, ForwardDecision{Forward: true, Accountable: false}, d)

	p := pendingOf(t, m, req.Incoming)
	require.Equal(t, bucketProtected, p.bucket)
	require.False(t, p.accountable)
}

// TestAccountableNeedsReputation checks the rule for HTLCs that arrive as
// accountable: refused without reputation, protected with it.
func TestAccountableNeedsReputation(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)

	req := request(1, 2, 0)
	req.Accountable = true

	d := m.OnForward(req)
	require.False(t, d.Forward)
	require.NotContains(t, m.htlcIndex, req.Incoming, "refused htlc kept")

	giveReputation(m, 2, clk.Now())
	d = m.OnForward(req)
	require.Equal(t, ForwardDecision{Forward: true, Accountable: true}, d)
	require.Equal(t, bucketProtected, pendingOf(t, m, req.Incoming).bucket)

	// Once the protected bucket is full the general bucket is used.
	for i := uint64(1); i <= 7; i++ {
		req := request(1, 2, i)
		req.Accountable = true
		require.True(t, m.OnForward(req).Forward, "htlc %d", i)
	}
	req = request(1, 2, 8)
	req.Accountable = true
	require.True(t, m.OnForward(req).Forward)
	require.Equal(t, bucketGeneral, pendingOf(t, m, req.Incoming).bucket)
}

// TestGeneralBucketPerPair checks that a pair of channels gets its slots of
// the general bucket and no more, and that resolutions free them.
func TestGeneralBucketPerPair(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)

	// Five single slot HTLCs fill the pair, the sixth is refused.
	for i := range uint64(5) {
		d := m.OnForward(request(1, 2, i))
		require.True(t, d.Forward, "htlc %d", i)
		p := pendingOf(t, m, circuit(1, i))
		require.Equal(t, bucketGeneral, p.bucket)
		require.Len(t, p.slots, 1)
	}
	require.False(t, m.OnForward(request(1, 2, 5)).Forward)

	// A different pair has its own slots.
	require.True(t, m.OnForward(request(1, 3, 6)).Forward)

	// Settling one frees its slot.
	m.OnSettle(circuit(1, 0))
	require.True(t, m.OnForward(request(1, 2, 7)).Forward)

	// A failure frees its slot too.
	m.OnFail(circuit(1, 1))
	require.True(t, m.OnForward(request(1, 2, 8)).Forward)
	require.False(t, m.OnForward(request(1, 2, 9)).Forward)

	// A larger HTLC takes several slots.
	m.OnSettle(circuit(1, 2))
	m.OnSettle(circuit(1, 3))
	req := request(1, 2, 10)
	req.IncomingAmt = 2000
	require.True(t, m.OnForward(req).Forward)
	require.Len(t, pendingOf(t, m, req.Incoming).slots, 2)
	require.False(t, m.OnForward(request(1, 2, 11)).Forward)
}

// TestProtectedBucket checks that once the pair's general slots are used, an
// outgoing channel with reputation moves to the protected bucket and is
// offered as accountable only when the sender allows it.
func TestProtectedBucket(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)
	giveReputation(m, 2, clk.Now())

	for i := range uint64(5) {
		d := m.OnForward(request(1, 2, i))
		require.True(t, d.Forward)
		p := pendingOf(t, m, circuit(1, i))
		require.Equal(t, bucketGeneral, p.bucket)
	}

	// Without the upgrade the HTLC is protected but stays unaccountable.
	d := m.OnForward(request(1, 2, 5))
	require.Equal(t, ForwardDecision{Forward: true, Accountable: false}, d)
	require.Equal(t, bucketProtected, pendingOf(t, m, circuit(1, 5)).bucket)

	// With the upgrade it is offered as accountable, and scored as such.
	req := request(1, 2, 6)
	req.UpgradeAccountability = true
	d = m.OnForward(req)
	require.Equal(t, ForwardDecision{Forward: true, Accountable: true}, d)
	p := pendingOf(t, m, req.Incoming)
	require.Equal(t, bucketProtected, p.bucket)
	require.True(t, p.accountable)

	// The protected bucket is bounded too: 8 slots.
	for i := uint64(7); i < 13; i++ {
		require.True(t, m.OnForward(request(1, 2, i)).Forward)
	}
	p = pendingOf(t, m, circuit(1, 12))
	require.Equal(t, bucketProtected, p.bucket)
	d = m.OnForward(request(1, 2, 13))
	require.False(t, d.Forward)
}

// saturateGeneral fills every general slot of the incoming channel from
// pairs that start at the given outgoing channel.
func saturateGeneral(t *testing.T, m *Manager, in, firstOut uint64) {
	t.Helper()

	b := m.channels[chanID(in)].buckets
	for out := firstOut; !b.general.saturated(); out++ {
		require.Less(t, out, firstOut+100, "general never saturated")
		for i := uint64(0); ; i++ {
			req := request(in, out, out*1000+i)
			if !m.OnForward(req).Forward {
				break
			}
		}
	}
}

// TestCongestionBucket checks the conditions for using the congestion bucket
// and the one shot it gives an outgoing channel.
func TestCongestionBucket(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)

	// upgradable builds a request whose sender allows the upgrade.
	upgradable := func(in, out, htlcID uint64) ForwardRequest {
		req := request(in, out, htlcID)
		req.UpgradeAccountability = true

		return req
	}

	// Prime the incoming channel's buckets, then fill the general bucket
	// from many pairs so that nothing fits in it any more.
	m.OnForward(request(1, 2, 0))
	saturateGeneral(t, m, 1, 10)

	// Without the upgrade marker the HTLC is refused.
	require.False(t, m.OnForward(request(1, 3, 3000)).Forward)

	// With it the HTLC uses the congestion bucket, as accountable.
	req := upgradable(1, 3, 3001)
	d := m.OnForward(req)
	require.Equal(t, ForwardDecision{Forward: true, Accountable: true}, d)
	p := pendingOf(t, m, req.Incoming)
	require.Equal(t, bucketCongestion, p.bucket)
	require.True(t, p.accountable)

	// The channel gets one at a time, in any congestion bucket.
	require.False(t, m.OnForward(upgradable(1, 3, 3002)).Forward)

	m.OnForward(request(4, 3, 0))
	saturateGeneral(t, m, 4, 10)
	require.False(t, m.OnForward(upgradable(4, 3, 1)).Forward)

	// Other channels have their own shot. One too large for a congestion
	// slot is refused, an accountable one never gets in.
	req = upgradable(1, 5, 5000)
	req.IncomingAmt = 1001
	require.False(t, m.OnForward(req).Forward)

	req = upgradable(1, 5, 5001)
	req.Accountable = true
	require.False(t, m.OnForward(req).Forward)

	require.True(t, m.OnForward(upgradable(1, 5, 5002)).Forward)

	// A fast resolution keeps the channel eligible.
	advance(clk, 10*time.Second)
	m.OnSettle(circuit(1, 5002))
	require.True(t, m.OnForward(upgradable(1, 5, 5003)).Forward)

	// A slow one costs the channel its access for the revenue window.
	advance(clk, 2*shortWindowConfig().ResolutionPeriod)
	m.OnFail(circuit(1, 5003))
	require.False(t, m.OnForward(upgradable(1, 5, 5004)).Forward)

	advance(clk, shortWindowConfig().RevenueWindow)
	require.True(t, m.OnForward(upgradable(1, 5, 5004)).Forward)

	// The bucket itself is bounded: 4 slots, two of which are taken.
	for out := uint64(6); out < 8; out++ {
		d := m.OnForward(upgradable(1, out, out*1000))
		require.True(t, d.Forward, "out %d", out)
	}
	require.False(t, m.OnForward(upgradable(1, 8, 8000)).Forward)
}

// TestRemoveChannelReleasesResources checks that closing a channel frees the
// resources its HTLCs held in other channels, and the congestion shot of
// channels with HTLCs in its own buckets.
func TestRemoveChannelReleasesResources(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)

	// Channel 2 fills its pair on channel 1, then closes.
	for i := range uint64(5) {
		require.True(t, m.OnForward(request(1, 2, i)).Forward)
	}
	require.False(t, m.OnForward(request(1, 2, 5)).Forward)
	require.NoError(t, m.RemoveChannel(chanID(2)))

	general := m.channels[chanID(1)].buckets.general
	require.EqualValues(t, general.slots, general.free)
	require.NotContains(t, general.assigned, chanID(2))

	// Channel 3 has its one congestion HTLC on channel 1, which closes.
	saturateGeneral(t, m, 1, 10)
	req := request(1, 3, 0)
	req.UpgradeAccountability = true
	require.True(t, m.OnForward(req).Forward)
	require.EqualValues(t, 1, m.channels[chanID(3)].congestionInFlight)

	require.NoError(t, m.RemoveChannel(chanID(1)))
	require.Zero(t, m.channels[chanID(3)].congestionInFlight)
	require.Empty(t, m.htlcIndex)
}

// TestReplayPlacesInFlight checks that replayed HTLCs occupy their buckets,
// and are kept even when they no longer fit.
func TestReplayPlacesInFlight(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)

	var htlcs []InFlightHTLC
	for i := range uint64(6) {
		htlcs = append(htlcs, InFlightHTLC{
			Incoming:       circuit(1, i),
			IncomingChan:   chanID(1),
			OutgoingChan:   chanID(2),
			Fee:            10,
			IncomingCltv:   200,
			IncomingAmt:    100,
			IncomingLimits: smallLimits,
		})
	}
	require.Equal(t, 6, m.ReplayInFlight(htlcs, testHeight))

	for i := range uint64(5) {
		require.Equal(
			t, bucketGeneral, pendingOf(t, m, circuit(1, i)).bucket,
		)
	}
	require.Equal(t, bucketNone, pendingOf(t, m, circuit(1, 5)).bucket)

	// Live traffic sees the replayed occupancy.
	require.False(t, m.OnForward(request(1, 2, 6)).Forward)
}

// TestNoLimitsNoBuckets checks that a channel whose limits are unknown is not
// bucketed, while the reputation rule still applies.
func TestNoLimitsNoBuckets(t *testing.T) {
	t.Parallel()

	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m := startManager(t, enforcingConfig(), clk, nil)

	req := request(1, 2, 0)
	req.IncomingLimits = ChannelLimits{}
	for i := range uint64(50) {
		req.Incoming = circuit(1, i)
		require.True(t, m.OnForward(req).Forward)
		p := pendingOf(t, m, req.Incoming)
		require.Equal(t, bucketNone, p.bucket)
	}
	require.Nil(t, m.channels[chanID(1)].buckets)

	req.Incoming = circuit(1, 50)
	req.Accountable = true
	require.False(t, m.OnForward(req).Forward)
}

// TestConfigBuckets checks the bucket config validation and the salt.
func TestConfigBuckets(t *testing.T) {
	t.Parallel()

	cfg := DefaultConfig()
	require.NoError(t, cfg.Validate())

	cfg.GeneralBucketPercent, cfg.CongestionBucketPercent = 60, 41
	require.Error(t, cfg.Validate())

	cfg.GeneralBucketPercent, cfg.CongestionBucketPercent = 100, 0
	require.NoError(t, cfg.Validate())

	// A zero salt is replaced by a random one.
	clk := clock.NewTestClock(time.Unix(1_000_000, 0))
	m1, err := NewManager(DefaultConfig(), clk, nil)
	require.NoError(t, err)
	m2, err := NewManager(DefaultConfig(), clk, nil)
	require.NoError(t, err)
	require.NotEqual(t, [32]byte{}, m1.cfg.Salt)
	require.NotEqual(t, m1.cfg.Salt, m2.cfg.Salt)

	// A given salt is kept.
	cfg = DefaultConfig()
	cfg.Salt = testSalt
	m3, err := NewManager(cfg, clk, nil)
	require.NoError(t, err)
	require.Equal(t, testSalt, m3.cfg.Salt)
}
