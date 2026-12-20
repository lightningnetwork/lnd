package protofsm

import (
	"github.com/lightningnetwork/lnd/fn/v2"
)

// TransitionObserver is called by ApplyEvents after each state transition,
// with the state it left, the event it applied and the transition it took.
type TransitionObserver[Event any, OutboxEvent any, Env Environment] func(
	from State[Event, OutboxEvent, Env], event Event,
	transition *StateTransition[Event, OutboxEvent, Env])

// ApplyEvents applies event to state, and then every internal event that the
// transitions emit, in order, on the calling goroutine, until no internal
// event is left. It returns the final state, the outbox events and the daemon
// events the transitions emitted, each in order, without executing them.
//
// ApplyEvents is the synchronous counterpart of the event loop of
// StateMachine, and the way to get the outbox of an event back. It lets a
// caller that already serializes the events of one state machine, such as an
// actor that owns it, apply an event, execute the outbox, and feed the
// answer of an outbox event back as the next event. It also lets a test step
// a state machine deterministically.
//
// observe, when not nil, is called after each transition. If a transition
// returns an error, ApplyEvents stops and returns the state the failing
// event was applied to, the events emitted until then, and the error.
func ApplyEvents[Event any, OutboxEvent any, Env Environment](
	state State[Event, OutboxEvent, Env], event Event, env Env,
	observe TransitionObserver[Event, OutboxEvent, Env]) (
	State[Event, OutboxEvent, Env], []OutboxEvent, DaemonEventSet, error) {

	var (
		outbox       []OutboxEvent
		daemonEvents DaemonEventSet
	)

	queue := fn.NewQueue(event)
	for next := queue.Dequeue(); next.IsSome(); next = queue.Dequeue() {
		ev := next.UnsafeFromSome()

		transition, err := state.ProcessEvent(ev, env)
		if err != nil {
			return state, outbox, daemonEvents, err
		}

		transition.NewEvents.WhenSome(func(
			e EmittedEvent[Event, OutboxEvent]) {

			outbox = append(outbox, e.Outbox...)
			daemonEvents = append(daemonEvents, e.ExternalEvents...)
			for _, internal := range e.InternalEvent {
				queue.Enqueue(internal)
			}
		})

		if observe != nil {
			observe(state, ev, transition)
		}

		state = transition.NextState
	}

	return state, outbox, daemonEvents, nil
}
