package protofsm

import (
	"errors"
	"testing"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// countEvent is the event of the counting state machine: add N, emit N as an
// outbox event when Out is set, and emit the events of Then as internal
// events.
type countEvent struct {
	N    int
	Then []countEvent
	Fail bool
	Send bool
	Out  bool
}

// countEnv records the events the counting states saw.
type countEnv struct {
	seen []int
}

// Name returns the name of the environment.
func (c *countEnv) Name() string {
	return "count"
}

// countTransition is a transition of the counting state machine, whose outbox
// events are ints.
type countTransition = StateTransition[countEvent, int, *countEnv]

// countState is a state that counts.
type countState struct {
	total int
}

var errCount = errors.New("count failed")

// ProcessEvent adds the event to the total.
func (c *countState) ProcessEvent(ev countEvent,
	env *countEnv) (*countTransition, error) {

	if ev.Fail {
		return nil, errCount
	}
	env.seen = append(env.seen, ev.N)

	emitted := EmittedEvent[countEvent, int]{InternalEvent: ev.Then}
	if ev.Send {
		emitted.ExternalEvents = DaemonEventSet{&BroadcastTxn{
			Label: "count",
		}}
	}
	if ev.Out {
		emitted.Outbox = []int{ev.N}
	}

	return &countTransition{
		NextState: &countState{total: c.total + ev.N},
		NewEvents: fn.Some(emitted),
	}, nil
}

// IsTerminal returns false.
func (c *countState) IsTerminal() bool {
	return false
}

// String names the state.
func (c *countState) String() string {
	return "count"
}

// TestApplyEventsInternalOrder checks that ApplyEvents applies the event and
// then the internal events in FIFO order, returns the final state, the outbox
// events in the order of the transitions and the daemon events, and calls
// the observer once per transition.
func TestApplyEventsInternalOrder(t *testing.T) {
	t.Parallel()

	env := &countEnv{}
	ev := countEvent{N: 1, Out: true, Then: []countEvent{
		{N: 2, Then: []countEvent{{N: 4, Out: true}}, Send: true},
		{N: 3, Out: true},
	}}

	var observed []int
	observe := func(from State[countEvent, int, *countEnv], e countEvent,
		tr *countTransition) {

		fromState, ok := from.(*countState)
		require.True(t, ok)
		next, ok := tr.NextState.(*countState)
		require.True(t, ok)
		require.Equal(t, fromState.total+e.N, next.total)
		observed = append(observed, e.N)
	}

	final, outbox, daemon, err := ApplyEvents[countEvent, int, *countEnv](
		&countState{}, ev, env, observe,
	)
	require.NoError(t, err)
	require.Equal(t, 10, countTotal(t, final))
	require.Equal(t, []int{1, 2, 3, 4}, env.seen)
	require.Equal(t, []int{1, 2, 3, 4}, observed)
	require.Equal(t, []int{1, 3, 4}, outbox)
	require.Len(t, daemon, 1)
}

// TestApplyEventsAnswerLoop checks the loop of a caller that executes the
// outbox and feeds its answer back as the next event: each call applies one
// event and returns the outbox of that event only.
func TestApplyEventsAnswerLoop(t *testing.T) {
	t.Parallel()

	env := &countEnv{}
	var state State[countEvent, int, *countEnv] = &countState{}

	var outboxes [][]int
	ev := fn.Some(countEvent{N: 1, Out: true})
	for next := ev; next.IsSome(); {
		var (
			outbox []int
			err    error
		)
		state, outbox, _, err = ApplyEvents(
			state, next.UnsafeFromSome(), env, nil,
		)
		require.NoError(t, err)
		outboxes = append(outboxes, outbox)

		// The caller answers each outbox event below 4 with its
		// double, as the next event.
		next = fn.None[countEvent]()
		for _, o := range outbox {
			if o < 4 {
				next = fn.Some(countEvent{N: 2 * o, Out: true})
			}
		}
	}

	require.Equal(t, [][]int{{1}, {2}, {4}}, outboxes)
	require.Equal(t, 7, countTotal(t, state))
}

// TestApplyEventsError checks that ApplyEvents stops at the first error and
// returns the state the failing event was applied to and the outbox emitted
// until then.
func TestApplyEventsError(t *testing.T) {
	t.Parallel()

	env := &countEnv{}
	ev := countEvent{N: 1, Out: true, Then: []countEvent{
		{N: 2, Out: true}, {Fail: true}, {N: 5, Out: true},
	}}

	final, outbox, _, err := ApplyEvents[countEvent, int, *countEnv](
		&countState{}, ev, env, nil,
	)
	require.ErrorIs(t, err, errCount)
	require.Equal(t, 3, countTotal(t, final))
	require.Equal(t, []int{1, 2}, env.seen)
	require.Equal(t, []int{1, 2}, outbox)
}

// countTotal returns the total of a count state.
func countTotal(t *testing.T, s State[countEvent, int, *countEnv]) int {
	t.Helper()

	cs, ok := s.(*countState)
	require.True(t, ok)

	return cs.total
}
