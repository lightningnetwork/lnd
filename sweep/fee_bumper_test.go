package sweep

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	btcwallet "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/chainntnfs"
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
	mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Run(func(mock.Arguments) {
		close(publishing)
		<-release
	}).Return(nil).Once()

	resultChan := make(chan *BumpResult, 1)
	go func() {
		resultChan <- <-tp.Broadcast(req)
	}()
	select {
	case <-publishing:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for immediate publication")
	}

	tp.processRecords()
	count := 0
	tp.records.ForEach(func(_ uint64, _ *monitorRecord) error {
		count++
		return nil
	})
	require.Zero(t, count)
	close(release)

	select {
	case result := <-resultChan:
		require.Equal(t, TxPublished, result.Event)
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for immediate publication")
	}
	require.Eventually(t, func() bool {
		count = 0
		tp.records.ForEach(func(_ uint64, _ *monitorRecord) error {
			count++
			return nil
		})

		return count == 1
	}, time.Second, 10*time.Millisecond)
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

	// Assert that only the missing anchor is terminal; the wallet funder's
	// fee rejection must not strand the set or carry its aggregate fee.
	require.Equal(t, TxFailed, result.Event)
	require.ErrorIs(t, result.Err, ErrInputMissing)
	require.NotNil(t, result.BadInput)
	require.Equal(t, anchor.OutPoint(), *result.BadInput)
	require.Zero(t, result.FeeRate)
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

// TestInitialMempoolConflictIsolatesInput checks that a conflicting singleton
// is reported with transient evidence so its valid sibling can progress.
func TestInitialMempoolConflictIsolatesInput(t *testing.T) {
	t.Parallel()

	// Arrange a rejected two-input request with one independently
	// conflicting singleton; no fee increment or permanent input failure is
	// justified.
	tp, m := createTestPublisherNoAux(t)
	req := createBadInputTestRequest(2)
	record, subscriber := createBadInputTestRecord(tp, req, m.feeFunc)
	m.feeFunc.On("FeeRate").Return(chainfee.SatPerKWeight(1000)).Once()
	m.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	m.wallet.On("CheckMempoolAcceptance", mock.Anything).Return(
		chain.ErrMempoolConflict,
	).Once()

	// Act by handling the full conflict through normal initial diagnosis.
	tp.handleInitialTxError(record, fmt.Errorf("%w: %w", errMempoolRejected,
		chain.ErrMempoolConflict))
	result := <-subscriber

	// Assert that the exact outpoint carries a reversible conflict,
	// allowing the existing consumer to resubmit survivors without making
	// it fatal.
	require.Equal(t, TxFailed, result.Event)
	require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
	require.NotNil(t, result.BadInput)
	require.Equal(t, req.Inputs[0].OutPoint(), *result.BadInput)
}

// TestTimeoutMempoolConflict checks that pre-publication fee exhaustion
// isolates a controlled HTLC input only when its observed spend is
// incompatible.
func TestTimeoutMempoolConflict(t *testing.T) {
	t.Parallel()

	const lockTime = uint32(100)
	outpoint := wire.OutPoint{Index: 1}
	requiredOutput := &wire.TxOut{Value: 1_000, PkScript: []byte{0x51}}
	presigned := input.MakeHtlcSecondLevelTimeoutAnchorInput(
		&wire.MsgTx{
			LockTime: lockTime,
			TxIn: []*wire.TxIn{
				{PreviousOutPoint: outpoint},
			},
			TxOut: []*wire.TxOut{requiredOutput},
		},
		&input.SignDetails{}, 0,
	)
	legacySuccess := input.MakeHtlcSecondLevelSuccessAnchorInput(
		&wire.MsgTx{
			TxIn:  []*wire.TxIn{{PreviousOutPoint: outpoint}},
			TxOut: []*wire.TxOut{requiredOutput},
		},
		&input.SignDetails{}, lntypes.Preimage{1}, 0,
	)
	taprootSuccess := input.MakeHtlcSecondLevelSuccessTaprootInput(
		&wire.MsgTx{
			TxIn:  []*wire.TxIn{{PreviousOutPoint: outpoint}},
			TxOut: []*wire.TxOut{requiredOutput},
		},
		&input.SignDetails{}, lntypes.Preimage{1}, 0,
	)
	direct := input.NewCsvInputWithCltv(
		&outpoint, input.HtlcOfferedRemoteTimeout,
		&input.SignDescriptor{}, 0, 0, lockTime,
	)
	sibling := createTestInput(10_000, input.WitnessKeyHash)

	compatible := wire.MsgTx{
		LockTime: lockTime,
		TxIn:     []*wire.TxIn{{PreviousOutPoint: outpoint}},
		TxOut:    []*wire.TxOut{requiredOutput},
	}
	otherOutput := compatible
	otherOutput.TxOut = []*wire.TxOut{{Value: requiredOutput.Value}}
	lowerLockTime := compatible
	lowerLockTime.LockTime--
	unrelated := otherOutput
	unrelated.TxIn = []*wire.TxIn{{PreviousOutPoint: sibling.OutPoint()}}
	compatibleAtSecondIndex := compatible
	compatibleAtSecondIndex.TxIn = []*wire.TxIn{
		{PreviousOutPoint: sibling.OutPoint()},
		{PreviousOutPoint: outpoint},
	}
	compatibleAtSecondIndex.TxOut = []*wire.TxOut{
		otherOutput.TxOut[0], requiredOutput,
	}

	testCases := []struct {
		name     string
		input    input.Input
		spend    fn.Option[wire.MsgTx]
		conflict bool
	}{
		{
			name:     "incompatible output",
			input:    &presigned,
			spend:    fn.Some(otherOutput),
			conflict: true,
		},
		{
			name:     "incompatible direct timeout locktime",
			input:    direct,
			spend:    fn.Some(lowerLockTime),
			conflict: true,
		},
		{
			name:     "incompatible legacy success output",
			input:    &legacySuccess,
			spend:    fn.Some(otherOutput),
			conflict: true,
		},
		{
			name:     "incompatible taproot success output",
			input:    &taprootSuccess,
			spend:    fn.Some(otherOutput),
			conflict: true,
		},
		{
			name:  "matching output at the observed input index",
			input: &presigned,
			spend: fn.Some(compatibleAtSecondIndex),
		},
		{
			name:  "no observed spend",
			input: &presigned,
		},
		{
			name:  "unrelated observed spend",
			input: &presigned,
			spend: fn.Some(unrelated),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tp, m := createTestPublisherNoAux(t)
			watcher := chainntnfs.NewMockMempoolWatcher()
			watcher.On("LookupInputMempoolSpend", outpoint).
				Return(tc.spend).Once()
			t.Cleanup(func() { watcher.AssertExpectations(t) })
			tp.cfg.Notifier = struct {
				chainntnfs.ChainNotifier
				chainntnfs.MempoolWatcher
			}{m.notifier, watcher}

			record, results := createBadInputTestRecord(
				tp, &BumpRequest{
					Inputs: []input.Input{
						tc.input,
						&sibling,
					},
				}, m.feeFunc,
			)
			if !tc.conflict {
				m.feeFunc.On("FeeRate").
					Return(chainfee.SatPerKWeight(1_000))
				m.feeFunc.On("Increment").
					Return(false, ErrMaxPosition).Once()
			}
			tp.handleInitialTxError(record, fmt.Errorf(
				"%w: %w",
				ErrMaxPosition,
				chain.ErrInsufficientFee,
			))

			require.Len(t, results, 1)
			result := <-results
			require.Equal(t, TxFailed, result.Event)
			require.Nil(t, result.Tx)
			if tc.conflict {
				require.Equal(t, &outpoint, result.BadInput)
				require.ErrorIs(
					t, result.Err, chain.ErrMempoolConflict,
				)
			} else {
				require.Nil(t, result.BadInput)
				require.ErrorIs(t, result.Err, ErrMaxPosition)
			}
		})
	}
}

// TestPublishedTimeoutMempoolConflict checks that a published aggregate is
// handed off only for an incompatible external HTLC spend with strict backend
// evidence.
func TestPublishedTimeoutMempoolConflict(t *testing.T) {
	const legacySuccess = input.HtlcAcceptedSuccessSecondLevelInputConfirmed
	t.Parallel()

	testCases := []struct {
		name            string
		witness         input.WitnessType
		lockTime        uint32
		spendAccepted   bool
		compatibleSpend bool
		lookupErr       error
		missingSpend    bool
		expectConflict  bool
	}{
		{
			name:           "external incompatible spend",
			witness:        input.HtlcOfferedRemoteTimeout,
			lockTime:       10,
			expectConflict: true,
		},
		{
			name:           "legacy success incompatible spend",
			witness:        legacySuccess,
			expectConflict: true,
		},
		{
			name:           "taproot success incompatible spend",
			witness:        input.TaprootHtlcAcceptedLocalSuccess,
			expectConflict: true,
		},
		{
			name:          "accepted lineage spend",
			witness:       input.HtlcOfferedRemoteTimeout,
			lockTime:      10,
			spendAccepted: true,
		},
		{
			name:            "compatible timeout spend",
			witness:         input.HtlcOfferedRemoteTimeout,
			lockTime:        10,
			compatibleSpend: true,
		},
		{
			name:      "lookup error",
			witness:   input.HtlcOfferedRemoteTimeout,
			lockTime:  10,
			lookupErr: errDummy,
		},
		{
			name:         "no current spender",
			witness:      input.HtlcOfferedRemoteTimeout,
			lockTime:     10,
			missingSpend: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			watcher := chainntnfs.NewMockMempoolWatcher()
			notifier := &strictMockNotifier{
				MockChainNotifier:  watcherNotifier(),
				MockMempoolWatcher: watcher,
			}
			feeFunc := &MockFeeFunction{}
			t.Cleanup(func() {
				watcher.AssertExpectations(t)
				feeFunc.AssertExpectations(t)
			})

			tp := NewTxPublisher(TxPublisherConfig{
				Notifier: notifier,
			})

			timeoutOp := wire.OutPoint{
				Hash: chainhash.Hash{1}, Index: 1,
			}
			requiredOut := &wire.TxOut{
				Value: 10_000, PkScript: []byte{0x51},
			}
			timeout := &input.MockInput{}
			timeout.On("WitnessType").
				Return(testCase.witness).
				Once()
			timeout.On("OutPoint").Return(timeoutOp)
			timeout.On("RequiredLockTime").Return(
				testCase.lockTime, true,
			).Maybe()
			timeout.On("RequiredTxOut").Return(requiredOut).Maybe()
			t.Cleanup(func() {
				timeout.AssertExpectations(t)
			})

			sibling := createTestInput(20_000, input.WitnessKeyHash)
			acceptedTx := &wire.MsgTx{LockTime: testCase.lockTime}
			acceptedTx.AddTxIn(&wire.TxIn{
				PreviousOutPoint: timeoutOp,
			})
			acceptedTx.AddTxOut(requiredOut)

			spenderLockTime := testCase.lockTime
			if testCase.lockTime > 0 {
				spenderLockTime--
			}
			spender := &wire.MsgTx{LockTime: spenderLockTime}
			spender.AddTxIn(&wire.TxIn{
				PreviousOutPoint: timeoutOp,
			})
			spender.AddTxOut(&wire.TxOut{
				Value: 1, PkScript: []byte{0x51},
			})
			if testCase.compatibleSpend {
				spender.LockTime = testCase.lockTime
				spender.TxOut[0] = requiredOut
			}
			if testCase.spendAccepted {
				spender = acceptedTx
			}

			spends := map[wire.OutPoint]wire.MsgTx{
				timeoutOp: *spender,
			}
			if testCase.missingSpend || testCase.lookupErr != nil {
				spends = nil
			}
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeoutOp},
			).Return(spends, testCase.lookupErr).Once()

			if testCase.expectConflict {
				feeFunc.On("FeeRate").Return(
					chainfee.SatPerKWeight(1000),
				).Once()
			}

			record := &monitorRecord{
				requestID: 7,
				tx:        acceptedTx,
				req: &BumpRequest{
					Inputs: []input.Input{
						timeout,
						&sibling,
					},
				},
				feeFunction: feeFunc,
			}

			result := tp.publishedTimeoutMempoolConflict(record)
			if !testCase.expectConflict {
				require.Nil(t, result)

				return
			}

			require.NotNil(t, result)
			require.Equal(t, TxFailed, result.Event)
			require.Same(t, acceptedTx, result.Tx)
			require.Equal(t, timeoutOp, *result.BadInput)
			require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		})
	}
}

// TestIsMempoolConflictCandidate enumerates the HTLC paths for which a strict
// mempool lookup can positively attribute a competing spend.
func TestIsMempoolConflictCandidate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		witness  input.WitnessType
		expected bool
	}{
		{input.HtlcOfferedTimeoutSecondLevelInputConfirmed, true},
		{input.TaprootHtlcLocalOfferedTimeout, true},
		{input.HtlcOfferedRemoteTimeout, true},
		{input.TaprootHtlcOfferedRemoteTimeout, true},
		{input.TaprootHtlcOfferedRemoteTimeoutFinal, true},
		{input.HtlcAcceptedSuccessSecondLevelInputConfirmed, true},
		{input.TaprootHtlcAcceptedLocalSuccess, true},
		{input.HtlcAcceptedSuccessSecondLevel, false},
		{input.TaprootHtlcAcceptedSuccessSecondLevel, false},
		{input.WitnessKeyHash, false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.witness.String(), func(t *testing.T) {
			t.Parallel()

			inp := createTestInput(10_000, testCase.witness)
			require.Equal(
				t,
				testCase.expected,
				isMempoolConflictCandidate(&inp),
			)
		})
	}
}

// TestPublishedTimeoutConflictAtFeeCeiling checks both fee-function ceiling
// forms that can trigger a published conflict handoff.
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

	witnessTypes := []input.WitnessType{
		input.HtlcOfferedRemoteTimeout,
		input.HtlcAcceptedSuccessSecondLevelInputConfirmed,
		input.TaprootHtlcAcceptedLocalSuccess,
	}
	run := func(t *testing.T, witnessType input.WitnessType,
		testCase conflictCase) {

		t.Parallel()

		wallet := &MockWallet{}
		watcher :=
			chainntnfs.NewMockMempoolWatcher()
		notifier := &strictMockNotifier{
			MockChainNotifier:  watcherNotifier(),
			MockMempoolWatcher: watcher,
		}
		feeFunc := &MockFeeFunction{}
		t.Cleanup(func() {
			wallet.AssertExpectations(t)
			watcher.AssertExpectations(t)
			feeFunc.AssertExpectations(t)
		})

		tp := NewTxPublisher(TxPublisherConfig{
			Wallet:   wallet,
			Notifier: notifier,
		})

		timeoutOp := wire.OutPoint{
			Hash: chainhash.Hash{
				10,
			}, Index: 1,
		}
		timeout := &input.MockInput{}
		timeout.On("WitnessType").
			Return(witnessType).
			Once()
		timeout.On("OutPoint").Return(timeoutOp)
		lockTime := uint32(10)
		var requiredOutput *wire.TxOut
		if witnessType != input.HtlcOfferedRemoteTimeout {
			lockTime = 0
			requiredOutput = &wire.TxOut{
				Value: 10_000,
			}
			timeout.On("RequiredTxOut").
				Return(
					requiredOutput,
				).
				Once()
		}
		timeout.On("RequiredLockTime").
			Return(lockTime, true).
			Once()
		t.Cleanup(func() {
			timeout.AssertExpectations(t)
		})

		competitorLockTime := lockTime
		if competitorLockTime > 0 {
			competitorLockTime--
		}
		competitor := wire.MsgTx{
			LockTime: competitorLockTime,
		}
		competitor.AddTxIn(&wire.TxIn{
			PreviousOutPoint: timeoutOp,
		})
		watcher.On(
			"LookupMempoolSpendsErr",
			[]wire.OutPoint{timeoutOp},
		).Return(map[wire.OutPoint]wire.MsgTx{
			timeoutOp: competitor,
		}, nil).Once()

		feeFunc.On(
			"IncreaseFeeRate", uint32(1),
		).Return(testCase.increased,
			testCase.err).Once()
		feeFunc.On("FeeRate").Return(
			chainfee.SatPerKWeight(1000),
		).Once()

		accepted := &wire.MsgTx{
			LockTime: lockTime,
		}
		accepted.AddTxIn(&wire.TxIn{
			PreviousOutPoint: timeoutOp,
		})
		if requiredOutput != nil {
			accepted.AddTxOut(
				requiredOutput,
			)
		}
		sibling := createTestInput(
			20_000,
			input.WitnessKeyHash,
		)
		record := &monitorRecord{
			requestID: 8,
			tx:        accepted,
			req: &BumpRequest{
				Inputs: []input.Input{
					timeout,
					&sibling,
				},
				DeadlineHeight: 100,
			},
			feeFunction: feeFunc,
		}
		results := make(chan *BumpResult, 1)
		tp.records.Store(
			record.requestID,
			record,
		)
		tp.subscriberChans.Store(
			record.requestID,
			results,
		)

		tp.wg.Add(1)
		tp.handleFeeBumpTx(record, 99)

		select {
		case result := <-results:
			require.Equal(
				t,
				TxFailed,
				result.Event,
			)
			require.Equal(
				t,
				timeoutOp,
				*result.BadInput,
			)
			require.ErrorIs(
				t,
				result.Err,
				chain.ErrMempoolConflict,
			)
		case <-time.After(time.Second):
			t.Fatal(
				"timeout waiting for " +
					"conflict " +
					"handoff",
			)
		}

		_, ok := tp.records.Load(
			record.requestID,
		)
		require.False(t, ok)
	}

	for _, witnessType := range witnessTypes {
		for _, testCase := range testCases {
			t.Run(
				witnessType.String()+"/"+testCase.name,
				func(t *testing.T) {
					run(t, witnessType, testCase)
				},
			)
		}
	}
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
				// before its replacement is rejected.
				computeCalls, rawCalls := 3, 2
				if testCase.removed {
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
						btcwallet.ErrNoTx,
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
				s.handleBumpEventBadInputs(&bumpResp{
					set: &BudgetInputSet{
						inputs: []*SweeperInput{
							remotePI,
						},
					},
					result: diagnosed,
				})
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
			m.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(testCase.reject).Once()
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
				_, err := s.handleUpdateReq(&updateReq{
					input: op,
					params: Params{
						Budget:    req.Budget,
						Immediate: true,
					},
				})
				require.NoError(t, err)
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
				deliveryAddress: append(
					[]byte(nil),
					req.DeliveryAddress.DeliveryAddress...,
				),
				auxSweeper: true,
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
				deliveryAddress: append(
					[]byte(nil),
					req.DeliveryAddress.DeliveryAddress...,
				),
				auxSweeper: true,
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

// TestBroadcastPersistsBeforePublish verifies that ownership is durable before
// a transaction can become visible to the wallet or network.
func TestBroadcastPersistsBeforePublish(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		persistErr    error
		publishErr    error
		expectPublish bool
	}{
		{
			name:       "persistence failure",
			persistErr: errDummy,
		},
		{
			name:          "persistence precedes publication",
			expectPublish: true,
		},
		{
			name:          "publication failure retains ownership",
			publishErr:    errDummy,
			expectPublish: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tp, mocks := createTestPublisherNoAux(t)
			tx := &wire.MsgTx{LockTime: 1}
			feeRate := chainfee.SatPerKWeight(1_000)
			fee := btcutil.Amount(500)
			replaces := chainhash.Hash{9}
			persisted := false
			address := []byte(changePkScript.DeliveryAddress)

			request := &BumpRequest{
				DeliveryAddress: changePkScript,
				persistTx: func(gotTx *wire.MsgTx,
					gotRate chainfee.SatPerKWeight,
					gotFee btcutil.Amount,
					gotReplaces chainhash.Hash,
					gotDelivery []byte,
					gotAux bool) error {

					require.Same(t, tx, gotTx)
					require.Equal(t, feeRate, gotRate)
					require.Equal(t, fee, gotFee)
					require.Equal(t, replaces, gotReplaces)
					require.Equal(t, address, gotDelivery)
					require.False(t, gotAux)
					persisted = true

					return testCase.persistErr
				},
			}
			mocks.feeFunc.On("FeeRate").Return(feeRate)
			if testCase.expectPublish {
				mocks.wallet.On(
					"PublishTransaction", tx, mock.Anything,
				).Run(func(mock.Arguments) {
					require.True(t, persisted)
				}).Return(testCase.publishErr).Once()
			}

			record := &monitorRecord{
				tx:           tx,
				req:          request,
				feeFunction:  mocks.feeFunc,
				fee:          fee,
				replacesTxid: replaces,
			}
			result, err := tp.broadcast(record)
			if testCase.persistErr != nil {
				require.ErrorIs(t, err, testCase.persistErr)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				if testCase.publishErr != nil {
					require.Equal(t, TxFailed, result.Event)
					require.ErrorIs(t, result.Err,
						testCase.publishErr)
				} else {
					require.Equal(t, TxPublished,
						result.Event)
				}
			}

			require.True(t, persisted)
		})
	}
}

// TestResumeAcceptedTxRetainsFeeCurve verifies that restart recovery restores
// an accepted transaction at its persisted rate without discarding the
// remaining deadline-driven fee budget.
func TestResumeAcceptedTxRetainsFeeCurve(t *testing.T) {
	t.Parallel()

	tp, mocks := createTestPublisherNoAux(t)
	tp.currentHeight.Store(100)
	req := createTestBumpRequest()
	req.DeadlineHeight = 104
	req.MaxFeeRate = 5_000
	req.StartingFeeRate = fn.Some(chainfee.SatPerKWeight(1_000))
	req.Immediate = true
	req.resumeFeeRate = 1_000
	req.resumeFee = 500
	req.resumeTx = wire.NewMsgTx(2)
	req.resumeTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: req.Inputs[0].OutPoint(),
	})
	req.resumeTx.AddTxOut(&wire.TxOut{
		Value: 500, PkScript: changePkScript.DeliveryAddress,
	})

	results := tp.Broadcast(req)
	result := <-results
	require.Equal(t, TxPublished, result.Event)
	require.Equal(t, req.resumeTx.TxHash(), result.Tx.TxHash())

	var record *monitorRecord
	tp.records.ForEach(func(_ uint64, current *monitorRecord) error {
		record = current
		return nil
	})
	require.NotNil(t, record)
	require.Equal(t, chainfee.SatPerKWeight(1_000),
		record.feeFunction.FeeRate())
	mocks.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	mocks.wallet.On(
		"PublishTransaction", mock.MatchedBy(func(tx *wire.MsgTx) bool {
			return tx.TxHash() != req.resumeTx.TxHash()
		}), mock.Anything,
	).Return(nil).Once()

	// Advance one block through the ordinary publisher path. The resumed
	// record must construct and publish a higher-fee replacement rather
	// than
	// remaining pinned to its persisted rate.
	tp.wg.Add(1)
	tp.handleFeeBumpTx(record, 101)
	select {
	case replacement := <-results:
		require.Equal(t, TxReplaced, replacement.Event)
		require.Equal(t, req.resumeTx.TxHash(),
			replacement.ReplacedTx.TxHash())
		require.Greater(t, replacement.FeeRate,
			chainfee.SatPerKWeight(1_000))

	case <-time.After(time.Second):
		t.Fatal("timeout waiting for resumed fee replacement")
	}
}

// TestResumeAcceptedTxAtDeadlineRetriesRejectedReplacement verifies that a
// persisted lower-rate transaction can reach its budget at the deadline while
// the exact accepted transaction remains monitored across a policy rejection.
func TestResumeAcceptedTxAtDeadlineRetriesRejectedReplacement(t *testing.T) {
	t.Parallel()

	for _, confTarget := range []int32{1, 0} {
		t.Run(fmt.Sprintf("target_%d", confTarget), func(t *testing.T) {
			t.Parallel()

			tp, mocks := createTestPublisherNoAux(t)
			tp.currentHeight.Store(100)

			largeInput := createTestInput(
				100_000, input.WitnessKeyHash,
			)
			req := createTestBumpRequest()
			req.Inputs = []input.Input{&largeInput}
			req.Budget = 10_000
			req.DeadlineHeight = 100 + confTarget
			req.MaxFeeRate = 5_000
			req.StartingFeeRate = fn.Some(
				chainfee.SatPerKWeight(1_000),
			)
			req.Immediate = true
			req.resumeFeeRate = 1_000
			req.resumeFee = 500
			req.resumeTx = wire.NewMsgTx(2)
			req.resumeTx.AddTxIn(&wire.TxIn{
				PreviousOutPoint: largeInput.OutPoint(),
			})
			req.resumeTx.AddTxOut(&wire.TxOut{
				Value:    99_500,
				PkScript: changePkScript.DeliveryAddress,
			})

			results := tp.Broadcast(req)
			initial := <-results
			require.Equal(t, TxPublished, initial.Event)
			require.Equal(
				t,
				req.resumeTx.TxHash(),
				initial.Tx.TxHash(),
			)

			var record *monitorRecord
			tp.records.ForEach(
				func(_ uint64, current *monitorRecord) error {
					record = current
					return nil
				},
			)
			require.NotNil(t, record)
			require.Equal(t, chainfee.SatPerKWeight(1_000),
				record.feeFunction.FeeRate())

			mocks.signer.On(
				"ComputeInputScript",
				mock.Anything,
				mock.Anything,
			).Return(&input.Script{}, nil).Twice()
			mocks.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(chain.ErrInsufficientFee).Once()
			mocks.wallet.On(
				"CheckMempoolAcceptance", mock.Anything,
			).Return(nil).Once()
			mocks.wallet.On(
				"PublishTransaction",
				mock.Anything,
				mock.Anything,
			).Return(nil).Once()

			// The first candidate is rejected. The accepted tx
			// remains the
			// monitor authority and no result is emitted.
			tp.wg.Add(1)
			tp.handleFeeBumpTx(record, 100)
			require.Equal(
				t,
				req.resumeTx.TxHash(),
				record.tx.TxHash(),
			)
			require.Greater(t, record.attemptedFeeRate.Load(),
				record.acceptedFeeRate.Load())
			select {
			case unexpected := <-results:
				require.FailNowf(
					t,
					"unexpected rejected result",
					"%v",
					unexpected,
				)
			default:
			}

			// The next block retries the terminal-rate candidate
			// without
			// advancing away from it.
			tp.wg.Add(1)
			tp.handleFeeBumpTx(record, 101)
			select {
			case replacement := <-results:
				require.Equal(t, TxReplaced, replacement.Event)
				require.Equal(t, req.resumeTx.TxHash(),
					replacement.ReplacedTx.TxHash())
				require.Greater(t, replacement.FeeRate,
					chainfee.SatPerKWeight(1_000))

			case <-time.After(time.Second):
				t.Fatal(
					"timeout waiting for terminal " +
						"replacement",
				)
			}
		})
	}
}

// TestResumeRejectedReplacementYieldsToTimeoutConflict verifies that a
// retained policy rejection cannot hide later positive timeout attribution at
// the terminal rate.
func TestResumeRejectedReplacementYieldsToTimeoutConflict(t *testing.T) {
	t.Parallel()

	wallet := &MockWallet{}
	signer := &input.MockInputSigner{}
	watcher := chainntnfs.NewMockMempoolWatcher()
	notifier := &strictMockNotifier{
		MockChainNotifier:  watcherNotifier(),
		MockMempoolWatcher: watcher,
	}
	t.Cleanup(func() {
		wallet.AssertExpectations(t)
		signer.AssertExpectations(t)
		watcher.AssertExpectations(t)
	})

	tp := NewTxPublisher(TxPublisherConfig{
		Signer:   signer,
		Wallet:   wallet,
		Notifier: notifier,
	})
	tp.currentHeight.Store(100)

	timeoutSeed := createTestInput(
		50_000, input.HtlcOfferedRemoteTimeout,
	)
	timeoutOutpoint := timeoutSeed.OutPoint()
	timeout := input.NewCsvInputWithCltv(
		&timeoutOutpoint, input.HtlcOfferedRemoteTimeout,
		timeoutSeed.SignDesc(), 1, 0, 10,
	)
	sibling := createTestInput(50_000, input.WitnessKeyHash)
	req := &BumpRequest{
		Inputs:          []input.Input{timeout, &sibling},
		Budget:          10_000,
		DeadlineHeight:  101,
		DeliveryAddress: changePkScript,
		MaxFeeRate:      5_000,
		StartingFeeRate: fn.Some(chainfee.SatPerKWeight(1_000)),
		Immediate:       true,
		resumeFeeRate:   1_000,
		resumeFee:       500,
	}
	req.resumeTx = wire.NewMsgTx(2)
	for _, inp := range req.Inputs {
		req.resumeTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: inp.OutPoint(),
		})
	}
	req.resumeTx.AddTxOut(&wire.TxOut{
		Value:    99_500,
		PkScript: changePkScript.DeliveryAddress,
	})

	results := tp.Broadcast(req)
	require.Equal(t, TxPublished, (<-results).Event)

	var record *monitorRecord
	tp.records.ForEach(func(_ uint64, current *monitorRecord) error {
		record = current
		return nil
	})
	require.NotNil(t, record)
	signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Return(&input.Script{}, nil).Once()
	signer.On(
		"SignOutputRaw", mock.Anything, mock.Anything,
	).Return(&ecdsa.Signature{}, nil).Once()
	wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(chain.ErrScriptVerifyFlag).Once()

	tp.wg.Add(1)
	tp.handleFeeBumpTx(record, 100)
	require.True(t, record.retainedReplacement.Load())
	require.Equal(t, req.resumeTx.TxHash(), record.tx.TxHash())

	competitor := wire.MsgTx{LockTime: 9}
	competitor.AddTxIn(&wire.TxIn{
		PreviousOutPoint: timeout.OutPoint(),
	})
	watcher.On(
		"LookupMempoolSpendsErr",
		[]wire.OutPoint{timeout.OutPoint()},
	).Return(map[wire.OutPoint]wire.MsgTx{
		timeout.OutPoint(): competitor,
	}, nil).Once()

	tp.wg.Add(1)
	tp.handleFeeBumpTx(record, 101)
	select {
	case result := <-results:
		require.Equal(t, TxFailed, result.Event)
		require.ErrorIs(t, result.Err, chain.ErrMempoolConflict)
		require.Equal(t, timeout.OutPoint(), *result.BadInput)
		require.Equal(t, req.resumeTx.TxHash(), result.Tx.TxHash())

	case <-time.After(time.Second):
		t.Fatal("timeout waiting for timeout conflict")
	}
}

// TestResumeOverlappingBlocksPreserveAttemptedRate verifies that a slow
// lower-rate publication serializes the next block's terminal attempt. A
// rejected terminal rate must remain distinct from the accepted lower rate.
func TestResumeOverlappingBlocksPreserveAttemptedRate(t *testing.T) {
	t.Parallel()

	tp, mocks := createTestPublisherNoAux(t)
	tp.currentHeight.Store(100)
	largeInput := createTestInput(100_000, input.WitnessKeyHash)
	req := &BumpRequest{
		Inputs:          []input.Input{&largeInput},
		Budget:          10_000,
		DeadlineHeight:  103,
		DeliveryAddress: changePkScript,
		MaxFeeRate:      5_000,
		StartingFeeRate: fn.Some(chainfee.SatPerKWeight(1_000)),
		Immediate:       true,
		resumeFeeRate:   1_000,
		resumeFee:       500,
	}
	req.resumeTx = wire.NewMsgTx(2)
	req.resumeTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: largeInput.OutPoint(),
	})
	req.resumeTx.AddTxOut(&wire.TxOut{
		Value:    99_500,
		PkScript: changePkScript.DeliveryAddress,
	})

	results := tp.Broadcast(req)
	require.Equal(t, TxPublished, (<-results).Event)
	var record *monitorRecord
	tp.records.ForEach(func(_ uint64, current *monitorRecord) error {
		record = current
		return nil
	})
	require.NotNil(t, record)

	var signCalls atomic.Int32
	mocks.signer.On(
		"ComputeInputScript", mock.Anything, mock.Anything,
	).Run(func(mock.Arguments) {
		signCalls.Add(1)
	}).Return(&input.Script{}, nil).Times(3)
	mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()
	mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(chain.ErrInsufficientFee).Once()
	mocks.wallet.On(
		"CheckMempoolAcceptance", mock.Anything,
	).Return(nil).Once()

	publishStarted := make(chan struct{})
	releasePublish := make(chan struct{})
	mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Run(func(mock.Arguments) {
		close(publishStarted)
		<-releasePublish
	}).Return(nil).Once()
	mocks.wallet.On(
		"PublishTransaction", mock.Anything, mock.Anything,
	).Return(nil).Once()

	// Hold the lower-rate wallet response while the next block queues a
	// terminal attempt for the same record.
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, 101)
	select {
	case <-publishStarted:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for lower-rate publication")
	}
	require.Equal(t, int32(1), signCalls.Load())
	lowerAttempt := record.attemptedFeeRate.Load()
	require.Greater(t, lowerAttempt, int64(1_000))
	require.Less(t, lowerAttempt, int64(5_000))

	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, 102)
	require.Never(t, func() bool {
		return signCalls.Load() > 1
	}, 100*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, lowerAttempt, record.attemptedFeeRate.Load())

	close(releasePublish)
	first := <-results
	require.Equal(t, TxReplaced, first.Event)
	require.Equal(t, chainfee.SatPerKWeight(lowerAttempt), first.FeeRate)
	tp.wg.Wait()
	require.Equal(t, lowerAttempt, record.acceptedFeeRate.Load())
	require.Equal(t, int64(5_000), record.attemptedFeeRate.Load())

	// The unpaid terminal rate remains eligible and succeeds on the next
	// retry without advancing the already exhausted curve.
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, 103)
	select {
	case terminal := <-results:
		require.Equal(t, TxReplaced, terminal.Event)
		require.Equal(t, chainfee.SatPerKWeight(5_000),
			terminal.FeeRate)

	case <-time.After(time.Second):
		t.Fatal("timeout waiting for terminal retry")
	}
}

// TestResumeQueuedBlockStopsAfterTerminalResult verifies that a callback
// waiting behind a terminal publication result cannot sign, publish, or
// resurrect the retired monitor record.
func TestResumeQueuedBlockStopsAfterTerminalResult(t *testing.T) {
	t.Parallel()

	tp, _ := createTestPublisherNoAux(t)
	tp.currentHeight.Store(100)
	largeInput := createTestInput(100_000, input.WitnessKeyHash)
	req := &BumpRequest{
		Inputs:          []input.Input{&largeInput},
		Budget:          10_000,
		DeadlineHeight:  103,
		DeliveryAddress: changePkScript,
		MaxFeeRate:      5_000,
		StartingFeeRate: fn.Some(chainfee.SatPerKWeight(1_000)),
		Immediate:       true,
		resumeFeeRate:   1_000,
		resumeFee:       500,
	}
	req.resumeTx = wire.NewMsgTx(2)
	req.resumeTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: largeInput.OutPoint(),
	})
	req.resumeTx.AddTxOut(&wire.TxOut{
		Value:    99_500,
		PkScript: changePkScript.DeliveryAddress,
	})

	results := tp.Broadcast(req)
	require.Equal(t, TxPublished, (<-results).Event)
	var record *monitorRecord
	tp.records.ForEach(func(_ uint64, current *monitorRecord) error {
		record = current
		return nil
	})
	require.NotNil(t, record)

	record.bumpMu.Lock()
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, 101)
	tp.handleResult(&BumpResult{
		Event:     TxFailed,
		Tx:        record.tx,
		Err:       errDummy,
		requestID: record.requestID,
	})
	record.bumpMu.Unlock()

	terminal := <-results
	require.Equal(t, TxFailed, terminal.Event)
	require.ErrorIs(t, terminal.Err, errDummy)
	tp.wg.Wait()
	require.True(t, record.retired.Load())
	_, monitored := tp.records.Load(record.requestID)
	_, subscribed := tp.subscriberChans.Load(record.requestID)
	require.False(t, monitored)
	require.False(t, subscribed)
}

// TestRemoveResult checks the records and subscriptions are removed when a tx
// is confirmed or failed.
func TestRemoveResult(t *testing.T) {
	t.Parallel()

	// Create a publisher using the mocks.
	tp, m := createTestPublisher(t)

	// Create a test bump request.
	req := createTestBumpRequest()

	// Create a test tx.
	tx := &wire.MsgTx{LockTime: 1}

	// Create a testing record and put it in the map.
	fee := btcutil.Amount(1000)

	op := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}
	utxoIndex := map[wire.OutPoint]int{
		op: 0,
	}

	// Create a test request ID counter.
	requestCounter := atomic.Uint64{}

	// Create a sweepTxCtx.
	sweepCtx := &sweepTxCtx{
		tx:                tx,
		fee:               fee,
		outpointToTxIndex: utxoIndex,
	}

	testCases := []struct {
		name        string
		setupRecord func() uint64
		result      *BumpResult
		removed     bool
	}{
		{
			// When the tx is confirmed, the records will be
			// removed.
			name: "remove on TxConfirmed",
			setupRecord: func() uint64 {
				rid := requestCounter.Add(1)

				// Create a test record.
				record := &monitorRecord{
					requestID:   rid,
					req:         req,
					feeFunction: m.feeFunc,
				}

				tp.updateRecord(record, sweepCtx)
				tp.records.Store(rid, record)
				tp.subscriberChans.Store(rid, nil)

				return rid
			},
			result: &BumpResult{
				Event: TxConfirmed,
				Tx:    tx,
			},
			removed: true,
		},
		{
			// When the tx is failed, the records will be removed.
			name: "remove on TxFailed",
			setupRecord: func() uint64 {
				rid := requestCounter.Add(1)

				// Create a test record.
				record := &monitorRecord{
					requestID:   rid,
					req:         req,
					feeFunction: m.feeFunc,
				}

				tp.updateRecord(record, sweepCtx)
				tp.records.Store(rid, record)
				tp.subscriberChans.Store(rid, nil)

				return rid
			},
			result: &BumpResult{
				Event: TxFailed,
				Err:   errDummy,
				Tx:    tx,
			},
			removed: true,
		},
		{
			// Noop when the tx is neither confirmed or failed.
			name: "noop when tx is not confirmed or failed",
			setupRecord: func() uint64 {
				rid := requestCounter.Add(1)

				// Create a test record.
				record := &monitorRecord{
					requestID:   rid,
					req:         req,
					feeFunction: m.feeFunc,
				}

				tp.updateRecord(record, sweepCtx)
				tp.records.Store(rid, record)
				tp.subscriberChans.Store(rid, nil)

				return rid
			},
			result: &BumpResult{
				Event: TxPublished,
				Tx:    tx,
			},
			removed: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			requestID := tc.setupRecord()

			// Attach the requestID from the setup.
			tc.result.requestID = requestID

			// Remove the result.
			tp.removeResult(tc.result)

			// Check if the record is removed.
			_, found := tp.records.Load(requestID)
			require.Equal(t, !tc.removed, found)

			_, found = tp.subscriberChans.Load(requestID)
			require.Equal(t, !tc.removed, found)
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
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, testHeight)

	// Check there's no result sent back.
	select {
	case <-time.After(time.Second):
	case result := <-subscriber:
		t.Fatalf("unexpected result received: %v", result)
	}

	// Mock the fee function to skip the bump.
	m.feeFunc.On("IncreaseFeeRate", mock.Anything).Return(false, nil).Once()

	// Call the method and expect no result received.
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, testHeight)

	// Check there's no result sent back.
	select {
	case <-time.After(time.Second):
	case result := <-subscriber:
		t.Fatalf("unexpected result received: %v", result)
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
	tp.wg.Add(1)
	go tp.handleFeeBumpTx(record, testHeight)

	select {
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subscriber to receive result")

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
