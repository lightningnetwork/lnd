package invoices

import (
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/clock"
	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestBolt12SetActorLifetime checks the lifetime of a set actor: a request
// that leaves the hash without a memory set retires the actor, a message to a
// retired actor is answered as retired, a hash without an actor runs a
// request in the caller, and Stop stops every actor and refuses new ones.
func TestBolt12SetActorLifetime(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(nil, nil, &RegistryConfig{
		Clock: clock.NewTestClock(time.Unix(1, 0)),
	})
	hash := lntypes.Hash{0x01}

	// An actor for a request that keeps no set retires after it: a timer
	// without a set goes to the row.
	a, err := registry.bolt12SetActorOf(hash, true)
	require.NoError(t, err)
	require.NotNil(t, a)

	timer := &bolt12SetMsg{
		kind: bolt12MsgUpdate, req: bolt12TimerRequest(CircuitKey{}),
	}
	reply := registry.askBolt12Set(hash, timer)
	require.NoError(t, reply.err)
	require.True(t, reply.idle)
	require.True(t, reply.update.useRow)
	require.Empty(t, registry.bolt12Sets)

	// The retired actor answers every later message as retired, and is
	// stopped.
	_, err = a.actor.Ref().Ask(t.Context(), timer).Await(
		t.Context(),
	).Unpack()
	require.ErrorIs(t, err, actor.ErrActorTerminated)

	// Without an actor, the request runs in the caller on NoSet: an add
	// finds the hash free, and no actor starts.
	reply = registry.askBolt12Set(hash, &bolt12SetMsg{kind: bolt12MsgAdd})
	require.False(t, reply.refused)
	require.Empty(t, registry.bolt12Sets)

	// Stop stops the actors and refuses new ones.
	a, err = registry.bolt12SetActorOf(hash, true)
	require.NoError(t, err)
	registry.stopBolt12Sets()
	require.Empty(t, registry.bolt12Sets)

	_, err = registry.bolt12SetActorOf(hash, true)
	require.ErrorIs(t, err, ErrShuttingDown)

	select {
	case <-a.actor.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("actor did not stop")
	}
}

// TestBolt12SetActorRetiredReply checks that a behavior retires after a
// request that leaves the hash without a memory set, and then answers every
// message as retired without serving it, so that no message queued before
// the actor stops can start a set in an actor the registry no longer knows.
func TestBolt12SetActorRetiredReply(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(nil, nil, &RegistryConfig{
		Clock: clock.NewTestClock(time.Unix(1, 0)),
	})
	hash := lntypes.Hash{0x02}

	b := &bolt12SetBehavior{set: newBolt12Set(registry, hash)}

	reply, err := b.Receive(t.Context(), &bolt12SetMsg{
		kind: bolt12MsgUpdate, req: bolt12CancelRequest(),
	}).Unpack()
	require.NoError(t, err)
	require.False(t, reply.retired)
	require.True(t, reply.idle)

	// A later update with a rebuilt invoice would start a set; the
	// retired behavior does not serve it.
	reply, err = b.Receive(t.Context(), &bolt12SetMsg{
		kind:    bolt12MsgUpdate,
		req:     bolt12HtlcRequest(CircuitKey{HtlcID: 1}, nil),
		rebuilt: &Invoice{},
	}).Unpack()
	require.NoError(t, err)
	require.True(t, reply.retired)
	require.Equal(t, fsm.Initial(), b.set.state)
}
