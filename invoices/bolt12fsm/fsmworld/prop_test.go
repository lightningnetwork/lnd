package fsmworld

import (
	"math/rand"
	"os"
	"strconv"
	"testing"

	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestCoreInvariants runs generated traces through the world and the core and
// requires every invariant of invariants_test.go.
func TestCoreInvariants(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		w := NewWorld()
		w.Run(GenTrace(t))

		if len(w.violations) > 0 {
			t.Fatalf("%s", w.report())
		}
	})
}

// TestCoreDeterministic runs each generated trace twice and requires the
// same trace log, effect counts and final state.
func TestCoreDeterministic(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		trace := GenTrace(t)

		a, b := NewWorld(), NewWorld()
		a.Run(trace)
		b.Run(trace)

		require.Equal(t, a.trace, b.trace)
		require.Equal(t, a.effects, b.effects)
		require.Equal(t, a.core, b.core)
		require.Equal(t, a.violations, b.violations)
	})
}

// volumeEnv raises the event budget of TestCoreVolume.
const volumeEnv = "BOLT12FSM_VOLUME_TRACES"

// TestCoreVolume runs a seeded budget of random traces through the world,
// with no rapid shrinking, to cover more of the state space per second.
func TestCoreVolume(t *testing.T) {
	t.Parallel()

	traces := 2000
	if v := os.Getenv(volumeEnv); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err)
		traces = n
	}

	rng := rand.New(rand.NewSource(1))
	steps := 0
	for i := range traces {
		trace := RandomTrace(rng)

		w := NewWorld()
		w.Run(trace)
		steps += w.steps

		if len(w.violations) > 0 {
			t.Fatalf("trace %d:\n%s", i, w.report())
		}
	}

	t.Logf("%d traces, %d transitions", traces, steps)
}

// canceledHandoverTrace is the shortest trace the volume run found for the
// handover to a canceled own row: a cancel whose canceled row commits but
// whose acknowledgement is lost, then the MPP timer of the held HTLC.
var canceledHandoverTrace = []Action{
	{Kind: ActArrive, Key: 1, Htlc: KindBolt12, Amt: 1},
	{Kind: ActLostAck},
	{Kind: ActCancel},
	{Kind: ActTimer, Key: 1},
}

// TestCanceledHandoverFailsHeld checks the handover to a canceled own row:
// the timer finds the own row, the memory set goes, and the held HTLC fails
// as canceled at once instead of waiting for its link or its expiry. The
// liveness check holds on the trace.
func TestCanceledHandoverFailsHeld(t *testing.T) {
	t.Parallel()

	w := NewWorld()
	for _, a := range canceledHandoverTrace {
		w.Apply(a)
		w.CheckWorld()
	}
	require.Empty(t, w.violations)

	require.IsType(t, &fsm.NoSet{}, w.core)
	require.Equal(t, RowOwn, w.row)
	require.Equal(t, fsm.ContractCanceled, w.rowContract)
	require.Equal(t, 1, w.cancelErrs)

	h := w.htlcs[1]
	require.Equal(t, LinkFailed, h.status)
	require.Equal(t, "Canceled", h.code)

	w.CheckLive()
	require.Empty(t, w.violations)
	require.Empty(t, w.Unresolved())
}

// timerFaultTrace holds an HTLC in a memory set and lets its MPP timer meet a
// lookup fault.
var timerFaultTrace = []Action{
	{Kind: ActArrive, Key: 1, Htlc: KindBolt12, Amt: 1},
	{Kind: ActFaultLookup},
	{Kind: ActTimer, Key: 1},
}

// TestTimerRetriesAfterStoreError checks that the MPP timer of a held HTLC
// that meets a store error is armed again, as the registry's event loop does,
// so that the HTLC fails with the MPP timeout once the store recovers.
func TestTimerRetriesAfterStoreError(t *testing.T) {
	t.Parallel()

	w := NewWorld()
	for _, a := range timerFaultTrace {
		w.Apply(a)
		w.CheckWorld()
	}
	require.Empty(t, w.violations)

	require.True(t, fsm.HoldsSet(w.core))
	h := w.htlcs[1]
	require.Equal(t, LinkHeld, h.status)
	require.True(t, h.timer)
	require.Equal(t, 1, w.timerErrs)

	w.CheckLive()
	require.Empty(t, w.violations)
	require.Equal(t, LinkFailed, h.status)
	require.Equal(t, "MppTimeout", h.code)
	require.False(t, fsm.HoldsSet(w.core))
}

// TestLiveCatchesLostTimer shows that the liveness check fails when a timer
// that met a store error is not armed again, as before the retry of the event
// loop.
func TestLiveCatchesLostTimer(t *testing.T) {
	t.Parallel()

	w := NewWorld()
	w.dropTimerOnError = true
	w.Run(timerFaultTrace)
	require.Len(t, w.violations, 1)
	require.Contains(t, w.violations[0], "live: HTLCs without")
}

// timerInReplayTrace holds an HTLC in a memory set, then restarts its link,
// which replays the HTLC, and fires its MPP timer between the read of the
// replay and the subscription of the link.
var timerInReplayTrace = []Action{
	{Kind: ActArrive, Key: 1, Htlc: KindBolt12, Amt: 1},
	{Kind: ActTimerInReplay, Key: 1},
}

// TestTimerInReplayFailsLink checks that the link of a replayed HTLC learns
// the fail of an MPP timer that fired between the read of the replay and the
// subscription of the link.
func TestTimerInReplayFailsLink(t *testing.T) {
	t.Parallel()

	w := NewWorld()
	w.Run(timerInReplayTrace)
	require.Empty(t, w.violations, w.report())

	h := w.htlcs[1]
	require.Equal(t, LinkFailed, h.status)
	require.Equal(t, "MppTimeout", h.code)
	require.False(t, h.timer)
	require.False(t, fsm.HoldsSet(w.core))
}

// TestLiveCatchesMissedFail shows that the liveness check fails when the fail
// of a timer that fires in that window is lost, as before the subscription
// kept it.
func TestLiveCatchesMissedFail(t *testing.T) {
	t.Parallel()

	w := NewWorld()
	w.dropMissed = true
	w.Run(timerInReplayTrace)
	require.Len(t, w.violations, 1)
	require.Contains(t, w.violations[0], "live: HTLCs without")
}
