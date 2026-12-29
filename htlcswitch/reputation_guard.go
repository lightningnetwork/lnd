package htlcswitch

import (
	"github.com/lightningnetwork/lnd/reputation"
)

// guardedReputationManager wraps a ReputationManager so that a panic in any of
// its hooks can never propagate into the switch's forwarding goroutine. If a
// hook panics we log it and forward the HTLC as we would without the
// subsystem.
//
// The hooks run synchronously on the switch's forwarding goroutine, so this
// boundary keeps a subsystem bug, such as a nil deref or an arithmetic panic,
// from taking down the node's HTLC forwarding.
type guardedReputationManager struct {
	inner ReputationManager
}

// NewGuardedReputationManager wraps the given ReputationManager with a panic
// boundary. It returns nil when inner is nil, so the switch's existing nil
// check still short-circuits a disabled subsystem with zero overhead.
func NewGuardedReputationManager(inner ReputationManager) ReputationManager {
	if inner == nil {
		return nil
	}

	return &guardedReputationManager{inner: inner}
}

// OnForward asks the wrapped manager behind a panic boundary. If the manager
// panics the HTLC is forwarded with the accountable signal it arrived with.
func (g *guardedReputationManager) OnForward(
	req reputation.ForwardRequest) reputation.ForwardDecision {

	decision := reputation.ForwardDecision{
		Forward:     true,
		Accountable: req.Accountable,
	}

	func() {
		defer g.recoverHook("OnForward")

		decision = g.inner.OnForward(req)
	}()

	return decision
}

// OnSettle forwards the observation to the wrapped manager behind a panic
// boundary.
func (g *guardedReputationManager) OnSettle(incoming CircuitKey) {
	defer g.recoverHook("OnSettle")

	g.inner.OnSettle(incoming)
}

// OnFail forwards the observation to the wrapped manager behind a panic
// boundary.
func (g *guardedReputationManager) OnFail(incoming CircuitKey) {
	defer g.recoverHook("OnFail")

	g.inner.OnFail(incoming)
}

// recoverHook recovers from a panic in a reputation hook and logs it, so that a
// bug in the subsystem cannot affect forwarding.
func (g *guardedReputationManager) recoverHook(method string) {
	if r := recover(); r != nil {
		log.Errorf("Reputation %s hook panicked (forwarding is "+
			"unaffected): %v", method, r)
	}
}
