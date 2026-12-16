package sweep

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/lightningnetwork/lnd/chainio"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	// Create  a taproot change script.
	changePkScript = lnwallet.AddrWithKey{
		DeliveryAddress: []byte{
			0x51, 0x20,
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		},
	}

	testInputCount atomic.Uint64
)

// createTestInput builds a funded input with a unique test outpoint.
func createTestInput(value int64,
	witnessType input.WitnessType) input.BaseInput {

	// Preserve the full counter so repeated and parallel probe tests cannot
	// wrap a single hash byte to the empty outpoint.
	var hash chainhash.Hash
	binary.LittleEndian.PutUint64(hash[:], testInputCount.Add(1))

	input := input.MakeBaseInput(
		&wire.OutPoint{
			Hash: hash,
		},
		witnessType,
		&input.SignDescriptor{
			Output: &wire.TxOut{
				Value: value,
			},
			KeyDesc: keychain.KeyDescriptor{
				PubKey: testPubKey,
			},
		},
		1,
		nil,
	)

	return input
}

// TestBumpResultValidate tests the validate method of the BumpResult struct.
func TestBumpResultValidate(t *testing.T) {
	t.Parallel()

	// An empty result will give an error.
	b := BumpResult{}
	require.ErrorIs(t, b.Validate(), ErrInvalidBumpResult)

	// Unknown event type will give an error.
	b = BumpResult{
		Tx:    &wire.MsgTx{},
		Event: sentinelEvent,
	}
	require.ErrorIs(t, b.Validate(), ErrInvalidBumpResult)

	// A replacing event without a new tx will give an error.
	b = BumpResult{
		Tx:    &wire.MsgTx{},
		Event: TxReplaced,
	}
	require.ErrorIs(t, b.Validate(), ErrInvalidBumpResult)

	// A failed event without a failure reason will give an error.
	b = BumpResult{
		Tx:    &wire.MsgTx{},
		Event: TxFailed,
	}
	require.ErrorIs(t, b.Validate(), ErrInvalidBumpResult)

	// A fatal event without a failure reason will give an error.
	b = BumpResult{
		Event: TxFailed,
	}
	require.ErrorIs(t, b.Validate(), ErrInvalidBumpResult)

	// A confirmed event without fee info will give an error.
	b = BumpResult{
		Tx:    &wire.MsgTx{},
		Event: TxConfirmed,
	}
	require.ErrorIs(t, b.Validate(), ErrInvalidBumpResult)

	// Test a valid result.
	b = BumpResult{
		Tx:    &wire.MsgTx{},
		Event: TxPublished,
	}
	require.NoError(t, b.Validate())

	// Tx is allowed to be nil in a TxFailed event.
	b = BumpResult{
		Event: TxFailed,
		Err:   errDummy,
	}
	require.NoError(t, b.Validate())

	// Tx is allowed to be nil in a TxFatal event.
	b = BumpResult{
		Event: TxFatal,
		Err:   errDummy,
	}
	require.NoError(t, b.Validate())
}

// TestCalcSweepTxWeight checks that the weight of the sweep tx is calculated
// correctly.
func TestCalcSweepTxWeight(t *testing.T) {
	t.Parallel()

	// Create an input.
	inp := createTestInput(100, input.WitnessKeyHash)

	// Use a wrong change script to test the error case.
	weight, err := calcSweepTxWeight(
		[]input.Input{&inp}, [][]byte{{0x00}},
	)
	require.Error(t, err)
	require.Zero(t, weight)

	// Use a correct change script to test the success case.
	weight, err = calcSweepTxWeight(
		[]input.Input{&inp}, [][]byte{changePkScript.DeliveryAddress},
	)
	require.NoError(t, err)

	// BaseTxSize 8 bytes
	// InputSize 1+41 bytes
	// One P2TROutputSize 1+43 bytes
	// One P2WKHWitnessSize 2+109 bytes
	// Total weight = (8+42+44) * 4 + 111 = 487
	require.EqualValuesf(t, 487, weight, "unexpected weight %v", weight)
}

// TestBumpRequestMaxFeeRateAllowed tests the max fee rate allowed for a bump
// request.
func TestBumpRequestMaxFeeRateAllowed(t *testing.T) {
	t.Parallel()

	// Create a test input.
	inp := createTestInput(100, input.WitnessKeyHash)

	// The weight is 487.
	weight, err := calcSweepTxWeight(
		[]input.Input{&inp}, [][]byte{changePkScript.DeliveryAddress},
	)
	require.NoError(t, err)

	// Define a test budget and calculates its fee rate.
	budget := btcutil.Amount(1000)
	budgetFeeRate := chainfee.NewSatPerKWeight(budget, weight)

	testCases := []struct {
		name               string
		req                *BumpRequest
		expectedMaxFeeRate chainfee.SatPerKWeight
		expectedErr        bool
	}{
		{
			// Use a wrong change script to test the error case.
			name: "error calc weight",
			req: &BumpRequest{
				DeliveryAddress: lnwallet.AddrWithKey{
					DeliveryAddress: []byte{1},
				},
			},
			expectedMaxFeeRate: 0,
			expectedErr:        true,
		},
		{
			// When the budget cannot give a fee rate that matches
			// the supplied MaxFeeRate, the max allowed feerate is
			// capped by the budget.
			name: "use budget as max fee rate",
			req: &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs:          []input.Input{&inp},
				Budget:          budget,
				MaxFeeRate:      budgetFeeRate + 1,
			},
			expectedMaxFeeRate: budgetFeeRate,
		},
		{
			// When the budget can give a fee rate that matches the
			// supplied MaxFeeRate, the max allowed feerate is
			// capped by the MaxFeeRate.
			name: "use config as max fee rate",
			req: &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs:          []input.Input{&inp},
				Budget:          budget,
				MaxFeeRate:      budgetFeeRate - 1,
			},
			expectedMaxFeeRate: budgetFeeRate - 1,
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			// Check the method under test.
			maxFeeRate, err := tc.req.MaxFeeRateAllowed()

			// If we expect an error, check the error is returned
			// and the feerate is empty.
			if tc.expectedErr {
				require.Error(t, err)
				require.Zero(t, maxFeeRate)

				return
			}

			// Otherwise, check the max fee rate is as expected.
			require.NoError(t, err)
			require.Equal(t, tc.expectedMaxFeeRate, maxFeeRate)
		})
	}
}

// TestCalcCurrentConfTarget checks that the current confirmation target is
// calculated correctly.
func TestCalcCurrentConfTarget(t *testing.T) {
	t.Parallel()

	// When the current block height is 100 and deadline height is 200, the
	// conf target should be 100.
	conf := calcCurrentConfTarget(int32(100), int32(200))
	require.EqualValues(t, 100, conf)

	// When the current block height is 200 and deadline height is 100, the
	// conf target should be 0 since the deadline has passed.
	conf = calcCurrentConfTarget(int32(200), int32(100))
	require.EqualValues(t, 0, conf)
}

// TestInitializeFeeFunction tests the initialization of the fee function.
func TestInitializeFeeFunction(t *testing.T) {
	t.Parallel()

	// Create a test input.
	inp := createTestInput(100, input.WitnessKeyHash)

	// Create a mock fee estimator.
	estimator := &chainfee.MockEstimator{}
	defer estimator.AssertExpectations(t)

	// Create a publisher using the mocks.
	tp := NewTxPublisher(TxPublisherConfig{
		Estimator:  estimator,
		AuxSweeper: fn.Some[AuxSweeper](&MockAuxSweeper{}),
	})

	// Create a test feerate.
	feerate := chainfee.SatPerKWeight(1000)

	// Create a testing bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
		MaxFeeRate:      feerate * 10,
		DeadlineHeight:  10,
	}

	// Mock the fee estimator to return an error.
	//
	// We are not testing `NewLinearFeeFunction` here, so the actual params
	// used are irrelevant.
	dummyErr := fmt.Errorf("dummy error")
	estimator.On("EstimateFeePerKW", mock.Anything).Return(
		chainfee.SatPerKWeight(0), dummyErr).Once()

	// Call the method under test and assert the error is returned.
	f, err := tp.initializeFeeFunction(req)
	require.ErrorIs(t, err, dummyErr)
	require.Nil(t, f)

	// Mock the fee estimator to return the testing fee rate.
	//
	// We are not testing `NewLinearFeeFunction` here, so the actual params
	// used are irrelevant.
	estimator.On("EstimateFeePerKW", mock.Anything).Return(
		feerate, nil).Once()
	estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Once()

	// Call the method under test.
	f, err = tp.initializeFeeFunction(req)
	require.NoError(t, err)
	require.Equal(t, feerate, f.FeeRate())
}

// TestUpdateRecord correctly updates the fields fee and tx, and saves the
// record.
func TestUpdateRecord(t *testing.T) {
	t.Parallel()

	// Create a test input.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
	}

	// Create a naive fee function.
	feeFunc := &LinearFeeFunction{}

	// Create a test fee and tx.
	fee := btcutil.Amount(1000)
	tx := &wire.MsgTx{}

	// Create a publisher using the mocks.
	tp := NewTxPublisher(TxPublisherConfig{
		AuxSweeper: fn.Some[AuxSweeper](&MockAuxSweeper{}),
	})

	// Get the current counter and check it's increased later.
	initialCounter := tp.requestCounter.Load()

	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}

	// Create a sweepTxCtx.
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}

	// Create a test record.
	record := &monitorRecord{
		requestID:   initialCounter,
		req:         req,
		feeFunction: feeFunc,
	}

	// Call the method under test.
	tp.updateRecord(record, sweepCtx)

	// Updating accepted state does not make a new record visible. Initial
	// publication controls that ordering after its first result is queued.
	_, ok := tp.records.Load(initialCounter)
	require.False(t, ok)
	require.Equal(t, tx, record.tx)
	require.Equal(t, feeFunc, record.feeFunction)
	require.Equal(t, fee, record.fee)
	require.Equal(t, req, record.req)
	require.Equal(t, utxoIndex, record.outpointToTxIndex)
}

// mockers wraps a list of mocked interfaces used inside tx publisher.
type mockers struct {
	signer    *input.MockInputSigner
	wallet    *MockWallet
	estimator *chainfee.MockEstimator
	notifier  *chainntnfs.MockChainNotifier

	feeFunc *MockFeeFunction
}

type strictMockNotifier struct {
	*chainntnfs.MockChainNotifier
	*chainntnfs.MockMempoolWatcher
}

var _ chainntnfs.ChainNotifier = (*strictMockNotifier)(nil)
var _ chainntnfs.MempoolWatcherWithError = (*strictMockNotifier)(nil)

// createTestPublisherWithAux creates a new tx publisher using the provided
// mockers and aux sweeper option.
func createTestPublisherWithAux(t *testing.T,
	auxSweeper fn.Option[AuxSweeper]) (*TxPublisher, *mockers) {

	// Create a mock fee estimator.
	estimator := &chainfee.MockEstimator{}

	// Create a mock fee function.
	feeFunc := &MockFeeFunction{}

	// Create a mock signer.
	signer := &input.MockInputSigner{}

	// Create a mock wallet.
	wallet := &MockWallet{}

	// Create a mock chain notifier.
	notifier := &chainntnfs.MockChainNotifier{}

	// Create a test sweeper store for tx attribution and persistence.
	cdb, err := channeldb.MakeTestDB(t)
	require.NoError(t, err)
	store, err := NewSweeperStore(cdb, &chainhash.Hash{})
	require.NoError(t, err)

	t.Cleanup(func() {
		estimator.AssertExpectations(t)
		feeFunc.AssertExpectations(t)
		signer.AssertExpectations(t)
		wallet.AssertExpectations(t)
		notifier.AssertExpectations(t)
	})

	m := &mockers{
		signer:    signer,
		wallet:    wallet,
		estimator: estimator,
		notifier:  notifier,
		feeFunc:   feeFunc,
	}

	// Create a publisher using the mocks.
	tp := NewTxPublisher(TxPublisherConfig{
		Estimator:  m.estimator,
		Signer:     m.signer,
		Wallet:     m.wallet,
		Notifier:   m.notifier,
		AuxSweeper: auxSweeper,
		Store:      store,
	})

	return tp, m
}

// createTestPublisher creates a new tx publisher using the provided mockers.
func createTestPublisher(t *testing.T) (*TxPublisher, *mockers) {
	return createTestPublisherWithAux(
		t, fn.Some[AuxSweeper](&MockAuxSweeper{}),
	)
}

// createTestPublisherNoAux creates a new tx publisher without an aux sweeper.
func createTestPublisherNoAux(t *testing.T) (*TxPublisher, *mockers) {
	return createTestPublisherWithAux(t, fn.None[AuxSweeper]())
}

// txSpendsInputs returns a matcher that checks that a tx spends the exact input
// set, regardless of ordering.
func txSpendsInputs(inputs ...input.Input) func(*wire.MsgTx) bool {
	// Membership, rather than input order, identifies a rebuilt probe.
	want := make(map[wire.OutPoint]struct{}, len(inputs))
	for _, inp := range inputs {
		want[inp.OutPoint()] = struct{}{}
	}

	return func(tx *wire.MsgTx) bool {
		if tx == nil || len(tx.TxIn) != len(want) {
			return false
		}

		for _, txIn := range tx.TxIn {
			if _, ok := want[txIn.PreviousOutPoint]; !ok {
				return false
			}
		}

		return true
	}
}

// TestCreateAndCheckTx checks `createAndCheckTx` behaves as expected.
func TestCreateAndCheckTx(t *testing.T) {
	t.Parallel()

	// Arrange a funded input and ordered backend verdicts so the table
	// distinguishes construction budget failure from mempool rejection.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate).Times(3)

	// Mock the wallet to fail on testmempoolaccept on the first call, and
	// succeed on the second.
	m.wallet.On("CheckMempoolAcceptance",
		mock.Anything).Return(errDummy).Once()
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Once()

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(script, nil).Times(3)

	testCases := []struct {
		name                string
		req                 *BumpRequest
		expectedErr         error
		expectedWrappedErrs []error
	}{
		{
			// When the budget cannot cover the fee, an error
			// should be returned.
			name: "not enough budget",
			req: &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs:          []input.Input{&inp},
			},
			expectedErr: ErrNotEnoughBudget,
		},
		{
			// When the mempool rejects the transaction, an error
			// should be returned.
			name: "testmempoolaccept fail",
			req: &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs:          []input.Input{&inp},
				Budget:          btcutil.Amount(1000),
			},
			expectedErr:         errDummy,
			expectedWrappedErrs: []error{errMempoolRejected},
		},
		{
			// When the mempool accepts the transaction, no error
			// should be returned.
			name: "testmempoolaccept pass",
			req: &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs:          []input.Input{&inp},
				Budget:          btcutil.Amount(1000),
			},
			expectedErr: nil,
		},
	}

	for _, tc := range testCases {

		r := &monitorRecord{
			req:         tc.req,
			feeFunction: m.feeFunc,
		}

		t.Run(tc.name, func(t *testing.T) {
			// Act by constructing and testing the candidate for
			// this budget.
			_, err := tp.createAndCheckTx(r)

			// Assert both the underlying rejection and the
			// eligibility marker used to distinguish a constructed
			// candidate from a build failure.
			require.ErrorIs(t, err, tc.expectedErr)
			for _, expectedErr := range tc.expectedWrappedErrs {
				require.ErrorIs(t, err, expectedErr)
			}
		})
	}
}

// createTestBumpRequest creates a new bump request.
func createTestBumpRequest() *BumpRequest {
	// Create a test input.
	inp := createTestInput(1000, input.WitnessKeyHash)

	return &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
	}
}

// TestImmediateBroadcastHiddenUntilInitialized verifies that the block loop
// cannot observe an immediate request before its initial result is queued.
func TestImmediateBroadcastHiddenUntilInitialized(t *testing.T) {
	t.Parallel()

	tp, mocks := createTestPublisherNoAux(t)
	const height = 1
	require.NoError(t, tp.Start(chainio.NewBeat(chainntnfs.BlockEpoch{
		Height: height,
		Hash:   &chainhash.Hash{1},
	})))
	t.Cleanup(func() {
		require.NoError(t, tp.Stop())
	})

	req := createTestBumpRequest()
	req.Immediate = true
	req.DeadlineHeight = 10
	req.MaxFeeRate = 5_000
	req.StartingFeeRate = fn.Some(chainfee.SatPerKWeight(1_000))

	mocks.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	publishing := make(chan struct{})
	release := make(chan struct{})
	releasePublish := sync.OnceFunc(func() { close(release) })
	defer releasePublish()
	mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Run(func(mock.Arguments) {
		close(publishing)
		<-release
	}).Return(nil).Once()

	resultChan := make(chan *BumpResult, 2)
	go func() {
		sub := tp.Broadcast(req)
		resultChan <- <-sub
		resultChan <- <-sub
	}()
	select {
	case <-publishing:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for immediate publication")
	}

	// A same-height replacement block arrives while the record is hidden.
	spend := make(chan *chainntnfs.SpendDetail, 1)
	spend <- &chainntnfs.SpendDetail{
		SpendingTx: &wire.MsgTx{LockTime: 99},
	}
	op := req.Inputs[0].OutPoint()
	mocks.notifier.On(
		"RegisterSpendNtfn", &op, mock.Anything, mock.Anything,
	).Return(&chainntnfs.SpendEvent{
		Spend: spend, Cancel: func() {},
	}, nil).Once()
	replacement := chainio.NewBeat(chainntnfs.BlockEpoch{
		Height: height,
		Hash:   &chainhash.Hash{2},
	})
	require.NoError(t, tp.ProcessBlock(replacement))
	count := 0
	tp.records.ForEach(func(_ uint64, _ *monitorRecord) error {
		count++
		return nil
	})
	require.Zero(t, count)
	releasePublish()

	select {
	case result := <-resultChan:
		require.Equal(t, TxPublished, result.Event)
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for immediate publication")
	}

	// Catch-up observes the spend without another block and queues its
	// result after TxPublished.
	select {
	case result := <-resultChan:
		require.Equal(t, TxUnknownSpend, result.Event)
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for immediate catch-up")
	}

	// Arrange an unbuffered subscriber on handleInitialResult so delivery
	// blocks until the caller receives TxPublished.
	orderedRec := &monitorRecord{
		requestID: 99,
		req:       req,
		tx:        &wire.MsgTx{LockTime: 99},
	}
	orderedRec.bumpRunning.Store(true)
	unbuffered := make(chan *BumpResult)
	tp.subscriberChans.Store(orderedRec.requestID, unbuffered)

	// Act by launching handleInitialResult in a goroutine and checking
	// record visibility before and after receiving TxPublished.
	done := make(chan struct{})
	go func() {
		defer close(done)
		tp.handleInitialResult(orderedRec, &BumpResult{
			Event:     TxPublished,
			Tx:        orderedRec.tx,
			requestID: orderedRec.requestID,
		})
	}()

	// Assert the record stays absent from tp.records and bumpRunning stays
	// held while notifyResult is blocked on the unbuffered subscriber,
	// then becomes visible and unlocked immediately after receipt.
	require.Never(t, func() bool {
		_, ok := tp.records.Load(orderedRec.requestID)
		return ok
	}, 50*time.Millisecond, 5*time.Millisecond)
	require.True(t, orderedRec.bumpRunning.Load())

	select {
	case res := <-unbuffered:
		require.Equal(t, TxPublished, res.Event)
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for unbuffered result")
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for handleInitialResult")
	}

	storedOrdered, ok := tp.records.Load(orderedRec.requestID)
	require.True(t, ok)
	require.Same(t, orderedRec, storedOrdered)
	require.False(t, orderedRec.bumpRunning.Load())
}

// TestCreateRBFCompliantTx checks that `createRBFCompliantTx` behaves as
// expected.
func TestCreateRBFCompliantTx(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test bump request.
	req := createTestBumpRequest()

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil)

	testCases := []struct {
		name        string
		setupMock   func()
		expectedErr error
		feeRefusal  error
	}{
		{
			// When testmempoolaccept accepts the tx, no error
			// should be returned.
			name: "success case",
			setupMock: func() {
				// Mock the testmempoolaccept to pass.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(nil).Once()
			},
			expectedErr: nil,
		},
		{
			// When testmempoolaccept fails due to a non-fee
			// related error, an error should be returned.
			name: "non-fee related testmempoolaccept fail",
			setupMock: func() {
				// Mock the testmempoolaccept to fail.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(errDummy).Once()
			},
			expectedErr: errDummy,
		},
		{
			// When increase feerate gives an error, the error
			// should be returned.
			name: "fail on increase fee",
			setupMock: func() {
				// Mock the testmempoolaccept to fail on fee.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(
					lnwallet.ErrMempoolFee).Once()

				// Mock the fee function to return an error.
				m.feeFunc.On("Increment").Return(
					false, errDummy).Once()
			},
			expectedErr: errDummy,
			feeRefusal:  lnwallet.ErrMempoolFee,
		},
		{
			// Test that after one round of increasing the feerate
			// the tx passes testmempoolaccept.
			name: "increase fee and success on min mempool fee",
			setupMock: func() {
				// Mock the testmempoolaccept to fail on fee
				// for the first call.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(
					lnwallet.ErrMempoolFee).Once()

				// Mock the fee function to increase feerate.
				m.feeFunc.On("Increment").Return(
					true, nil).Once()

				// Mock the testmempoolaccept to pass on the
				// second call.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(nil).Once()
			},
			expectedErr: nil,
		},
		{
			// Test that after one round of increasing the feerate
			// the tx passes testmempoolaccept.
			name: "increase fee and success on insufficient fee",
			setupMock: func() {
				// Mock the testmempoolaccept to fail on fee
				// for the first call.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(
					chain.ErrInsufficientFee).Once()

				// Mock the fee function to increase feerate.
				m.feeFunc.On("Increment").Return(
					true, nil).Once()

				// Mock the testmempoolaccept to pass on the
				// second call.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(nil).Once()
			},
			expectedErr: nil,
		},
		{
			// Test that the fee function increases the fee rate
			// after one round.
			name: "increase fee on second round",
			setupMock: func() {
				// Mock the testmempoolaccept to fail on fee
				// for the first call.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(
					chain.ErrInsufficientFee).Once()

				// Mock the fee function to NOT increase
				// feerate on the first round.
				m.feeFunc.On("Increment").Return(
					false, nil).Once()

				// Mock the fee function to increase feerate.
				m.feeFunc.On("Increment").Return(
					true, nil).Once()

				// Mock the testmempoolaccept to pass on the
				// second call.
				m.wallet.On("CheckMempoolAcceptance",
					mock.Anything).Return(nil).Once()
			},
			expectedErr: nil,
		},
	}

	var requestCounter atomic.Uint64
	for _, tc := range testCases {

		rid := requestCounter.Add(1)

		// Create a test record.
		record := &monitorRecord{
			requestID:   rid,
			req:         req,
			feeFunction: m.feeFunc,
		}

		t.Run(tc.name, func(t *testing.T) {
			tc.setupMock()

			// Call the method under test.
			rec, err := tp.createRBFCompliantTx(record)

			// Check the result is as expected.
			require.ErrorIs(t, err, tc.expectedErr)
			if tc.feeRefusal != nil {
				require.ErrorIs(t, err, tc.feeRefusal)
			}

			if tc.expectedErr != nil {
				return
			}

			// Assert the returned record has the following fields
			// populated.
			require.NotEmpty(t, rec.tx)
			require.NotEmpty(t, rec.fee)
		})
	}
}

// createBadInputTestRequest creates a bump request with the given number of
// inputs and enough budget for subset probes.
func createBadInputTestRequest(numInputs int) *BumpRequest {
	// Uniform, well-funded inputs let diagnosis tests vary membership and
	// rejection evidence without introducing independent funding failures.
	inputs := make([]input.Input, 0, numInputs)
	for range numInputs {
		inp := createTestInput(10_000, input.WitnessKeyHash)
		inputs = append(inputs, &inp)
	}

	return &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          inputs,
		Budget:          btcutil.Amount(10_000),
	}
}

// TestProbeInputSetFundsRequiredOutput checks collective funding and prevents
// rejection of the funding group from becoming evidence against the target.
func TestProbeInputSetFundsRequiredOutput(t *testing.T) {
	t.Parallel()

	// Arrange target and funding verdicts for one committed output.
	// Funding fee policy proves availability only; it cannot establish that
	// the funder's script is valid for a combined script rejection.
	testCases := []struct {
		name         string
		probeErr     error
		fundingErr   error
		expectedErr  error
		transientErr error
	}{
		{
			name:        "accepted funding",
			probeErr:    chain.ErrMissingInputs,
			expectedErr: ErrInputMissing,
		},
		{
			name:        "spent funding",
			probeErr:    chain.ErrMissingInputs,
			fundingErr:  chain.ErrMissingInputs,
			expectedErr: errProbeTxConstruction,
		},
		{
			name:         "RPC failure with conflicted funding",
			probeErr:     io.EOF,
			fundingErr:   chain.ErrMempoolConflict,
			expectedErr:  errProbeTxConstruction,
			transientErr: io.EOF,
		},
		{
			name:         "RPC failure on funding probe",
			probeErr:     chain.ErrScriptVerifyFlag,
			fundingErr:   io.EOF,
			expectedErr:  errProbeTxConstruction,
			transientErr: io.EOF,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			tp, m := createTestPublisherNoAux(t)
			requiredBase := createTestInput(
				10_000, input.WitnessKeyHash,
			)
			required := &input.MockInput{}
			defer required.AssertExpectations(t)
			required.On("OutPoint").Return(
				requiredBase.OutPoint(),
			).Times(7)
			required.On("SignDesc").Return(
				requiredBase.SignDesc(),
			).Times(4)
			required.On("RequiredTxOut").Return(&wire.TxOut{
				Value: 10_000,
			}).Times(16)
			required.On("RequiredLockTime").Return(
				uint32(0), false,
			).Times(3)
			required.On("UnconfParent").Return(nil).Times(3)
			required.On("WitnessType").Return(
				input.WitnessKeyHash,
			).Times(7)
			required.On("BlocksToMaturity").Return(uint32(0)).Once()
			required.On(
				"CraftInputScript", mock.Anything,
				mock.Anything, mock.Anything, mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Once()
			base1 := createTestInput(700, input.WitnessKeyHash)
			base2 := createTestInput(700, input.WitnessKeyHash)
			record := &monitorRecord{
				req: &BumpRequest{
					DeliveryAddress: changePkScript,
					Inputs: []input.Input{
						required, &base1, &base2,
					},
				},
				feeFunction: m.feeFunc,
			}
			m.feeFunc.On("FeeRate").Return(
				chainfee.SatPerKWeight(1000),
			).Once()
			m.signer.On(
				"ComputeInputScript", mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Times(4)
			m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
				txSpendsInputs(required, &base1, &base2),
			)).Return(testCase.probeErr).Once()
			m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
				txSpendsInputs(&base1, &base2),
			)).Return(testCase.fundingErr).Once()

			// Act by probing the target with companions that are
			// individually insufficient; only their combined value
			// can pay its fee.
			err := tp.probeInputSet(record, []input.Input{required})

			// Assert that funding availability suffices only for
			// missing-target evidence; script or ambiguous funding
			// failures cannot identify the target.
			require.ErrorIs(t, err, testCase.expectedErr)
			if errors.Is(err, errProbeTxConstruction) {
				require.NotErrorIs(t, err, ErrInputMissing)
			}
			// An interrupted backend check must remain reversible
			// without turning funding uncertainty into input proof.
			if testCase.transientErr != nil {
				require.ErrorIs(t, err, testCase.transientErr)
				require.ErrorIs(t, err, chain.ErrUndefined)
			}
			if errors.Is(
				testCase.fundingErr, chain.ErrMempoolConflict,
			) {

				require.ErrorIs(
					t, err, chain.ErrMempoolConflict,
				)
			}
		})
	}
}

// TestFindBadInputContinuesAfterConstructionError checks that an
// unconstructible subset falls back to singleton probes across the full set.
func TestFindBadInputContinuesAfterConstructionError(t *testing.T) {
	t.Parallel()

	// Arrange an unconstructible half and valid early singletons, with a
	// bad input at the end that the construction failure must not hide.
	tp, m := createTestPublisherNoAux(t)
	req := createBadInputTestRequest(4)
	record := &monitorRecord{
		requestID:   1,
		req:         req,
		feeFunction: m.feeFunc,
	}

	m.feeFunc.On("FeeRate").Return(chainfee.SatPerKWeight(1000)).Times(5)
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(nil, errDummy).Once()
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Times(4)

	inputs := req.Inputs
	for _, inp := range inputs[:3] {
		m.wallet.On(
			"CheckMempoolAcceptance",
			mock.MatchedBy(txSpendsInputs(inp)),
		).Return(nil).Once()
	}
	m.wallet.On(
		"CheckMempoolAcceptance",
		mock.MatchedBy(txSpendsInputs(inputs[3])),
	).Return(chain.ErrScriptVerifyFlag).Once()

	// Act by searching for a single independently rejected input.
	badInput, err := tp.findBadInputInSet(record, req.Inputs)

	// Assert that the last singleton is identified despite the earlier
	// construction failure, allowing unrelated members to remain retryable.
	require.ErrorIs(t, err, chain.ErrScriptVerifyFlag)
	require.Equal(t, inputs[3].OutPoint(), badInput)
}

// createBadInputTestRecord creates a monitored record and subscriber used by
// initial-broadcast error tests.
func createBadInputTestRecord(tp *TxPublisher, req *BumpRequest,
	feeFunc FeeFunction) (*monitorRecord, chan *BumpResult) {

	const requestID = uint64(1)
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: feeFunc,
	}

	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	tp.records.Store(requestID, record)

	return record, subscriber
}

// mockNoInputSpends models pending historical delivery without sleeps.
func mockNoInputSpends(m *mockers, inputs []input.Input) {
	for _, inp := range inputs {
		op := inp.OutPoint()
		spendEvent := &chainntnfs.SpendEvent{
			Spend:  make(chan *chainntnfs.SpendDetail),
			Cancel: func() {},
		}
		m.notifier.On(
			"RegisterSpendNtfn", &op, mock.Anything, mock.Anything,
		).Return(spendEvent, nil).Once()
	}
}

// TestHandleBadInputsDiagnosesBadInput checks that singleton attribution
// carries the diagnosed cause and restarts survivors without the aggregate fee.
func TestHandleBadInputsDiagnosesBadInput(t *testing.T) {
	t.Parallel()

	// Arrange the same rejected half and second singleton for each cause. A
	// conflict may become a missing input while probing, so the newer
	// missing evidence must reach the resolver instead of the old conflict.
	testCases := []struct {
		name         string
		initialCause error
		probeErr     error
		expectedErr  error
	}{
		{
			name:         "script failure",
			initialCause: chain.ErrScriptVerifyFlag,
			probeErr:     chain.ErrScriptVerifyFlag,
			expectedErr:  chain.ErrScriptVerifyFlag,
		},
		{
			name:         "missing becomes script failure",
			initialCause: ErrInputMissing,
			probeErr:     chain.ErrScriptVerifyFlag,
			expectedErr:  chain.ErrScriptVerifyFlag,
		},
		{
			name:         "missing after generic rejection",
			initialCause: errDummy,
			probeErr:     chain.ErrMissingInputs,
			expectedErr:  ErrInputMissing,
		},
		{
			name:         "conflict becomes missing",
			initialCause: chain.ErrMempoolConflict,
			probeErr:     chain.ErrMissingInputs,
			expectedErr:  ErrInputMissing,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			tp, m := createTestPublisherNoAux(t)
			req := createBadInputTestRequest(4)
			record := &monitorRecord{
				requestID:   1,
				req:         req,
				feeFunction: m.feeFunc,
			}
			m.feeFunc.On("FeeRate").Return(
				chainfee.SatPerKWeight(1000),
			).Times(3)
			m.signer.On(
				"ComputeInputScript", mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Times(4)
			inputs := req.Inputs
			m.wallet.On(
				"CheckMempoolAcceptance",
				mock.MatchedBy(txSpendsInputs(
					inputs[0], inputs[1],
				)),
			).Return(testCase.probeErr).Once()
			m.wallet.On(
				"CheckMempoolAcceptance",
				mock.MatchedBy(txSpendsInputs(inputs[0])),
			).Return(nil).Once()
			m.wallet.On(
				"CheckMempoolAcceptance",
				mock.MatchedBy(txSpendsInputs(inputs[1])),
			).Return(testCase.probeErr).Once()
			initialErr := fmt.Errorf("%w: %w", errMempoolRejected,
				testCase.initialCause)

			// Act through actual subset transactions until the
			// rejected half's second singleton supplies independent
			// evidence.
			result := tp.handleBadInputs(record, initialErr)

			// Assert that only that singleton is attributed,
			// survivors restart their own fees, and a now-missing
			// input cannot be mistaken for the earlier reversible
			// mempool conflict.
			require.Equal(t, TxFailed, result.Event)
			require.ErrorIs(t, result.Err, testCase.expectedErr)
			if errors.Is(
				testCase.expectedErr, chain.ErrScriptVerifyFlag,
			) {
				// Script failure cannot signal a spend.
				require.NotErrorIs(
					t, result.Err, ErrInputMissing,
				)
			}
			require.NotErrorIs(
				t, result.Err, chain.ErrMempoolConflict,
			)
			require.NotNil(t, result.BadInput)
			require.Equal(t, inputs[1].OutPoint(), *result.BadInput)
			require.Zero(t, result.FeeRate)
		})
	}
}

// TestHandleBadInputsProbeConstructionError keeps inconclusive diagnosis
// bounded without changing the generic retry helper's exhaustion policy.
func TestHandleBadInputsProbeConstructionError(t *testing.T) {
	t.Parallel()

	// Arrange signing failures for every subset, leaving no singleton
	// proof. The cases distinguish a rounded position from an exhausted fee
	// function.
	testCases := []struct {
		name   string
		feeErr error
		rate   chainfee.SatPerKWeight
		event  BumpEvent
	}{
		{
			name:  "advance after rounding",
			rate:  1100,
			event: TxFailed,
		},
		{
			name:   "inconclusive diagnosis reaches ceiling",
			feeErr: ErrMaxPosition,
			rate:   1000,
			event:  TxFatal,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			tp, m := createTestPublisherNoAux(t)
			record := &monitorRecord{
				req:         createBadInputTestRequest(4),
				feeFunction: m.feeFunc,
			}
			m.feeFunc.On("FeeRate").Return(
				chainfee.SatPerKWeight(1000),
			).Times(5)
			if testCase.feeErr == nil {
				m.feeFunc.On("Increment").Return(
					false, nil,
				).Once()
				m.feeFunc.On("Increment").Return(
					true, nil,
				).Once()
			} else {
				m.feeFunc.On("Increment").Return(
					false, testCase.feeErr,
				).Once()
			}
			m.feeFunc.On("FeeRate").Return(testCase.rate).Once()
			m.signer.On(
				"ComputeInputScript", mock.Anything,
				mock.Anything,
			).Return(nil, errDummy).Times(5)
			initialErr := fmt.Errorf("%w: %w", errMempoolRejected,
				errDummy)

			// Act by running failed construction through normal
			// diagnosis and its local retry policy, including
			// rounded fee positions.
			result := tp.handleBadInputs(record, initialErr)

			// Assert that only an actual rate increase permits this
			// inconclusive non-conflict retry; its ceiling remains
			// fatal without inventing an attributable input.
			require.Equal(t, testCase.event, result.Event)
			require.Equal(t, testCase.rate, result.FeeRate)
			require.Nil(t, result.BadInput)
			if testCase.feeErr == nil {
				require.ErrorIs(t, result.Err, errDummy)
			} else {
				require.ErrorIs(t, result.Err, testCase.feeErr)
			}
		})
	}
}

// TestHandleMissingInputsFundsAnchor checks that an ordinary underfunded anchor
// can be isolated even when its wallet funder cannot replace a mempool spend.
func TestHandleMissingInputsFundsAnchor(t *testing.T) {
	t.Parallel()

	// Arrange a missing 330-sat anchor and a funded wallet input with empty
	// historical spend channels. The wallet-only probe reaches RBF fee
	// policy, proving its input exists without validating its script.
	tp, m := createTestPublisherNoAux(t)
	anchor := createTestInput(330, input.CommitmentAnchor)
	funder := createTestInput(50_000, input.TaprootPubKeySpend)
	inputs := []input.Input{&anchor, &funder}
	record := &monitorRecord{
		requestID: 1,
		req: &BumpRequest{
			Inputs:          inputs,
			DeliveryAddress: changePkScript,
		},
		feeFunction: m.feeFunc,
	}
	m.feeFunc.On("FeeRate").Return(chainfee.SatPerKWeight(2500)).Once()
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Twice()
	m.signer.On(
		"SignOutputRaw", mock.Anything, mock.Anything,
	).Return(&ecdsa.Signature{}, nil).Once()
	m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
		txSpendsInputs(inputs...),
	)).Return(chain.ErrMissingInputs).Once()
	m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
		txSpendsInputs(&funder),
	)).Return(chain.ErrInsufficientFee).Once()
	for _, inp := range inputs {
		op := inp.OutPoint()
		spendEvent := &chainntnfs.SpendEvent{
			Spend:  make(chan *chainntnfs.SpendDetail, 1),
			Cancel: func() {},
		}
		m.notifier.On(
			"RegisterSpendNtfn", &op, mock.Anything, mock.Anything,
		).Return(spendEvent, nil).Once()
	}

	// Act through missing-input handling, which must borrow funding for the
	// anchor's otherwise unconstructible singleton before attributing it.
	result := tp.handleMissingInputs(record)

	// Only the anchor is missing. The wallet funder's fee rejection
	// must not strand the set or carry its aggregate fee.
	require.Equal(t, TxFailed, result.Event)
	require.ErrorIs(t, result.Err, ErrInputMissing)
	require.NotNil(t, result.BadInput)
	require.Equal(t, anchor.OutPoint(), *result.BadInput)
	require.Zero(t, result.FeeRate)

	// The probe identifies the missing outpoint, not whether its spend
	// notification is merely late. Keep the watch until it arrives.
	s := New(&UtxoSweeperConfig{})
	resolved := make(chan Result, 1)
	canceled := false
	pi := &SweeperInput{
		Input:         &anchor,
		state:         PendingPublish,
		listeners:     []chan Result{resolved},
		ntfnRegCancel: func() { canceled = true },
	}
	s.inputs[anchor.OutPoint()] = pi
	set := &BudgetInputSet{
		inputs: []*SweeperInput{pi, {Input: &funder}},
	}
	require.NoError(t, s.handleBumpEvent(&bumpResp{
		result: result, set: set,
	}))
	require.Equal(t, PublishFailed, pi.state)
	require.False(t, canceled)
	require.Empty(t, resolved)
	require.False(t, s.excludedWalletInputs.Contains(funder.OutPoint()))

	spend := wire.NewMsgTx(2)
	spend.AddTxIn(&wire.TxIn{PreviousOutPoint: anchor.OutPoint()})
	s.markInputsSwept(spend, true)
	require.True(t, canceled)
	require.Len(t, resolved, 1)
	require.Equal(t, Result{Tx: spend}, <-resolved)
}

// TestHandleMissingInputsNoAttributionFatal checks that a completed diagnosis
// without a rejected singleton is fatal for the complete set.
func TestHandleMissingInputsNoAttributionFatal(t *testing.T) {
	t.Parallel()

	// Arrange empty historical spend channels and two accepted singleton
	// probes, so completed diagnosis supplies no narrower missing-input
	// proof.
	tp, m := createTestPublisherNoAux(t)
	req := createBadInputTestRequest(2)
	record := &monitorRecord{
		requestID:   1,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          &wire.MsgTx{LockTime: 2},
	}

	mockNoInputSpends(m, req.Inputs)
	m.feeFunc.On("FeeRate").Return(chainfee.SatPerKWeight(1000)).Times(2)
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Times(2)
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Twice()

	// Act by handling the full missing-input failure through spend lookup
	// and a completed singleton search.
	result := tp.handleMissingInputs(record)

	// Assert the existing whole-set fatal policy for completed,
	// non-conflict diagnosis with no attributable singleton, retaining
	// ErrInputMissing.
	require.Equal(t, TxFatal, result.Event)
	require.ErrorIs(t, result.Err, ErrInputMissing)
	require.Nil(t, result.BadInput)
}

// TestInitialMempoolFailureSingletonFatal checks that known script
// rejection stays terminal when there is no smaller membership to probe.
func TestInitialMempoolFailureSingletonFatal(t *testing.T) {
	t.Parallel()

	// Arrange a known-fee singleton with a script rejection.
	// There is no smaller membership to probe, and no backend call is
	// arranged.
	tp, m := createTestPublisherNoAux(t)
	req := createBadInputTestRequest(1)
	record, subscriber := createBadInputTestRecord(tp, req, m.feeFunc)
	initialErr := fmt.Errorf("%w: %w", errMempoolRejected,
		chain.ErrScriptVerifyFlag)

	// Act by delivering that rejection through the initial error handler.
	tp.handleInitialTxError(record, initialErr)
	result := <-subscriber

	// Assert that the existing singleton fatal outcome remains intact and
	// no extra BadInput evidence is manufactured by skipped diagnosis.
	require.Equal(t, TxFatal, result.Event)
	require.Nil(t, result.BadInput)
}

// TestInitialMempoolFailureAuxSweeperSkipsDiagnosis checks that aux-enabled
// requests retain script-failure handling without subset probes.
func TestInitialMempoolFailureAuxSweeperSkipsDiagnosis(t *testing.T) {
	t.Parallel()

	// Arrange an aux-enabled batch with a script rejection.
	// Subset construction could bypass its address policy, so no probe call
	// or fee-function call is allowed by the fixture.
	tp, m := createTestPublisher(t)
	req := createBadInputTestRequest(4)
	record, subscriber := createBadInputTestRecord(tp, req, m.feeFunc)
	initialErr := fmt.Errorf("%w: %w", errMempoolRejected,
		chain.ErrScriptVerifyFlag)

	// Act by delivering the rejection through the aux-aware diagnosis gate.
	tp.handleInitialTxError(record, initialErr)
	result := <-subscriber

	// Assert the preserved whole-set fatal policy for skipped aux
	// diagnosis, with no invented singleton attribution.
	require.Equal(t, TxFatal, result.Event)
	require.Nil(t, result.BadInput)
}

// TestInitialMempoolConflictIsolatesInput checks that initial foreign mempool
// conflicts isolate the conflicting input while owned mempool spends abort
// attribution.
func TestInitialMempoolConflictIsolatesInput(t *testing.T) {
	t.Parallel()

	makeNotifier := func(tp *TxPublisher) *chainntnfs.MockMempoolWatcher {
		watcher := chainntnfs.NewMockMempoolWatcher()
		tp.cfg.Notifier = &strictMockNotifier{
			MockChainNotifier:  watcherNotifier(),
			MockMempoolWatcher: watcher,
		}
		t.Cleanup(func() {
			watcher.AssertExpectations(t)
		})

		return watcher
	}

	t.Run("two-input foreign conflict", func(t *testing.T) {
		t.Parallel()

		// Arrange a two-input request whose first input has a foreign
		// mempool spend not present in SweeperStore.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)
		req := createBadInputTestRequest(2)
		record, subscriber := createBadInputTestRecord(
			tp, req, m.feeFunc,
		)
		op0 := req.Inputs[0].OutPoint()
		op1 := req.Inputs[1].OutPoint()
		foreignTx := wire.MsgTx{LockTime: 42}
		foreignTx.AddTxIn(&wire.TxIn{PreviousOutPoint: op0})
		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{op0, op1},
		).Return(map[wire.OutPoint]wire.MsgTx{
			op0: foreignTx,
		}, nil).Once()
		m.feeFunc.On("FeeRate").Return(
			chainfee.SatPerKWeight(1000),
		).Once()

		// Act by handling the batch rejection through initial error
		// attribution.
		tp.handleInitialTxError(record, fmt.Errorf(
			"%w: %w", errMempoolRejected, chain.ErrMempoolConflict,
		))
		result := <-subscriber

		// Assert the conflicting input is isolated as reversible.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.NotNil(t, result.BadInput)
		require.Equal(t, op0, *result.BadInput)
	})

	t.Run("funded singleton initial foreign conflict", func(
		t *testing.T) {

		t.Parallel()

		// Arrange a wallet-funded singleton (one 5,000-sat tracked
		// input with a 10,000-sat budget plus one 20,000-sat wallet
		// funder, with SoleTrackedInput set) whose tracked input has a
		// foreign mempool spend absent from SweeperStore.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)
		trackedInp := createTestInput(
			5_000, input.HtlcOfferedRemoteTimeout,
		)
		walletInp := createTestInput(20_000, input.WitnessKeyHash)
		trackedOp := trackedInp.OutPoint()
		walletOp := walletInp.OutPoint()
		req := &BumpRequest{
			Inputs: []input.Input{
				&trackedInp, &walletInp,
			},
			SoleTrackedInput: &trackedOp,
			Budget:           10_000,
			DeadlineHeight:   100,
			DeliveryAddress:  changePkScript,
		}
		record, subscriber := createBadInputTestRecord(
			tp, req, m.feeFunc,
		)
		foreignTx := wire.MsgTx{LockTime: 43}
		foreignTx.AddTxIn(&wire.TxIn{PreviousOutPoint: trackedOp})
		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{trackedOp, walletOp},
		).Return(map[wire.OutPoint]wire.MsgTx{
			trackedOp: foreignTx,
		}, nil).Once()
		m.feeFunc.On("FeeRate").Return(
			chainfee.SatPerKWeight(1000),
		).Once()

		// Act by handling the funded singleton's non-fee initial
		// rejection through handleInitialTxError.
		tp.handleInitialTxError(record, fmt.Errorf("%w: %w",
			errMempoolRejected, chain.ErrMempoolConflict))
		result := <-subscriber

		// Assert the non-fee rejection still attributes the sole
		// tracked input as a reversible mempool conflict.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.NotNil(t, result.BadInput)
		require.Equal(t, trackedOp, *result.BadInput)
	})

	t.Run("diagnoseInputSet ignores own-tx spender", func(t *testing.T) {
		t.Parallel()

		// Arrange a two-input rejection where the singleton probe sees
		// a mempool conflict whose spender belongs to our own store.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)
		req := createBadInputTestRequest(2)
		record, subscriber := createBadInputTestRecord(
			tp, req, m.feeFunc,
		)
		op0 := req.Inputs[0].OutPoint()
		op1 := req.Inputs[1].OutPoint()
		ownTx := wire.MsgTx{LockTime: 44}
		ownTx.AddTxIn(&wire.TxIn{PreviousOutPoint: op0})
		require.NoError(t, tp.cfg.Store.StoreTx(&TxRecord{
			Txid:      ownTx.TxHash(),
			FeeRate:   1000,
			Fee:       500,
			Published: true,
		}))

		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{op0, op1},
		).Return(map[wire.OutPoint]wire.MsgTx{}, nil).Once()
		m.feeFunc.On("FeeRate").Return(
			chainfee.SatPerKWeight(1000),
		).Twice()
		m.signer.On(
			"ComputeInputScript", mock.Anything, mock.Anything,
		).Return(&input.Script{}, nil).Once()
		m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(
			chain.ErrMempoolConflict,
		).Once()
		watcher.On(
			"LookupMempoolSpendsErr", []wire.OutPoint{op0},
		).Return(map[wire.OutPoint]wire.MsgTx{
			op0: ownTx,
		}, nil).Once()

		// Act by running initial error handling through diagnosis.
		tp.handleInitialTxError(record, fmt.Errorf(
			"%w: %w", errMempoolRejected, chain.ErrMempoolConflict,
		))
		result := <-subscriber

		// Assert own-tx spend aborts attribution instead of blaming
		// the input.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.Nil(t, result.BadInput)
	})

	t.Run("post-preflight initial failure isolates foreign conflict", func(
		t *testing.T) {

		t.Parallel()

		// Arrange a two-input initial broadcast that passes
		// CheckMempoolAcceptance but fails PublishTransaction while a
		// foreign mempool tx spends the first input.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)
		req := createBadInputTestRequest(2)
		req.Immediate = true
		op0 := req.Inputs[0].OutPoint()
		op1 := req.Inputs[1].OutPoint()

		foreignTx := wire.MsgTx{LockTime: 45}
		foreignTx.AddTxIn(&wire.TxIn{PreviousOutPoint: op0})
		m.signer.On(
			"ComputeInputScript", mock.Anything, mock.Anything,
		).Return(&input.Script{}, nil).Twice()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(nil).Once()
		m.wallet.On(
			"PublishTransaction", mock.Anything, mock.Anything,
		).Return(errDummy).Once()
		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{op0, op1},
		).Return(map[wire.OutPoint]wire.MsgTx{
			op0: foreignTx,
		}, nil).Once()

		// Act by broadcasting the request through Broadcast and
		// handleInitialBroadcast.
		result := <-tp.Broadcast(req)

		// Assert the post-preflight initial broadcast failure
		// attributes the foreign conflict to op0.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.NotNil(t, result.BadInput)
		require.Equal(t, op0, *result.BadInput)
		require.NotNil(t, result.Tx)
	})
}

// TestSingletonForeignConflictEscalatesRBF verifies that fee rejections on a
// sole tracked input (self-funded or wallet-funded) continue RBF escalation
// instead of aborting early on foreign mempool conflicts, while conflicted
// wallet funders and multi-tracked batches still isolate immediately.
func TestSingletonForeignConflictEscalatesRBF(t *testing.T) {
	t.Parallel()

	makeNotifier := func(tp *TxPublisher) *chainntnfs.MockMempoolWatcher {
		watcher := chainntnfs.NewMockMempoolWatcher()
		tp.cfg.Notifier = &strictMockNotifier{
			MockChainNotifier:  watcherNotifier(),
			MockMempoolWatcher: watcher,
		}
		t.Cleanup(func() {
			watcher.AssertExpectations(t)
		})

		return watcher
	}

	t.Run("self-funded singleton outbids replaceable foreign spend", func(
		t *testing.T) {

		t.Parallel()

		// Arrange a self-funded HtlcOfferedRemoteTimeout singleton
		// whose first candidate is rejected by CheckMempoolAcceptance
		// with ErrInsufficientFee before the incremented fee succeeds.
		tp, m := createTestPublisherNoAux(t)
		_ = makeNotifier(tp)

		timeoutInp := createTestInput(
			50_000, input.HtlcOfferedRemoteTimeout,
		)
		timeoutOp := timeoutInp.OutPoint()
		req := &BumpRequest{
			Inputs:           []input.Input{&timeoutInp},
			SoleTrackedInput: &timeoutOp,
			Budget:           20_000,
			DeadlineHeight:   10,
			DeliveryAddress:  changePkScript,
			MaxFeeRate:       100_000,
			Immediate:        true,
		}

		m.estimator.On(
			"EstimateFeePerKW", uint32(10),
		).Return(chainfee.SatPerKWeight(500), nil).Once()
		m.estimator.On("RelayFeePerKW").Return(
			chainfee.FeePerKwFloor,
		).Once()
		m.signer.On(
			"SignOutputRaw", mock.Anything, mock.Anything,
		).Return(&ecdsa.Signature{}, nil).Twice()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(chain.ErrInsufficientFee).Once()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(nil).Once()
		m.wallet.On(
			"PublishTransaction", mock.Anything, mock.Anything,
		).Return(nil).Once()

		// Act by broadcasting the singleton immediately.
		result := <-tp.Broadcast(req)

		// Assert RBF escalated past the initial fee rejection and
		// published the singleton without querying mempool conflicts.
		require.Equal(t, TxPublished, result.Event)
		require.NoError(t, result.Err)
		require.Greater(t, result.FeeRate, chainfee.SatPerKWeight(500))
	})

	t.Run("wallet-funded singleton outbids sole tracked conflict", func(
		t *testing.T) {

		t.Parallel()

		// Arrange a wallet-funded singleton with SoleTrackedInput set
		// to the tracked HTLC input. The wallet funder has no mempool
		// conflict, so both initial and replacement fee rejections
		// must continue escalating rather than aborting early.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)

		timeoutInp := createTestInput(
			5_000, input.HtlcOfferedRemoteTimeout,
		)
		walletInp := createTestInput(25_000, input.WitnessKeyHash)
		timeoutOp := timeoutInp.OutPoint()
		walletOp := walletInp.OutPoint()
		req := &BumpRequest{
			Inputs: []input.Input{
				&timeoutInp, &walletInp,
			},
			SoleTrackedInput: &timeoutOp,
			Budget:           20_000,
			DeadlineHeight:   10,
			DeliveryAddress:  changePkScript,
			MaxFeeRate:       100_000,
			Immediate:        true,
		}

		m.estimator.On(
			"EstimateFeePerKW", uint32(10),
		).Return(chainfee.SatPerKWeight(500), nil).Once()
		m.estimator.On("RelayFeePerKW").Return(
			chainfee.FeePerKwFloor,
		).Once()
		m.signer.On(
			"ComputeInputScript", mock.Anything, mock.Anything,
		).Return(&input.Script{}, nil).Twice()
		m.signer.On(
			"SignOutputRaw", mock.Anything, mock.Anything,
		).Return(&ecdsa.Signature{}, nil).Twice()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(chain.ErrInsufficientFee).Once()
		watcher.On(
			"LookupMempoolSpendsErr", []wire.OutPoint{walletOp},
		).Return(map[wire.OutPoint]wire.MsgTx{}, nil).Twice()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(nil).Once()
		m.wallet.On(
			"PublishTransaction", mock.Anything, mock.Anything,
		).Return(nil).Once()

		// Act by broadcasting the wallet-funded singleton and then
		// feeding a replacement ErrInsufficientFee to
		// handleReplacementTxError using the live published record.
		result := <-tp.Broadcast(req)
		rec, ok := tp.records.Load(result.requestID)
		require.True(t, ok)
		replOpt := tp.handleReplacementTxError(
			rec, result.Tx, chain.ErrInsufficientFee,
		)

		// Assert initial broadcast escalated and published, and
		// replacement fee rejection returned None to keep escalating.
		require.Equal(t, TxPublished, result.Event)
		require.NoError(t, result.Err)
		require.Greater(t, result.FeeRate, chainfee.SatPerKWeight(500))
		require.True(t, replOpt.IsNone())
	})

	t.Run("wallet-funded singleton isolates conflicted wallet funder", func(
		t *testing.T) {

		t.Parallel()

		// Arrange a wallet-funded singleton whose wallet funder is
		// spent by a foreign mempool tx. Early fee-error lookup must
		// still inspect and isolate the wallet funder immediately.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)

		timeoutInp := createTestInput(
			5_000, input.HtlcOfferedRemoteTimeout,
		)
		walletInp := createTestInput(25_000, input.WitnessKeyHash)
		timeoutOp := timeoutInp.OutPoint()
		walletOp := walletInp.OutPoint()
		foreignTx := wire.MsgTx{LockTime: 51}
		foreignTx.AddTxIn(&wire.TxIn{PreviousOutPoint: walletOp})

		req := &BumpRequest{
			Inputs: []input.Input{
				&timeoutInp, &walletInp,
			},
			SoleTrackedInput: &timeoutOp,
			Budget:           20_000,
			DeadlineHeight:   10,
			DeliveryAddress:  changePkScript,
			MaxFeeRate:       100_000,
			Immediate:        true,
		}

		m.estimator.On(
			"EstimateFeePerKW", uint32(10),
		).Return(chainfee.SatPerKWeight(500), nil).Once()
		m.estimator.On("RelayFeePerKW").Return(
			chainfee.FeePerKwFloor,
		).Once()
		m.signer.On(
			"ComputeInputScript", mock.Anything, mock.Anything,
		).Return(&input.Script{}, nil).Once()
		m.signer.On(
			"SignOutputRaw", mock.Anything, mock.Anything,
		).Return(&ecdsa.Signature{}, nil).Once()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(chain.ErrInsufficientFee).Once()
		watcher.On(
			"LookupMempoolSpendsErr", []wire.OutPoint{walletOp},
		).Return(map[wire.OutPoint]wire.MsgTx{
			walletOp: foreignTx,
		}, nil).Once()

		// Act by broadcasting the wallet-funded singleton.
		result := <-tp.Broadcast(req)

		// Assert the conflicted wallet funder is isolated immediately
		// without escalating fees.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.NotNil(t, result.BadInput)
		require.Equal(t, walletOp, *result.BadInput)
	})

	t.Run("multi-tracked batch isolates conflict", func(t *testing.T) {
		t.Parallel()

		// Arrange a two-tracked-input batch (SoleTrackedInput nil)
		// where the first input has a foreign mempool spend. Fee
		// rejection must isolate it immediately so the healthy sibling
		// is unpinned.
		tp, m := createTestPublisherNoAux(t)
		watcher := makeNotifier(tp)

		timeoutInp := createTestInput(
			50_000, input.HtlcOfferedRemoteTimeout,
		)
		siblingInp := createTestInput(
			20_000, input.WitnessKeyHash,
		)
		timeoutOp := timeoutInp.OutPoint()
		siblingOp := siblingInp.OutPoint()
		foreignTx := wire.MsgTx{LockTime: 52}
		foreignTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: timeoutOp,
		})

		req := &BumpRequest{
			Inputs: []input.Input{
				&timeoutInp, &siblingInp,
			},
			Budget:          20_000,
			DeadlineHeight:  10,
			DeliveryAddress: changePkScript,
			MaxFeeRate:      100_000,
			Immediate:       true,
		}

		m.estimator.On(
			"EstimateFeePerKW", uint32(10),
		).Return(chainfee.SatPerKWeight(500), nil).Once()
		m.estimator.On("RelayFeePerKW").Return(
			chainfee.FeePerKwFloor,
		).Once()
		m.signer.On(
			"ComputeInputScript", mock.Anything, mock.Anything,
		).Return(&input.Script{}, nil).Once()
		m.signer.On(
			"SignOutputRaw", mock.Anything, mock.Anything,
		).Return(&ecdsa.Signature{}, nil).Once()
		m.wallet.On(
			"CheckMempoolAcceptance", mock.Anything,
		).Return(chain.ErrInsufficientFee).Once()
		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{timeoutOp, siblingOp},
		).Return(map[wire.OutPoint]wire.MsgTx{
			timeoutOp: foreignTx,
		}, nil).Once()

		// Act by broadcasting the multi-tracked batch.
		result := <-tp.Broadcast(req)

		// Assert the contested input is isolated immediately on the
		// first fee rejection.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.NotNil(t, result.BadInput)
		require.Equal(t, timeoutOp, *result.BadInput)
	})
}

// TestPublishedTimeoutConflictAtFeeCeiling checks fee-curve ceiling and
// pre-/post-preflight replacement conflicts via findForeignMempoolConflict.
func TestPublishedTimeoutConflictAtFeeCeiling(t *testing.T) {
	t.Parallel()

	type conflictCase struct {
		name      string
		increased bool
		err       error
	}
	testCases := []conflictCase{
		{
			name: "explicit max position",
			err:  ErrMaxPosition,
		},
		{
			name: "rounded deadline position",
		},
	}

	setupCeilingCase := func(t *testing.T) (*TxPublisher, *mockers,
		*chainntnfs.MockMempoolWatcher, wire.OutPoint, *wire.MsgTx,
		*monitorRecord, chan *BumpResult) {

		t.Helper()

		tp, m := createTestPublisherNoAux(t)
		watcher := chainntnfs.NewMockMempoolWatcher()
		tp.cfg.Notifier = &strictMockNotifier{
			MockChainNotifier:  watcherNotifier(),
			MockMempoolWatcher: watcher,
		}
		t.Cleanup(func() { watcher.AssertExpectations(t) })

		timeoutSeed := createTestInput(
			50_000, input.HtlcOfferedRemoteTimeout,
		)
		timeoutOp := timeoutSeed.OutPoint()
		sibling := createTestInput(20_000, input.WitnessKeyHash)
		accepted := &wire.MsgTx{LockTime: 10}
		accepted.AddTxIn(&wire.TxIn{PreviousOutPoint: timeoutOp})
		accepted.AddTxOut(&wire.TxOut{
			Value:    10_000,
			PkScript: changePkScript.DeliveryAddress,
		})

		record := &monitorRecord{
			requestID: 8,
			tx:        accepted,
			req: &BumpRequest{
				Inputs: []input.Input{
					&timeoutSeed, &sibling,
				},
				DeliveryAddress: changePkScript,
				Budget:          10_000,
				DeadlineHeight:  100,
			},
			feeFunction: m.feeFunc,
		}
		record.bumpRunning.Store(true)
		results := make(chan *BumpResult, 1)
		tp.records.Store(record.requestID, record)
		tp.subscriberChans.Store(record.requestID, results)

		return tp, m, watcher, timeoutOp, accepted, record, results
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a published aggregate at its fee ceiling
			// while a foreign spender occupies timeoutOp.
			tp, m, watcher, timeoutOp, accepted, record, results :=
				setupCeilingCase(t)
			siblingOp := record.req.Inputs[1].OutPoint()
			competitor := wire.MsgTx{LockTime: 9}
			competitor.AddTxIn(&wire.TxIn{
				PreviousOutPoint: timeoutOp,
			})
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeoutOp, siblingOp},
			).Return(map[wire.OutPoint]wire.MsgTx{
				timeoutOp: competitor,
			}, nil).Once()
			m.feeFunc.On("IncreaseFeeRate", uint32(1)).Return(
				testCase.increased, testCase.err,
			).Once()
			m.feeFunc.On("FeeRate").Return(
				chainfee.SatPerKWeight(1000),
			).Once()

			// Act by running handleFeeBumpTx under its bumpRunning
			// claim.
			tp.wg.Add(1)
			tp.handleFeeBumpTx(record, 99)

			// Assert terminal foreign conflict delivery, record
			// removal, and permanent bumpRunning tombstoning.
			select {
			case result := <-results:
				require.Equal(t, TxFailed, result.Event)
				require.Same(t, accepted, result.Tx)
				require.Equal(t, timeoutOp, *result.BadInput)
				require.ErrorIs(
					t, result.Err,
					chain.ErrMempoolConflict,
				)

			case <-time.After(time.Second):
				require.FailNow(
					t, "timeout waiting for conflict",
				)
			}

			_, ok := tp.records.Load(record.requestID)
			require.False(t, ok)
			require.True(t, record.bumpRunning.Load())
		})
	}

	t.Run("replacement pre-preflight and post-preflight conflicts", func(
		t *testing.T) {

		t.Parallel()

		// Arrange pre-preflight rejection via handleReplacementTxError.
		tp, m, watcher, timeoutOp, accepted, record, _ :=
			setupCeilingCase(t)
		siblingOp := record.req.Inputs[1].OutPoint()
		competitor := wire.MsgTx{LockTime: 9}
		competitor.AddTxIn(&wire.TxIn{PreviousOutPoint: timeoutOp})
		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{timeoutOp, siblingOp},
		).Return(map[wire.OutPoint]wire.MsgTx{
			timeoutOp: competitor,
		}, nil).Twice()
		m.feeFunc.On("FeeRate").Return(
			chainfee.SatPerKWeight(1000),
		).Times(5)
		m.signer.On(
			"ComputeInputScript", mock.Anything, mock.Anything,
		).Return(&input.Script{}, nil).Once()
		m.signer.On(
			"SignOutputRaw", mock.Anything, mock.Anything,
		).Return(&ecdsa.Signature{}, nil).Once()
		m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(
			nil,
		).Once()
		m.wallet.On(
			"PublishTransaction", mock.Anything, mock.Anything,
		).Return(errDummy).Once()

		// Act (pre-preflight) and assert conflict preserves oldTx.
		preOpt := tp.handleReplacementTxError(
			record, accepted, chain.ErrInsufficientFee,
		)
		preRes := preOpt.UnwrapOrFail(t)
		require.Equal(t, TxFailed, preRes.Event)
		require.Same(t, accepted, preRes.Tx)
		require.Equal(t, timeoutOp, *preRes.BadInput)
		require.ErrorIs(t, preRes.Err, chain.ErrMempoolConflict)

		// Act (post-preflight) and assert conflict preserves oldTx.
		postOpt := tp.createAndPublishTx(record)
		postRes := postOpt.UnwrapOrFail(t)
		require.Equal(t, TxFailed, postRes.Event)
		require.Same(t, accepted, postRes.Tx)
		require.Equal(t, timeoutOp, *postRes.BadInput)
		require.ErrorIs(t, postRes.Err, chain.ErrMempoolConflict)
	})

	t.Run("flat bump tick above confTarget 1 isolates multi-input batch",
		func(t *testing.T) {
			t.Parallel()

			// Arrange a published two-input batch with 5 blocks
			// remaining whose fee curve reports no increase
			// (e.g., initial broadcast jumped ahead of schedule)
			// while a foreign spender occupies timeoutOp.
			tp, m, watcher, timeoutOp, accepted, record, results :=
				setupCeilingCase(t)
			siblingOp := record.req.Inputs[1].OutPoint()
			competitor := wire.MsgTx{LockTime: 11}
			competitor.AddTxIn(&wire.TxIn{
				PreviousOutPoint: timeoutOp,
			})
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeoutOp, siblingOp},
			).Return(map[wire.OutPoint]wire.MsgTx{
				timeoutOp: competitor,
			}, nil).Once()
			m.feeFunc.On("IncreaseFeeRate", uint32(5)).Return(
				false, nil,
			).Once()
			m.feeFunc.On("FeeRate").Return(
				chainfee.SatPerKWeight(1000),
			).Once()

			// Act by running handleFeeBumpTx at height 95
			// (confTarget = 5 > 1).
			tp.wg.Add(1)
			tp.handleFeeBumpTx(record, 95)

			// Assert the evicted batch isolates timeoutOp
			// immediately without waiting until confTarget <= 1.
			select {
			case result := <-results:
				require.Equal(t, TxFailed, result.Event)
				require.Same(t, accepted, result.Tx)
				require.Equal(t, timeoutOp, *result.BadInput)
				require.ErrorIs(
					t, result.Err,
					chain.ErrMempoolConflict,
				)

			case <-time.After(time.Second):
				require.FailNow(
					t, "timeout waiting for conflict",
				)
			}
			require.True(t, record.bumpRunning.Load())
		},
	)

	t.Run("flat bump tick above confTarget 1 skips sole tracked input",
		func(t *testing.T) {
			t.Parallel()

			// Arrange a published wallet-funded singleton with 5
			// blocks remaining whose fee curve reports no increase
			// and whose wallet funder has no mempool conflict.
			tp, m, watcher, timeoutOp, _, record, results :=
				setupCeilingCase(t)
			siblingOp := record.req.Inputs[1].OutPoint()
			record.req.SoleTrackedInput = &timeoutOp
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{siblingOp},
			).Return(map[wire.OutPoint]wire.MsgTx{}, nil).Once()
			m.feeFunc.On("IncreaseFeeRate", uint32(5)).Return(
				false, nil,
			).Once()

			// Act by running handleFeeBumpTx at height 95
			// (confTarget = 5 > 1).
			tp.wg.Add(1)
			tp.handleFeeBumpTx(record, 95)

			// Assert the sole tracked input was skipped, no
			// terminal result was emitted, and bumpRunning was
			// released for subsequent blocks.
			require.Empty(t, results)
			require.False(t, record.bumpRunning.Load())
		},
	)

	t.Run("sole tracked non-fee replacement conflict isolates immediately",
		func(t *testing.T) {
			t.Parallel()

			// Arrange a published wallet-funded singleton whose
			// sole tracked input faces a non-fee ErrMempoolConflict
			// in both pre-preflight handleReplacementTxError and
			// post-preflight createAndPublishTx.
			tp, m, watcher, timeoutOp, accepted, record, _ :=
				setupCeilingCase(t)
			siblingOp := record.req.Inputs[1].OutPoint()
			record.req.SoleTrackedInput = &timeoutOp
			competitor := wire.MsgTx{LockTime: 12}
			competitor.AddTxIn(&wire.TxIn{
				PreviousOutPoint: timeoutOp,
			})
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeoutOp, siblingOp},
			).Return(map[wire.OutPoint]wire.MsgTx{
				timeoutOp: competitor,
			}, nil).Twice()
			m.feeFunc.On("FeeRate").Return(
				chainfee.SatPerKWeight(1000),
			).Times(5)
			m.signer.On(
				"ComputeInputScript", mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Once()
			m.signer.On(
				"SignOutputRaw", mock.Anything, mock.Anything,
			).Return(&ecdsa.Signature{}, nil).Once()
			m.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(nil).Once()
			m.wallet.On(
				"PublishTransaction", mock.Anything,
				mock.Anything,
			).Return(chain.ErrMempoolConflict).Once()

			// Act on pre-preflight non-fee ErrMempoolConflict.
			preOpt := tp.handleReplacementTxError(
				record, accepted, chain.ErrMempoolConflict,
			)

			// Assert non-fee conflict does not skip
			// SoleTrackedInput and isolates timeoutOp.
			preRes := preOpt.UnwrapOrFail(t)
			require.Equal(t, TxFailed, preRes.Event)
			require.Same(t, accepted, preRes.Tx)
			require.Equal(t, timeoutOp, *preRes.BadInput)
			require.ErrorIs(
				t, preRes.Err, chain.ErrMempoolConflict,
			)

			// Act on post-preflight non-fee ErrMempoolConflict.
			postOpt := tp.createAndPublishTx(record)

			// Assert post-preflight non-fee conflict also isolates
			// timeoutOp without skipping SoleTrackedInput.
			postRes := postOpt.UnwrapOrFail(t)
			require.Equal(t, TxFailed, postRes.Event)
			require.Same(t, accepted, postRes.Tx)
			require.Equal(t, timeoutOp, *postRes.BadInput)
			require.ErrorIs(
				t, postRes.Err, chain.ErrMempoolConflict,
			)
		},
	)
}

func watcherNotifier() *chainntnfs.MockChainNotifier {
	return &chainntnfs.MockChainNotifier{}
}

// TestInitialConflictWithUntestableFunding preserves reversible evidence
// after an earlier singleton construction failure without blaming its target.
func TestInitialConflictWithUntestableFunding(t *testing.T) {
	t.Parallel()

	// Arrange two reversible failures after an underfunded singleton has
	// already failed construction. Both must survive fallback at the cap.
	testCases := []struct {
		name     string
		probeErr error
	}{
		{
			name:     "mempool conflict",
			probeErr: chain.ErrMempoolConflict,
		},
		{
			name:     "RPC transport failure",
			probeErr: io.EOF,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange an underfunded companion before the committed
			// output. The pair is constructible, but its companion
			// cannot fund its own output; a one-block deadline caps
			// the fee without any remaining increment.
			tp, m := createTestPublisherNoAux(t)
			companion := createTestInput(300, input.WitnessKeyHash)
			base := createTestInput(10_000, input.WitnessKeyHash)
			required := &input.MockInput{}
			defer required.AssertExpectations(t)
			required.On("OutPoint").Return(
				base.OutPoint(),
			).Times(13)
			required.On("SignDesc").Return(base.SignDesc()).Times(5)
			required.On("RequiredTxOut").Return(&wire.TxOut{
				Value: 10_000,
			}).Times(20)
			required.On("RequiredLockTime").Return(
				uint32(0), false,
			).Times(3)
			required.On("UnconfParent").Return(nil).Times(3)
			required.On("WitnessType").Return(
				input.WitnessKeyHash,
			).Times(11)
			required.On("BlocksToMaturity").Return(
				uint32(0),
			).Twice()
			required.On(
				"CraftInputScript", mock.Anything,
				mock.Anything, mock.Anything, mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Twice()
			const feeRate = chainfee.SatPerKWeight(250)
			req := &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs: []input.Input{
					&companion, required,
				},
				Budget:         10_000,
				MaxFeeRate:     feeRate,
				DeadlineHeight: 1,
			}
			feeFunction, err := NewLinearFeeFunction(
				feeRate, 1, m.estimator,
				fn.None[chainfee.SatPerKWeight](),
			)
			require.NoError(t, err)
			record, subscriber := createBadInputTestRecord(
				tp, req, feeFunction,
			)
			m.signer.On(
				"ComputeInputScript", mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Twice()
			m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
				txSpendsInputs(req.Inputs...),
			)).Return(chain.ErrScriptVerifyFlag).Once()
			m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
				txSpendsInputs(required, &companion),
			)).Return(tc.probeErr).Once()

			// Act through initial rejection and diagnosis. Earlier
			// construction failure must not erase the reversible
			// cause when funding-only construction also fails.
			_, err = tp.createAndCheckTx(record)
			require.ErrorIs(t, err, chain.ErrScriptVerifyFlag)
			tp.handleInitialTxError(record, err)
			result := <-subscriber

			// Assert retry at the current rate. No singleton was
			// independently blamed, so none may be quarantined.
			require.Equal(t, TxFailed, result.Event)
			require.ErrorIs(t, result.Err, tc.probeErr)
			require.Equal(t, feeRate, result.FeeRate)
			require.Nil(t, result.BadInput)
		})
	}
}

// TestReplacementRejectionKeepsOldTx checks that rejected candidates preserve
// accepted monitoring until an actual spend or conclusive exclusion ends it.
func TestReplacementRejectionKeepsOldTx(t *testing.T) {
	t.Parallel()

	// Arrange singleton/multi-input rejection and pending/ready historical
	// delivery through the real replacement path, without diagnostic
	// probes.
	testCases := []struct {
		name      string
		inputs    int
		reject    error
		spent     bool
		excluded  bool
		checkCap  bool
		removed   bool
		winner    bool
		ungrouped bool
	}{
		{
			name:   "singleton script rejection",
			inputs: 1,
			reject: chain.ErrScriptVerifyFlag,
		},
		{
			name:   "multi-input script rejection",
			inputs: 2,
			reject: chain.ErrScriptVerifyFlag,
		},
		{
			name:     "pending historical spend",
			inputs:   2,
			reject:   chain.ErrMissingInputs,
			checkCap: true,
		},
		{
			name:   "attributed historical spend",
			inputs: 2,
			reject: chain.ErrMissingInputs,
			spent:  true,
		},
		{
			name:     "confirmed alternative after removal",
			inputs:   2,
			reject:   chain.ErrMissingInputs,
			excluded: true,
			checkCap: true,
		},
		{
			name:     "legacy fee retention after exclusion",
			inputs:   2,
			reject:   chain.ErrInsufficientFee,
			excluded: true,
			checkCap: true,
		},
		{
			name:     "removed local alternative after fee update",
			inputs:   2,
			reject:   chain.ErrMissingInputs,
			excluded: true,
			checkCap: true,
			removed:  true,
		},
		{
			name:     "confirmed request input",
			inputs:   2,
			reject:   chain.ErrScriptVerifyFlag,
			excluded: true,
			checkCap: true,
			winner:   true,
		},
		{
			name:      "unrelated ungrouped request",
			inputs:    2,
			reject:    chain.ErrScriptVerifyFlag,
			excluded:  true,
			checkCap:  true,
			ungrouped: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			tp, m := createTestPublisherNoAux(t)
			req := createBadInputTestRequest(testCase.inputs)
			// Arrange every accepted attempt at the same real cap;
			// exclusion must work after fee growth has stopped.
			req.DeadlineHeight = 1
			feeFunc, err := NewLinearFeeFunction(
				1000, 1, m.estimator,
				fn.Some(chainfee.SatPerKWeight(1000)),
			)
			require.NoError(t, err)
			var record *monitorRecord
			var subscriber <-chan *BumpResult
			if !testCase.removed {
				var results chan *BumpResult
				record, results = createBadInputTestRecord(
					tp, req, feeFunc,
				)
				subscriber = results
			}
			// Arrange the real capped curve and the two speculative
			// anchors in one group. Remove the remote anchor before
			// the confirmed resolver offers it again.
			var s *UtxoSweeper
			var confirmed input.BaseInput
			groupID := uint64(7)
			if testCase.excluded {
				anchor := createTestInput(
					330, input.CommitmentAnchor,
				)
				op := anchor.OutPoint()
				pending := input.MakeBaseInput(
					&op, anchor.WitnessType(),
					anchor.SignDesc(), 1,
					&input.TxInfo{Fee: 1000, Weight: 1000},
				)
				req.Inputs[0] = &pending
				confirmed = createTestInput(
					330, input.CommitmentAnchor,
				)
				remoteOp := confirmed.OutPoint()
				remote := input.MakeBaseInput(
					&remoteOp, confirmed.WitnessType(),
					confirmed.SignDesc(), 1,
					pending.UnconfParent(),
				)
				store := &MockSweeperStore{}
				defer store.AssertExpectations(t)
				s = New(&UtxoSweeperConfig{
					Publisher: tp,
					Wallet:    m.wallet,
					Notifier:  m.notifier,
					Store:     store,
				})
				// Buffer the queue for delivery without
				// another test goroutine.
				s.newInputs = make(chan *sweepInputMessage, 1)
				t.Cleanup(func() {
					close(s.quit)
					s.wg.Wait()
				})
				params := Params{ExclusiveGroup: &groupID}
				if !testCase.ungrouped {
					req.ExclusiveGroup = &groupID
				}
				localParams := params
				if testCase.ungrouped {
					localParams.ExclusiveGroup = nil
				}
				s.inputs[op] = &SweeperInput{
					Input:  &pending,
					state:  Published,
					params: localParams,
				}
				remotePI := &SweeperInput{
					Input:  &remote,
					state:  PendingPublish,
					params: params,
				}
				s.inputs[remoteOp] = remotePI
				remoteReq := &BumpRequest{
					Inputs: []input.Input{
						&remote, req.Inputs[1],
					},
					DeliveryAddress: changePkScript,
				}
				mockNoInputSpends(m, remoteReq.Inputs)
				// Initial publication needs both signatures
				// before its replacement is rejected. Fee
				// rejections also retry the capped candidate
				// during checkCap.
				computeCalls, rawCalls := 3, 2
				if testCase.removed {
					computeCalls++
					rawCalls++
				}
				if testCase.checkCap &&
					isMempoolFeeError(testCase.reject) {

					computeCalls++
					rawCalls++
				}
				m.signer.On(
					"ComputeInputScript", mock.Anything,
					mock.Anything,
				).Return(&input.Script{}, nil).Times(
					computeCalls,
				)
				m.signer.On(
					"SignOutputRaw", mock.Anything,
					mock.Anything,
				).Return(&ecdsa.Signature{}, nil).Times(
					rawCalls,
				)
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						remoteReq.Inputs...,
					)),
				).Return(chain.ErrMissingInputs).Once()
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs[1],
					)),
				).Return(chain.ErrInsufficientFee).Once()
				if !testCase.removed && !testCase.winner &&
					!testCase.ungrouped {

					// Live alternatives reach the existing
					// wallet cleanup may fail separately.
					staleTx := chainhash.Hash{99}
					store.On("ListSweeps").Return(
						[]chainhash.Hash{staleTx}, nil,
					).Once()
					m.wallet.On("FetchTx", staleTx).Return(
						(*wire.MsgTx)(nil),
						errDummy,
					).Once()
				}
				if !testCase.winner {
					mockNoInputSpends(
						m, []input.Input{&confirmed},
					)
				}

				// Act through diagnosis and removal before the
				// remote commitment confirms.
				remoteRecord := &monitorRecord{
					req:         remoteReq,
					feeFunction: feeFunc,
				}
				diagnosed := tp.handleMissingInputs(
					remoteRecord,
				)
				require.ErrorIs(
					t, diagnosed.Err, ErrInputMissing,
				)
				require.NotNil(t, diagnosed.BadInput)
				// Model the final miss before the remote
				// anchor is removed from the sweeper.
				remotePI.missingInputAttempts =
					maxMissingInputRetries - 1
				resp := &bumpResp{
					set: &BudgetInputSet{
						inputs: []*SweeperInput{
							remotePI,
						},
					},
					result: diagnosed,
				}
				require.NoError(t, s.handleBumpEvent(resp))
				s.updateSweeperInputs()
				require.NotContains(t, s.inputs, remoteOp)
				if testCase.winner {
					confirmed = input.MakeBaseInput(
						&op, pending.WitnessType(),
						pending.SignDesc(), 1, nil,
					)
				}
			} else {
				m.signer.On(
					"ComputeInputScript", mock.Anything,
					mock.Anything,
				).Return(&input.Script{}, nil).Times(
					testCase.inputs,
				)
			}

			// Arrange the local replacement after remote diagnosis;
			// only the accepted local request remains monitored.
			oldTx := &wire.MsgTx{LockTime: 1}
			if testCase.removed {
				// Arrange the accepted public request and
				// its subsequent missing replacement.
				req.MaxFeeRate = 1000
				req.StartingFeeRate = fn.Some(
					chainfee.SatPerKWeight(1000),
				)
				req.Immediate = true
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs...,
					)),
				).Return(nil).Once()
				m.wallet.On(
					"PublishTransaction", mock.Anything,
					mock.Anything,
				).Return(nil).Once()
			} else {
				record.tx = oldTx
			}
			checkCalls := 1
			if testCase.checkCap &&
				isMempoolFeeError(testCase.reject) {

				checkCalls = 2
			}
			m.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(testCase.reject).Times(checkCalls)
			if errors.Is(testCase.reject, chain.ErrMissingInputs) {
				for i, inp := range req.Inputs {
					spendChan := make(
						chan *chainntnfs.SpendDetail, 1,
					)
					event := &chainntnfs.SpendEvent{
						Spend:  spendChan,
						Cancel: func() {},
					}
					if testCase.spent && i == 0 {
						event = createTestSpendEvent(
							&wire.MsgTx{
								LockTime: 2,
							},
						)
					}
					op := inp.OutPoint()
					m.notifier.On(
						"RegisterSpendNtfn", &op,
						mock.Anything, mock.Anything,
					).Return(event, nil).Once()
				}
			}

			if testCase.removed {
				// Act through public publication to obtain the
				// actual accepted publisher record.
				subscriber = tp.Broadcast(req)
				require.Equal(
					t, TxPublished, (<-subscriber).Event,
				)
				var ok bool
				record, ok = tp.records.Load(
					tp.requestCounter.Load(),
				)
				require.True(t, ok)
				oldTx = record.tx
			}

			// Act by rejecting an actual rebuilt replacement
			// transaction.
			result := tp.createAndPublishTx(record)

			// Assert that rejection alone preserves the accepted
			// record, while actual spend cleanup identifies oldTx
			// rather than its candidate.
			require.Same(t, oldTx, record.tx)
			if testCase.spent {
				value := result.UnwrapOrFail(t)
				require.Equal(t, TxUnknownSpend, value.Event)
				require.Same(t, oldTx, value.Tx)
			} else {
				require.True(t, result.IsNone())
			}
			if testCase.removed {
				// Arrange another funder for the fee retry.
				// its initial failure must remove the tracked
				// anchor without touching the older request.
				funder := createTestInput(
					10_000, input.WitnessKeyHash,
				)
				retry := *req
				retry.Inputs = []input.Input{
					req.Inputs[0], &funder,
				}
				mockNoInputSpends(m, retry.Inputs)
				m.signer.On(
					"ComputeInputScript", mock.Anything,
					mock.Anything,
				).Return(&input.Script{}, nil).Times(3)
				m.signer.On(
					"SignOutputRaw", mock.Anything,
					mock.Anything,
				).Return(&ecdsa.Signature{}, nil).Twice()
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						retry.Inputs...,
					)),
				).Return(chain.ErrMissingInputs).Twice()
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(&funder)),
				).Return(chain.ErrInsufficientFee).Once()
				op := req.Inputs[0].OutPoint()
				set := &BudgetInputSet{
					inputs: []*SweeperInput{
						s.inputs[op],
						{
							Input: &funder,
						},
					},
				}

				// Act through the existing fee update and the
				// real initial diagnosis and consumer.
				_, _, err := s.handleUpdateReq(&updateReq{
					input: op,
					params: Params{
						Budget:    req.Budget,
						Immediate: true,
					},
				})
				require.NoError(t, err)
				// Exhaust the local anchor's retry budget too.
				s.inputs[op].missingInputAttempts =
					maxMissingInputRetries - 1
				s.markInputsPendingPublish(set)
				failed := <-tp.Broadcast(&retry)
				require.Equal(t, TxFailed, failed.Event)
				require.ErrorIs(t, failed.Err, ErrInputMissing)
				require.NotNil(t, failed.BadInput)
				require.NoError(t, s.handleBumpEvent(&bumpResp{
					set: set, result: failed,
				}))
				s.updateSweeperInputs()
				require.NotContains(t, s.inputs, op)
			}

			if testCase.excluded {
				// Act through the confirmed anchor's NEW offer,
				// exercising the real input consumer.
				_, err := s.SweepInput(&confirmed, Params{
					Budget: 330, ExclusiveGroup: &groupID,
					ParentConfirmed: true,
				})
				require.NoError(t, err)
				require.NoError(
					t, s.handleNewInput(<-s.newInputs),
				)
			}
			if testCase.checkCap {
				// Act at the ceiling, where fee growth stops.
				// Retirement must use the confirmed exclusion.
				record.bumpRunning.Store(true)
				tp.wg.Add(1)
				tp.handleFeeBumpTx(record, 0)

				// Assert that introduced retention retires and
				// live/legacy requests keep their monitoring.
				retired := testCase.excluded && errors.Is(
					testCase.reject, chain.ErrMissingInputs,
				)
				id := record.requestID
				_, monitored := tp.records.Load(id)
				_, subscribed := tp.subscriberChans.Load(id)
				require.Equal(t, !retired, monitored)
				require.Equal(t, !retired, subscribed)
				if retired {
					terminal := <-subscriber
					require.Equal(
						t, TxFailed, terminal.Event,
					)
					require.ErrorIs(
						t, terminal.Err,
						ErrExclusiveGroupSpend,
					)
					require.Same(t, oldTx, terminal.Tx)
					require.Nil(t, terminal.BadInput)
					require.EqualValues(
						t, 1000, terminal.FeeRate,
					)
					op := req.Inputs[0].OutPoint()
					if testCase.removed {
						require.NotContains(
							t, s.inputs, op,
						)
					} else {
						require.Equal(
							t, Excluded,
							s.inputs[op].state,
						)
					}
				} else {
					require.Empty(t, subscriber)
				}
			}
		})
	}
}

// TestTxPublisherBroadcast checks the internal `broadcast` method behaves as
// expected.
func TestTxPublisherBroadcast(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test bump request.
	req := createTestBumpRequest()

	// Create a test tx.
	tx := &wire.MsgTx{LockTime: 1}

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)

	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}

	// Create a testing record and put it in the map.
	fee := btcutil.Amount(1000)
	requestID := uint64(1)

	// Create a sweepTxCtx.
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}

	// Create a test record.
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
	}
	rec := tp.updateRecord(record, sweepCtx)

	testCases := []struct {
		name           string
		setupMock      func()
		expectedErr    error
		expectedResult *BumpResult
	}{
		{
			// When the wallet cannot publish this tx, the error
			// should be put inside the result.
			name: "fail to publish",
			setupMock: func() {
				// Mock the wallet to fail to publish.
				m.wallet.On("PublishTransaction",
					tx, mock.Anything).Return(
					errDummy).Once()
			},
			expectedErr: nil,
			expectedResult: &BumpResult{
				Event:     TxFailed,
				Tx:        tx,
				Fee:       fee,
				FeeRate:   feerate,
				Err:       errDummy,
				requestID: requestID,
			},
		},
		{
			// When nothing goes wrong, the result is returned.
			name: "publish success",
			setupMock: func() {
				// Mock the wallet to publish successfully.
				m.wallet.On("PublishTransaction",
					tx, mock.Anything).Return(nil).Once()
			},
			expectedErr: nil,
			expectedResult: &BumpResult{
				Event:     TxPublished,
				Tx:        tx,
				Fee:       fee,
				FeeRate:   feerate,
				Err:       nil,
				requestID: requestID,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setupMock()

			// Call the method under test.
			result, err := tp.broadcast(rec)

			// Check the result is as expected.
			require.ErrorIs(t, err, tc.expectedErr)
			require.Equal(t, tc.expectedResult, result)
		})
	}
}

// TestBroadcastPersistsBeforePublish verifies that ownership is persisted via
// StoreTx before publication.
func TestBroadcastPersistsBeforePublish(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		storeErr      error
		publishErr    error
		expectPublish bool
		expectEvent   BumpEvent
		expectStored  bool
		feeRateCalls  int
	}{
		{
			name:         "persistence failure",
			storeErr:     errDummy,
			feeRateCalls: 1,
		},
		{
			name:          "persistence precedes publication",
			expectPublish: true,
			expectEvent:   TxPublished,
			expectStored:  true,
			feeRateCalls:  2,
		},
		{
			name:          "publish fail keeps ownership",
			publishErr:    errDummy,
			expectPublish: true,
			expectEvent:   TxFailed,
			expectStored:  true,
			feeRateCalls:  2,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Arrange publisher with either a failing mock store or
			// a real store matching the case inputs.
			tp, mocks := createTestPublisherNoAux(t)
			tx := &wire.MsgTx{LockTime: 1}
			feeRate := chainfee.SatPerKWeight(1_000)
			fee := btcutil.Amount(500)
			mocks.feeFunc.On("FeeRate").Return(feeRate).Times(
				testCase.feeRateCalls,
			)

			if testCase.storeErr != nil {
				mockStore := NewMockSweeperStore()
				t.Cleanup(func() {
					mockStore.AssertExpectations(t)
				})
				mockStore.On(
					"StoreTx", mock.Anything,
				).Return(testCase.storeErr).Once()
				tp.cfg.Store = mockStore
			}

			if testCase.expectPublish {
				mocks.wallet.On(
					"PublishTransaction", tx, mock.Anything,
				).Run(func(mock.Arguments) {
					rec, err := tp.cfg.Store.GetTx(
						tx.TxHash(),
					)
					require.NoError(t, err)
					require.False(t, rec.Published)
				}).Return(testCase.publishErr).Once()
			}

			record := &monitorRecord{
				tx: tx,
				req: &BumpRequest{
					DeliveryAddress: changePkScript,
				},
				feeFunction: mocks.feeFunc,
				fee:         fee,
			}

			// Act by executing broadcast.
			result, err := tp.broadcast(record)

			// Assert store errors abort publication and durable
			// records reflect expected pre-publication ownership.
			require.ErrorIs(t, err, testCase.storeErr)
			require.Equal(t, testCase.expectPublish, result != nil)
			if result != nil {
				require.Equal(t, testCase.expectEvent,
					result.Event)
				require.ErrorIs(t, result.Err,
					testCase.publishErr)
			}
			if testCase.expectStored {
				rec, err := tp.cfg.Store.GetTx(tx.TxHash())
				require.NoError(t, err)
				require.False(t, rec.Published)
			}
		})
	}
}

// TestHandleResult checks that terminal results delete monitor records and
// tombstone bumpRunning before notifyResult, and delete subscribers afterward,
// while non-terminal results retain all tracking.
func TestHandleResult(t *testing.T) {
	t.Parallel()

	req := createTestBumpRequest()
	tx := &wire.MsgTx{LockTime: 1}
	fee := btcutil.Amount(1000)
	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}

	var requestCounter atomic.Uint64
	terminalCases := []struct {
		name   string
		result *BumpResult
	}{
		{
			name: "remove on TxConfirmed",
			result: &BumpResult{
				Event: TxConfirmed,
				Tx:    tx,
			},
		},
		{
			name: "remove on TxFailed",
			result: &BumpResult{
				Event: TxFailed,
				Err:   errDummy,
				Tx:    tx,
			},
		},
		{
			name: "remove on TxFatal",
			result: &BumpResult{
				Event: TxFatal,
				Err:   errDummy,
			},
		},
		{
			name: "remove on TxUnknownSpend",
			result: &BumpResult{
				Event: TxUnknownSpend,
				Err:   ErrUnknownSpent,
			},
		},
	}

	for _, tc := range terminalCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange a dedicated publisher, live monitor record,
			// and unbuffered subscriber channel with cleanup
			// registered before launching the worker goroutine.
			tp, m := createTestPublisher(t)
			rid := requestCounter.Add(1)
			record := &monitorRecord{
				requestID:   rid,
				req:         req,
				feeFunction: m.feeFunc,
			}
			tp.updateRecord(record, sweepCtx)
			tp.records.Store(rid, record)
			subscriber := make(chan *BumpResult)
			tp.subscriberChans.Store(rid, subscriber)

			result := *tc.result
			result.requestID = rid

			var wg sync.WaitGroup
			t.Cleanup(func() {
				close(tp.quit)
				wg.Wait()
			})

			// Act asynchronously so handleResult pauses at
			// notifyResult's unbuffered send after pre-notify
			// record cleanup finishes.
			wg.Add(1)
			go func() {
				defer wg.Done()
				tp.handleResult(&result)
			}()

			// Assert records.Delete and bumpRunning tombstoning
			// complete while notifyResult is still blocked before
			// receiving from subscriber, and subscriberChans is
			// still present.
			require.Eventually(t, func() bool {
				_, inRecords := tp.records.Load(rid)
				return !inRecords
			}, time.Second, 5*time.Millisecond)
			require.True(t, record.bumpRunning.Load())
			_, inSubscribers := tp.subscriberChans.Load(rid)
			require.True(t, inSubscribers)

			// Assert subscriber delivery completes and
			// subscriberChans is removed afterward.
			select {
			case got := <-subscriber:
				require.Equal(t, &result, got)

			case <-time.After(time.Second):
				require.FailNow(t, "timeout waiting for result")
			}

			wg.Wait()
			_, inSubscribers = tp.subscriberChans.Load(rid)
			require.False(t, inSubscribers)
		})
	}

	nonTerminalCases := []struct {
		name   string
		result *BumpResult
	}{
		{
			name: "retain on TxPublished",
			result: &BumpResult{
				Event: TxPublished,
				Tx:    tx,
			},
		},
		{
			name: "retain on TxReplaced",
			result: &BumpResult{
				Event:      TxReplaced,
				Tx:         tx,
				ReplacedTx: tx,
			},
		},
	}

	for _, tc := range nonTerminalCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange a dedicated publisher, live monitor record,
			// and buffered subscriber channel for a non-terminal
			// event.
			tp, m := createTestPublisher(t)
			rid := requestCounter.Add(1)
			record := &monitorRecord{
				requestID:   rid,
				req:         req,
				feeFunction: m.feeFunc,
			}
			tp.updateRecord(record, sweepCtx)
			tp.records.Store(rid, record)
			subscriber := make(chan *BumpResult, 1)
			tp.subscriberChans.Store(rid, subscriber)

			result := *tc.result
			result.requestID = rid

			// Act by dispatching handleResult.
			tp.handleResult(&result)

			// Assert result delivery and full record/subscriber
			// retention with bumpRunning still false.
			select {
			case got := <-subscriber:
				require.Equal(t, &result, got)

			case <-time.After(time.Second):
				require.FailNow(t, "timeout waiting for result")
			}

			_, inRecords := tp.records.Load(rid)
			require.True(t, inRecords)
			require.False(t, record.bumpRunning.Load())
			_, inSubscribers := tp.subscriberChans.Load(rid)
			require.True(t, inSubscribers)
		})
	}
}

// TestNotifyResult checks the subscribers are notified when a result is sent.
func TestNotifyResult(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test bump request.
	req := createTestBumpRequest()

	// Create a test tx.
	tx := &wire.MsgTx{LockTime: 1}

	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}

	// Create a testing record and put it in the map.
	fee := btcutil.Amount(1000)
	requestID := uint64(1)

	// Create a sweepTxCtx.
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}
	// Create a test record.
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
	}

	tp.updateRecord(record, sweepCtx)

	// Create a subscription to the event.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)

	// Create a test result.
	result := &BumpResult{
		requestID: requestID,
		Tx:        tx,
	}

	// Notify the result and expect the subscriber to receive it.
	//
	// NOTE: must be done inside a goroutine in case it blocks.
	go tp.notifyResult(result)

	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

	case received := <-subscriber:
		require.Equal(t, result, received)
	}

	// Notify two results. This time it should block because the channel is
	// full. We then shutdown TxPublisher to test the quit behavior.
	done := make(chan struct{})
	go func() {
		// Call notifyResult twice, which blocks at the second call.
		tp.notifyResult(result)
		tp.notifyResult(result)

		close(done)
	}()

	// Shutdown the publisher and expect notifyResult to exit.
	close(tp.quit)

	// We expect to done chan.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for notifyResult to exit")

	case <-done:
	}
}

// TestBroadcast checks the public `Broadcast` method can successfully register
// a broadcast request.
func TestBroadcast(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, _ := createTestPublisher(t)

	// Create a test feerate.
	feerate := chainfee.SatPerKWeight(1000)

	// Create a test request.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a testing bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
		MaxFeeRate:      feerate * 10,
		DeadlineHeight:  10,
	}

	// Send the req and expect no error.
	resultChan := tp.Broadcast(req)
	require.NotNil(t, resultChan)

	// Validate the record was stored.
	require.Equal(t, 1, tp.records.Len())
	require.Equal(t, 1, tp.subscriberChans.Len())

	// Validate the record.
	rid := tp.requestCounter.Load()
	record, found := tp.records.Load(rid)
	require.True(t, found)
	require.Equal(t, req, record.req)
}

// TestBroadcastImmediate checks immediate requests initialize synchronously
// and preserve fatal errors that occur before mempool acceptance.
func TestBroadcastImmediate(t *testing.T) {
	t.Parallel()

	// Arrange an immediate request whose estimator fails before a candidate
	// reaches the backend, separating local failure from RPC uncertainty.
	tp, m := createTestPublisher(t)

	// Create a test feerate.
	feerate := chainfee.SatPerKWeight(1000)

	// Create a test request.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a testing bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
		MaxFeeRate:      feerate * 10,
		DeadlineHeight:  10,
		Immediate:       true,
	}

	// Estimation is the first initialization step; no backend call is
	// expected when it fails, and fixture cleanup verifies the sole call.
	m.estimator.On("EstimateFeePerKW", mock.Anything).Return(
		chainfee.SatPerKWeight(0), errDummy).Once()

	// Act through the public interface without starting block processing;
	// the immediate flag must deliver the initialization outcome now.
	resultChan := tp.Broadcast(req)
	require.NotNil(t, resultChan)

	// Assert that local initialization failure stays fatal and removes its
	// request rather than entering the backend-error retry path. Bound the
	// receive so missing delivery fails before the suite timeout.
	var result *BumpResult
	select {
	case result = <-resultChan:

	case <-time.After(time.Second):
		t.Fatal("timeout waiting for initial broadcast result")
	}

	require.Equal(t, TxFatal, result.Event)
	require.ErrorIs(t, result.Err, errDummy)
	require.Empty(t, tp.records.Len())
	require.Empty(t, tp.subscriberChans.Len())
}

// TestBroadcastRetryMempoolErrors checks backend uncertainty and transient
// policy rejections return retry metadata even at the fee ceiling.
func TestBroadcastRetryMempoolErrors(t *testing.T) {
	t.Parallel()

	// Arrange an unknown reason and recognized reversible policy
	// failures; only the final case varies the available fee headroom.
	unknownErr := fmt.Errorf("%w: unknown rejection", chain.ErrUndefined)
	testCases := []struct {
		name      string
		err       error
		atCeiling bool
	}{
		{
			name: "unknown rejection",
			err:  unknownErr,
		},
		{
			name: "RPC transport failure",
			err:  io.EOF,
		},
		{
			name: "mempool full",
			err:  chain.ErrMempoolFull,
		},
		{
			name: "mempool chain limit",
			err:  chain.ErrMempoolChainTooLong,
		},
		{
			name: "replacement count limit",
			err:  chain.ErrTooManyReplacements,
		},
		{
			name: "replacement unconfirmed input",
			err:  chain.ErrReplacementAddsUnconfirmed,
		},
		{
			name: "unconfirmed conflicting spend",
			err:  chain.ErrMempoolConflict,
		},
		{
			name:      "unknown rejection at fee ceiling",
			err:       unknownErr,
			atCeiling: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange one funded singleton and an explicit starting
			// rate so the fee function needs no estimator calls.
			tp, m := createTestPublisher(t)
			inp := createTestInput(100_000, input.WitnessKeyHash)
			feeRate := chainfee.SatPerKWeight(1000)
			maxFeeRate := feeRate * 10
			deadline := int32(10)

			// A one-block deadline initializes directly at the cap.
			// This checks retry metadata. A distant capped start
			// still takes the zero-delta path, which permits
			// re-estimation on the next block.
			if tc.atCeiling {
				deadline = 1
			}
			req := &BumpRequest{
				DeliveryAddress: changePkScript,
				Inputs:          []input.Input{&inp},
				Budget:          btcutil.Amount(10_000),
				MaxFeeRate:      maxFeeRate,
				StartingFeeRate: fn.Some(feeRate),
				DeadlineHeight:  deadline,
				Immediate:       true,
			}
			m.signer.On(
				"ComputeInputScript",
				mock.Anything, mock.Anything,
			).Return(&input.Script{}, nil).Once()
			m.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(tc.err).Once()

			// Act with one public broadcast; the failed acceptance
			// must return without trying to publish the candidate.
			resultChan := tp.Broadcast(req)

			// Assert retry preserves cause and next fee, keeping
			// the cap when no further increase is possible. Bound
			// missing delivery so a regression fails promptly.
			var result *BumpResult
			select {
			case result = <-resultChan:

			case <-time.After(time.Second):
				t.Fatal("timeout waiting for retry result")
			}

			require.Equal(t, TxFailed, result.Event)
			require.ErrorIs(t, result.Err, tc.err)
			if tc.atCeiling {
				require.Equal(t, maxFeeRate, result.FeeRate)
			} else {
				require.Greater(t, result.FeeRate, feeRate)
			}
		})
	}
}

// TestBroadcastAlreadyInMempool checks an accepted initial transaction reaches
// publication so the existing tracking path can continue managing its inputs.
func TestBroadcastAlreadyInMempool(t *testing.T) {
	t.Parallel()

	// Arrange a funded immediate request with an explicit rate, isolating
	// acceptance handling from estimation. The wallet wraps its sentinel,
	// as the acceptance adapter does before returning to the publisher.
	tp, m := createTestPublisher(t)
	inp := createTestInput(100_000, input.WitnessKeyHash)
	feeRate := chainfee.SatPerKWeight(1000)
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(10_000),
		MaxFeeRate:      feeRate * 10,
		StartingFeeRate: fn.Some(feeRate),
		DeadlineHeight:  10,
		Immediate:       true,
	}
	acceptanceErr := fmt.Errorf("check: %w", chain.ErrTxAlreadyInMempool)
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(acceptanceErr).Once()
	m.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Act through the public immediate interface; an already accepted
	// candidate must still reach idempotent publication and registration.
	resultChan := tp.Broadcast(req)

	// Assert the public result keeps the transaction managed instead of
	// reporting a fatal rejection. Fixture cleanup verifies publication was
	// called once; bounded delivery exposes notification regressions.
	select {
	case result := <-resultChan:
		require.Equal(t, TxPublished, result.Event)
		require.NoError(t, result.Err)
		require.NotNil(t, result.Tx)

	case <-time.After(time.Second):
		t.Fatal("timeout waiting for already accepted broadcast result")
	}
}

// TestBroadcastProbeFailureRetries retains inputs when RPC or fee policy
// uncertainty interrupts diagnosis after a different initial rejection.
func TestBroadcastProbeFailureRetries(t *testing.T) {
	t.Parallel()

	// Arrange distinct RPC and fee failures. Small input values make funded
	// checks unavoidable; each fee source must survive real construction.
	testCases := []struct {
		name        string
		atCeiling   bool
		initialErr  error
		probeErr    error
		funding     bool
		feeSource   string
		values      []int64
		scriptCalls int
	}{
		{
			name:       "fee headroom",
			initialErr: chain.ErrScriptVerifyFlag,
			probeErr:   io.EOF,
		},
		{
			name:       "fee ceiling",
			atCeiling:  true,
			initialErr: chain.ErrScriptVerifyFlag,
			probeErr:   io.EOF,
		},
		{
			name:       "conflict before RPC failure",
			initialErr: chain.ErrMempoolConflict,
			probeErr:   io.EOF,
		},
		{
			name:       "funded fallback before fee policy",
			atCeiling:  true,
			initialErr: chain.ErrScriptVerifyFlag,
			probeErr:   io.EOF,
			funding:    true,
		},
		{
			name:        "funded probe fee at ceiling",
			atCeiling:   true,
			initialErr:  chain.ErrScriptVerifyFlag,
			probeErr:    chain.ErrInsufficientFee,
			feeSource:   "combined",
			values:      []int64{700, 10000, 10000, 700},
			scriptCalls: 9,
		},
		{
			name:        "funding group fee at ceiling",
			atCeiling:   true,
			initialErr:  chain.ErrScriptVerifyFlag,
			probeErr:    chain.ErrInsufficientFee,
			feeSource:   "funding",
			values:      []int64{330, 700, 700, 10000},
			scriptCalls: 19,
		},
		{
			name:        "fee after construction uncertainty",
			atCeiling:   true,
			initialErr:  chain.ErrScriptVerifyFlag,
			probeErr:    chain.ErrInsufficientFee,
			feeSource:   "after construction",
			values:      []int64{700, 330, 700, 10000},
			scriptCalls: 18,
		},
		{
			name:       "minimum relay fee at ceiling",
			atCeiling:  true,
			initialErr: chain.ErrScriptVerifyFlag,
			probeErr:   chain.ErrMinRelayFeeNotMet,
		},
		{
			name:        "funding minimum mempool fee at ceiling",
			atCeiling:   true,
			initialErr:  chain.ErrScriptVerifyFlag,
			probeErr:    chain.ErrMempoolMinFeeNotMet,
			feeSource:   "funding",
			values:      []int64{330, 700, 700, 10000},
			scriptCalls: 19,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange the public fixture and real fee curve.
			// Fee refusals at the cap must retain all inputs.
			tp, m := createTestPublisherNoAux(t)
			req := createBadInputTestRequest(2)
			feeRate := chainfee.SatPerKWeight(1000)
			maxFeeRate := feeRate * 10
			scriptCalls := 3
			if tc.values != nil {
				// Values isolate constructible groups using
				// the existing request builder and fee policy.
				req = createBadInputTestRequest(len(tc.values))
				for i, value := range tc.values {
					inp := createTestInput(
						value, input.WitnessKeyHash,
					)
					req.Inputs[i] = &inp
				}
				maxFeeRate = feeRate
				scriptCalls = tc.scriptCalls
			}
			req.MaxFeeRate = maxFeeRate
			req.StartingFeeRate = fn.Some(feeRate)
			req.DeadlineHeight = 10
			req.Immediate = true
			if tc.atCeiling {
				req.DeadlineHeight = 1
			}
			if tc.funding {
				// The anchor needs funding from its companion,
				// so both must be tested to avoid false blame.
				anchor := createTestInput(
					330, input.CommitmentAnchor,
				)
				req.Inputs[0] = &anchor
				scriptCalls = 6
				m.signer.On(
					"SignOutputRaw", mock.Anything,
					mock.Anything,
				).Return(&ecdsa.Signature{}, nil).Times(3)
			}
			m.signer.On(
				"ComputeInputScript", mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Times(scriptCalls)
			m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
				txSpendsInputs(req.Inputs...),
			)).Return(tc.initialErr).Once()
			switch tc.feeSource {
			case "combined":
				// Accepted halves reach a small singleton.
				// Only its funded probe is fee-rejected; the
				// companion alone cannot produce an output.
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs[:2]...,
					)),
				).Return(nil).Once()
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs[2],
					)),
				).Return(nil).Once()
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs[0], req.Inputs[3],
					)),
				).Return(tc.probeErr).Once()

			case "funding", "after construction":
				// Funding fees leave script failures unproven.
				// The second case saves bare construction
				// uncertainty before the later fee evidence.
				calls := 4
				funders := req.Inputs[1:3]
				fundingCalls := 1
				if tc.feeSource == "after construction" {
					calls = 3
					funders = []input.Input{
						req.Inputs[0], req.Inputs[2],
					}
					fundingCalls = 2
				}
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs[:3]...,
					)),
				).Return(chain.ErrScriptVerifyFlag).Times(calls)
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						funders...,
					)),
				).Return(tc.probeErr).Times(fundingCalls)
				m.wallet.On(
					"CheckMempoolAcceptance",
					mock.MatchedBy(txSpendsInputs(
						req.Inputs[3],
					)),
				).Return(nil).Once()

			default:
				if tc.funding {
					// Lost funded RPCs precede a later fee
					// Fee refusal keeps the RPC evidence.
					m.wallet.On(
						"CheckMempoolAcceptance",
						mock.MatchedBy(txSpendsInputs(
							req.Inputs...,
						)),
					).Return(tc.probeErr).Twice()
					m.wallet.On(
						"CheckMempoolAcceptance",
						mock.MatchedBy(txSpendsInputs(
							req.Inputs[1],
						)),
					).Return(
						chain.ErrInsufficientFee,
					).Times(3)
				} else {
					m.wallet.On(
						"CheckMempoolAcceptance",
						mock.MatchedBy(txSpendsInputs(
							req.Inputs[0],
						)),
					).Return(tc.probeErr).Once()
				}
			}

			// Act through immediate Broadcast so initialization,
			// actual subset construction and retry policy all run.
			result := <-tp.Broadcast(req)

			// Assert that inconclusive evidence retains all inputs
			// and a usable retry rate, including the existing cap.
			require.Equal(t, TxFailed, result.Event)
			require.ErrorIs(t, result.Err, tc.probeErr)
			if errors.Is(tc.probeErr, io.EOF) {
				// Transport errors retain backend normalization
				// as well as their original RPC cause.
				require.ErrorIs(
					t, result.Err, chain.ErrUndefined,
				)
			}
			require.Nil(t, result.BadInput)
			switch {
			case errors.Is(tc.initialErr, chain.ErrMempoolConflict):
				// Interrupted checks cannot clear the conflict
				// or justify escalating its fee.
				require.ErrorIs(t, result.Err, tc.initialErr)
				require.Equal(t, feeRate, result.FeeRate)
			case tc.atCeiling:
				require.Equal(t, maxFeeRate, result.FeeRate)
			default:
				require.Greater(t, result.FeeRate, feeRate)
			}
		})
	}
}

// TestCreateAndPublishFail checks all the error cases are handled properly in
// the method createAndPublishTx.
func TestCreateAndPublishFail(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test requestID.
	requestID := uint64(1)

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)
	m.feeFunc.On("Increment").Return(true, nil).Once()

	// Create a testing monitor record.
	req := createTestBumpRequest()

	// Overwrite the budget to make it smaller than the fee.
	req.Budget = 100
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          &wire.MsgTx{},
	}

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil)

	// Call the createAndPublish method.
	resultOpt := tp.createAndPublishTx(record)
	result := resultOpt.UnwrapOrFail(t)

	// We expect the result to be TxFailed and the error is set in the
	// result.
	require.Equal(t, TxFailed, result.Event)
	require.ErrorIs(t, result.Err, ErrNotEnoughBudget)
	require.Equal(t, requestID, result.requestID)

	// Increase the budget and call it again. This time we will mock an
	// error to be returned from CheckMempoolAcceptance.
	req.Budget = 1000

	// Mock the testmempoolaccept to return a fee related error that should
	// be ignored.
	m.wallet.On("CheckMempoolAcceptance",
		mock.Anything).Return(lnwallet.ErrMempoolFee).Once()

	// Call the createAndPublish method and expect a none option.
	resultOpt = tp.createAndPublishTx(record)
	require.True(t, resultOpt.IsNone())

	// Mock the testmempoolaccept to return a fee related error that should
	// be ignored.
	m.wallet.On("CheckMempoolAcceptance",
		mock.Anything).Return(chain.ErrInsufficientFee).Once()

	// Call the createAndPublish method and expect a none option.
	resultOpt = tp.createAndPublishTx(record)
	require.True(t, resultOpt.IsNone())
}

// TestCreateAndPublishSameTx verifies that fee rounding on an input with a
// fixed locktime cannot cause a live transaction to replace itself.
func TestCreateAndPublishSameTx(t *testing.T) {
	t.Parallel()

	tp, m := createTestPublisherNoAux(t)
	const locktime = 10
	req := createTestBumpRequest()
	req.Inputs = []input.Input{createTestInputWithLocktime(
		1_000, input.WitnessKeyHash, locktime,
	)}

	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil)

	tp.currentHeight.Store(locktime)
	accepted, err := tp.createSweepTx(
		req.Inputs, req.DeliveryAddress, 1_000,
	)
	require.NoError(t, err)

	tp.currentHeight.Store(locktime + 1)
	m.feeFunc.On("FeeRate").Return(chainfee.SatPerKWeight(1_001))
	m.wallet.On("CheckMempoolAcceptance", mock.MatchedBy(
		func(tx *wire.MsgTx) bool {
			return tx.TxHash() == accepted.tx.TxHash()
		},
	)).Return(chain.ErrTxAlreadyInMempool).Once()

	record := &monitorRecord{req: req, feeFunction: m.feeFunc}
	tp.updateRecord(record, accepted)
	require.True(t, tp.createAndPublishTx(record).IsNone())
	require.Same(t, accepted.tx, record.tx)
}

// TestCreateAndPublishSuccess checks the expected result is returned from the
// method createAndPublishTx.
func TestCreateAndPublishSuccess(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test requestID.
	requestID := uint64(1)

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)

	// Create a testing monitor record.
	req := createTestBumpRequest()
	oldTx := &wire.MsgTx{LockTime: 99}
	oldFee := btcutil.Amount(321)
	oldIndexes := map[wire.OutPoint]int{
		req.Inputs[0].OutPoint(): 0,
	}
	record := &monitorRecord{
		requestID:         requestID,
		req:               req,
		feeFunction:       m.feeFunc,
		tx:                oldTx,
		fee:               oldFee,
		outpointToTxIndex: oldIndexes,
	}
	tp.records.Store(requestID, record)

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil)

	// The first candidate passes its acceptance check but reports an
	// ambiguous publication error. The retry observes the exact candidate
	// already in the backend and must adopt it through idempotent
	// publication.
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(fmt.Errorf("check: %w", chain.ErrTxAlreadyInMempool)).Once()

	// Mock the wallet to publish and return an error.
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(errDummy).Once()

	// An ambiguous publication error retains the accepted transaction and
	// schedules the candidate rate for retry without emitting TxFailed.
	resultOpt := tp.createAndPublishTx(record)
	require.True(t, resultOpt.IsNone())
	require.True(t, record.retryCandidate.Load())

	// A rejected replacement must leave every accepted-candidate field on
	// the old transaction until another publication succeeds.
	require.Same(t, oldTx, record.tx)
	require.Equal(t, oldFee, record.fee)
	require.Equal(t, oldIndexes, record.outpointToTxIndex)
	require.True(t, record.req.ExtraTxOut.IsNone())
	_, found := tp.records.Load(requestID)
	require.True(t, found)

	// We now check a successful RBF.
	//
	// Mock the wallet to publish successfully.
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(nil).Once()

	// Call the createAndPublish method and expect a success result.
	resultOpt = tp.createAndPublishTx(record)
	result := resultOpt.UnwrapOrFail(t)
	require.True(t, resultOpt.IsSome())

	// We expect the result to be TxReplaced and the error is nil.
	require.Equal(t, TxReplaced, result.Event)
	require.Nil(t, result.Err)

	// Check the Tx and ReplacedTx are set.
	require.NotNil(t, result.Tx)
	require.NotNil(t, result.ReplacedTx)

	// Check the record is stored.
	_, found = tp.records.Load(requestID)
	require.True(t, found)

	// Advance the height so the next candidate has a different txid.
	tp.currentHeight.Add(1)

	// Arrange a failing sweeper store so pre-publish persistence fails
	// during replacement creation while capturing the accepted tx state.
	failingStore := NewMockSweeperStore()
	t.Cleanup(func() { failingStore.AssertExpectations(t) })
	realStore := tp.cfg.Store
	tp.cfg.Store = failingStore
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	failingStore.On("StoreTx", mock.Anything).Return(errDummy).Once()
	acceptedTx := record.tx
	acceptedIndexes := record.outpointToTxIndex

	// Act by attempting replacement publication against the failing store.
	resultOpt = tp.createAndPublishTx(record)

	// Assert the store failure keeps r.tx and its outpoint mapping intact
	// while setting retryCandidate for the next block.
	require.True(t, resultOpt.IsNone())
	require.True(t, record.retryCandidate.Load())
	require.Same(t, acceptedTx, record.tx)
	require.Equal(t, acceptedIndexes, record.outpointToTxIndex)

	// Arrange the real store and a fee function at ErrMaxPosition so the
	// next block exercises retryPendingCandidate at the curve ceiling.
	tp.cfg.Store = realStore
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(
		false, ErrMaxPosition,
	).Once()
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	m.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Act by running handleFeeBumpTx under its bumpRunning claim at the
	// fee curve ceiling.
	record.bumpRunning.Store(true)
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, 0)

	// Assert the pending candidate publishes as TxReplaced referencing the
	// preserved acceptedTx and clears retryCandidate.
	select {
	case ceilingResult := <-subscriber:
		require.Equal(t, TxReplaced, ceilingResult.Event)
		require.Same(t, acceptedTx, ceilingResult.ReplacedTx)
		require.False(t, record.retryCandidate.Load())

	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for ceiling retry")
	}
}

// TestHandleTxConfirmed checks the expected result is returned from the method
// handleTxConfirmed.
func TestHandleTxConfirmed(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test bump request.
	req := createTestBumpRequest()

	// Create a test tx.
	tx := &wire.MsgTx{LockTime: 1}

	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}

	// Create a testing record and put it in the map.
	fee := btcutil.Amount(1000)
	requestID := uint64(1)

	// Create a sweepTxCtx.
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}

	// Create a test record.
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
	}

	tp.updateRecord(record, sweepCtx)
	tp.records.Store(requestID, record)
	record, ok := tp.records.Load(requestID)
	require.True(t, ok)

	// Create a subscription to the event.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)

	// Mock the fee function to return a fee rate.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate).Once()

	// Call the method and expect a result to be received.
	//
	// NOTE: must be called in a goroutine in case it blocks.
	tp.wg.Add(1)
	done := make(chan struct{})
	go func() {
		tp.handleTxConfirmed(record)
		close(done)
	}()

	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

	case result := <-subscriber:
		// We expect the result to be TxConfirmed and the tx is set.
		require.Equal(t, TxConfirmed, result.Event)
		require.Equal(t, tx, result.Tx)
		require.Nil(t, result.Err)
		require.Equal(t, requestID, result.requestID)
		require.Equal(t, record.fee, result.Fee)
		require.Equal(t, feerate, result.FeeRate)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for handleTxConfirmed to return")
	}

	// We expect the record to be removed from the maps.
	_, found := tp.records.Load(requestID)
	require.False(t, found)
	_, found = tp.subscriberChans.Load(requestID)
	require.False(t, found)
}

// TestHandleFeeBumpTx validates handleFeeBumpTx behaves as expected.
func TestHandleFeeBumpTx(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test tx.
	tx := &wire.MsgTx{LockTime: 1}

	// Create a test current height.
	testHeight := int32(800000)

	// Create a testing monitor record.
	req := createTestBumpRequest()

	// Create a testing record and put it in the map.
	requestID := uint64(1)
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          tx,
	}

	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}
	fee := btcutil.Amount(1000)

	// Create a sweepTxCtx.
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}

	tp.updateRecord(record, sweepCtx)
	tp.records.Store(requestID, record)

	// Create a subscription to the event.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)

	// Mock the fee function to skip the bump due to error.
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(
		false, errDummy).Once()

	// Call the method and expect no result received.
	record.bumpRunning.Store(true)
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, testHeight)

	// Check there's no result sent back.
	select {
	case <-time.After(time.Second):
	case result := <-subscriber:
		require.FailNowf(t, "unexpected result received", "%v", result)
	}

	// Mock the fee function to skip the bump.
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(false, nil).Once()

	// Call the method and expect no result received.
	record.bumpRunning.Store(true)
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, testHeight)

	// Check there's no result sent back.
	select {
	case <-time.After(time.Second):
	case result := <-subscriber:
		require.FailNowf(t, "unexpected result received", "%v", result)
	}

	// Mock the fee function to perform the fee bump.
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(true, nil)

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil)

	// Mock the testmempoolaccept to return nil.
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil)

	// Mock the wallet to publish successfully.
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(nil).Once()

	// Call the method and expect a result to be received.
	//
	// NOTE: must be called in a goroutine in case it blocks.
	record.bumpRunning.Store(true)
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, testHeight)

	select {
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for subscriber result")

	case result := <-subscriber:
		// We expect the result to be TxReplaced.
		require.Equal(t, TxReplaced, result.Event)

		// The new tx and old tx should be properly set.
		require.NotEqual(t, tx, result.Tx)
		require.Equal(t, tx, result.ReplacedTx)

		// No error should be set.
		require.Nil(t, result.Err)
		require.Equal(t, requestID, result.requestID)
	}

	// We expect the record to NOT be removed from the maps.
	_, found := tp.records.Load(requestID)
	require.True(t, found)
	_, found = tp.subscriberChans.Load(requestID)
	require.True(t, found)
}

// TestProcessRecordsInitial validates processRecords behaves as expected when
// processing the initial broadcast.
func TestProcessRecordsInitial(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create testing objects.
	requestID := uint64(1)
	req := createTestBumpRequest()
	op := req.Inputs[0].OutPoint()

	// Mock RegisterSpendNtfn.
	//
	// Create the spending event that doesn't send an event.
	se := &chainntnfs.SpendEvent{
		Cancel: func() {},
	}
	m.notifier.On("RegisterSpendNtfn",
		&op, mock.Anything, mock.Anything).Return(se, nil).Once()

	// Create a monitor record that's broadcast the first time.
	record := &monitorRecord{
		requestID: requestID,
		req:       req,
	}

	// Setup the initial publisher state by adding the records to the maps.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	tp.records.Store(requestID, record)

	// The following methods should only be called once when creating the
	// initial broadcast tx.
	//
	// Mock the signer to always return a valid script.
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(&input.Script{}, nil).Once()

	// Mock the testmempoolaccept to return nil.
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Once()

	// Mock the wallet to publish successfully.
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(nil).Once()

	// Call processRecords and expect the results are notified back.
	tp.processRecords()

	// We expect the published tx to be notified back.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber")

	case result := <-subscriber:
		// We expect the result to be TxPublished.
		require.Equal(t, TxPublished, result.Event)

		// Expect the tx to be set but not the replaced tx.
		require.NotNil(t, result.Tx)
		require.Nil(t, result.ReplacedTx)

		// No error should be set.
		require.Nil(t, result.Err)
		require.Equal(t, requestID, result.requestID)
	}
}

// TestProcessRecordsInitialSpent validates processRecords behaves as expected
// when processing the initial broadcast when the input is spent.
func TestProcessRecordsInitialSpent(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create testing objects.
	requestID := uint64(1)
	req := createTestBumpRequest()
	tx := &wire.MsgTx{LockTime: 1}
	op := req.Inputs[0].OutPoint()

	// Mock RegisterSpendNtfn.
	se := createTestSpendEvent(tx)
	m.notifier.On("RegisterSpendNtfn",
		&op, mock.Anything, mock.Anything).Return(se, nil).Once()

	// Create a monitor record that's broadcast the first time.
	record := &monitorRecord{
		requestID: requestID,
		req:       req,
	}

	// Setup the initial publisher state by adding the records to the maps.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	tp.records.Store(requestID, record)

	// Call processRecords and expect the results are notified back.
	tp.processRecords()

	// We expect the published tx to be notified back.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber")

	case result := <-subscriber:
		// We expect the result to be TxUnknownSpend.
		require.Equal(t, TxUnknownSpend, result.Event)

		// Expect the tx and the replaced tx to be nil.
		require.Nil(t, result.Tx)
		require.Nil(t, result.ReplacedTx)

		// The error should be set.
		require.ErrorIs(t, result.Err, ErrUnknownSpent)
		require.Equal(t, requestID, result.requestID)
	}
}

// TestProcessRecordsFeeBump validates processRecords behaves as expected when
// processing fee bump records.
func TestProcessRecordsFeeBump(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create testing objects.
	requestID := uint64(1)
	req := createTestBumpRequest()
	tx := &wire.MsgTx{LockTime: 1}
	op := req.Inputs[0].OutPoint()

	// Mock RegisterSpendNtfn.
	//
	// Create the spending event that doesn't send an event.
	se := &chainntnfs.SpendEvent{
		Cancel: func() {},
	}
	m.notifier.On("RegisterSpendNtfn",
		&op, mock.Anything, mock.Anything).Return(se, nil).Once()

	// Create a monitor record that's not confirmed. We know it's not
	// confirmed because the `SpendEvent` is empty.
	record := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          tx,
	}

	// Setup the initial publisher state by adding the records to the maps.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	tp.records.Store(requestID, record)

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)

	// The following methods should only be called once when creating the
	// replacement tx.
	//
	// Mock the fee function to NOT skip the fee bump.
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(true, nil).Once()

	// Mock the signer to always return a valid script.
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(&input.Script{}, nil).Once()

	// Mock the testmempoolaccept to return nil.
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Once()

	// Mock the wallet to publish successfully.
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(nil).Once()

	// Call processRecords and expect the results are notified back.
	tp.processRecords()

	// We expect the replaced tx to be notified back.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriberReplaced")

	case result := <-subscriber:
		// We expect the result to be TxReplaced.
		require.Equal(t, TxReplaced, result.Event)

		// The new tx and old tx should be properly set.
		require.NotEqual(t, tx, result.Tx)
		require.Equal(t, tx, result.ReplacedTx)

		// No error should be set.
		require.Nil(t, result.Err)
		require.Equal(t, requestID, result.requestID)
	}
}

// TestProcessRecordsConfirmed validates processRecords behaves as expected when
// processing confirmed records.
func TestProcessRecordsConfirmed(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create testing objects.
	requestID := uint64(1)
	req := createTestBumpRequest()
	tx := &wire.MsgTx{LockTime: 1}
	op := req.Inputs[0].OutPoint()

	// Mock RegisterSpendNtfn.
	se := createTestSpendEvent(tx)
	m.notifier.On("RegisterSpendNtfn",
		&op, mock.Anything, mock.Anything).Return(se, nil).Once()

	// Create a monitor record that's confirmed.
	recordConfirmed := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          tx,
	}

	// Setup the initial publisher state by adding the records to the maps.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	tp.records.Store(requestID, recordConfirmed)

	// Create a test feerate and return it from the mock fee function.
	feerate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feerate)

	// Call processRecords and expect the results are notified back.
	tp.processRecords()

	// Check the confirmed tx result.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber")

	case result := <-subscriber:
		// We expect the result to be TxConfirmed.
		require.Equal(t, TxConfirmed, result.Event)
		require.Equal(t, tx, result.Tx)

		// No error should be set.
		require.Nil(t, result.Err)
		require.Equal(t, requestID, result.requestID)
	}
}

// TestProcessRecordsSpent validates processRecords behaves as expected when
// processing unknown spent records.
func TestProcessRecordsSpent(t *testing.T) {
	t.Parallel()

	// Arrange a monitored input with a confirmed third-party spend and the
	// existing next fee, which survivors need to continue their fee line.

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create testing objects.
	requestID := uint64(1)
	req := createTestBumpRequest()
	tx := &wire.MsgTx{LockTime: 1}
	op := req.Inputs[0].OutPoint()

	// Create a unknown tx.
	txUnknown := &wire.MsgTx{LockTime: 2}

	// Mock RegisterSpendNtfn.
	se := createTestSpendEvent(txUnknown)
	m.notifier.On("RegisterSpendNtfn",
		&op, mock.Anything, mock.Anything).Return(se, nil).Once()

	// Create a monitor record that's spent by txUnknown.
	recordConfirmed := &monitorRecord{
		requestID:   requestID,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          tx,
	}

	// Setup the initial publisher state by adding the records to the maps.
	subscriber := make(chan *BumpResult, 1)
	tp.subscriberChans.Store(requestID, subscriber)
	tp.records.Store(requestID, recordConfirmed)

	m.feeFunc.On("Increment").Return(true, nil).Once()
	feeRate := chainfee.SatPerKWeight(1000)
	m.feeFunc.On("FeeRate").Return(feeRate).Once()

	// Act by processing the spend and delivering its scoped publisher
	// result.
	tp.processRecords()

	// Check the unknown tx result.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber")

	case result := <-subscriber:
		// Assert that the confirmed spend retains its transaction and
		// next fee so survivor retries preserve the existing fee line.
		require.Equal(t, TxUnknownSpend, result.Event)
		require.Equal(t, tx, result.Tx)

		require.Equal(t, feeRate, result.FeeRate)

		// No error should be set.
		require.ErrorIs(t, result.Err, ErrUnknownSpent)
		require.Equal(t, requestID, result.requestID)
	}
}

// TestProcessRecordsBumpRunningFencing verifies that processRecords skips
// busy bumpRunning records without stalling ready records.
func TestProcessRecordsBumpRunningFencing(t *testing.T) {
	t.Parallel()

	// Arrange one busy record (bumpRunning=true) and one ready record.
	tp, m := createTestPublisher(t)
	busyReq := createTestBumpRequest()
	busyRecord := &monitorRecord{
		requestID:   1,
		req:         busyReq,
		feeFunction: m.feeFunc,
		tx:          &wire.MsgTx{LockTime: 1},
	}
	busyRecord.bumpRunning.Store(true)
	tp.records.Store(busyRecord.requestID, busyRecord)

	readyReq := createTestBumpRequest()
	readyRecord := &monitorRecord{
		requestID: 2,
		req:       readyReq,
	}
	readyOp := readyReq.Inputs[0].OutPoint()
	readySub := make(chan *BumpResult, 1)
	tp.records.Store(readyRecord.requestID, readyRecord)
	tp.subscriberChans.Store(readyRecord.requestID, readySub)

	se := &chainntnfs.SpendEvent{Cancel: func() {}}
	m.notifier.On(
		"RegisterSpendNtfn", &readyOp, mock.Anything, mock.Anything,
	).Return(se, nil).Once()
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Once()
	m.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Act by processing records once.
	tp.processRecords()

	// Assert the ready record published without touching the busy record.
	select {
	case res := <-readySub:
		require.Equal(t, TxPublished, res.Event)

	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for ready record publish")
	}

	// Arrange a published idle record that completes a non-terminal bump
	// tick so bumpRunning must be cleared before the next block tick.
	tp.records.Delete(readyRecord.requestID)
	busyRecord.bumpRunning.Store(false)
	busyOp := busyReq.Inputs[0].OutPoint()
	m.notifier.On(
		"RegisterSpendNtfn", &busyOp, mock.Anything, mock.Anything,
	).Return(se, nil).Twice()
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(
		false, nil,
	).Twice()

	// Act by processing records across two consecutive block ticks,
	// waiting for the first worker goroutine to release bumpRunning.
	tp.processRecords()
	tp.wg.Wait()
	require.False(t, busyRecord.bumpRunning.Load())

	tp.processRecords()
	tp.wg.Wait()

	// Assert both ticks ran handleFeeBumpTx and left bumpRunning cleared.
	require.False(t, busyRecord.bumpRunning.Load())
}

// TestProcessRecordsPendingBlockDispatchesOnCompletion verifies that if a new
// block arrives while handleFeeBumpTx is in flight (holding bumpRunning), the
// worker immediately processes the missed block upon completion rather than
// dropping it.
func TestProcessRecordsPendingBlockDispatchesOnCompletion(t *testing.T) {
	t.Parallel()

	tp, m := createTestPublisher(t)
	req := createTestBumpRequest()
	req.DeadlineHeight = 110
	record := &monitorRecord{
		requestID:   1,
		req:         req,
		feeFunction: m.feeFunc,
		tx:          &wire.MsgTx{LockTime: 1},
	}
	tp.records.Store(record.requestID, record)
	tp.currentHeight.Store(100)

	op := req.Inputs[0].OutPoint()
	se := &chainntnfs.SpendEvent{Cancel: func() {}}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})

	m.notifier.On(
		"RegisterSpendNtfn", &op, mock.Anything, mock.Anything,
	).Return(se, nil).Twice()

	m.feeFunc.On("IncreaseFeeRate", uint32(10)).Run(func(mock.Arguments) {
		close(firstStarted)
		<-releaseFirst
	}).Return(false, nil).Once()

	m.feeFunc.On("IncreaseFeeRate", uint32(9)).Run(func(mock.Arguments) {
		close(secondDone)
	}).Return(false, nil).Once()

	// Process block 100 and wait until the worker is mid-flight.
	tp.processRecords()
	<-firstStarted

	// Block 101 arrives while the block-100 worker still holds bumpRunning.
	tp.currentHeight.Store(101)
	tp.processRecords()
	require.True(t, record.pendingBlock.Load())

	// Release the block-100 worker and assert it dispatches block 101.
	close(releaseFirst)
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for missed block dispatch")
	}

	tp.wg.Wait()
	require.False(t, record.bumpRunning.Load())
	require.False(t, record.pendingBlock.Load())
}

// TestHandleInitialBroadcastSuccess checks `handleInitialBroadcast` method can
// successfully broadcast a tx based on the request.
func TestHandleInitialBroadcastSuccess(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test feerate.
	feerate := chainfee.SatPerKWeight(1000)

	// Mock the fee estimator to return the testing fee rate.
	//
	// We are not testing `NewLinearFeeFunction` here, so the actual params
	// used are irrelevant.
	m.estimator.On("EstimateFeePerKW", mock.Anything).Return(
		feerate, nil).Once()
	m.estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Once()

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil)

	// Mock the testmempoolaccept to pass.
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Once()

	// Mock the wallet to publish successfully.
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(nil).Once()

	// Create a test request.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a testing bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
		MaxFeeRate:      feerate * 10,
		DeadlineHeight:  10,
	}

	// Register the testing record use `Broadcast`.
	resultChan := tp.Broadcast(req)

	// Grab the monitor record from the map.
	rid := tp.requestCounter.Load()
	rec, ok := tp.records.Load(rid)
	require.True(t, ok)

	// Call the method under test.
	tp.wg.Add(1)
	tp.handleInitialBroadcast(rec)

	// Check the result is sent back.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

	case result := <-resultChan:
		// We expect the first result to be TxPublished.
		require.Equal(t, TxPublished, result.Event)
	}

	// Validate the record was stored.
	require.Equal(t, 1, tp.records.Len())
	require.Equal(t, 1, tp.subscriberChans.Len())
}

// TestHandleInitialBroadcastFail checks `handleInitialBroadcast` returns the
// error or a failed result when the broadcast fails.
func TestHandleInitialBroadcastFail(t *testing.T) {
	t.Parallel()

	// Arrange a permanent script rejection followed by a publication
	// failure, keeping their different terminal/retry outcomes explicit.
	tp, m := createTestPublisher(t)

	// Create a test feerate.
	feerate := chainfee.SatPerKWeight(1000)

	// Create a test request.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a testing bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
		MaxFeeRate:      feerate * 10,
		DeadlineHeight:  10,
	}

	// Mock the fee estimator to return the testing fee rate.
	//
	// We are not testing `NewLinearFeeFunction` here, so the actual params
	// used are irrelevant.
	m.estimator.On("EstimateFeePerKW", mock.Anything).Return(
		feerate, nil).Twice()
	m.estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Twice()

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil).Twice()

	// Both attempts reach acceptance, but only the second can publish.
	// Fixture cleanup verifies each required call exactly once.
	m.wallet.On("CheckMempoolAcceptance",
		mock.Anything).Return(chain.ErrScriptVerifyFlag).Once()
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(nil).Once()
	m.wallet.On("PublishTransaction",
		mock.Anything, mock.Anything).Return(errDummy).Once()

	// Act by registering a deferred request and driving its first attempt
	// directly, so no background block processing is needed.
	resultChan := tp.Broadcast(req)

	// Grab the monitor record from the map.
	rid := tp.requestCounter.Load()
	rec, ok := tp.records.Load(rid)
	require.True(t, ok)

	// Call the method under test and expect an error returned.
	tp.wg.Add(1)
	tp.handleInitialBroadcast(rec)

	// Assert recognized script failure remains fatal rather than being
	// normalized as backend uncertainty, and its record is removed.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

	case result := <-resultChan:
		require.Equal(t, TxFatal, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrScriptVerifyFlag)
	}

	// Validate the record was NOT stored.
	require.Equal(t, 0, tp.records.Len())
	require.Equal(t, 0, tp.subscriberChans.Len())

	// Act with the separately arranged accepted candidate whose publication
	// fails, exercising the existing retry contract after acceptance.
	resultChan = tp.Broadcast(req)

	// Grab the monitor record from the map.
	rid = tp.requestCounter.Load()
	rec, ok = tp.records.Load(rid)
	require.True(t, ok)

	// Call the method under test.
	tp.wg.Add(1)
	tp.handleInitialBroadcast(rec)

	// Assert publication still returns the original retryable error and
	// releases this attempt's monitoring records for later re-offering.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

	case result := <-resultChan:
		// We expect the result to be TxFailed and the error is set in
		// the result.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, errDummy)
	}

	// Validate the record was removed.
	require.Equal(t, 0, tp.records.Len())
	require.Equal(t, 0, tp.subscriberChans.Len())
}

// TestHandleInitialBroadcastTxTooLarge tests that when the initial tx is
// rejected for exceeding the standardness weight limit, a TxFailed event is
// sent back so the inputs can be retried, instead of a TxFatal event.
func TestHandleInitialBroadcastTxTooLarge(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test feerate.
	feerate := chainfee.SatPerKWeight(1000)

	// Create a test request.
	inp := createTestInput(1000, input.WitnessKeyHash)

	// Create a testing bump request.
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1000),
		MaxFeeRate:      feerate * 10,
		DeadlineHeight:  10,
	}

	// Mock the fee estimator to return the testing fee rate.
	//
	// We are not testing `NewLinearFeeFunction` here, so the actual params
	// used are irrelevant.
	m.estimator.On("EstimateFeePerKW", mock.Anything).Return(
		feerate, nil).Once()
	m.estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Once()

	// Mock the signer to always return a valid script.
	//
	// NOTE: we are not testing the utility of creating valid txes here, so
	// this is fine to be mocked. This behaves essentially as skipping the
	// Signer check and always assume the tx has a valid sig.
	script := &input.Script{}
	m.signer.On("ComputeInputScript", mock.Anything,
		mock.Anything).Return(script, nil)

	// Mock the testmempoolaccept to reject the tx for exceeding the
	// standardness weight limit.
	m.wallet.On("CheckMempoolAcceptance",
		mock.Anything).Return(chain.ErrTxTooLarge).Once()

	// Register the testing record use `Broadcast`.
	resultChan := tp.Broadcast(req)

	// Grab the monitor record from the map.
	rid := tp.requestCounter.Load()
	rec, ok := tp.records.Load(rid)
	require.True(t, ok)

	// Call the method under test.
	tp.wg.Add(1)
	tp.handleInitialBroadcast(rec)

	// Check the result is sent back.
	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

	case result := <-resultChan:
		// We expect a TxFailed event so the inputs are retried, with
		// the current fee rate attached for the next attempt.
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrTxTooLarge)
		require.Equal(t, feerate, result.FeeRate)
	}

	// Validate the record was removed.
	require.Equal(t, 0, tp.records.Len())
	require.Equal(t, 0, tp.subscriberChans.Len())
}

// TestMissingInputsWaitsForSpend verifies that a missing spend notification
// is not proof of an orphan. An indexed backend can learn of a spend after the
// mempool backend has already rejected a replacement transaction.
func TestMissingInputsWaitsForSpend(t *testing.T) {
	t.Parallel()

	tp, m := createTestPublisher(t)
	req := createTestBumpRequest()
	op := req.Inputs[0].OutPoint()
	record := &monitorRecord{
		requestID: 1,
		req:       req,
		tx:        wire.NewMsgTx(2),
	}

	// The first lookup has no notification yet. Retrying must leave the
	// sweeper's long-lived spend subscription and resolver alive.
	event := chainntnfs.NewSpendEvent(func() {})
	m.notifier.On("RegisterSpendNtfn", &op, mock.Anything,
		mock.Anything).Return(event, nil).Once()

	result := tp.handleMissingInputs(record)
	require.Equal(t, TxFailed, result.Event)
	require.ErrorIs(t, result.Err, ErrInputMissing)
	require.NoError(t, result.Validate())

	set := &MockInputSet{}
	t.Cleanup(func() { set.AssertExpectations(t) })
	set.On("Inputs").Return(req.Inputs)
	resolved := make(chan Result, 1)
	canceled := false
	sweeper := New(&UtxoSweeperConfig{})
	sweeper.inputs[op] = &SweeperInput{
		Input:         req.Inputs[0],
		state:         Published,
		listeners:     []chan Result{resolved},
		ntfnRegCancel: func() { canceled = true },
	}
	require.NoError(t, sweeper.handleBumpEvent(&bumpResp{
		result: result,
		set:    set,
	}))
	require.Equal(t, PublishFailed, sweeper.inputs[op].state)
	require.False(t, canceled)
	require.Empty(t, resolved)

	// Once the index catches up, the normal spend reconciliation path can
	// resolve the input, including a previous sweep that won the RBF race.
	spendingTx := wire.NewMsgTx(2)
	spendingTx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
	m.notifier.On("RegisterSpendNtfn", &op, mock.Anything,
		mock.Anything).Return(
		createTestSpendEvent(spendingTx), nil,
	).Once()

	result = tp.handleMissingInputs(record)
	require.Equal(t, TxUnknownSpend, result.Event)
	require.Equal(t, spendingTx, result.SpentInputs[op])
	require.NoError(t, result.Validate())

	sweeper.markInputsSwept(spendingTx, true)
	require.True(t, canceled)
	select {
	case result := <-resolved:
		require.NoError(t, result.Err)
		require.Equal(t, spendingTx, result.Tx)

	default:
		t.Fatal("confirmed sweep did not resolve the input")
	}
}

// TestMissingInputsOrphanBecomesFatal verifies that a genuinely orphaned input
// (for example, a remote commitment anchor after the local commitment
// confirmed) is retried only a bounded number of times before becoming fatal
// and canceling its spend watch.
func TestMissingInputsOrphanBecomesFatal(t *testing.T) {
	t.Parallel()

	tp, m := createTestPublisher(t)
	req := createTestBumpRequest()
	op := req.Inputs[0].OutPoint()
	record := &monitorRecord{
		requestID: 1,
		req:       req,
		tx:        wire.NewMsgTx(2),
	}

	set := &MockInputSet{}
	t.Cleanup(func() { set.AssertExpectations(t) })
	set.On("Inputs").Return(req.Inputs)

	resolved := make(chan Result, 1)
	canceled := false
	initialFeeRate := fn.Some(chainfee.SatPerKWeight(2500))
	sweeper := New(&UtxoSweeperConfig{})
	sweeper.inputs[op] = &SweeperInput{
		Input:         req.Inputs[0],
		state:         PendingPublish,
		listeners:     []chan Result{resolved},
		ntfnRegCancel: func() { canceled = true },
		params: Params{
			StartingFeeRate: initialFeeRate,
		},
	}

	for attempt := 1; attempt <= maxMissingInputRetries; attempt++ {
		event := chainntnfs.NewSpendEvent(func() {})
		m.notifier.On("RegisterSpendNtfn", &op, mock.Anything,
			mock.Anything).Return(event, nil).Once()

		result := tp.handleMissingInputs(record)
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, ErrInputMissing)

		sweeper.inputs[op].state = PendingPublish
		require.NoError(t, sweeper.handleBumpEvent(&bumpResp{
			result: result,
			set:    set,
		}))

		if attempt < maxMissingInputRetries {
			require.Equal(
				t, PublishFailed, sweeper.inputs[op].state,
			)
			require.Equal(
				t, initialFeeRate,
				sweeper.inputs[op].params.StartingFeeRate,
			)
			require.False(t, canceled)
			require.Empty(t, resolved)

			continue
		}

		require.Equal(t, Fatal, sweeper.inputs[op].state)
		require.True(t, canceled)
		select {
		case res := <-resolved:
			require.ErrorIs(t, res.Err, ErrInputMissing)
			require.Equal(t, record.tx, res.Tx)

		default:
			t.Fatal("orphan input did not deliver fatal result")
		}
	}

	// Next sweeper tick removes the terminated fatal input.
	require.Empty(t, sweeper.updateSweeperInputs())
	_, stillTracked := sweeper.inputs[op]
	require.False(t, stillTracked)
}

// TestHasInputsSpent checks the expected outpoint:tx map is returned.
func TestHasInputsSpent(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create mock inputs.
	op1 := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 1,
	}
	inp1 := &input.MockInput{}
	heightHint1 := uint32(1)
	defer inp1.AssertExpectations(t)

	op2 := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 2,
	}
	inp2 := &input.MockInput{}
	heightHint2 := uint32(2)
	defer inp2.AssertExpectations(t)

	op3 := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 3,
	}
	walletInp := &input.MockInput{}
	heightHint3 := uint32(0)
	defer walletInp.AssertExpectations(t)

	// We expect all the inputs to call OutPoint and HeightHint.
	inp1.On("OutPoint").Return(op1).Once()
	inp2.On("OutPoint").Return(op2).Once()
	walletInp.On("OutPoint").Return(op3).Once()
	inp1.On("HeightHint").Return(heightHint1).Once()
	inp2.On("HeightHint").Return(heightHint2).Once()
	walletInp.On("HeightHint").Return(heightHint3).Once()

	// We expect the normal inputs to call SignDesc.
	pkScript1 := []byte{1}
	sd1 := &input.SignDescriptor{
		Output: &wire.TxOut{
			PkScript: pkScript1,
		},
	}
	inp1.On("SignDesc").Return(sd1).Once()

	pkScript2 := []byte{1}
	sd2 := &input.SignDescriptor{
		Output: &wire.TxOut{
			PkScript: pkScript2,
		},
	}
	inp2.On("SignDesc").Return(sd2).Once()

	pkScript3 := []byte{3}
	sd3 := &input.SignDescriptor{
		Output: &wire.TxOut{
			PkScript: pkScript3,
		},
	}
	walletInp.On("SignDesc").Return(sd3).Once()

	// Mock RegisterSpendNtfn.
	//
	// spendingTx1 is the tx spending op1.
	spendingTx1 := &wire.MsgTx{}
	se1 := createTestSpendEvent(spendingTx1)
	m.notifier.On("RegisterSpendNtfn",
		&op1, pkScript1, heightHint1).Return(se1, nil).Once()

	// Create the spending event that doesn't send an event.
	se2 := &chainntnfs.SpendEvent{
		Cancel: func() {},
	}
	m.notifier.On("RegisterSpendNtfn",
		&op2, pkScript2, heightHint2).Return(se2, nil).Once()

	se3 := &chainntnfs.SpendEvent{
		Cancel: func() {},
	}
	m.notifier.On("RegisterSpendNtfn",
		&op3, pkScript3, heightHint3).Return(se3, nil).Once()

	// Prepare the test inputs.
	inputs := []input.Input{inp1, inp2, walletInp}

	// Prepare the test record.
	record := &monitorRecord{
		req: &BumpRequest{
			Inputs: inputs,
		},
	}

	// Call the method under test.
	result, err := tp.getSpentInputs(record)
	require.NoError(t, err)

	// Assert the expected map is created.
	expected := map[wire.OutPoint]*wire.MsgTx{
		op1: spendingTx1,
	}
	require.Equal(t, expected, result)
}

// TestSpendNotificationFailure ensures failed checks never classify inputs.
func TestSpendNotificationFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		closed bool
	}{
		{name: "registration", err: fmt.Errorf("registration failed")},
		{
			name: "shutdown",
			err:  chainntnfs.ErrChainNotifierShuttingDown,
		},
		{
			name: "closed", closed: true,
			err: chainntnfs.ErrChainNotifierShuttingDown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp, m := createTestPublisher(t)
			req := createTestBumpRequest()
			op := req.Inputs[0].OutPoint()
			var event *chainntnfs.SpendEvent
			err := tc.err
			if tc.closed {
				spends := make(chan *chainntnfs.SpendDetail)
				close(spends)
				event = &chainntnfs.SpendEvent{
					Spend: spends, Cancel: func() {},
				}
				err = nil
			}
			m.notifier.On("RegisterSpendNtfn", &op, mock.Anything,
				mock.Anything).Return(event, err).Twice()
			r := &monitorRecord{requestID: 1, req: req}
			result := tp.handleMissingInputs(r)
			require.Equal(t, TxFailed, result.Event)
			if tc.closed {
				require.ErrorContains(t, result.Err, "closed")
			} else {
				require.ErrorIs(t, result.Err, tc.err)
			}

			// An inconclusive check during record processing must
			// not stop a broadcast record from being fee bumped.
			r.tx = &wire.MsgTx{LockTime: 1}
			r.feeFunction = m.feeFunc

			bumped := make(chan struct{})
			m.feeFunc.On("IncreaseFeeRate", mock.Anything).Run(
				func(mock.Arguments) { close(bumped) },
			).Return(false, nil).Once()

			tp.records.Store(r.requestID, r)
			tp.processRecords()

			select {
			case <-bumped:
			case <-time.After(time.Second):
				t.Fatal("record was not fee bumped")
			}

			_, found := tp.records.Load(r.requestID)
			require.True(t, found)
		})
	}
}

// createTestSpendEvent creates a SpendEvent which places the specified tx in
// the channel, which can be read by a spending subscriber.
func createTestSpendEvent(tx *wire.MsgTx) *chainntnfs.SpendEvent {
	// Create a monitor record that's confirmed.
	spendDetails := chainntnfs.SpendDetail{
		SpendingTx: tx,
	}
	spendChan1 := make(chan *chainntnfs.SpendDetail, 1)
	spendChan1 <- &spendDetails

	// Create the spend events.
	return &chainntnfs.SpendEvent{
		Spend:  spendChan1,
		Cancel: func() {},
	}
}

// TestPrepareSweepTx tests the prepareSweepTx function behavior.
func TestPrepareSweepTx(t *testing.T) {
	t.Parallel()

	// Create test inputs with different values.
	inp1 := createTestInput(1000000, input.WitnessKeyHash)
	inp2 := createTestInput(2000000, input.WitnessKeyHash)

	// Test fee rate and height.
	feeRate := chainfee.SatPerKWeight(1000)
	currentHeight := int32(800000)

	testCases := []struct {
		name           string
		inputs         []input.Input
		changePkScript lnwallet.AddrWithKey
		feeRate        chainfee.SatPerKWeight
		currentHeight  int32
		auxSweeper     fn.Option[AuxSweeper]
		expectedErr    error
		checkResults   func(t *testing.T, fee btcutil.Amount,
			changeOuts fn.Option[[]SweepOutput],
			locktime fn.Option[int32])
	}{
		{
			name: "successful sweep with change - no " +
				"extra output",
			inputs:         []input.Input{&inp1, &inp2},
			changePkScript: changePkScript,
			feeRate:        feeRate,
			currentHeight:  currentHeight,
			auxSweeper:     fn.None[AuxSweeper](),
			expectedErr:    nil,
			checkResults: func(t *testing.T, fee btcutil.Amount,
				changeOuts fn.Option[[]SweepOutput],
				locktime fn.Option[int32]) {

				// Calculate expected weight - only regular
				// change output, no extra.
				expectedWeight, err := calcSweepTxWeight(
					[]input.Input{&inp1, &inp2},
					[][]byte{
						changePkScript.DeliveryAddress,
					},
				)
				require.NoError(t, err)

				// Expected fee based on fee rate and weight.
				expectedFee := feeRate.FeeForWeight(
					expectedWeight,
				)

				require.Equal(t, fee, expectedFee)
			},
		},
		{
			name:           "successful sweep with extra output",
			inputs:         []input.Input{&inp1, &inp2},
			changePkScript: changePkScript,
			feeRate:        feeRate,
			currentHeight:  currentHeight,
			auxSweeper:     fn.Some[AuxSweeper](&MockAuxSweeper{}),
			expectedErr:    nil,
			checkResults: func(t *testing.T, fee btcutil.Amount,
				changeOuts fn.Option[[]SweepOutput],
				locktime fn.Option[int32]) {

				// Calculate expected weight - includes both
				// regular change and extra output.
				expectedWeight, err := calcSweepTxWeight(
					[]input.Input{&inp1, &inp2},
					[][]byte{changePkScript.DeliveryAddress,
						changePkScript.DeliveryAddress},
				)
				require.NoError(t, err)

				// Expected fee based on fee rate and weight.
				expectedFee := feeRate.FeeForWeight(
					expectedWeight,
				)

				require.Equal(t, fee, expectedFee)

				// Should have change outputs (both regular
				// and extra).
				require.True(t, changeOuts.IsSome())
				outputs := changeOuts.UnwrapOr([]SweepOutput{})
				require.Equal(t, 2, len(outputs))

				// Check if extra output is present.
				hasExtra := false
				for _, out := range outputs {
					if out.IsExtra {
						hasExtra = true
						break
					}
				}
				require.True(
					t, hasExtra, "Should have extra output",
				)

				// Locktime should be None since no inputs
				// require locktime.
				require.True(t, locktime.IsNone())
			},
		},
		{
			name:           "insufficient inputs",
			inputs:         []input.Input{},
			changePkScript: changePkScript,
			feeRate:        feeRate,
			currentHeight:  currentHeight,
			auxSweeper:     fn.None[AuxSweeper](),
			expectedErr:    ErrNotEnoughInputs,
		},
		{
			name: "high fee rate causes insufficient " +
				"inputs",
			inputs:         []input.Input{&inp1},
			changePkScript: changePkScript,
			feeRate:        chainfee.SatPerKWeight(10000000),
			currentHeight:  currentHeight,
			auxSweeper:     fn.None[AuxSweeper](),
			expectedErr:    ErrNotEnoughInputs,
		},
		{
			name: "immature locktime",
			inputs: []input.Input{
				createTestInputWithLocktime(
					1000000, input.WitnessKeyHash,
					uint32(currentHeight+100),
				),
			},
			changePkScript: changePkScript,
			feeRate:        feeRate,
			currentHeight:  currentHeight,
			auxSweeper:     fn.None[AuxSweeper](),
			expectedErr:    ErrLocktimeImmature,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fee, changeOuts, locktime, err := prepareSweepTx(
				tc.inputs,
				tc.changePkScript,
				tc.feeRate,
				tc.currentHeight,
				tc.auxSweeper,
			)

			// Check error expectations.
			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)
				return
			}

			// For successful cases, run additional checks.
			require.NoError(t, err)
			if tc.checkResults != nil {
				tc.checkResults(t, fee, changeOuts, locktime)
			}
		})
	}
}

// createTestInputWithLocktime creates a test input with a specific locktime
// requirement.
func createTestInputWithLocktime(value int64, witnessType input.WitnessType,
	locktime uint32) *input.BaseInput {

	// Create a unique test identifier based on input count.
	hash := chainhash.Hash{}
	hash[lntypes.HashSize-1] = byte(testInputCount.Add(1))

	// Use NewCsvInputWithCltv to create an input with locktime requirement.
	inp := input.NewCsvInputWithCltv(
		&wire.OutPoint{
			Hash: hash,
		},
		witnessType,
		&input.SignDescriptor{
			Output: &wire.TxOut{
				Value: value,
			},
			KeyDesc: keychain.KeyDescriptor{
				PubKey: testPubKey,
			},
		},
		1, 0, locktime,
	)

	return inp
}

// TestTxPublisherZeroDeltaStartAtMax verifies that when the budget-derived
// maximum fee rate caps the estimated fee rate across a multi-block deadline,
// TxPublisher publishes immediately at the budget ceiling instead of failing
// initialization with a zero-delta error.
func TestTxPublisherZeroDeltaStartAtMax(t *testing.T) {
	t.Parallel()

	// Arrange a publisher at height 100 with a 10-block deadline (width=9)
	// and a small budget whose max fee rate is strictly below the
	// estimator's returned fee rate.
	tp, m := createTestPublisherNoAux(t)
	tp.currentHeight.Store(100)

	inp := createTestInput(100_000, input.WitnessKeyHash)
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1_000),
		MaxFeeRate:      chainfee.SatPerKWeight(50_000),
		DeadlineHeight:  110,
		StartingFeeRate: fn.None[chainfee.SatPerKWeight](),
		Immediate:       true,
	}

	maxFeeRateAllowed, err := req.MaxFeeRateAllowed()
	require.NoError(t, err)
	require.Greater(t, maxFeeRateAllowed, chainfee.SatPerKWeight(253))

	// Return a deadline estimate higher than maxFeeRateAllowed so the fee
	// function caps the starting fee rate at the budget maximum with zero
	// delta.
	m.estimator.On("EstimateFeePerKW", uint32(10)).Return(
		maxFeeRateAllowed*2, nil,
	).Once()
	m.estimator.On("RelayFeePerKW").Return(
		chainfee.SatPerKWeight(253),
	).Once()
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	m.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Broadcast the immediate request so TxPublisher initializes the
	// zero-delta fee curve and publishes the sweep transaction at once.
	results := tp.Broadcast(req)

	// Assert the sweep publishes immediately at maxFeeRateAllowed within
	// budget without failing fee-function initialization.
	select {
	case res := <-results:
		require.NoError(t, res.Err)
		require.Equal(t, TxPublished, res.Event)
		require.Equal(t, maxFeeRateAllowed, res.FeeRate)
		require.LessOrEqual(t, res.Fee, req.Budget)
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for immediate publish")
	}
}

// TestTxPublisherWalletFundedZeroDeltaDefers verifies that a wallet-funded
// sweep whose estimated fee rate exceeds its budget-derived maximum with more
// than one block remaining defers synchronously with ErrZeroFeeRateDelta
// rather than spending confirmed wallet UTXOs in an under-priced tx.
func TestTxPublisherWalletFundedZeroDeltaDefers(t *testing.T) {
	t.Parallel()

	// Arrange a wallet-funded request at height 100 with a 10-block
	// deadline (width=9) whose budget max fee rate is below the estimate.
	tp, m := createTestPublisherNoAux(t)
	tp.currentHeight.Store(100)

	inp := createTestInput(100_000, input.WitnessKeyHash)
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1_000),
		MaxFeeRate:      chainfee.SatPerKWeight(50_000),
		DeadlineHeight:  110,
		StartingFeeRate: fn.None[chainfee.SatPerKWeight](),
		Immediate:       true,
		HasWalletInputs: true,
	}

	maxFeeRateAllowed, err := req.MaxFeeRateAllowed()
	require.NoError(t, err)
	require.Greater(t, maxFeeRateAllowed, chainfee.SatPerKWeight(253))

	// Return an estimate above maxFeeRateAllowed so the fee curve starts
	// capped with zero delta across width=9.
	m.estimator.On("EstimateFeePerKW", uint32(10)).Return(
		maxFeeRateAllowed*2, nil,
	).Once()
	m.estimator.On("RelayFeePerKW").Return(
		chainfee.SatPerKWeight(253),
	).Once()

	// Broadcast the immediate wallet-funded request and expect synchronous
	// deferral before any signing or mempool broadcast occurs.
	results := tp.Broadcast(req)

	// Verify Broadcast buffered a retryable ErrZeroFeeRateDelta result
	// immediately so the sweeper can release wallet reservations in the
	// same round.
	select {
	case res := <-results:
		require.Equal(t, TxFailed, res.Event)
		require.ErrorIs(t, res.Err, ErrZeroFeeRateDelta)
		require.Nil(t, res.Tx)
	default:
		require.Fail(t, "expected synchronous ErrZeroFeeRateDelta")
	}
}

// TestTxPublisherWalletFundedAtDeadlinePublishes verifies that a wallet-funded
// sweep with confTarget <= 1 (width == 0, delta == 0) still publishes at its
// budget ceiling when the deadline is reached.
func TestTxPublisherWalletFundedAtDeadlinePublishes(t *testing.T) {
	t.Parallel()

	// Arrange a wallet-funded request at height 100 with deadline 101
	// (confTarget=1, width=0, delta=0).
	tp, m := createTestPublisherNoAux(t)
	tp.currentHeight.Store(100)

	inp := createTestInput(100_000, input.WitnessKeyHash)
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(1_000),
		MaxFeeRate:      chainfee.SatPerKWeight(50_000),
		DeadlineHeight:  101,
		StartingFeeRate: fn.None[chainfee.SatPerKWeight](),
		Immediate:       true,
		HasWalletInputs: true,
	}

	maxFeeRateAllowed, err := req.MaxFeeRateAllowed()
	require.NoError(t, err)

	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	m.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Broadcast the wallet-funded request at the deadline and expect it to
	// publish at maxFeeRateAllowed rather than deferring on zero delta.
	results := tp.Broadcast(req)

	// Verify publication succeeds immediately at the budget ceiling.
	select {
	case res := <-results:
		require.NoError(t, res.Err)
		require.Equal(t, TxPublished, res.Event)
		require.Equal(t, maxFeeRateAllowed, res.FeeRate)
	default:
		require.Fail(t, "expected immediate deadline publish")
	}
}

// capRetryFixture holds a published fresh CommitmentRevoke sweep whose next
// block bump advances directly to maxFeeRateAllowed.
type capRetryFixture struct {
	tp                *TxPublisher
	mocks             *mockers
	record            *monitorRecord
	results           <-chan *BumpResult
	initialTxid       chainhash.Hash
	maxFeeRateAllowed chainfee.SatPerKWeight
}

// setupCapRetryPublisher publishes a fresh CommitmentRevoke sweep at height 100
// with a 2-block deadline (height 102) and low initial fee rate so the first
// bump at height 101 steps directly to maxFeeRateAllowed.
func setupCapRetryPublisher(t *testing.T,
	store SweeperStore) *capRetryFixture {

	t.Helper()

	tp, m := createTestPublisherNoAux(t)
	if store != nil {
		tp.cfg.Store = store
	}
	tp.currentHeight.Store(100)

	inp := createTestInput(100_000, input.CommitmentRevoke)
	req := &BumpRequest{
		DeliveryAddress: changePkScript,
		Inputs:          []input.Input{&inp},
		Budget:          btcutil.Amount(10_000),
		MaxFeeRate:      chainfee.SatPerKWeight(50_000),
		DeadlineHeight:  102,
		StartingFeeRate: fn.None[chainfee.SatPerKWeight](),
		Immediate:       true,
	}

	maxFeeRateAllowed, err := req.MaxFeeRateAllowed()
	require.NoError(t, err)
	require.Greater(t, maxFeeRateAllowed, chainfee.SatPerKWeight(1_000))

	// Publish the initial sweep tx at the low 253 sat/kw floor.
	m.estimator.On("EstimateFeePerKW", uint32(2)).Return(
		chainfee.SatPerKWeight(253), nil,
	).Once()
	m.estimator.On("RelayFeePerKW").Return(
		chainfee.SatPerKWeight(253),
	).Once()
	m.signer.On(
		"SignOutputRaw", mock.Anything, mock.Anything,
	).Return(&ecdsa.Signature{}, nil).Once()
	m.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	m.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	results := tp.Broadcast(req)
	var (
		initialTxid chainhash.Hash
		requestID   uint64
	)
	select {
	case res := <-results:
		require.NoError(t, res.Err)
		require.Equal(t, TxPublished, res.Event)
		initialTxid = res.Tx.TxHash()
		requestID = res.requestID
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for initial publish")
	}

	record, ok := tp.records.Load(requestID)
	require.True(t, ok)
	require.False(t, record.retryCandidate.Load())

	return &capRetryFixture{
		tp:                tp,
		mocks:             m,
		record:            record,
		results:           results,
		initialTxid:       initialTxid,
		maxFeeRateAllowed: maxFeeRateAllowed,
	}
}

// TestTxPublisherRetryRejectedAtCap verifies that when a fresh sweep advances
// to its fee ceiling and CheckMempoolAcceptance rejects the replacement with a
// fee refusal or transient mempool/backend error, TxPublisher marks
// retryCandidate and retries the ceiling replacement on the next block until
// accepted.
func TestTxPublisherRetryRejectedAtCap(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		checkErr       error
		expectRetained bool
	}{
		{
			name:           "insufficient_fee_refusal",
			checkErr:       chain.ErrInsufficientFee,
			expectRetained: false,
		},
		{
			name:           "mempool_min_fee_rejected",
			checkErr:       chain.ErrMempoolMinFeeNotMet,
			expectRetained: false,
		},
		{
			name:           "transient_rpc_eof",
			checkErr:       io.EOF,
			expectRetained: true,
		},
		{
			name:           "transient_mempool_full",
			checkErr:       chain.ErrMempoolFull,
			expectRetained: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a published CommitmentRevoke sweep whose
			// ceiling replacement is rejected on height 101 and
			// accepted on height 102.
			fx := setupCapRetryPublisher(t, nil)

			fx.mocks.signer.On(
				"SignOutputRaw",
				mock.Anything, mock.Anything,
			).Return(&ecdsa.Signature{}, nil).Twice()
			fx.mocks.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(tc.checkErr).Once()
			fx.mocks.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(nil).Once()
			fx.mocks.wallet.On(
				"PublishTransaction",
				mock.Anything, mock.Anything,
			).Return(nil).Once()

			// Step to the ceiling at height 101 and verify the
			// rejected replacement retains the initial tx while
			// scheduling a candidate retry.
			require.True(
				t, fx.record.bumpRunning.CompareAndSwap(
					false, true,
				),
			)
			fx.tp.wg.Add(1)
			fx.tp.handleFeeBumpTx(fx.record, 101)
			require.Equal(t, fx.initialTxid, fx.record.tx.TxHash())
			require.True(t, fx.record.retryCandidate.Load())
			require.Equal(
				t, tc.expectRetained,
				fx.record.retainedReplacement.Load(),
			)

			// Advance to height 102 (curve already at ceiling) and
			// verify retryPendingCandidate publishes the cap-rate
			// replacement and clears retryCandidate and
			// retainedReplacement.
			require.True(
				t, fx.record.bumpRunning.CompareAndSwap(
					false, true,
				),
			)
			fx.tp.wg.Add(1)
			fx.tp.handleFeeBumpTx(fx.record, 102)
			select {
			case res := <-fx.results:
				require.NoError(t, res.Err)
				require.Equal(t, TxReplaced, res.Event)
				require.Equal(
					t, fx.maxFeeRateAllowed, res.FeeRate,
				)
				require.NotEqual(
					t, fx.initialTxid, res.Tx.TxHash(),
				)
			case <-time.After(time.Second):
				require.Fail(
					t, "timed out waiting for cap retry",
				)
			}
			require.False(t, fx.record.retryCandidate.Load())
			require.False(t, fx.record.retainedReplacement.Load())

			// Advance to height 103 and verify no further
			// replacement attempts occur once accepted.
			require.True(
				t, fx.record.bumpRunning.CompareAndSwap(
					false, true,
				),
			)
			fx.tp.wg.Add(1)
			fx.tp.handleFeeBumpTx(fx.record, 103)
		})
	}
}

// TestTxPublisherRetryBroadcastFeeErrorAtCap verifies that a fee refusal from
// PublishTransaction on a ceiling replacement marks retryCandidate from false
// and succeeds on the next block.
func TestTxPublisherRetryBroadcastFeeErrorAtCap(t *testing.T) {
	t.Parallel()

	// Arrange a published CommitmentRevoke sweep whose ceiling replacement
	// passes CheckMempoolAcceptance on height 101, fails PublishTransaction
	// with lnwallet.ErrMempoolFee, and succeeds on height 102.
	fx := setupCapRetryPublisher(t, nil)

	fx.mocks.signer.On(
		"SignOutputRaw", mock.Anything, mock.Anything,
	).Return(&ecdsa.Signature{}, nil).Twice()
	fx.mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Twice()
	fx.mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(lnwallet.ErrMempoolFee).Once()
	fx.mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Step to ceiling at height 101 and verify the PublishTransaction fee
	// refusal keeps the initial tx active and sets retryCandidate.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 101)
	require.Equal(t, fx.initialTxid, fx.record.tx.TxHash())
	require.True(t, fx.record.retryCandidate.Load())

	// Retry on height 102 and confirm TxReplaced arrives at
	// maxFeeRateAllowed with retryCandidate cleared.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 102)
	select {
	case res := <-fx.results:
		require.NoError(t, res.Err)
		require.Equal(t, TxReplaced, res.Event)
		require.Equal(t, fx.maxFeeRateAllowed, res.FeeRate)
		require.NotEqual(t, fx.initialTxid, res.Tx.TxHash())
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for cap replacement retry")
	}
	require.False(t, fx.record.retryCandidate.Load())

	// Advance to height 103 and verify no further publication occurs.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 103)
}

// TestTxPublisherRetryPersistErrorAtCap verifies that a transient persistence
// failure during broadcast of a ceiling replacement marks retryCandidate from
// false and retries both persistence and publication on the next block.
func TestTxPublisherRetryPersistErrorAtCap(t *testing.T) {
	t.Parallel()

	// Arrange three ordered StoreTx expectations: initial broadcast
	// succeeds, the first ceiling replacement fails persistence, and the
	// next-block retry persists ownership before PublishTransaction runs.
	store := &MockSweeperStore{}
	t.Cleanup(func() {
		store.AssertExpectations(t)
	})

	initialStore := store.On("StoreTx", mock.Anything).Return(nil).Once()
	failedReplaceStore := store.On(
		"StoreTx", mock.Anything,
	).Return(errDummy).Once().NotBefore(initialStore)
	retryReplaceStore := store.On(
		"StoreTx", mock.Anything,
	).Return(nil).Once().NotBefore(failedReplaceStore)

	fx := setupCapRetryPublisher(t, store)

	fx.mocks.signer.On(
		"SignOutputRaw", mock.Anything, mock.Anything,
	).Return(&ecdsa.Signature{}, nil).Twice()
	fx.mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Twice()
	fx.mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once().NotBefore(retryReplaceStore)

	// Step to ceiling at height 101 and verify the persistence failure
	// keeps the initial tx active and sets retryCandidate.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 101)
	require.Equal(t, fx.initialTxid, fx.record.tx.TxHash())
	require.True(t, fx.record.retryCandidate.Load())

	// Retry on height 102 and confirm persistence precedes publication,
	// TxReplaced arrives at maxFeeRateAllowed, and retryCandidate clears.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 102)
	select {
	case res := <-fx.results:
		require.NoError(t, res.Err)
		require.Equal(t, TxReplaced, res.Event)
		require.Equal(t, fx.maxFeeRateAllowed, res.FeeRate)
		require.NotEqual(t, fx.initialTxid, res.Tx.TxHash())
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for cap replacement retry")
	}
	require.False(t, fx.record.retryCandidate.Load())

	// Advance to height 103 and verify no further publication occurs.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 103)
}

// TestTxPublisherPermanentRejectionClearsRetryAtCap verifies that when a
// transient mempool check failure at the fee ceiling is followed by a
// permanent rejection on the next block, retryCandidate is cleared and later
// blocks stop re-signing the rejected replacement while retaining oldTx.
func TestTxPublisherPermanentRejectionClearsRetryAtCap(t *testing.T) {
	t.Parallel()

	// Arrange a published CommitmentRevoke sweep whose ceiling replacement
	// hits a transient io.EOF at height 101 followed by a permanent script
	// rejection at height 102.
	fx := setupCapRetryPublisher(t, nil)

	fx.mocks.signer.On(
		"SignOutputRaw", mock.Anything, mock.Anything,
	).Return(&ecdsa.Signature{}, nil).Twice()
	transientCheck := fx.mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(io.EOF).Once()
	fx.mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(chain.ErrScriptVerifyFlag).Once().NotBefore(transientCheck)

	// Height 101 hits io.EOF (wrapped as ErrUndefined) and schedules retry.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 101)
	require.Equal(t, fx.initialTxid, fx.record.tx.TxHash())
	require.True(t, fx.record.retryCandidate.Load())
	require.True(t, fx.record.retainedReplacement.Load())

	// Height 102 retries and hits a permanent script rejection, clearing
	// retryCandidate while keeping oldTx monitored.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 102)
	require.Equal(t, fx.initialTxid, fx.record.tx.TxHash())
	require.False(t, fx.record.retryCandidate.Load())
	require.True(t, fx.record.retainedReplacement.Load())

	// Height 103 must not re-sign or re-check the permanently rejected
	// replacement.
	require.True(t, fx.record.bumpRunning.CompareAndSwap(false, true))
	fx.tp.wg.Add(1)
	fx.tp.handleFeeBumpTx(fx.record, 103)
}
