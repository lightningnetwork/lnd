//go:build switchrpc
// +build switchrpc

package switchrpc

import (
	"context"

	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
)

// mockPayer is a mock implementation of the htlcswitch.Payer interface.
type mockPayer struct {
	sendErr         error
	getResultResult *htlcswitch.PaymentResult
	getResultErr    error
	resultChan      chan *htlcswitch.PaymentResult

	// gotDone is the Done channel of the context passed to the last
	// result lookup.
	gotDone <-chan struct{}
}

// SendHTLC is a mock implementation of the SendHTLC method.
func (m *mockPayer) SendHTLC(firstHop lnwire.ShortChannelID,
	attemptID uint64, htlc *lnwire.UpdateAddHTLC) error {

	return m.sendErr
}

// GetAttemptResultWithContext is a mock implementation of the
// GetAttemptResultWithContext method. It records the Done channel of the
// context it is given.
// When no result is configured, it acts like a pending attempt and returns a
// channel that never delivers.
func (m *mockPayer) GetAttemptResultWithContext(ctx context.Context,
	attemptID uint64, paymentHash lntypes.Hash,
	errorDecryptor htlcswitch.ErrorDecrypter) (
	<-chan *htlcswitch.PaymentResult, error) {

	m.gotDone = ctx.Done()

	if m.getResultErr != nil {
		return nil, m.getResultErr
	}

	// If a result channel is provided, use it.
	if m.resultChan != nil {
		return m.resultChan, nil
	}

	resultChan := make(chan *htlcswitch.PaymentResult, 1)
	if m.getResultResult != nil {
		resultChan <- m.getResultResult
	}

	return resultChan, nil
}

// GetAttemptResult is a mock implementation of the GetAttemptResult method.
func (m *mockPayer) HasAttemptResult(attemptID uint64) (bool, error) {
	return true, nil
}

// CleanStore is a mock implementation of the CleanStore method.
func (m *mockPayer) CleanStore(keepPids map[uint64]struct{}) error {
	return nil
}

// mockRouteProcessor is a mock implementation of the routing.RouteProcessor
// interface.
type mockRouteProcessor struct {
	unmarshallErr   error
	unmarshallRoute *route.Route
}

// UnmarshallRoute is a mock implementation of the UnmarshallRoute method.
func (m *mockRouteProcessor) UnmarshallRoute(route *lnrpc.Route) (
	*route.Route, error) {

	return m.unmarshallRoute, m.unmarshallErr
}

// mockAttemptStore is a mock implementation of the AttemptStore interface.
type mockAttemptStore struct {
	htlcswitch.AttemptStore
	initErr    error
	failErr    error
	deleteErr  error
	deleteResp map[uint64]htlcswitch.DeletionStatus
}

// InitAttempt returns the mocked initErr.
func (m *mockAttemptStore) InitAttempt(attemptID uint64) error {
	return m.initErr
}

// FailPendingAttempt returns the mocked failErr.
func (m *mockAttemptStore) FailPendingAttempt(attemptID uint64,
	reason *htlcswitch.LinkError) error {

	return m.failErr
}

// DeleteAttempts returns the mocked deleteResp and deleteErr.
func (m *mockAttemptStore) DeleteAttempts(
	attemptIDs []uint64) (map[uint64]htlcswitch.DeletionStatus, error) {

	if m.deleteErr != nil {
		return nil, m.deleteErr
	}

	return m.deleteResp, nil
}

// mockErrorDecrypter is a mock implementation of htlcswitch.ErrorDecrypter.
type mockErrorDecrypter struct {
	decryptedErr htlcswitch.ForwardingError
	receivedData lnwire.OpaqueReason
}

func (m *mockErrorDecrypter) DecryptError(
	err lnwire.OpaqueReason) (*htlcswitch.ForwardingError, error) {

	m.receivedData = err

	return &m.decryptedErr, nil
}
