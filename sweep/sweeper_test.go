package sweep

import (
	"bytes"
	"crypto/rand"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/chainio"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	errDummy = errors.New("dummy error")

	testPubKey, _ = btcec.ParsePubKey([]byte{
		0x04, 0x11, 0xdb, 0x93, 0xe1, 0xdc, 0xdb, 0x8a,
		0x01, 0x6b, 0x49, 0x84, 0x0f, 0x8c, 0x53, 0xbc, 0x1e,
		0xb6, 0x8a, 0x38, 0x2e, 0x97, 0xb1, 0x48, 0x2e, 0xca,
		0xd7, 0xb1, 0x48, 0xa6, 0x90, 0x9a, 0x5c, 0xb2, 0xe0,
		0xea, 0xdd, 0xfb, 0x84, 0xcc, 0xf9, 0x74, 0x44, 0x64,
		0xf8, 0x2e, 0x16, 0x0b, 0xfa, 0x9b, 0x8b, 0x64, 0xf9,
		0xd4, 0xc0, 0x3f, 0x99, 0x9b, 0x86, 0x43, 0xf6, 0x56,
		0xb4, 0x12, 0xa3,
	})
)

type lockTrackingWallet struct {
	*MockWallet
	locked bool
}

type failSpendNotifier struct {
	*MockNotifier

	failOutpoint wire.OutPoint
	failErr      error
}

func (f *failSpendNotifier) RegisterSpendNtfn(outpoint *wire.OutPoint,
	pkScript []byte, heightHint uint32) (*chainntnfs.SpendEvent, error) {

	if *outpoint == f.failOutpoint {
		return nil, f.failErr
	}

	return f.MockNotifier.RegisterSpendNtfn(
		outpoint, pkScript, heightHint,
	)
}

func (w *lockTrackingWallet) WithCoinSelectLock(f func() error) error {
	w.locked = true
	defer func() {
		w.locked = false
	}()

	return f()
}

// createMockInput creates a mock input and saves it to the sweeper's inputs
// map. The created input has the specified state and a random outpoint. It
// will assert the method `OutPoint` is called at least once.
func createMockInput(t *testing.T, s *UtxoSweeper,
	state SweepState) *input.MockInput {

	inp := &input.MockInput{}
	t.Cleanup(func() {
		inp.AssertExpectations(t)
	})

	randBuf := make([]byte, lntypes.HashSize)
	_, err := rand.Read(randBuf)
	require.NoError(t, err, "internal error, cannot generate random bytes")

	randHash, err := chainhash.NewHash(randBuf)
	require.NoError(t, err)

	inp.On("OutPoint").Return(wire.OutPoint{
		Hash:  *randHash,
		Index: 0,
	})

	// We don't do branch switches based on the witness type here so we
	// just mock it.
	inp.On("WitnessType").Return(input.CommitmentTimeLock).Maybe()

	s.inputs[inp.OutPoint()] = &SweeperInput{
		Input: inp,
		state: state,
	}

	return inp
}

// TestMarkInputsPendingPublish checks that given a list of inputs with
// different states, only the non-terminal state will be marked as `Published`.
func TestMarkInputsPendingPublish(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{})

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create three inputs with different states.
	// - inputInit specifies a newly created input.
	// - inputPendingPublish specifies an input about to be published.
	// - inputTerminated specifies an input that's terminated.
	var (
		inputInit           = createMockInput(t, s, Init)
		inputPendingPublish = createMockInput(t, s, PendingPublish)
		inputTerminated     = createMockInput(t, s, Excluded)
	)

	// Mark the test inputs. We expect the non-exist input and the
	// inputTerminated to be skipped, and the rest to be marked as pending
	// publish.
	set.On("Inputs").Return([]input.Input{
		inputInit, inputPendingPublish, inputTerminated,
	})
	s.markInputsPendingPublish(set)

	// We expect unchanged number of pending inputs.
	require.Len(s.inputs, 3)

	// We expect the init input's state to become pending publish.
	require.Equal(PendingPublish, s.inputs[inputInit.OutPoint()].state)

	// We expect the pending-publish to stay unchanged.
	require.Equal(PendingPublish,
		s.inputs[inputPendingPublish.OutPoint()].state)

	// We expect the terminated to stay unchanged.
	require.Equal(Excluded, s.inputs[inputTerminated.OutPoint()].state)
}

// TestMarkInputsPublished checks that given a list of inputs with different
// states, only the state `PendingPublish` will be marked as `Published`.
func TestMarkInputsPublished(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a mock sweeper store.
	mockStore := NewMockSweeperStore()

	// Create a test TxRecord and a dummy error.
	dummyTR := &TxRecord{}
	dummyErr := errors.New("dummy error")

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: mockStore,
	})

	// Create two inputs with different states.
	// - inputInit specifies a newly created input.
	// - inputPendingPublish specifies an input about to be published.
	var (
		inputInit           = createMockInput(t, s, Init)
		inputPendingPublish = createMockInput(t, s, PendingPublish)
	)

	// First, check that when an error is returned from db, it's properly
	// returned here.
	mockStore.On("StoreTx", dummyTR).Return(dummyErr).Once()
	err := s.markInputsPublished(dummyTR, nil)
	require.ErrorIs(err, dummyErr)

	// We also expect the record has been marked as published.
	require.True(dummyTR.Published)

	// Then, check that the target input has will be correctly marked as
	// published.
	//
	// Mock the store to return nil
	mockStore.On("StoreTx", dummyTR).Return(nil).Once()

	// Mark the test inputs. We expect the non-exist input and the
	// inputInit to be skipped, and the final input to be marked as
	// published.
	set.On("Inputs").Return([]input.Input{inputInit, inputPendingPublish})

	err = s.markInputsPublished(dummyTR, set)
	require.NoError(err)

	// We expect unchanged number of pending inputs.
	require.Len(s.inputs, 2)

	// We expect the init input's state to stay unchanged.
	require.Equal(Init,
		s.inputs[inputInit.OutPoint()].state)

	// We expect the pending-publish input's is now marked as published.
	require.Equal(Published,
		s.inputs[inputPendingPublish.OutPoint()].state)

	// Assert mocked statements are executed as expected.
	mockStore.AssertExpectations(t)
}

// TestMarkInputsPublishFailed checks that given a list of inputs with
// different states, only the state `PendingPublish` and `Published` will be
// marked as `PublishFailed`.
func TestMarkInputsPublishFailed(t *testing.T) {
	t.Parallel()

	// Arrange all input states and an unchanged-set retry fee.
	require := require.New(t)

	// Create a mock sweeper store.
	mockStore := NewMockSweeperStore()

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: mockStore,
	})

	// Create inputs with different states.
	// - inputInit specifies a newly created input. When marking this as
	//   published, we should see an error log as this input hasn't been
	//   published yet.
	// - inputPendingPublish specifies an input about to be published.
	// - inputPublished specifies an input that's published.
	// - inputPublishFailed specifies an input that's failed to be
	//   published.
	// - inputSwept specifies an input that's swept.
	// - inputExcluded specifies an input that's excluded.
	// - inputFatal specifies an input that's fatal.
	var (
		inputInit           = createMockInput(t, s, Init)
		inputPendingPublish = createMockInput(t, s, PendingPublish)
		inputPublished      = createMockInput(t, s, Published)
		inputPublishFailed  = createMockInput(t, s, PublishFailed)
		inputSwept          = createMockInput(t, s, Swept)
		inputExcluded       = createMockInput(t, s, Excluded)
		inputFatal          = createMockInput(t, s, Fatal)
	)

	// Gather all inputs.
	set.On("Inputs").Return([]input.Input{
		inputInit, inputPendingPublish, inputPublished,
		inputPublishFailed, inputSwept, inputExcluded, inputFatal,
	}).Once()

	feeRate := chainfee.SatPerKWeight(1000)

	// Mark the test inputs. We expect the non-exist input and the
	// inputInit to be skipped, and the final input to be marked as
	// published.
	// Act by marking the published members for another attempt.
	s.markInputsPublishFailed(set, fn.Some(fn.Some(feeRate)), false)

	// We expect unchanged number of pending inputs.
	// Assert only eligible states change and membership remains intact.
	require.Len(s.inputs, 7)

	// We expect the init input's state to stay unchanged.
	pi := s.inputs[inputInit.OutPoint()]
	require.Equal(Init, pi.state)
	require.True(pi.params.StartingFeeRate.IsNone())

	// We expect the pending-publish input's is now marked as publish
	// failed.
	pi = s.inputs[inputPendingPublish.OutPoint()]
	require.Equal(PublishFailed, pi.state)
	require.Equal(feeRate, pi.params.StartingFeeRate.UnsafeFromSome())

	// We expect the published input's is now marked as publish failed.
	pi = s.inputs[inputPublished.OutPoint()]
	require.Equal(PublishFailed, pi.state)
	require.Equal(feeRate, pi.params.StartingFeeRate.UnsafeFromSome())

	// We expect the publish failed input to stay unchanged.
	pi = s.inputs[inputPublishFailed.OutPoint()]
	require.Equal(PublishFailed, pi.state)
	require.True(pi.params.StartingFeeRate.IsNone())

	// We expect the swept input to stay unchanged.
	pi = s.inputs[inputSwept.OutPoint()]
	require.Equal(Swept, pi.state)
	require.True(pi.params.StartingFeeRate.IsNone())

	// We expect the excluded input to stay unchanged.
	pi = s.inputs[inputExcluded.OutPoint()]
	require.Equal(Excluded, pi.state)
	require.True(pi.params.StartingFeeRate.IsNone())

	// We expect the fatal input to stay unchanged.
	pi = s.inputs[inputFatal.OutPoint()]
	require.Equal(Fatal, pi.state)
	require.True(pi.params.StartingFeeRate.IsNone())

	// Assert mocked statements are executed as expected.
	mockStore.AssertExpectations(t)
}

// TestMarkInputsSwept checks that given a list of inputs with different
// states, only the non-terminal state will be marked as `Swept`.
func TestMarkInputsSwept(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a mock input.
	mockInput := &input.MockInput{}
	defer mockInput.AssertExpectations(t)

	// Mock the `OutPoint` to return a dummy outpoint.
	mockInput.On("OutPoint").Return(wire.OutPoint{Hash: chainhash.Hash{1}})

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{})

	// Create three testing inputs.
	//
	// inputNotExist specifies an input that's not found in the sweeper's
	// `inputs` map.
	inputNotExist := &wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 1},
	}

	// inputInit specifies a newly created input.
	inputInit := &wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 2},
	}
	s.inputs[inputInit.PreviousOutPoint] = &SweeperInput{
		state: Init,
		Input: mockInput,
	}

	// inputPendingPublish specifies an input that's about to be published.
	inputPendingPublish := &wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 3},
	}
	s.inputs[inputPendingPublish.PreviousOutPoint] = &SweeperInput{
		state: PendingPublish,
		Input: mockInput,
	}

	// inputTerminated specifies an input that's terminated.
	inputTerminated := &wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 4},
	}
	s.inputs[inputTerminated.PreviousOutPoint] = &SweeperInput{
		state: Excluded,
		Input: mockInput,
	}

	tx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			inputNotExist, inputInit,
			inputPendingPublish, inputTerminated,
		},
	}

	// Mark the test inputs. We expect the inputTerminated to be skipped,
	// and the rest to be marked as swept.
	s.markInputsSwept(tx, true)

	// We expect unchanged number of pending inputs.
	require.Len(s.inputs, 3)

	// We expect the init input's state to become swept.
	require.Equal(Swept,
		s.inputs[inputInit.PreviousOutPoint].state)

	// We expect the pending-publish becomes swept.
	require.Equal(Swept,
		s.inputs[inputPendingPublish.PreviousOutPoint].state)

	// We expect the terminated to stay unchanged.
	require.Equal(Excluded,
		s.inputs[inputTerminated.PreviousOutPoint].state)
}

// TestMempoolLookup checks that the method `mempoolLookup` works as expected.
func TestMempoolLookup(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a test outpoint.
	op := wire.OutPoint{Index: 1}

	// Create a mock mempool watcher.
	mockMempool := chainntnfs.NewMockMempoolWatcher()
	defer mockMempool.AssertExpectations(t)

	// Create a test sweeper without a mempool.
	s := New(&UtxoSweeperConfig{})

	// Since we don't have a mempool, we expect the call to return a
	// fn.None indicating it's not found.
	tx := s.mempoolLookup(op)
	require.True(tx.IsNone())

	// Re-create the sweeper with the mocked mempool watcher.
	s = New(&UtxoSweeperConfig{
		Mempool: mockMempool,
	})

	// Mock the mempool watcher to return not found.
	mockMempool.On("LookupInputMempoolSpend", op).Return(
		fn.None[wire.MsgTx]()).Once()

	// We expect a fn.None tx to be returned.
	tx = s.mempoolLookup(op)
	require.True(tx.IsNone())

	// Mock the mempool to return a spending tx.
	dummyTx := wire.MsgTx{}
	mockMempool.On("LookupInputMempoolSpend", op).Return(
		fn.Some(dummyTx)).Once()

	// Calling the loopup again, we expect the dummyTx to be returned.
	tx = s.mempoolLookup(op)
	require.False(tx.IsNone())
	require.Equal(dummyTx, tx.UnsafeFromSome())
}

// TestUpdateSweeperInputs checks that the method `updateSweeperInputs` will
// properly update the inputs based on their states.
func TestUpdateSweeperInputs(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a test sweeper.
	s := New(nil)

	// Create mock inputs.
	inp1 := &input.MockInput{}
	defer inp1.AssertExpectations(t)
	inp2 := &input.MockInput{}
	defer inp2.AssertExpectations(t)
	inp3 := &input.MockInput{}
	defer inp3.AssertExpectations(t)

	// Create a list of inputs using all the states.
	//
	// Mock the input to have a locktime that's matured so it will be
	// returned.
	inp1.On("RequiredLockTime").Return(
		uint32(s.currentHeight), false).Once()
	inp1.On("BlocksToMaturity").Return(uint32(0)).Once()
	inp1.On("HeightHint").Return(uint32(s.currentHeight)).Once()
	input0 := &SweeperInput{state: Init, Input: inp1}

	// These inputs won't hit RequiredLockTime so we won't mock.
	input1 := &SweeperInput{state: PendingPublish, Input: inp1}
	input2 := &SweeperInput{state: Published, Input: inp1}

	// Mock the input to have a locktime that's matured so it will be
	// returned.
	inp1.On("RequiredLockTime").Return(
		uint32(s.currentHeight), false).Once()
	inp1.On("BlocksToMaturity").Return(uint32(0)).Once()
	inp1.On("HeightHint").Return(uint32(s.currentHeight)).Once()
	input3 := &SweeperInput{state: PublishFailed, Input: inp1}

	// These inputs won't hit RequiredLockTime so we won't mock.
	input4 := &SweeperInput{state: Swept, Input: inp1}
	input5 := &SweeperInput{state: Excluded, Input: inp1}
	input6 := &SweeperInput{state: Fatal, Input: inp1}

	// Mock the input to have a locktime in the future so it will NOT be
	// returned.
	inp2.On("RequiredLockTime").Return(
		uint32(s.currentHeight+1), true).Once()
	inp2.On("OutPoint").Return(wire.OutPoint{Index: 2}).Maybe()
	input7 := &SweeperInput{state: Init, Input: inp2}

	// Mock the input to have a CSV expiry in the future so it will NOT be
	// returned.
	inp3.On("RequiredLockTime").Return(
		uint32(s.currentHeight), false).Once()
	inp3.On("BlocksToMaturity").Return(uint32(2)).Once()
	inp3.On("HeightHint").Return(uint32(s.currentHeight)).Once()
	inp3.On("OutPoint").Return(wire.OutPoint{Index: 3}).Maybe()
	input8 := &SweeperInput{state: Init, Input: inp3}

	// Add the inputs to the sweeper. After the update, we should see the
	// terminated inputs being removed.
	s.inputs = map[wire.OutPoint]*SweeperInput{
		{Index: 0}: input0,
		{Index: 1}: input1,
		{Index: 2}: input2,
		{Index: 3}: input3,
		{Index: 4}: input4,
		{Index: 5}: input5,
		{Index: 6}: input6,
		{Index: 7}: input7,
		{Index: 8}: input8,
	}

	// We expect the inputs with `Swept`, `Excluded`, and `Failed` to be
	// removed.
	expectedInputs := map[wire.OutPoint]*SweeperInput{
		{Index: 0}: input0,
		{Index: 1}: input1,
		{Index: 2}: input2,
		{Index: 3}: input3,
		{Index: 7}: input7,
		{Index: 8}: input8,
	}

	// We expect only the inputs with `Init` and `PublishFailed` to be
	// returned.
	expectedReturn := map[wire.OutPoint]*SweeperInput{
		{Index: 0}: input0,
		{Index: 3}: input3,
	}

	// Update the sweeper inputs.
	inputs := s.updateSweeperInputs()

	// Assert the returned inputs are as expected.
	require.Equal(expectedReturn, inputs)

	// Assert the sweeper inputs are as expected.
	require.Equal(expectedInputs, s.inputs)
}

// TestDecideRBFInfo checks that the expected RBFInfo is returned based on
// whether this input can be found both in mempool and the sweeper store.
func TestDecideRBFInfo(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a test outpoint.
	op := wire.OutPoint{Index: 1}

	// Create a mock mempool watcher and a mock sweeper store.
	mockMempool := chainntnfs.NewMockMempoolWatcher()
	defer mockMempool.AssertExpectations(t)
	mockStore := NewMockSweeperStore()
	defer mockStore.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store:   mockStore,
		Mempool: mockMempool,
	})

	// First, mock the mempool to return false.
	mockMempool.On("LookupInputMempoolSpend", op).Return(
		fn.None[wire.MsgTx]()).Once()

	// Since the mempool lookup failed, we expect no RBFInfo.
	rbf := s.decideRBFInfo(op)
	require.True(rbf.IsNone())

	// Mock the mempool lookup to return a tx three times as we are calling
	// attachAvailableRBFInfo three times.
	tx := wire.MsgTx{}
	mockMempool.On("LookupInputMempoolSpend", op).Return(
		fn.Some(tx)).Times(3)

	// Mock the store to return an error saying the tx cannot be found.
	mockStore.On("GetTx", tx.TxHash()).Return(nil, ErrTxNotFound).Once()

	// The db lookup failed, we expect no RBFInfo.
	rbf = s.decideRBFInfo(op)
	require.True(rbf.IsNone())

	// Mock the store to return a db error.
	dummyErr := errors.New("dummy error")
	mockStore.On("GetTx", tx.TxHash()).Return(nil, dummyErr).Once()

	// The db lookup failed, we expect no RBFInfo.
	rbf = s.decideRBFInfo(op)
	require.True(rbf.IsNone())

	// Mock the store to return a record.
	tr := &TxRecord{
		Fee:     100,
		FeeRate: 100,
	}
	mockStore.On("GetTx", tx.TxHash()).Return(tr, nil).Once()

	// Call the method again.
	rbf = s.decideRBFInfo(op)

	// Assert that the RBF info is returned.
	rbfInfo := fn.Some(RBFInfo{
		Txid:    tx.TxHash(),
		Fee:     btcutil.Amount(tr.Fee),
		FeeRate: chainfee.SatPerKWeight(tr.FeeRate),
	})
	require.Equal(rbfInfo, rbf)
}

// TestMarkInputFatal checks that the input is marked as expected.
func TestMarkInputFailed(t *testing.T) {
	t.Parallel()

	// Create a mock input.
	mockInput := &input.MockInput{}
	defer mockInput.AssertExpectations(t)

	// Mock the `OutPoint` to return a dummy outpoint.
	mockInput.On("OutPoint").Return(wire.OutPoint{Hash: chainhash.Hash{1}})

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{})

	// Create a testing pending input.
	pi := &SweeperInput{
		state: Init,
		Input: mockInput,
	}

	// Call the method under test.
	s.markInputFatal(pi, nil, errors.New("dummy error"))

	// Assert the state is updated.
	require.Equal(t, Fatal, pi.state)
}

// TestCollectorContinuesAfterSpendRegistrationError verifies that one input's
// spend registration error doesn't stop the singleton sweeper collector.
func TestCollectorContinuesAfterSpendRegistrationError(t *testing.T) {
	t.Parallel()

	unrelated := createTestInput(10_000, input.WitnessKeyHash)
	failed := createTestInput(20_000, input.WitnessKeyHash)
	third := createTestInput(30_000, input.WitnessKeyHash)

	registerErr := errors.New("spend registration failed")
	notifier := &failSpendNotifier{
		MockNotifier: NewMockNotifier(t),
		failOutpoint: failed.OutPoint(),
		failErr:      registerErr,
	}

	estimator := &chainfee.MockEstimator{}
	estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Once()

	aggregator := &mockUtxoAggregator{}
	aggregator.On(
		"ClusterInputs", mock.MatchedBy(func(inputs InputsMap) bool {
			_, unrelatedPending := inputs[unrelated.OutPoint()]
			_, failedPending := inputs[failed.OutPoint()]

			return unrelatedPending && !failedPending
		}),
	).Return([]InputSet{}).Once()

	s := New(&UtxoSweeperConfig{
		Notifier:             notifier,
		FeeEstimator:         estimator,
		Aggregator:           aggregator,
		NoDeadlineConfTarget: uint32(DefaultDeadlineDelta),
	})
	require.NoError(t, s.Start(chainio.NewBeat(chainntnfs.BlockEpoch{
		Height: mockChainHeight,
	})))
	t.Cleanup(func() {
		require.NoError(t, s.Stop())
		estimator.AssertExpectations(t)
		aggregator.AssertExpectations(t)
	})

	_, err := s.SweepInput(&unrelated, Params{})
	require.NoError(t, err)

	failedResult, err := s.SweepInput(&failed, Params{})
	require.NoError(t, err)

	result, err := fn.RecvOrTimeout(failedResult, time.Second)
	require.NoError(t, err)
	require.ErrorIs(t, result.Err, registerErr)
	require.ErrorContains(t, result.Err, "wait for spend")

	blockResult := make(chan error, 1)
	go func() {
		blockResult <- s.ProcessBlock(chainio.NewBeat(
			chainntnfs.BlockEpoch{Height: mockChainHeight + 1},
		))
	}()

	err, recvErr := fn.RecvOrTimeout(blockResult, time.Second)
	require.NoError(t, recvErr)
	require.NoError(t, err)

	pending, err := s.PendingInputs()
	require.NoError(t, err)
	require.Contains(t, pending, unrelated.OutPoint())
	require.NotContains(t, pending, failed.OutPoint())

	_, err = s.SweepInput(&third, Params{})
	require.NoError(t, err)

	pending, err = s.PendingInputs()
	require.NoError(t, err)
	require.Contains(t, pending, unrelated.OutPoint())
	require.Contains(t, pending, third.OutPoint())
	require.NotContains(t, pending, failed.OutPoint())
}

// TestSweepPendingInputs checks that `sweepPendingInputs` correctly executes
// its workflow based on the returned values from the interfaces.
func TestSweepPendingInputs(t *testing.T) {
	t.Parallel()

	// Arrange clusters with and without wallet funding to exercise
	// selection.
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)

	aggregator := &mockUtxoAggregator{}
	defer aggregator.AssertExpectations(t)

	publisher := &MockBumper{}
	defer publisher.AssertExpectations(t)

	// The estimator reports a relay fee rate that differs from the one
	// cached at startup, so the test can check which one is used.
	const relayFeeRate = chainfee.SatPerKWeight(5_000)

	estimator := &chainfee.MockEstimator{}
	defer estimator.AssertExpectations(t)

	estimator.On("RelayFeePerKW").Return(relayFeeRate).Once()

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Wallet:       wallet,
		Aggregator:   aggregator,
		Publisher:    publisher,
		FeeEstimator: estimator,
		GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
			address := testPubKey.SerializeCompressed()
			desc := lnwallet.AddrWithKey{DeliveryAddress: address}

			return fn.Ok(desc)
		},
		MaxFeeRate:           DefaultMaxFeeRate,
		NoDeadlineConfTarget: uint32(DefaultDeadlineDelta),
	})

	// Set a current height to test the deadline override, and a stale
	// relay fee rate as if it was read at startup.
	s.currentHeight = testHeight
	s.relayFeeRate = chainfee.FeePerKwFloor

	// Create an input set that needs wallet inputs.
	setNeedWallet := &MockInputSet{}
	defer setNeedWallet.AssertExpectations(t)

	// Mock this set to ask for wallet input. Wallet inputs must be
	// selected against the relay fee rate read for this round, not the
	// one cached at startup.
	setNeedWallet.On("NeedWalletInput").Return(true).Once()
	setNeedWallet.On(
		"AddWalletInputs", wallet, relayFeeRate, s.excludedWalletInputs,
	).Return(nil).Once()

	// Mock the wallet to require the lock once.
	wallet.On("WithCoinSelectLock", mock.Anything).Return(nil).Once()

	// Create an input set that doesn't need wallet inputs.
	normalSet := &MockInputSet{}
	defer normalSet.AssertExpectations(t)

	normalSet.On("NeedWalletInput").Return(false).Once()

	// Mock the methods used in `sweep`. This is not important for this
	// unit test.
	setNeedWallet.On("Inputs").Return(nil).Times(2)
	setNeedWallet.On("DeadlineHeight").Return(testHeight).Once()
	setNeedWallet.On("Budget").Return(btcutil.Amount(1)).Once()
	setNeedWallet.On("StartingFeeRate").Return(
		fn.None[chainfee.SatPerKWeight]()).Once()
	setNeedWallet.On("Immediate").Return(false).Once()
	// Arrange one exclusive input in the ordinary set so publication must
	// carry its group even if a later attempt removes the tracked entry.
	group := uint64(7)
	anchor := createTestInput(10_000, input.WitnessKeyHash)
	s.inputs[anchor.OutPoint()] = &SweeperInput{
		Input: &anchor,
		params: Params{
			ExclusiveGroup: &group,
		},
	}
	normalSet.On("Inputs").Return([]input.Input{&anchor}).Times(2)
	normalSet.On("DeadlineHeight").Return(testHeight).Once()
	normalSet.On("Budget").Return(btcutil.Amount(1)).Once()
	normalSet.On("StartingFeeRate").Return(
		fn.None[chainfee.SatPerKWeight]()).Once()
	normalSet.On("Immediate").Return(false).Once()

	// Make pending inputs for testing. We don't need real values here as
	// the returned clusters are mocked.
	pis := make(InputsMap)

	// Mock the aggregator to return the mocked input sets.
	aggregator.On("ClusterInputs", pis).Return([]InputSet{
		setNeedWallet, normalSet,
	}).Once()

	// Arrange exact publication calls: ordinary requests have no group,
	// while the exclusive request preserves its original identity.
	publisher.On("Broadcast", mock.MatchedBy(func(req *BumpRequest) bool {
		return req.ExclusiveGroup == nil
	})).Return(nil).Once()
	publisher.On("Broadcast", mock.MatchedBy(func(req *BumpRequest) bool {
		return req.ExclusiveGroup != nil && *req.ExclusiveGroup == group
	})).Return(nil).Once()

	// Act by sweeping the clusters through their configured publisher.
	s.sweepPendingInputs(pis, nil)

	// Assert the publication and funding calls through fixture cleanup.
}

// TestSweepPendingInputsReservesWalletInputs checks that asynchronously
// published sets cannot select the same wallet input within one sweep round.
func TestSweepPendingInputsReservesWalletInputs(t *testing.T) {
	t.Parallel()

	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)
	aggregator := &mockUtxoAggregator{}
	defer aggregator.AssertExpectations(t)
	publisher := &MockBumper{}
	defer publisher.AssertExpectations(t)
	estimator := &chainfee.MockEstimator{}
	defer estimator.AssertExpectations(t)

	const relayFeeRate = chainfee.SatPerKWeight(5_000)
	estimator.On("RelayFeePerKW").Return(relayFeeRate).Twice()
	wallet.On("WithCoinSelectLock", mock.Anything).Return(nil).Twice()

	s := New(&UtxoSweeperConfig{
		Wallet:       wallet,
		Aggregator:   aggregator,
		Publisher:    publisher,
		FeeEstimator: estimator,
		GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
			address := testPubKey.SerializeCompressed()
			desc := lnwallet.AddrWithKey{DeliveryAddress: address}

			return fn.Ok(desc)
		},
		MaxFeeRate: DefaultMaxFeeRate,
	})

	firstWalletInput := wire.OutPoint{Hash: chainhash.Hash{1}}
	secondWalletInput := wire.OutPoint{Hash: chainhash.Hash{2}}
	first := &MockInputSet{walletInputs: []wire.OutPoint{firstWalletInput}}
	defer first.AssertExpectations(t)
	second :=
		&MockInputSet{walletInputs: []wire.OutPoint{secondWalletInput}}
	defer second.AssertExpectations(t)

	configureSet := func(set *MockInputSet) {
		set.On("NeedWalletInput").Return(true).Once()
		set.On("Inputs").Return(nil).Times(2)
		set.On("DeadlineHeight").Return(testHeight).Once()
		set.On("Budget").Return(btcutil.Amount(1)).Once()
		set.On("StartingFeeRate").Return(
			fn.None[chainfee.SatPerKWeight]()).Once()
		set.On("Immediate").Return(false).Once()
	}
	configureSet(first)
	configureSet(second)

	first.On(
		"AddWalletInputs", wallet, relayFeeRate,
		mock.MatchedBy(func(excluded fn.Set[wire.OutPoint]) bool {
			return excluded.IsEmpty()
		}),
	).Return(nil).Once()
	second.On(
		"AddWalletInputs", wallet, relayFeeRate,
		mock.MatchedBy(func(excluded fn.Set[wire.OutPoint]) bool {
			return excluded.Contains(firstWalletInput) &&
				!excluded.Contains(secondWalletInput)
		}),
	).Return(nil).Once()

	pis := make(InputsMap)
	aggregator.On("ClusterInputs", pis).Return([]InputSet{
		first, second,
	}).Once()
	publisher.On("Broadcast", mock.Anything).Return(nil).Twice()

	s.sweepPendingInputs(pis, nil)
}

// TestSweepPendingInputsExclusiveGroupWalletSharing checks that mutually
// exclusive input sets in the same ExclusiveGroup can share a single wallet
// UTXO within the same sweep round, while sets in different exclusive groups
// or non-exclusive sets remain isolated.
func TestSweepPendingInputsExclusiveGroupWalletSharing(t *testing.T) {
	t.Parallel()

	const (
		relayFeeRate = chainfee.FeePerKwFloor
		anchorBudget = btcutil.Amount(5_000)
	)

	makeAnchorSet := func(t *testing.T,
		group *uint64) *BudgetInputSet {

		inp := createTestInput(330, input.CommitmentAnchor)
		set, err := NewBudgetInputSet(
			[]SweeperInput{{
				Input: &inp,
				params: Params{
					Budget:         anchorBudget,
					ExclusiveGroup: group,
				},
			}},
			testHeight,
			fn.None[AuxSweeper](),
		)
		require.NoError(t, err)

		return set
	}

	makeUtxo := func(seed byte, value btcutil.Amount) *lnwallet.Utxo {
		return &lnwallet.Utxo{
			AddressType: lnwallet.WitnessPubKey,
			Value:       value,
			OutPoint: wire.OutPoint{
				Hash: chainhash.Hash{seed},
			},
		}
	}

	t.Run("same exclusive group shares single wallet utxo", func(
		t *testing.T) {

		wallet := &MockWallet{}
		defer wallet.AssertExpectations(t)
		aggregator := &mockUtxoAggregator{}
		defer aggregator.AssertExpectations(t)
		publisher := &MockBumper{}
		defer publisher.AssertExpectations(t)
		estimator := &chainfee.MockEstimator{}
		defer estimator.AssertExpectations(t)

		groupA := uint64(1)
		setA1 := makeAnchorSet(t, &groupA)
		setA2 := makeAnchorSet(t, &groupA)

		utxoA := makeUtxo(1, 100_000)
		utxos := []*lnwallet.Utxo{utxoA}

		estimator.On("RelayFeePerKW").Return(relayFeeRate).Twice()
		wallet.On("WithCoinSelectLock", mock.Anything).
			Return(nil).Twice()
		wallet.On(
			"ListUnspentWitnessFromDefaultAccount",
			int32(1), int32(math.MaxInt32),
		).Return(utxos, nil).Twice()

		s := New(&UtxoSweeperConfig{
			Wallet:       wallet,
			Aggregator:   aggregator,
			Publisher:    publisher,
			FeeEstimator: estimator,
			GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
				return fn.Ok(lnwallet.AddrWithKey{
					DeliveryAddress: testPubKey.
						SerializeCompressed(),
				})
			},
			MaxFeeRate: DefaultMaxFeeRate,
		})

		pis := make(InputsMap)
		aggregator.On("ClusterInputs", pis).Return([]InputSet{
			setA1, setA2,
		}).Once()
		publisher.On("Broadcast", mock.Anything).Return(nil).Twice()

		s.sweepPendingInputs(pis, nil)

		require.Equal(
			t, []wire.OutPoint{utxoA.OutPoint},
			setA1.WalletInputOutpoints(),
		)
		require.Equal(
			t, []wire.OutPoint{utxoA.OutPoint},
			setA2.WalletInputOutpoints(),
		)
	})

	t.Run("different groups and non-exclusive sets stay isolated", func(
		t *testing.T) {

		wallet := &MockWallet{}
		defer wallet.AssertExpectations(t)
		aggregator := &mockUtxoAggregator{}
		defer aggregator.AssertExpectations(t)
		publisher := &MockBumper{}
		defer publisher.AssertExpectations(t)
		estimator := &chainfee.MockEstimator{}
		defer estimator.AssertExpectations(t)

		groupA := uint64(1)
		groupB := uint64(2)
		setNonExclFirst := makeAnchorSet(t, nil)
		setA1 := makeAnchorSet(t, &groupA)
		setA2 := makeAnchorSet(t, &groupA)
		setB := makeAnchorSet(t, &groupB)
		setNonExclLast := makeAnchorSet(t, nil)

		// Descending values ensure deterministic value-density
		// selection order: utxo1 -> utxo2 -> utxo3 -> utxo4.
		utxo1 := makeUtxo(1, 100_000)
		utxo2 := makeUtxo(2, 90_000)
		utxo3 := makeUtxo(3, 80_000)
		utxo4 := makeUtxo(4, 70_000)
		utxos := []*lnwallet.Utxo{utxo1, utxo2, utxo3, utxo4}

		estimator.On("RelayFeePerKW").Return(relayFeeRate).Times(5)
		wallet.On("WithCoinSelectLock", mock.Anything).
			Return(nil).Times(5)
		wallet.On(
			"ListUnspentWitnessFromDefaultAccount",
			int32(1), int32(math.MaxInt32),
		).Return(utxos, nil).Times(5)

		s := New(&UtxoSweeperConfig{
			Wallet:       wallet,
			Aggregator:   aggregator,
			Publisher:    publisher,
			FeeEstimator: estimator,
			GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
				return fn.Ok(lnwallet.AddrWithKey{
					DeliveryAddress: testPubKey.
						SerializeCompressed(),
				})
			},
			MaxFeeRate: DefaultMaxFeeRate,
		})

		pis := make(InputsMap)
		aggregator.On("ClusterInputs", pis).Return([]InputSet{
			setNonExclFirst, setA1, setA2, setB, setNonExclLast,
		}).Once()
		publisher.On("Broadcast", mock.Anything).Return(nil).Times(5)

		s.sweepPendingInputs(pis, nil)

		// The first non-exclusive set reserves utxo1 for everyone.
		require.Equal(
			t, []wire.OutPoint{utxo1.OutPoint},
			setNonExclFirst.WalletInputOutpoints(),
		)

		// Both sets in groupA exclude utxo1 and share utxo2.
		require.Equal(
			t, []wire.OutPoint{utxo2.OutPoint},
			setA1.WalletInputOutpoints(),
		)
		require.Equal(
			t, []wire.OutPoint{utxo2.OutPoint},
			setA2.WalletInputOutpoints(),
		)

		// groupB excludes both utxo1 and utxo2 and selects utxo3.
		require.Equal(
			t, []wire.OutPoint{utxo3.OutPoint},
			setB.WalletInputOutpoints(),
		)

		// A later non-exclusive set excludes utxo1, utxo2, and utxo3,
		// selecting utxo4.
		require.Equal(
			t, []wire.OutPoint{utxo4.OutPoint},
			setNonExclLast.WalletInputOutpoints(),
		)
	})
}

// TestPublishedTimeoutRecovery checks that restart recovery scans timeout
// conflicts once, then reconstructs one complete accepted lineage.
func TestPublishedTimeoutRecovery(t *testing.T) {
	t.Parallel()

	badSeed := createTestInput(10_000, input.HtlcOfferedRemoteTimeout)
	badOutpoint := badSeed.OutPoint()
	bad := input.NewCsvInputWithCltv(
		&badOutpoint, input.HtlcOfferedRemoteTimeout,
		badSeed.SignDesc(), 1, 0, 10,
	)
	survivor := createTestInput(20_000, input.WitnessKeyHash)
	funder := wire.OutPoint{Hash: chainhash.Hash{33}, Index: 2}
	tracked := []wire.OutPoint{bad.OutPoint(), survivor.OutPoint()}

	makeSweepTx := func(lockTime uint32) *wire.MsgTx {
		tx := &wire.MsgTx{LockTime: lockTime}
		for _, outpoint := range append(
			append([]wire.OutPoint(nil), tracked...), funder,
		) {
			tx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
		}

		return tx
	}
	rootTx := makeSweepTx(1)
	tipTx := makeSweepTx(2)
	rootRecord := &TxRecord{
		Txid:         rootTx.TxHash(),
		FeeRate:      1_000,
		Fee:          500,
		Published:    true,
		WalletInputs: []wire.OutPoint{funder},
		Inputs:       tracked,
	}
	tipRecord := &TxRecord{
		Txid:            tipTx.TxHash(),
		FeeRate:         1_000,
		Fee:             500,
		Published:       true,
		WalletInputs:    []wire.OutPoint{funder},
		Inputs:          tracked,
		Replaces:        rootTx.TxHash(),
		DeliveryAddress: changePkScript.DeliveryAddress,
	}
	historicalRecord := &TxRecord{
		Txid:         chainhash.Hash{99},
		Published:    true,
		WalletInputs: []wire.OutPoint{{Hash: chainhash.Hash{98}}},
	}

	store := NewMockSweeperStore()
	watcher := chainntnfs.NewMockMempoolWatcher()
	t.Cleanup(func() {
		store.AssertExpectations(t)
		watcher.AssertExpectations(t)
	})

	store.On("ListSweeps").Return([]chainhash.Hash{
		rootTx.TxHash(), tipTx.TxHash(), historicalRecord.Txid,
	}, nil).Once()
	store.On("GetTx", rootTx.TxHash()).Return(rootRecord, nil).Once()
	store.On("GetTx", tipTx.TxHash()).Return(tipRecord, nil).Once()
	store.On("GetTx", historicalRecord.Txid).Return(
		historicalRecord, nil,
	).Once()

	competitor := wire.MsgTx{LockTime: 3}
	competitor.AddTxIn(&wire.TxIn{
		PreviousOutPoint: bad.OutPoint(),
	})
	watcher.On(
		"LookupMempoolSpendsErr", []wire.OutPoint{bad.OutPoint()},
	).Return(map[wire.OutPoint]wire.MsgTx{
		bad.OutPoint(): competitor,
	}, nil).Once()

	s := New(&UtxoSweeperConfig{
		Store:   store,
		Mempool: watcher,
	})
	current := InputsMap{
		bad.OutPoint(): {
			Input: bad,
			state: PublishFailed,
		},
		survivor.OutPoint(): {
			Input: &survivor,
			state: PublishFailed,
		},
	}

	recoveries := s.publishedTimeoutRecoveries(current, chainhash.Hash{})
	require.Len(t, recoveries, 1)
	recovery := recoveries[0]
	require.Equal(t, tipRecord, recovery.tip)
	require.False(t, recovery.atCeiling)
	require.Same(t, current[bad.OutPoint()],
		recovery.current[bad.OutPoint()])
	require.True(t, recovery.allowed.Equal(fn.NewSet(
		rootTx.TxHash(), tipTx.TxHash(),
	)))
}

func makeSecondLevelSuccessInput(t *testing.T,
	witness input.WitnessType) input.Input {

	t.Helper()

	seed := createTestInput(10_000, witness)
	signedTx := wire.NewMsgTx(2)
	signedTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: seed.OutPoint(),
	})
	signedTx.AddTxOut(&wire.TxOut{
		Value: 9_000, PkScript: []byte{0x51},
	})

	switch witness {
	case input.HtlcAcceptedSuccessSecondLevelInputConfirmed:
		legacy := input.MakeHtlcSecondLevelSuccessAnchorInput(
			signedTx, &input.SignDetails{}, lntypes.Preimage{1}, 0,
		)

		return &legacy

	case input.TaprootHtlcAcceptedLocalSuccess:
		taproot := input.MakeHtlcSecondLevelSuccessTaprootInput(
			signedTx, &input.SignDetails{}, lntypes.Preimage{1}, 0,
		)

		return &taproot

	default:
		require.FailNowf(
			t, "unexpected success witness type", "%v", witness,
		)

		return nil
	}
}

// TestPublishedSuccessRecovery checks that restart recovery reconstructs a
// wallet-funded accepted lineage for both second-level success variants.
func TestPublishedSuccessRecovery(t *testing.T) {
	const legacySuccess = input.HtlcAcceptedSuccessSecondLevelInputConfirmed
	t.Parallel()

	testCases := []struct {
		name    string
		witness input.WitnessType
	}{
		{
			name:    "legacy",
			witness: legacySuccess,
		},
		{
			name:    "taproot",
			witness: input.TaprootHtlcAcceptedLocalSuccess,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			success := makeSecondLevelSuccessInput(
				t, testCase.witness,
			)
			sibling := createTestInput(20_000, input.WitnessKeyHash)
			funder := wire.OutPoint{
				Hash: chainhash.Hash{35}, Index: 2,
			}
			tipTx := wire.NewMsgTx(2)
			for _, op := range []wire.OutPoint{
				success.OutPoint(), sibling.OutPoint(), funder,
			} {
				tipTx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
			}
			tipTx.AddTxOut(success.RequiredTxOut())
			tipRecord := &TxRecord{
				Txid:            tipTx.TxHash(),
				FeeRate:         1_000,
				Fee:             500,
				Published:       true,
				WalletInputs:    []wire.OutPoint{funder},
				DeliveryAddress: changePkScript.DeliveryAddress,
				Inputs: []wire.OutPoint{
					success.OutPoint(), sibling.OutPoint(),
				},
			}

			store := NewMockSweeperStore()
			watcher := chainntnfs.NewMockMempoolWatcher()
			t.Cleanup(func() {
				store.AssertExpectations(t)
				watcher.AssertExpectations(t)
			})
			store.On("ListSweeps").Return(
				[]chainhash.Hash{tipRecord.Txid}, nil,
			).Once()
			store.On("GetTx", tipRecord.Txid).Return(
				tipRecord, nil,
			).Once()

			competitor := wire.NewMsgTx(2)
			competitor.AddTxIn(&wire.TxIn{
				PreviousOutPoint: success.OutPoint(),
			})
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{success.OutPoint()},
			).Return(map[wire.OutPoint]wire.MsgTx{
				success.OutPoint(): *competitor,
			}, nil).Once()

			current := InputsMap{
				success.OutPoint(): {
					Input: success,
					state: PublishFailed,
				},
				sibling.OutPoint(): {
					Input: &sibling,
					state: PublishFailed,
				},
			}
			s := New(&UtxoSweeperConfig{
				Store: store, Mempool: watcher,
			})

			recoveries := s.publishedTimeoutRecoveries(
				current, chainhash.Hash{},
			)
			require.Len(t, recoveries, 1)
			require.Equal(t, tipRecord, recoveries[0].tip)
			require.True(t, recoveries[0].allowed.Equal(
				fn.NewSet(tipRecord.Txid),
			))
		})
	}
}

// TestPublishedTimeoutRecoveryRearmsAcceptedTip checks that a live handoff can
// rearm its exact accepted transaction after a transient competitor vanishes.
func TestPublishedTimeoutRecoveryRearmsAcceptedTip(t *testing.T) {
	t.Parallel()

	timeoutSeed := createTestInput(
		10_000, input.HtlcOfferedRemoteTimeout,
	)
	timeoutOutpoint := timeoutSeed.OutPoint()
	timeout := input.NewCsvInputWithCltv(
		&timeoutOutpoint, input.HtlcOfferedRemoteTimeout,
		timeoutSeed.SignDesc(), 1, 0, 10,
	)
	sibling := createTestInput(20_000, input.WitnessKeyHash)
	funder := wire.OutPoint{Hash: chainhash.Hash{34}, Index: 2}

	tipTx := wire.NewMsgTx(2)
	for _, outpoint := range []wire.OutPoint{
		timeout.OutPoint(), sibling.OutPoint(), funder,
	} {
		tipTx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
	}
	tipRecord := &TxRecord{
		Txid:            tipTx.TxHash(),
		FeeRate:         1_000,
		Fee:             500,
		Published:       true,
		WalletInputs:    []wire.OutPoint{funder},
		DeliveryAddress: changePkScript.DeliveryAddress,
		Inputs: []wire.OutPoint{
			timeout.OutPoint(), sibling.OutPoint(),
		},
	}

	store := NewMockSweeperStore()
	watcher := chainntnfs.NewMockMempoolWatcher()
	t.Cleanup(func() {
		store.AssertExpectations(t)
		watcher.AssertExpectations(t)
	})
	watcher.On(
		"LookupMempoolSpendsErr", []wire.OutPoint{timeout.OutPoint()},
	).Return(map[wire.OutPoint]wire.MsgTx{}, nil).Once()
	store.On("ListSweeps").Return(
		[]chainhash.Hash{tipTx.TxHash()}, nil,
	).Once()
	store.On("GetTx", tipTx.TxHash()).Return(tipRecord, nil).Once()

	current := InputsMap{
		timeout.OutPoint(): {
			Input: timeout,
			state: PublishFailed,
		},
		sibling.OutPoint(): {
			Input: &sibling,
			state: PublishFailed,
		},
	}
	s := New(&UtxoSweeperConfig{
		Store:   store,
		Mempool: watcher,
	})

	recoveries := s.publishedTimeoutRecoveries(
		current, tipTx.TxHash(),
	)
	require.Len(t, recoveries, 1)
	require.Equal(t, tipRecord, recoveries[0].tip)
	require.True(t, recoveries[0].atCeiling)
	require.True(t, recoveries[0].allowed.Equal(
		fn.NewSet(tipTx.TxHash()),
	))
}

// TestPublishedTimeoutRecoveryReconcilesIntent checks that an interrupted
// pre-publication child suppresses its parent only after strict backend
// evidence proves the child was accepted.
func TestPublishedTimeoutRecoveryReconcilesIntent(t *testing.T) {
	t.Parallel()

	timeoutSeed := createTestInput(
		10_000, input.HtlcOfferedRemoteTimeout,
	)
	timeoutOutpoint := timeoutSeed.OutPoint()
	timeout := input.NewCsvInputWithCltv(
		&timeoutOutpoint, input.HtlcOfferedRemoteTimeout,
		timeoutSeed.SignDesc(), 1, 0, 10,
	)
	sibling := createTestInput(20_000, input.WitnessKeyHash)
	funder := wire.OutPoint{Hash: chainhash.Hash{37}, Index: 2}
	makeTx := func(sequence uint32) *wire.MsgTx {
		tx := wire.NewMsgTx(2)
		tx.LockTime = 10
		for _, outpoint := range []wire.OutPoint{
			timeout.OutPoint(), sibling.OutPoint(), funder,
		} {
			tx.AddTxIn(&wire.TxIn{
				PreviousOutPoint: outpoint,
				Sequence:         sequence,
			})
		}
		if required := timeout.RequiredTxOut(); required != nil {
			tx.AddTxOut(required)
		}

		return tx
	}
	rootTx := makeTx(1)
	childTx := makeTx(2)
	tracked := []wire.OutPoint{
		timeout.OutPoint(), sibling.OutPoint(),
	}
	rootRecord := &TxRecord{
		Txid:            rootTx.TxHash(),
		FeeRate:         1_000,
		Fee:             500,
		Published:       true,
		WalletInputs:    []wire.OutPoint{funder},
		Inputs:          tracked,
		DeliveryAddress: changePkScript.DeliveryAddress,
	}
	childIntent := &TxRecord{
		Txid:            childTx.TxHash(),
		FeeRate:         1_000,
		Fee:             500,
		WalletInputs:    []wire.OutPoint{funder},
		Inputs:          tracked,
		Replaces:        rootTx.TxHash(),
		DeliveryAddress: changePkScript.DeliveryAddress,
	}
	current := InputsMap{
		timeout.OutPoint(): {Input: timeout},
		sibling.OutPoint(): {Input: &sibling},
	}

	testCases := []struct {
		name     string
		spender  *wire.MsgTx
		expected chainhash.Hash
	}{
		{
			name:     "unsubmitted child preserves parent",
			spender:  rootTx,
			expected: rootTx.TxHash(),
		},
		{
			name:     "accepted child suppresses parent",
			spender:  childTx,
			expected: childTx.TxHash(),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			store := NewMockSweeperStore()
			watcher := chainntnfs.NewMockMempoolWatcher()
			t.Cleanup(func() {
				store.AssertExpectations(t)
				watcher.AssertExpectations(t)
			})
			store.On("ListSweeps").Return([]chainhash.Hash{
				rootTx.TxHash(), childTx.TxHash(),
			}, nil).Once()
			store.On("GetTx", rootTx.TxHash()).Return(
				rootRecord, nil,
			).Once()
			store.On("GetTx", childTx.TxHash()).Return(
				childIntent, nil,
			).Once()
			timeoutSpends := make(map[wire.OutPoint]wire.MsgTx)
			if testCase.spender != nil {
				timeoutSpends[timeout.OutPoint()] =
					*testCase.spender
			}
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeout.OutPoint()},
			).Return(timeoutSpends, nil).Once()

			funderSpends := map[wire.OutPoint]wire.MsgTx{}
			if testCase.spender != nil {
				funderSpends[funder] = *testCase.spender
			}
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{funder},
			).Return(funderSpends, nil).Once()

			s := New(&UtxoSweeperConfig{
				Store: store, Mempool: watcher,
			})
			recoveries := s.publishedTimeoutRecoveries(
				current, chainhash.Hash{},
			)
			require.Len(t, recoveries, 1)
			require.Equal(t, testCase.expected,
				recoveries[0].tip.Txid)
		})
	}
}

// TestPublishedTimeoutRecoveryDisjointLineages checks that independent
// accepted batches can both recover after restart without authorizing an
// overlapping lineage.
func TestPublishedTimeoutRecoveryDisjointLineages(t *testing.T) {
	t.Parallel()

	makeTimeout := func(value int64, expiry uint32) *input.BaseInput {
		seed := createTestInput(value, input.HtlcOfferedRemoteTimeout)
		outpoint := seed.OutPoint()

		return input.NewCsvInputWithCltv(
			&outpoint, input.HtlcOfferedRemoteTimeout,
			seed.SignDesc(), 1, 0, expiry,
		)
	}

	timeoutOne := makeTimeout(10_000, 10)
	timeoutTwo := makeTimeout(11_000, 11)
	siblingOne := createTestInput(20_000, input.WitnessKeyHash)
	siblingTwo := createTestInput(21_000, input.WitnessKeyHash)
	funderOne := wire.OutPoint{Hash: chainhash.Hash{35}, Index: 1}
	funderTwo := wire.OutPoint{Hash: chainhash.Hash{36}, Index: 2}

	makeRecord := func(timeout, sibling wire.OutPoint,
		funder wire.OutPoint, lockTime uint32) *TxRecord {

		tx := &wire.MsgTx{LockTime: lockTime}
		for _, outpoint := range []wire.OutPoint{
			timeout, sibling, funder,
		} {
			tx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
		}

		return &TxRecord{
			Txid:            tx.TxHash(),
			FeeRate:         1_000,
			Fee:             500,
			Published:       true,
			WalletInputs:    []wire.OutPoint{funder},
			Inputs:          []wire.OutPoint{timeout, sibling},
			DeliveryAddress: changePkScript.DeliveryAddress,
		}
	}
	recordOne := makeRecord(
		timeoutOne.OutPoint(), siblingOne.OutPoint(), funderOne, 1,
	)
	recordTwo := makeRecord(
		timeoutTwo.OutPoint(), siblingTwo.OutPoint(), funderTwo, 2,
	)

	competitorOne := wire.MsgTx{LockTime: 3}
	competitorOne.AddTxIn(&wire.TxIn{
		PreviousOutPoint: timeoutOne.OutPoint(),
	})
	competitorTwo := wire.MsgTx{LockTime: 4}
	competitorTwo.AddTxIn(&wire.TxIn{
		PreviousOutPoint: timeoutTwo.OutPoint(),
	})
	current := InputsMap{
		timeoutOne.OutPoint(): {Input: timeoutOne},
		timeoutTwo.OutPoint(): {Input: timeoutTwo},
		siblingOne.OutPoint(): {Input: &siblingOne},
		siblingTwo.OutPoint(): {Input: &siblingTwo},
	}

	testCases := []struct {
		name      string
		preferred chainhash.Hash
		failFirst bool
		expected  fn.Set[chainhash.Hash]
	}{
		{
			name: "restart recovers both",
			expected: fn.NewSet(
				recordOne.Txid, recordTwo.Txid,
			),
		},
		{
			name:      "live handoff recovers one",
			preferred: recordTwo.Txid,
			expected:  fn.NewSet(recordTwo.Txid),
		},
		{
			name:      "ambiguous timeout isolates its lineage",
			failFirst: true,
			expected:  fn.NewSet(recordTwo.Txid),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			store := NewMockSweeperStore()
			watcher := chainntnfs.NewMockMempoolWatcher()
			t.Cleanup(func() {
				store.AssertExpectations(t)
				watcher.AssertExpectations(t)
			})
			firstSpends := map[wire.OutPoint]wire.MsgTx{
				timeoutOne.OutPoint(): competitorOne,
			}
			var firstErr error
			if testCase.failFirst {
				firstSpends = nil
				firstErr = errDummy
			}
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeoutOne.OutPoint()},
			).Return(firstSpends, firstErr).Once()
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{timeoutTwo.OutPoint()},
			).Return(map[wire.OutPoint]wire.MsgTx{
				timeoutTwo.OutPoint(): competitorTwo,
			}, nil).Once()
			store.On("ListSweeps").Return([]chainhash.Hash{
				recordOne.Txid, recordTwo.Txid,
			}, nil).Once()
			store.On("GetTx", recordOne.Txid).Return(
				recordOne, nil,
			).Once()
			store.On("GetTx", recordTwo.Txid).Return(
				recordTwo, nil,
			).Once()

			s := New(&UtxoSweeperConfig{
				Store:   store,
				Mempool: watcher,
			})
			recoveries := s.publishedTimeoutRecoveries(
				current, testCase.preferred,
			)
			got := fn.NewSet[chainhash.Hash]()
			for _, recovery := range recoveries {
				got.Add(recovery.tip.Txid)
			}
			require.True(t, got.Equal(testCase.expected))
		})
	}
}

// TestPublishedTimeoutRecoveryResumesSurvivorLineage verifies that restart
// restores an accepted survivor child after its only disputed timeout is no
// longer reoffered.
func TestPublishedTimeoutRecoveryResumesSurvivorLineage(t *testing.T) {
	t.Parallel()

	timeout := createTestInput(10_000, input.HtlcOfferedRemoteTimeout)
	survivor := createTestInput(20_000, input.WitnessKeyHash)
	funder := wire.OutPoint{Hash: chainhash.Hash{40}, Index: 1}
	root := &TxRecord{
		Txid:         chainhash.Hash{41},
		FeeRate:      1_000,
		Fee:          500,
		Published:    true,
		WalletInputs: []wire.OutPoint{funder},
		Inputs: []wire.OutPoint{
			timeout.OutPoint(), survivor.OutPoint(),
		},
		DeliveryAddress: changePkScript.DeliveryAddress,
	}
	tip := &TxRecord{
		Txid:            chainhash.Hash{42},
		FeeRate:         2_000,
		Fee:             700,
		Published:       true,
		WalletInputs:    []wire.OutPoint{funder},
		Inputs:          []wire.OutPoint{survivor.OutPoint()},
		Replaces:        root.Txid,
		DeliveryAddress: changePkScript.DeliveryAddress,
	}

	store := NewMockSweeperStore()
	watcher := chainntnfs.NewMockMempoolWatcher()
	t.Cleanup(func() {
		store.AssertExpectations(t)
		watcher.AssertExpectations(t)
	})
	store.On("ListSweeps").Return(
		[]chainhash.Hash{root.Txid, tip.Txid}, nil,
	).Once()
	store.On("GetTx", root.Txid).Return(root, nil).Once()
	store.On("GetTx", tip.Txid).Return(tip, nil).Once()

	s := New(&UtxoSweeperConfig{Store: store, Mempool: watcher})
	recoveries := s.publishedTimeoutRecoveries(InputsMap{
		survivor.OutPoint(): {Input: &survivor},
	}, chainhash.Hash{})
	require.Len(t, recoveries, 1)
	require.Equal(t, tip, recoveries[0].tip)
	require.True(t, recoveries[0].allowed.Equal(
		fn.NewSet(root.Txid, tip.Txid),
	))
}

// TestPublishedTimeoutRecoveryFailsClosed checks that legacy and ambiguous
// store state cannot authorize historical wallet-input reuse.
func TestPublishedTimeoutRecoveryFailsClosed(t *testing.T) {
	t.Parallel()

	badSeed := createTestInput(10_000, input.HtlcOfferedRemoteTimeout)
	badOutpoint := badSeed.OutPoint()
	bad := input.NewCsvInputWithCltv(
		&badOutpoint, input.HtlcOfferedRemoteTimeout,
		badSeed.SignDesc(), 1, 0, 10,
	)
	survivor := createTestInput(20_000, input.WitnessKeyHash)
	current := InputsMap{
		bad.OutPoint():      {Input: bad},
		survivor.OutPoint(): {Input: &survivor},
	}

	testCases := []struct {
		name    string
		records []*TxRecord
	}{
		{
			name: "legacy record",
			records: []*TxRecord{{
				Txid:      chainhash.Hash{1},
				Published: true,
				Inputs: []wire.OutPoint{
					bad.OutPoint(), survivor.OutPoint(),
				},
			}},
		},
		{
			name: "ambiguous tips",
			records: []*TxRecord{
				{
					Txid:      chainhash.Hash{2},
					Published: true,
					WalletInputs: []wire.OutPoint{
						{Index: 1},
					},
					Inputs: []wire.OutPoint{
						bad.OutPoint(),
						survivor.OutPoint(),
					},
				},
				{
					Txid:      chainhash.Hash{3},
					Published: true,
					WalletInputs: []wire.OutPoint{
						{Index: 2},
					},
					Inputs: []wire.OutPoint{
						bad.OutPoint(),
						survivor.OutPoint(),
					},
				},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			store := NewMockSweeperStore()
			watcher := chainntnfs.NewMockMempoolWatcher()
			t.Cleanup(func() {
				store.AssertExpectations(t)
				watcher.AssertExpectations(t)
			})
			competitor := wire.MsgTx{LockTime: 1}
			competitor.AddTxIn(&wire.TxIn{
				PreviousOutPoint: bad.OutPoint(),
			})
			watcher.On(
				"LookupMempoolSpendsErr",
				[]wire.OutPoint{bad.OutPoint()},
			).Return(map[wire.OutPoint]wire.MsgTx{
				bad.OutPoint(): competitor,
			}, nil).Once()

			hashes := make([]chainhash.Hash,
				0, len(testCase.records))
			for _, record := range testCase.records {
				hashes = append(hashes, record.Txid)
				store.On("GetTx", record.Txid).Return(
					record, nil,
				).Once()
			}
			store.On("ListSweeps").Return(hashes, nil).Once()

			s := New(&UtxoSweeperConfig{
				Store:   store,
				Mempool: watcher,
			})
			recoveries := s.publishedTimeoutRecoveries(
				current, chainhash.Hash{},
			)
			require.Empty(t, recoveries)
		})
	}
}

// TestInputSetMatchesRecord checks that exact transaction rearming rejects a
// partially reoffered tracked set or a reduced wallet-funder set.
func TestInputSetMatchesRecord(t *testing.T) {
	t.Parallel()

	trackedOne := createTestInput(10_000, input.WitnessKeyHash)
	trackedTwo := createTestInput(20_000, input.WitnessKeyHash)
	funder := createTestInput(30_000, input.WitnessKeyHash)
	newPending := func(inp input.Input) *SweeperInput {
		return &SweeperInput{Input: inp}
	}
	record := &TxRecord{
		Inputs: []wire.OutPoint{
			trackedOne.OutPoint(), trackedTwo.OutPoint(),
		},
		WalletInputs: []wire.OutPoint{funder.OutPoint()},
	}

	testCases := []struct {
		name     string
		inputs   []*SweeperInput
		funders  []wire.OutPoint
		expected bool
	}{
		{
			name: "exact",
			inputs: []*SweeperInput{
				newPending(&trackedOne),
				newPending(&trackedTwo),
				newPending(&funder),
			},
			funders:  []wire.OutPoint{funder.OutPoint()},
			expected: true,
		},
		{
			name: "missing tracked input",
			inputs: []*SweeperInput{
				newPending(&trackedOne), newPending(&funder),
			},
			funders: []wire.OutPoint{funder.OutPoint()},
		},
		{
			name: "missing funder",
			inputs: []*SweeperInput{
				newPending(&trackedOne),
				newPending(&trackedTwo),
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			set := &BudgetInputSet{
				inputs:       testCase.inputs,
				walletInputs: testCase.funders,
			}
			require.Equal(t, testCase.expected,
				inputSetMatchesRecord(set, record))
		})
	}
}

// TestWalletFunderSpenders verifies that recovery permits missing historical
// predecessors and a retained successor intent, but rejects an unrelated live
// wallet spender.
func TestWalletFunderSpenders(t *testing.T) {
	t.Parallel()

	tracked := wire.OutPoint{Hash: chainhash.Hash{61}, Index: 1}
	funder := wire.OutPoint{Hash: chainhash.Hash{62}, Index: 2}
	makeTx := func(sequence uint32) *wire.MsgTx {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: tracked, Sequence: sequence,
		})
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: funder, Sequence: sequence,
		})

		return tx
	}
	parentTx := makeTx(1)
	childTx := makeTx(2)
	otherTx := makeTx(3)
	parent := &TxRecord{
		Txid: parentTx.TxHash(), Inputs: []wire.OutPoint{tracked},
		WalletInputs: []wire.OutPoint{funder},
	}
	child := &TxRecord{
		Txid: childTx.TxHash(), Inputs: []wire.OutPoint{tracked},
		WalletInputs: []wire.OutPoint{funder}, Replaces: parent.Txid,
	}
	detail := func(tx *wire.MsgTx) *lnwallet.TransactionDetail {
		var raw bytes.Buffer
		require.NoError(t, tx.Serialize(&raw))

		return &lnwallet.TransactionDetail{
			Hash: tx.TxHash(), RawTx: raw.Bytes(),
		}
	}

	testCases := []struct {
		name     string
		tip      *TxRecord
		lineage  map[chainhash.Hash]*TxRecord
		details  []*lnwallet.TransactionDetail
		expected fn.Set[chainhash.Hash]
		err      bool
	}{
		{
			name: "historical predecessor absent",
			tip:  child,
			lineage: map[chainhash.Hash]*TxRecord{
				parent.Txid: parent, child.Txid: child,
			},
			details: []*lnwallet.TransactionDetail{detail(
				childTx)},
			expected: fn.NewSet(child.Txid),
		},
		{
			name: "successor intent retained",
			tip:  parent,
			lineage: map[chainhash.Hash]*TxRecord{
				parent.Txid: parent, child.Txid: child,
			},
			details: []*lnwallet.TransactionDetail{
				detail(parentTx), detail(childTx),
			},
			expected: fn.NewSet(parent.Txid, child.Txid),
		},
		{
			name: "unrelated spender",
			tip:  parent,
			lineage: map[chainhash.Hash]*TxRecord{
				parent.Txid: parent,
			},
			details: []*lnwallet.TransactionDetail{
				detail(parentTx), detail(otherTx),
			},
			err: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recovery := &timeoutRecovery{
				tip:           testCase.tip,
				walletLineage: testCase.lineage,
			}
			spenders, err := walletFunderSpenders(
				testCase.details, recovery,
			)
			if testCase.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, spenders[funder].Equal(
				testCase.expected),
			)
		})
	}
}

// TestPublishHealthyHTLCSubset checks that recovery revalidates authority under
// the coin-selection lock, removes disputed success inputs, and records the
// accepted aggregate as the immediate survivor's parent.
func TestPublishHealthyHTLCSubset(t *testing.T) {
	t.Parallel()

	walletMock := &MockWallet{}
	wallet := &lockTrackingWallet{MockWallet: walletMock}
	watcher := chainntnfs.NewMockMempoolWatcher()
	aggregator := &mockUtxoAggregator{}
	publisher := &MockBumper{}
	estimator := &chainfee.MockEstimator{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
		watcher.AssertExpectations(t)
		aggregator.AssertExpectations(t)
		publisher.AssertExpectations(t)
		estimator.AssertExpectations(t)
	})

	makeTimeout := func(value int64, expiry uint32) input.Input {
		seed := createTestInput(value, input.HtlcOfferedRemoteTimeout)
		outpoint := seed.OutPoint()
		return input.NewCsvInputWithCltv(
			&outpoint, input.HtlcOfferedRemoteTimeout,
			seed.SignDesc(), 1, 0, expiry,
		)
	}
	badOne := makeSecondLevelSuccessInput(
		t,
		input.HtlcAcceptedSuccessSecondLevelInputConfirmed,
	)
	badTwo := makeSecondLevelSuccessInput(
		t, input.TaprootHtlcAcceptedLocalSuccess,
	)
	survivor := makeTimeout(10_000, 12)
	funder := wire.OutPoint{Hash: chainhash.Hash{44}, Index: 2}

	newPending := func(inp input.Input) *SweeperInput {
		return &SweeperInput{
			Input: inp,
			state: PublishFailed,
			params: Params{
				Budget:         15_000,
				DeadlineHeight: fn.Some(int32(200)),
			},
			DeadlineHeight: 200,
		}
	}
	badOnePending := newPending(badOne)
	badTwoPending := newPending(badTwo)
	survivorPending := newPending(survivor)
	current := InputsMap{
		badOne.OutPoint():   badOnePending,
		badTwo.OutPoint():   badTwoPending,
		survivor.OutPoint(): survivorPending,
	}
	survivors := InputsMap{survivor.OutPoint(): survivorPending}
	set := &BudgetInputSet{
		inputs: []*SweeperInput{
			survivorPending,
		},
		deadlineHeight: 200,
	}
	aggregator.On("ClusterInputs", survivors).Return([]InputSet{set}).Once()

	tipTx := wire.NewMsgTx(2)
	for _, outpoint := range []wire.OutPoint{
		badOne.OutPoint(), badTwo.OutPoint(),
		survivor.OutPoint(), funder,
	} {
		tipTx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
	}
	tipTx.AddTxOut(badOne.RequiredTxOut())
	tipTx.AddTxOut(badTwo.RequiredTxOut())
	tipRecord := &TxRecord{
		Txid:         tipTx.TxHash(),
		Published:    true,
		WalletInputs: []wire.OutPoint{funder},
		Inputs: []wire.OutPoint{
			badOne.OutPoint(), badTwo.OutPoint(),
			survivor.OutPoint(),
		},
	}
	recovery := &timeoutRecovery{
		tip:     tipRecord,
		allowed: fn.NewSet(tipTx.TxHash()),
		current: current,
	}
	recovery.walletLineage = map[chainhash.Hash]*TxRecord{
		tipRecord.Txid: tipRecord,
	}

	badOneSpend := wire.NewMsgTx(2)
	badOneSpend.LockTime = 1
	badOneSpend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: badOne.OutPoint(),
	})
	badTwoSpend := wire.NewMsgTx(2)
	badTwoSpend.LockTime = 1
	badTwoSpend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: badTwo.OutPoint(),
	})
	watcher.On(
		"LookupMempoolSpendsErr", mock.MatchedBy(
			func(outpoints []wire.OutPoint) bool {
				return fn.NewSet(outpoints...).Equal(fn.NewSet(
					funder, badOne.OutPoint(),
					badTwo.OutPoint(), survivor.OutPoint(),
				))
			},
		),
	).Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(map[wire.OutPoint]wire.MsgTx{
		badOne.OutPoint(): *badOneSpend,
		badTwo.OutPoint(): *badTwoSpend,
	}, nil).Once()

	walletMock.On("LockedOutpoints").Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(nil).Once()
	walletMock.On("ListLeasedOutputs").Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(nil, nil).Once()
	var tipRaw bytes.Buffer
	require.NoError(t, tipTx.Serialize(&tipRaw))
	walletMock.On(
		"ListTransactionDetails", int32(-1), int32(-1), "",
		uint32(0), uint32(0),
	).Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return([]*lnwallet.TransactionDetail{{
		Hash: tipTx.TxHash(), RawTx: tipRaw.Bytes(),
	}}, uint64(0), uint64(0), nil).Once()
	walletMock.On("FetchOutpointInfo", mock.MatchedBy(
		func(outpoint *wire.OutPoint) bool {
			return outpoint != nil && *outpoint == funder
		},
	)).Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(&lnwallet.Utxo{
		AddressType:   lnwallet.WitnessPubKey,
		Value:         30_000,
		Confirmations: 6,
		PkScript: append(
			[]byte{0x00, 0x14}, make([]byte, 20)...,
		),
		OutPoint: funder,
	}, nil).Once()
	walletMock.On("FetchTx", tipTx.TxHash()).Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(tipTx, nil).Once()

	estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Once()
	resultChan := make(chan *BumpResult, 1)
	publisher.On("Broadcast", mock.MatchedBy(func(req *BumpRequest) bool {
		inputs := fn.NewSet[wire.OutPoint]()
		for _, inp := range req.Inputs {
			inputs.Add(inp.OutPoint())
		}

		return req.Immediate && inputs.Equal(fn.NewSet(
			survivor.OutPoint(), funder,
		))
	})).Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(resultChan).Once()

	s := New(&UtxoSweeperConfig{
		Wallet:       wallet,
		Mempool:      watcher,
		Aggregator:   aggregator,
		Publisher:    publisher,
		FeeEstimator: estimator,
		GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
			return fn.Ok(changePkScript)
		},
		MaxFeeRate: DefaultMaxFeeRate,
	})
	for outpoint, pending := range current {
		s.inputs[outpoint] = pending
	}

	err := s.publishTimeoutRecovery(
		recovery, fn.NewSet[wire.OutPoint](),
	)
	require.NoError(t, err)
	require.False(t, wallet.locked)
	require.Equal(t, PublishFailed, badOnePending.state)
	require.Equal(t, PublishFailed, badTwoPending.state)
	require.Equal(t, PendingPublish, survivorPending.state)

	child := wire.NewMsgTx(2)
	child.AddTxIn(&wire.TxIn{PreviousOutPoint: survivor.OutPoint()})
	child.AddTxIn(&wire.TxIn{PreviousOutPoint: funder})
	store := NewMockSweeperStore()
	store.On("StoreTx", mock.MatchedBy(func(record *TxRecord) bool {
		return record.Txid == child.TxHash() && record.Published &&
			record.Replaces == tipTx.TxHash() &&
			len(record.Inputs) == 1 &&
			record.Inputs[0] == survivor.OutPoint() &&
			len(record.WalletInputs) == 1 &&
			record.WalletInputs[0] == funder
	})).Return(nil).Once()
	t.Cleanup(func() { store.AssertExpectations(t) })
	s.cfg.Store = store
	resultChan <- &BumpResult{
		Event: TxPublished,
		Tx:    child,
	}
	select {
	case resp := <-s.bumpRespChan:
		require.NoError(t, s.handleBumpEvent(resp))
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for survivor publication")
	}
	close(s.quit)
	s.wg.Wait()
	require.Equal(t, Published, survivorPending.state)
}

// TestPublishTimeoutRecoveryRearmsAcceptedTip checks that recovery republishes
// the full accepted set when a transient competitor is no longer present.
func TestPublishTimeoutRecoveryRearmsAcceptedTip(t *testing.T) {
	t.Parallel()

	walletMock := &MockWallet{}
	wallet := &lockTrackingWallet{MockWallet: walletMock}
	watcher := chainntnfs.NewMockMempoolWatcher()
	aggregator := &mockUtxoAggregator{}
	estimator := &chainfee.MockEstimator{}
	store := NewMockSweeperStore()
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
		watcher.AssertExpectations(t)
		aggregator.AssertExpectations(t)
		estimator.AssertExpectations(t)
		store.AssertExpectations(t)
	})

	timeoutSeed := createTestInput(
		10_000, input.HtlcOfferedRemoteTimeout,
	)
	timeoutOutpoint := timeoutSeed.OutPoint()
	timeout := input.NewCsvInputWithCltv(
		&timeoutOutpoint, input.HtlcOfferedRemoteTimeout,
		timeoutSeed.SignDesc(), 1, 0, 10,
	)
	sibling := createTestInput(20_000, input.WitnessKeyHash)
	funder := wire.OutPoint{Hash: chainhash.Hash{45}, Index: 2}
	newPending := func(inp input.Input) *SweeperInput {
		return &SweeperInput{
			Input: inp,
			state: PublishFailed,
			params: Params{
				Budget:         40_000,
				DeadlineHeight: fn.Some(int32(200)),
			},
			DeadlineHeight: 200,
		}
	}
	timeoutPending := newPending(timeout)
	siblingPending := newPending(&sibling)
	current := InputsMap{
		timeout.OutPoint(): timeoutPending,
		sibling.OutPoint(): siblingPending,
	}
	set := &BudgetInputSet{
		inputs: []*SweeperInput{
			timeoutPending, siblingPending,
		},
		deadlineHeight: 200,
	}
	aggregator.On("ClusterInputs", current).Return(
		[]InputSet{set},
	).Once()

	tipTx := wire.NewMsgTx(2)
	for _, outpoint := range []wire.OutPoint{
		timeout.OutPoint(), sibling.OutPoint(), funder,
	} {
		tipTx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
	}
	tipTx.AddTxOut(&wire.TxOut{
		Value: 20_000, PkScript: changePkScript.DeliveryAddress,
	})
	childTx := tipTx.Copy()
	childTx.TxIn[0].Sequence = 1
	childRecord := &TxRecord{
		Txid:            childTx.TxHash(),
		WalletInputs:    []wire.OutPoint{funder},
		DeliveryAddress: changePkScript.DeliveryAddress,
		Inputs: []wire.OutPoint{
			timeout.OutPoint(), sibling.OutPoint(),
		},
		Replaces: tipTx.TxHash(),
	}
	recovery := &timeoutRecovery{
		tip: &TxRecord{
			Txid:            tipTx.TxHash(),
			FeeRate:         1_000,
			Fee:             500,
			Published:       true,
			WalletInputs:    []wire.OutPoint{funder},
			DeliveryAddress: changePkScript.DeliveryAddress,
			Inputs: []wire.OutPoint{
				timeout.OutPoint(), sibling.OutPoint(),
			},
		},
		allowed:   fn.NewSet(tipTx.TxHash()),
		current:   current,
		atCeiling: true,
	}
	recovery.walletLineage = map[chainhash.Hash]*TxRecord{
		recovery.tip.Txid: recovery.tip,
		childRecord.Txid:  childRecord,
	}

	watcher.On(
		"LookupMempoolSpendsErr", mock.MatchedBy(
			func(outpoints []wire.OutPoint) bool {
				return fn.NewSet(outpoints...).Equal(fn.NewSet(
					funder, timeout.OutPoint(),
				))
			},
		),
	).Run(func(mock.Arguments) {
		require.True(t, wallet.locked)
	}).Return(map[wire.OutPoint]wire.MsgTx{
		funder: *tipTx,
	}, nil).Once()
	walletMock.On("LockedOutpoints").Return(nil).Once()
	walletMock.On("ListLeasedOutputs").Return(nil, nil).Once()
	var tipRaw bytes.Buffer
	require.NoError(t, tipTx.Serialize(&tipRaw))
	var childRaw bytes.Buffer
	require.NoError(t, childTx.Serialize(&childRaw))
	walletMock.On(
		"ListTransactionDetails", int32(-1), int32(-1), "",
		uint32(0), uint32(0),
	).Return([]*lnwallet.TransactionDetail{
		{Hash: tipTx.TxHash(), RawTx: tipRaw.Bytes()},
		{Hash: childTx.TxHash(), RawTx: childRaw.Bytes()},
	}, uint64(0), uint64(0), nil).Once()
	walletMock.On("FetchOutpointInfo", mock.MatchedBy(
		func(outpoint *wire.OutPoint) bool {
			return outpoint != nil && *outpoint == funder
		},
	)).Return(&lnwallet.Utxo{
		AddressType:   lnwallet.WitnessPubKey,
		Value:         30_000,
		Confirmations: 6,
		PkScript: append(
			[]byte{0x00, 0x14}, make([]byte, 20)...,
		),
		OutPoint: funder,
	}, nil).Once()
	walletMock.On("FetchTx", tipTx.TxHash()).Return(tipTx, nil).Once()
	walletMock.On(
		"ListUnspentWitnessFromDefaultAccount",
		int32(1), int32(math.MaxInt32),
	).Return([]*lnwallet.Utxo{{
		AddressType: lnwallet.WitnessPubKey,
		Value:       100_000,
		OutPoint: wire.OutPoint{
			Hash: chainhash.Hash{46}, Index: 3,
		},
	}}, nil).Maybe()
	estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Once()
	store.On("StoreTx", mock.MatchedBy(func(record *TxRecord) bool {
		return record.Txid == tipTx.TxHash() && record.Published &&
			record.Replaces == recovery.tip.Replaces &&
			record.FeeRate == recovery.tip.FeeRate &&
			record.Fee == recovery.tip.Fee &&
			fn.NewSet(record.Inputs...).Equal(
				fn.NewSet(recovery.tip.Inputs...),
			) && fn.NewSet(record.WalletInputs...).Equal(
			fn.NewSet(recovery.tip.WalletInputs...),
		) && bytes.Equal(
			record.DeliveryAddress,
			recovery.tip.DeliveryAddress,
		) && record.AuxSweeper == recovery.tip.AuxSweeper
	})).Return(nil).Once()

	publisher := NewTxPublisher(TxPublisherConfig{Wallet: wallet})

	s := New(&UtxoSweeperConfig{
		Wallet:       wallet,
		Mempool:      watcher,
		Aggregator:   aggregator,
		Publisher:    publisher,
		FeeEstimator: estimator,
		Store:        store,
		GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
			t.Fatal("accepted transaction resume derived a new " +
				"script")
			return fn.Err[lnwallet.AddrWithKey](errDummy)
		},
		MaxFeeRate: DefaultMaxFeeRate,
	})
	for outpoint, pending := range current {
		s.inputs[outpoint] = pending
	}

	err := s.publishTimeoutRecovery(
		recovery, fn.NewSet[wire.OutPoint](),
	)
	require.NoError(t, err)
	walletMock.AssertNotCalled(
		t, "ListUnspentWitnessFromDefaultAccount", int32(1),
		int32(math.MaxInt32),
	)
	require.False(t, wallet.locked)
	require.Equal(t, PendingPublish, timeoutPending.state)
	require.Equal(t, PendingPublish, siblingPending.state)

	monitored := make([]*monitorRecord, 0, 1)
	publisher.records.ForEach(func(_ uint64, record *monitorRecord) error {
		monitored = append(monitored, record)
		return nil
	})
	require.Len(t, monitored, 1)
	require.Equal(t, tipTx.TxHash(), monitored[0].tx.TxHash())
	require.Equal(t, chainfee.SatPerKWeight(1_000),
		monitored[0].feeFunction.FeeRate())
	increased, err := monitored[0].feeFunction.Increment()
	require.False(t, increased)
	require.ErrorIs(t, err, ErrMaxPosition)

	select {
	case resp := <-s.bumpRespChan:
		require.Equal(t, recovery.tip, resp.resumeRecord)
		require.NoError(t, s.handleBumpEvent(resp))
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for accepted transaction resume")
	}
	require.Equal(t, Published, timeoutPending.state)
	require.Equal(t, Published, siblingPending.state)
	close(s.quit)
	s.wg.Wait()
}

// TestPublishTimeoutRecoveryFailsClosed checks that a recovery never reuses a
// historical wallet input when any current authority check is inconclusive.
func TestPublishTimeoutRecoveryFailsClosed(t *testing.T) {
	t.Parallel()

	type recoveryCase struct {
		name            string
		lookupErr       error
		locked          bool
		leased          bool
		confirmations   int64
		walletCoSpender bool
		funderSpent     bool
	}
	testCases := []recoveryCase{
		{name: "strict lookup error", lookupErr: errDummy},
		{name: "transient wallet lock", locked: true, confirmations: 6},
		{name: "durable wallet lease", leased: true, confirmations: 6},
		{name: "unconfirmed funder"},
		{name: "wallet co-spender", confirmations: 6,
			walletCoSpender: true},
		{name: "evicted funder still spent", funderSpent: true},
	}

	run := func(t *testing.T, testCase recoveryCase) {
		t.Parallel()

		walletMock := &MockWallet{}
		wallet := &lockTrackingWallet{MockWallet: walletMock}
		watcher := chainntnfs.NewMockMempoolWatcher()
		aggregator := &mockUtxoAggregator{}
		estimator := &chainfee.MockEstimator{}
		t.Cleanup(func() {
			walletMock.AssertExpectations(t)
			watcher.AssertExpectations(t)
			aggregator.AssertExpectations(t)
			estimator.AssertExpectations(t)
		})

		badSeed := createTestInput(
			10_000, input.HtlcOfferedRemoteTimeout,
		)
		badOutpoint := badSeed.OutPoint()
		bad := input.NewCsvInputWithCltv(
			&badOutpoint, input.HtlcOfferedRemoteTimeout,
			badSeed.SignDesc(), 1, 0, 10,
		)
		survivor := createTestInput(10_000, input.WitnessKeyHash)
		funder := wire.OutPoint{Hash: chainhash.Hash{55}, Index: 2}
		badPending := &SweeperInput{Input: bad, state: PublishFailed}
		survivorPending := &SweeperInput{
			Input: &survivor,
			state: PublishFailed,
			params: Params{
				Budget:         15_000,
				DeadlineHeight: fn.Some(int32(200)),
			},
			DeadlineHeight: 200,
		}
		current := InputsMap{
			bad.OutPoint():      badPending,
			survivor.OutPoint(): survivorPending,
		}

		tipTx := wire.NewMsgTx(2)
		for _, outpoint := range []wire.OutPoint{
			bad.OutPoint(), survivor.OutPoint(), funder,
		} {
			tipTx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
		}
		recovery := &timeoutRecovery{
			tip: &TxRecord{
				Txid:         tipTx.TxHash(),
				Published:    true,
				WalletInputs: []wire.OutPoint{funder},
				Inputs: []wire.OutPoint{
					bad.OutPoint(), survivor.OutPoint(),
				},
			},
			allowed: fn.NewSet(tipTx.TxHash()),
			current: current,
		}
		recovery.walletLineage = map[chainhash.Hash]*TxRecord{
			recovery.tip.Txid: recovery.tip,
		}

		competitor := wire.NewMsgTx(2)
		competitor.LockTime = 1
		competitor.AddTxIn(&wire.TxIn{
			PreviousOutPoint: bad.OutPoint(),
		})
		spends := map[wire.OutPoint]wire.MsgTx{
			bad.OutPoint(): *competitor,
		}
		if testCase.funderSpent {
			spends[funder] = *tipTx
		}
		if testCase.lookupErr != nil {
			spends = nil
		}
		watcher.On(
			"LookupMempoolSpendsErr", mock.Anything,
		).Return(spends, testCase.lookupErr).Once()
		estimator.On("RelayFeePerKW").Return(
			chainfee.FeePerKwFloor,
		).Once()

		if testCase.lookupErr == nil {
			survivors := InputsMap{
				survivor.OutPoint(): survivorPending,
			}
			set := &BudgetInputSet{
				inputs: []*SweeperInput{
					survivorPending,
				},
				deadlineHeight: 200,
			}
			aggregator.On("ClusterInputs", survivors).Return(
				[]InputSet{set},
			).Once()

			var locked []*wire.OutPoint
			if testCase.locked {
				locked = []*wire.OutPoint{&funder}
			}
			walletMock.On("LockedOutpoints").Return(locked).Once()
			var leases []*base.ListLeasedOutputResult
			if testCase.leased {
				leases = []*base.ListLeasedOutputResult{{
					LockedOutput: &wtxmgr.LockedOutput{
						Outpoint: funder,
					},
				}}
			}
			walletMock.On("ListLeasedOutputs").Return(
				leases, nil,
			).Once()

			var tipRaw bytes.Buffer
			require.NoError(t, tipTx.Serialize(&tipRaw))
			details := []*lnwallet.TransactionDetail{{
				Hash: tipTx.TxHash(), RawTx: tipRaw.Bytes(),
			}}
			if testCase.walletCoSpender {
				extra := wire.NewMsgTx(2)
				extra.AddTxIn(&wire.TxIn{
					PreviousOutPoint: funder,
				})
				var extraRaw bytes.Buffer
				require.NoError(t, extra.Serialize(&extraRaw))
				details = append(details,
					&lnwallet.TransactionDetail{
						Hash:  extra.TxHash(),
						RawTx: extraRaw.Bytes(),
					},
				)
			}
			walletMock.On(
				"ListTransactionDetails", int32(-1), int32(-1),
				"", uint32(0), uint32(0),
			).Return(details, uint64(0), uint64(0), nil).Once()

			if !testCase.locked && !testCase.leased &&
				!testCase.walletCoSpender &&
				!testCase.funderSpent {

				walletMock.On(
					"FetchOutpointInfo", mock.Anything,
				).Return(&lnwallet.Utxo{
					AddressType:   lnwallet.WitnessPubKey,
					Value:         30_000,
					Confirmations: testCase.confirmations,
					OutPoint:      funder,
				}, nil).Once()
			}
		}

		s := New(&UtxoSweeperConfig{
			Wallet:       wallet,
			Mempool:      watcher,
			Aggregator:   aggregator,
			FeeEstimator: estimator,
		})
		err := s.publishTimeoutRecovery(
			recovery, fn.NewSet[wire.OutPoint](),
		)
		require.Error(t, err)
		require.False(t, wallet.locked)
		require.Equal(t, PublishFailed, survivorPending.state)
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			run(t, testCase)
		})
	}
}

// TestHandleBumpEventTxFailed checks that the sweeper correctly handles the
// case where the bump event tx fails to be published.
func TestHandleBumpEventTxFailed(t *testing.T) {
	t.Parallel()

	// Arrange a failed batch whose tracked members have existing rates.

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{})

	// inputNotExist specifies an input that's not found in the sweeper's
	// `pendingInputs` map.
	inputNotExist := &input.MockInput{}
	defer inputNotExist.AssertExpectations(t)
	inputNotExist.On("OutPoint").Return(wire.OutPoint{Index: 0}).Once()
	opNotExist := inputNotExist.OutPoint()

	// Create three mock inputs.
	var (
		input1 = createMockInput(t, s, PendingPublish)
		input2 = createMockInput(t, s, PendingPublish)
		input3 = createMockInput(t, s, PendingPublish)
	)

	op1 := input1.OutPoint()
	op2 := input2.OutPoint()
	op3 := input3.OutPoint()
	oldFeeRate := fn.Some(chainfee.SatPerKWeight(99))
	s.inputs[op1].params.StartingFeeRate = oldFeeRate
	s.inputs[op3].params.StartingFeeRate = oldFeeRate

	// Construct the initial state for the sweeper.
	set.On("Inputs").Return([]input.Input{input1, input2, input3}).Once()

	// Create a testing tx that spends the first two inputs.
	tx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op1},
			{PreviousOutPoint: op2},
			{PreviousOutPoint: opNotExist},
		},
	}

	// Create a testing bump result.
	br := &BumpResult{
		Tx:    tx,
		Event: TxFailed,
		Err:   errDummy,
	}

	// Create a testing bump response.
	resp := &bumpResp{
		result: br,
		set:    set,
	}

	// Call the method under test.
	// Act by delivering the failure through the normal event handler.
	err := s.handleBumpEvent(resp)
	// Assert every tracked member is retryable at the supplied rate.
	require.NoError(t, err)

	// Assert the states of the first two inputs are updated.
	require.Equal(t, PublishFailed, s.inputs[op1].state)
	require.Equal(t, PublishFailed, s.inputs[op2].state)

	// Assert the state of the third input.
	//
	// NOTE: Although the tx doesn't spend it, we still mark this input as
	// failed as we are treating the input set as the single source of
	// truth.
	require.Equal(t, PublishFailed, s.inputs[op3].state)

	// Assert the non-existing input is not added to the pending inputs.
	require.NotContains(t, s.inputs, opNotExist)
}

// TestHandleBumpEventTxFailedBadInputs checks that diagnosed bad inputs are
// marked fatal while the rest of the set is retried.
func TestHandleBumpEventTxFailedBadInputs(t *testing.T) {
	t.Parallel()

	// Arrange three tracked pending inputs and a result identifying only
	// the second input as permanently rejected.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{})

	var (
		input1 = createMockInput(t, s, PendingPublish)
		input2 = createMockInput(t, s, PendingPublish)
		input3 = createMockInput(t, s, PendingPublish)
	)

	op1 := input1.OutPoint()
	op2 := input2.OutPoint()
	op3 := input3.OutPoint()

	// Keep a viable caller rate on one survivor and leave the other
	// unset, so changed membership cannot erase either preference.
	s.inputs[op1].params.Budget = 5000
	s.inputs[op1].params.StartingFeeRate = fn.Some(
		chainfee.SatPerKWeight(2000),
	)

	set.On("Inputs").Return([]input.Input{input1, input2, input3}).Times(2)

	br := &BumpResult{
		Event:    TxFailed,
		Err:      errDummy,
		BadInput: &op2,
	}

	// Act by delivering the publisher attribution to the sweeper consumer.
	err := s.handleBumpEvent(&bumpResp{
		result: br,
		set:    set,
	})

	// Assert that only proven rejection terminates or quarantines an input
	// and survivors remain retryable without the rejected aggregate fee.
	require.NoError(t, err)
	require.Equal(t, PublishFailed, s.inputs[op1].state)
	require.Equal(t, Fatal, s.inputs[op2].state)
	require.Equal(t, PublishFailed, s.inputs[op3].state)
	require.Equal(t, fn.Some(chainfee.SatPerKWeight(2000)),
		s.inputs[op1].params.StartingFeeRate)
	require.True(t, s.inputs[op3].params.StartingFeeRate.IsNone())
}

// TestHandleBumpEventTxFailedWalletInput checks that a diagnosed wallet input
// is quarantined while tracked inputs remain retryable.
func TestHandleBumpEventTxFailedWalletInput(t *testing.T) {
	t.Parallel()

	// Arrange a tracked survivor and an untracked wallet input rejected by
	// script evidence, so permanent wallet quarantine is tested separately
	// from per-input starting-rate preservation.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{})
	trackedInput := createMockInput(t, s, PendingPublish)
	trackedOp := trackedInput.OutPoint()

	walletInput := &input.MockInput{}
	defer walletInput.AssertExpectations(t)
	walletOp := wire.OutPoint{Hash: chainhash.Hash{9}, Index: 1}
	walletInput.On("OutPoint").Return(walletOp).Times(2)
	walletInput.On("WitnessType").Return(input.WitnessKeyHash).Times(2)

	set.On("Inputs").Return([]input.Input{
		trackedInput, walletInput,
	}).Times(2)
	result := &BumpResult{
		Event:    TxFailed,
		Err:      errDummy,
		BadInput: &walletOp,
	}

	// Act by delivering the publisher attribution to the sweeper consumer.
	err := s.handleBumpEvent(&bumpResp{result: result, set: set})

	// Assert that only proven rejection terminates or quarantines an input
	// and survivors remain retryable without the rejected aggregate fee.
	require.NoError(t, err)
	require.Equal(t, PublishFailed, s.inputs[trackedOp].state)
	require.True(t, s.inputs[trackedOp].params.StartingFeeRate.IsNone())
	require.True(t, s.excludedWalletInputs.Contains(walletOp))
	require.NotContains(t, s.inputs, walletOp)
}

// TestHandleBumpEventTxFailedConflict checks that tracked conflicts remain
// retryable while only the current batch's healthy siblings are republished.
func TestHandleBumpEventTxFailedConflict(t *testing.T) {
	t.Parallel()

	// Arrange the tracked conflict plus an earlier isolated conflict.
	// Only this batch's healthy siblings may enter the immediate retry;
	// the previous conflict must wait for a normal block retry.
	aggregator := &mockUtxoAggregator{}
	defer aggregator.AssertExpectations(t)
	publisher := &MockBumper{}
	defer publisher.AssertExpectations(t)
	s := New(&UtxoSweeperConfig{
		Aggregator: aggregator,
		Publisher:  publisher,
	})
	s.currentOutputScript = fn.Some(lnwallet.AddrWithKey{})
	t.Cleanup(func() {
		close(s.quit)
		s.wg.Wait()
	})
	set := &MockInputSet{}
	defer set.AssertExpectations(t)
	in1 := createMockInput(t, s, PendingPublish)
	bad := createMockInput(t, s, PendingPublish)
	in2 := createMockInput(t, s, PendingPublish)
	all := []input.Input{in1, bad, in2}
	set.On("Inputs").Return(all).Times(2)
	badOp := bad.OutPoint()
	// An earlier conflict remains pending but is not a
	// member of the current publisher result's input set.
	tracked := []*input.MockInput{in1, bad, in2}
	prior := createMockInput(t, s, PublishFailed)
	tracked = append(tracked, prior)
	listeners := make([]chan Result, 0, len(s.inputs))
	for _, inp := range tracked {
		pi := s.inputs[inp.OutPoint()]
		listener := make(chan Result, 1)
		pi.listeners = []chan Result{listener}
		listeners = append(listeners, listener)
		inp.On("RequiredLockTime").Return(
			uint32(0), false,
		).Once()
		inp.On("BlocksToMaturity").Return(
			uint32(0),
		).Once()
		inp.On("HeightHint").Return(uint32(0)).Once()
	}
	good := []*SweeperInput{
		s.inputs[in1.OutPoint()],
		s.inputs[in2.OutPoint()],
	}
	for _, inp := range []*input.MockInput{in1, in2} {
		inp.On("RequiredTxOut").Return(
			(*wire.TxOut)(nil),
		).Twice()
		inp.On("SignDesc").Return(&input.SignDescriptor{
			Output: &wire.TxOut{Value: 10_000},
		}).Twice()
	}
	remaining := &BudgetInputSet{inputs: good}
	matchesInputs := func(inputs InputsMap) bool {
		return len(inputs) == 2 && inputs[badOp] == nil
	}
	aggregator.On(
		"ClusterInputs", mock.MatchedBy(matchesInputs),
	).Return([]InputSet{remaining}).Once()
	matchesRequest := func(req *BumpRequest) bool {
		if len(req.Inputs) != 2 {
			return false
		}
		actual := fn.NewSet(
			req.Inputs[0].OutPoint(),
			req.Inputs[1].OutPoint(),
		)

		return actual.Equal(fn.NewSet(
			in1.OutPoint(),
			in2.OutPoint(),
		))
	}
	publisher.On(
		"Broadcast", mock.MatchedBy(matchesRequest),
	).Return(make(chan *BumpResult)).Once()

	// Act by applying an attributed transient conflict
	// through the real resubmission path, including a fresh
	// publish request.
	err := s.handleBumpEvent(&bumpResp{
		set: set,
		result: &BumpResult{
			Event:    TxFailed,
			Err:      chain.ErrMempoolConflict,
			BadInput: &badOp,
		},
	})

	// Assert that valid siblings progress and conflict
	// listeners stay open, with no sweeper-lifetime
	// exclusion left after selection.
	require.NoError(t, err)
	require.False(t, s.excludedWalletInputs.Contains(badOp))
	require.Equal(
		t, PublishFailed, s.inputs[badOp].state,
	)
	for _, pi := range good {
		require.Equal(t, PendingPublish, pi.state)
	}
	require.Equal(
		t, PublishFailed, s.inputs[prior.OutPoint()].state,
	)
	for _, listener := range listeners {
		require.Empty(t, listener)
	}
}

// TestWalletConflictRetries checks that asynchronous funder conflicts cannot
// alternate forever, and that normal block retries can reuse those funders.
func TestWalletConflictRetries(t *testing.T) {
	t.Parallel()

	// Arrange both outcomes for the same A/B/C selection sequence: healthy
	// C publishes, or an unattributed failure returns to normal block
	// retry.
	testCases := []struct {
		name       string
		blockRetry bool
	}{
		{
			name: "healthy funder publishes",
		},
		{
			name:       "normal block retry reuses funders",
			blockRetry: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// Arrange real wallet funding for a tracked input whose
			// budget exceeds its value. The largest UTXO is
			// permanently quarantined; A/B conflict and C is
			// healthy.
			wallet := &MockWallet{}
			defer wallet.AssertExpectations(t)
			aggregator := &mockUtxoAggregator{}
			defer aggregator.AssertExpectations(t)
			publisher := &MockBumper{}
			defer publisher.AssertExpectations(t)
			store := &MockSweeperStore{}
			defer store.AssertExpectations(t)
			// Each continuation reads relay policy before
			// selecting the next wallet funder.
			estimator := &chainfee.MockEstimator{}
			defer estimator.AssertExpectations(t)
			s := New(&UtxoSweeperConfig{
				Wallet:       wallet,
				FeeEstimator: estimator,
				Aggregator:   aggregator,
				Publisher:    publisher,
				Store:        store,
			})
			s.currentOutputScript = fn.Some(lnwallet.AddrWithKey{})
			t.Cleanup(func() {
				require.NoError(t, s.Stop())
			})
			pi := &SweeperInput{
				Input: createP2WKHInput(330),
				state: PendingPublish,
				params: Params{
					Budget: 1000,
				},
			}
			s.inputs[pi.OutPoint()] = pi
			listener := make(chan Result, 1)
			pi.listeners = []chan Result{listener}
			utxos := make([]*lnwallet.Utxo, 4)
			for i := range utxos {
				value := btcutil.Amount(2000 * (len(utxos) - i))
				// Keep wallet hashes outside the input
				// fixture's counter so they cannot collide.
				hash := chainhash.Hash{31: byte(i + 100)}
				utxos[i] = &lnwallet.Utxo{
					AddressType: lnwallet.WitnessPubKey,
					Value:       value,
					OutPoint: wire.OutPoint{
						Hash: hash,
					},
				}
			}
			s.excludedWalletInputs.Add(utxos[0].OutPoint)
			original := &BudgetInputSet{
				inputs: []*SweeperInput{pi},
			}
			require.NoError(t, original.addWalletInput(utxos[1]))
			funders := []int{2, 3}
			if testCase.blockRetry {
				funders = append(funders, 1)
			} else {
				store.On(
					"StoreTx", mock.Anything,
				).Return(nil).Once()
			}
			estimator.On("RelayFeePerKW").Return(
				chainfee.FeePerKwFloor,
			).Times(len(funders))
			wallet.On(
				"WithCoinSelectLock", mock.Anything,
			).Return(nil).Times(len(funders))
			wallet.On(
				"ListUnspentWitnessFromDefaultAccount",
				int32(1), int32(math.MaxInt32),
			).Return(utxos, nil).Times(len(funders))
			channels := make([]chan *BumpResult, 0, len(funders))
			for _, funder := range funders {
				set := &BudgetInputSet{
					inputs: []*SweeperInput{pi},
				}
				aggregator.On("ClusterInputs", s.inputs).Return(
					[]InputSet{set},
				).Once()
				op := utxos[funder].OutPoint
				tracked := pi.OutPoint()
				matchesRequest := func(req *BumpRequest) bool {
					if len(req.Inputs) != 2 {
						return false
					}
					first := req.Inputs[0].OutPoint()

					return first == tracked &&
						req.Inputs[1].OutPoint() == op
				}
				resultChan := make(chan *BumpResult, 1)
				channels = append(channels, resultChan)
				publisher.On(
					"Broadcast",
					mock.MatchedBy(matchesRequest),
				).Return(resultChan).Once()
			}

			// Act through the consumer, then the real asynchronous
			// monitor: A's failure selects B, and B's later failure
			// must select C even after the first handler returned.
			badA := utxos[1].OutPoint
			require.NoError(t, s.handleBumpEvent(&bumpResp{
				set: original,
				result: &BumpResult{
					Event:    TxFailed,
					Err:      chain.ErrMempoolConflict,
					BadInput: &badA,
				},
			}))
			badB := utxos[2].OutPoint
			channels[0] <- &BumpResult{
				Event:    TxFailed,
				Err:      chain.ErrMempoolConflict,
				BadInput: &badB,
			}
			select {
			case resp := <-s.bumpRespChan:
				require.NoError(t, s.handleBumpEvent(resp))
			case <-time.After(time.Second):
				t.Fatal("wallet conflict result not delivered")
			}
			result := &BumpResult{
				Event: TxPublished,
				Tx:    &wire.MsgTx{},
			}
			if testCase.blockRetry {
				result = &BumpResult{
					Event: TxFailed,
					Err:   errDummy,
				}
			}
			channels[1] <- result
			select {
			case resp := <-s.bumpRespChan:
				require.NoError(t, s.handleBumpEvent(resp))
			case <-time.After(time.Second):
				t.Fatal("healthy funder result not delivered")
			}
			if testCase.blockRetry {
				// Resume the collector's normal block retry
				// entry; A can fund again, but permanent
				// quarantine stays.
				s.sweepPendingInputs(
					s.updateSweeperInputs(), nil,
				)
			}

			// Assert C's funded sweep progresses without
			// terminating its input. Exact publisher expectations
			// prove C was selected and the normal block retry can
			// select A again.
			expectedState := Published
			if testCase.blockRetry {
				expectedState = PendingPublish
			}
			require.Equal(t, expectedState, pi.state)
			require.Empty(t, listener)
		})
	}
}

// TestHandleBumpEventTxReplaced checks that the sweeper correctly handles the
// case where the bump event tx is replaced.
func TestHandleBumpEventTxReplaced(t *testing.T) {
	t.Parallel()

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock wallet.
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store:  store,
		Wallet: wallet,
	})

	// Create a mock input.
	inp := createMockInput(t, s, PendingPublish)
	set.On("Inputs").Return([]input.Input{inp})

	op := inp.OutPoint()

	// Create a testing tx that spends the input.
	tx := &wire.MsgTx{
		LockTime: 1,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}

	// Create a replacement tx.
	replacementTx := &wire.MsgTx{
		LockTime: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}

	// Create a testing bump result.
	br := &BumpResult{
		Tx:         replacementTx,
		ReplacedTx: tx,
		Event:      TxReplaced,
	}

	// Create a testing bump response.
	resp := &bumpResp{
		result: br,
		set:    set,
	}

	// Mock the store to return an error.
	dummyErr := errors.New("dummy error")
	store.On("GetTx", tx.TxHash()).Return(nil, dummyErr).Once()

	// Call the method under test and assert the error is returned.
	err := s.handleBumpEventTxReplaced(resp)
	require.ErrorIs(t, err, dummyErr)

	// Mock the store to return the old tx record.
	store.On("GetTx", tx.TxHash()).Return(&TxRecord{
		Txid: tx.TxHash(),
	}, nil).Once()

	// We expect to cancel rebroadcasting the replaced tx.
	wallet.On("CancelRebroadcast", tx.TxHash()).Once()

	// Save the replacement with its lineage and retain the old record for
	// late-confirmation recognition.
	store.On("StoreTx", &TxRecord{
		Txid:      replacementTx.TxHash(),
		Published: true,
		Inputs:    []wire.OutPoint{op},
		Replaces:  tx.TxHash(),
	}).Return(nil).Once()

	// Call the method under test.
	err = s.handleBumpEventTxReplaced(resp)
	require.NoError(t, err)

	// Assert the state of the input is updated.
	require.Equal(t, Published, s.inputs[op].state)
}

// TestHandleBumpEventTxPublished checks that the sweeper correctly handles the
// case where the bump event tx is published.
func TestHandleBumpEventTxPublished(t *testing.T) {
	t.Parallel()

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: store,
	})

	// Create a mock input.
	inp := createMockInput(t, s, PendingPublish)
	set.On("Inputs").Return([]input.Input{inp})

	op := inp.OutPoint()

	// Create a testing tx that spends the input.
	tx := &wire.MsgTx{
		LockTime: 1,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}

	// Create a testing bump result.
	br := &BumpResult{
		Tx:    tx,
		Event: TxPublished,
	}

	// Create a testing bump response.
	resp := &bumpResp{
		result: br,
		set:    set,
	}

	// Mock the store to save the new tx record.
	store.On("StoreTx", &TxRecord{
		Txid:      tx.TxHash(),
		Published: true,
		Inputs:    []wire.OutPoint{op},
	}).Return(nil).Once()

	// Call the method under test.
	err := s.handleBumpEventTxPublished(resp)
	require.NoError(t, err)

	// Assert the state of the input is updated.
	require.Equal(t, Published, s.inputs[op].state)
}

// TestMonitorFeeBumpResult checks terminal and ongoing publisher results
// control monitor exit and cancellation of the accepted transaction.
func TestMonitorFeeBumpResult(t *testing.T) {
	// Arrange result data for the existing terminal, ongoing and shutdown
	// cases. The monitor only needs a transaction identity, not signed
	// inputs.
	tx := &wire.MsgTx{LockTime: 1}
	testCases := []struct {
		name              string
		result            *BumpResult
		cancelRebroadcast bool
		shouldExit        bool
		shutdown          bool
	}{
		{
			name: "tx confirmed",
			result: &BumpResult{
				Tx:      tx,
				Event:   TxConfirmed,
				Fee:     10000,
				FeeRate: 100,
			},
			cancelRebroadcast: true,
			shouldExit:        true,
		},
		{
			name: "tx failed",
			result: &BumpResult{
				Tx:    tx,
				Event: TxFailed,
				Err:   errDummy,
			},
			cancelRebroadcast: true,
			shouldExit:        true,
		},
		{
			name: "tx fatal",
			result: &BumpResult{
				Tx:    tx,
				Event: TxFatal,
				Err:   errDummy,
			},
			cancelRebroadcast: true,
			shouldExit:        true,
		},
		{
			name: "tx unknown spend",
			result: &BumpResult{
				Tx:    tx,
				Event: TxUnknownSpend,
				Err:   ErrUnknownSpent,
			},
			cancelRebroadcast: true,
			shouldExit:        true,
		},
		{
			name: "tx fatal before creation",
			result: &BumpResult{
				Event: TxFatal,
				Err:   errDummy,
			},
			shouldExit: true,
		},
		{
			name: "no exit on normal event",
			result: &BumpResult{
				Tx:    tx,
				Event: TxPublished,
			},
		},
		{
			name:       "exit on sweeper shutdown",
			shutdown:   true,
			shouldExit: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// Arrange this case's channel and mocks directly.
			// Cleanup stops an ongoing monitor before its resources
			// are released.
			wallet := &MockWallet{}
			defer wallet.AssertExpectations(t)
			set := &MockInputSet{}
			defer set.AssertExpectations(t)
			s := New(&UtxoSweeperConfig{Wallet: wallet})
			t.Cleanup(func() {
				require.NoError(t, s.Stop())
			})
			if testCase.cancelRebroadcast {
				wallet.On(
					"CancelRebroadcast", tx.TxHash(),
				).Once()
			}
			var resultChan chan *BumpResult
			if testCase.result != nil {
				resultChan = make(chan *BumpResult, 1)
				resultChan <- testCase.result
			}
			if testCase.shutdown {
				require.NoError(t, s.Stop())
			}

			// Act by starting the real monitor with the selected
			// result or the closed shutdown signal and observing
			// its lifetime.
			done := make(chan struct{})
			s.wg.Add(1)
			go func() {
				s.monitorFeeBumpResult(
					set, resultChan, nil,
					chainhash.Hash{}, nil,
				)
				close(done)
			}()

			// Assert terminal results/shutdown exit; an ongoing
			// result waits for cleanup. Required cancellation is
			// checked once by this case's deferred mock
			// verification.
			if testCase.shouldExit {
				select {
				case <-done:
				case <-time.After(time.Second):
					require.Fail(t, "monitor not exited")
				}

				return
			}
			select {
			case <-done:
				require.Fail(t, "monitor exited")
			case <-time.After(time.Second):
			}
		})
	}
}

// TestMarkInputsFailed checks that given a list of inputs with different
// states, the method `markInputsFailed` correctly marks the inputs as failed.
func TestMarkInputsFailed(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{})

	// Create testing inputs for each state.
	// - inputInit specifies a newly created input. When marking this as
	//   published, we should see an error log as this input hasn't been
	//   published yet.
	// - inputPendingPublish specifies an input about to be published.
	// - inputPublished specifies an input that's published.
	// - inputPublishFailed specifies an input that's failed to be
	//   published.
	// - inputSwept specifies an input that's swept.
	// - inputExcluded specifies an input that's excluded.
	// - inputFatal specifies an input that's fatal.
	var (
		inputInit           = createMockInput(t, s, Init)
		inputPendingPublish = createMockInput(t, s, PendingPublish)
		inputPublished      = createMockInput(t, s, Published)
		inputPublishFailed  = createMockInput(t, s, PublishFailed)
		inputSwept          = createMockInput(t, s, Swept)
		inputExcluded       = createMockInput(t, s, Excluded)
		inputFatal          = createMockInput(t, s, Fatal)
	)

	// Gather all inputs.
	set.On("Inputs").Return([]input.Input{
		inputInit, inputPendingPublish, inputPublished,
		inputPublishFailed, inputSwept, inputExcluded, inputFatal,
	})

	// Mark the test inputs. We expect the non-exist input and
	// inputSwept/inputExcluded/inputFatal to be skipped.
	s.markInputsFatal(set, errDummy)

	// We expect unchanged number of pending inputs.
	require.Len(s.inputs, 7)

	// We expect the init input's to be marked as fatal.
	require.Equal(Fatal, s.inputs[inputInit.OutPoint()].state)

	// We expect the pending-publish input to be marked as failed.
	require.Equal(Fatal, s.inputs[inputPendingPublish.OutPoint()].state)

	// We expect the published input to be marked as fatal.
	require.Equal(Fatal, s.inputs[inputPublished.OutPoint()].state)

	// We expect the publish failed input to be markd as failed.
	require.Equal(Fatal, s.inputs[inputPublishFailed.OutPoint()].state)

	// We expect the swept input to stay unchanged.
	require.Equal(Swept, s.inputs[inputSwept.OutPoint()].state)

	// We expect the excluded input to stay unchanged.
	require.Equal(Excluded, s.inputs[inputExcluded.OutPoint()].state)

	// We expect the failed input to stay unchanged.
	require.Equal(Fatal, s.inputs[inputFatal.OutPoint()].state)
}

// TestHandleBumpEventTxFatal checks that `handleBumpEventTxFatal` correctly
// handles a `TxFatal` event.
func TestHandleBumpEventTxFatal(t *testing.T) {
	t.Parallel()

	rt := require.New(t)

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock input set. We are not testing `markInputFailed` here,
	// so the actual set doesn't matter.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)
	set.On("Inputs").Return(nil)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: store,
	})

	// Create a dummy tx.
	tx := &wire.MsgTx{
		LockTime: 1,
	}

	// Create a testing bump response.
	result := &BumpResult{
		Err: errDummy,
		Tx:  tx,
	}
	resp := &bumpResp{
		result: result,
		set:    set,
	}

	// Mock the store to return an error.
	store.On("DeleteTx", mock.Anything).Return(errDummy).Once()

	// Call the method under test and assert the error is returned.
	err := s.handleBumpEventTxFatal(resp)
	rt.ErrorIs(err, errDummy)

	// Mock the store to return nil.
	store.On("DeleteTx", mock.Anything).Return(nil).Once()

	// Call the method under test and assert no error is returned.
	err = s.handleBumpEventTxFatal(resp)
	rt.NoError(err)
}

// TestNoInputBatchFatalIsolation checks that a fatal result for a
// non-batchable input does not affect any unrelated pending input.
func TestNoInputBatchFatalIsolation(t *testing.T) {
	t.Parallel()

	s := New(&UtxoSweeperConfig{})
	isolated := createMockInput(t, s, PendingPublish)
	unrelated := createMockInput(t, s, Init)

	// Give both inputs enough budget to pass the aggregator's economic
	// filtering. They also have the same deadline, so NoInputBatch is the
	// only reason they end up in different input sets.
	const budget = btcutil.Amount(100_000)
	s.inputs[isolated.OutPoint()].params = Params{
		Budget:       budget,
		NoInputBatch: true,
	}
	s.inputs[unrelated.OutPoint()].params.Budget = budget

	for _, mockInp := range []*input.MockInput{isolated, unrelated} {
		mockInp.On("RequiredTxOut").Return(nil).Maybe()
		mockInp.On("RequiredLockTime").Return(uint32(0), false).Maybe()
	}

	estimator := chainfee.NewStaticEstimator(
		chainfee.FeePerKwFloor, chainfee.FeePerKwFloor,
	)
	aggregator := NewBudgetAggregator(
		estimator, DefaultMaxInputsPerTx, fn.None[AuxSweeper](),
	)
	sets := aggregator.ClusterInputs(s.inputs)
	require.Len(t, sets, 2)

	// Select the set created for the non-batchable input and confirm that
	// the aggregator kept the unrelated input out of it.
	var isolatedSet InputSet
	for _, set := range sets {
		inputs := set.Inputs()
		require.NotEmpty(t, inputs)
		if inputs[0].OutPoint() != isolated.OutPoint() {
			continue
		}

		require.Len(t, inputs, 1)
		isolatedSet = set

		break
	}
	require.NotNil(t, isolatedSet)

	err := s.handleBumpEvent(&bumpResp{
		result: &BumpResult{
			Event: TxFatal,
			Err:   ErrInputMissing,
		},
		set: isolatedSet,
	})
	require.NoError(t, err)

	require.Equal(t, Fatal, s.inputs[isolated.OutPoint()].state)
	require.Equal(t, Init, s.inputs[unrelated.OutPoint()].state)
}

// TestRaiseAnchorParams checks that a StrengthenOnly update only strengthens
// limits, preserves grouping and manual settings, is a no-op when unchanged,
// and reports unknown inputs as ErrNotMine.
func TestRaiseAnchorParams(t *testing.T) {
	t.Parallel()

	s := New(&UtxoSweeperConfig{})
	inp := createMockInput(t, s, PublishFailed)
	sibling := createMockInput(t, s, Init)
	op := inp.OutPoint()
	group := uint64(1)
	s.inputs[op].params = Params{
		Budget:          10_000,
		DeadlineHeight:  fn.Some[int32](110),
		StartingFeeRate: fn.Some[chainfee.SatPerKWeight](1000),
		ExclusiveGroup:  &group,
		NoInputBatch:    true,
		ParentConfirmed: true,
	}
	s.inputs[op].DeadlineHeight = 110
	s.inputs[sibling.OutPoint()].params.ExclusiveGroup = &group

	// A weaker or equal update is a complete no-op (no state reset, no
	// listener appended).
	_, _, err := s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			Budget:         10_000,
			DeadlineHeight: fn.Some[int32](120),
		},
	})
	require.NoError(t, err)
	pending := s.inputs[op]
	require.Equal(t, PublishFailed, pending.state)
	require.Empty(t, pending.listeners)

	// A higher budget with a later deadline raises only the budget and
	// resets state to Init while keeping all grouping and manual settings.
	_, _, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			Budget:         25_330,
			DeadlineHeight: fn.Some[int32](120),
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, 25_330, pending.params.Budget)
	require.Equal(t, fn.Some[int32](110), pending.params.DeadlineHeight)
	require.EqualValues(t, 110, pending.DeadlineHeight)
	require.Equal(t, Init, pending.state)
	require.Equal(t, Init, s.inputs[sibling.OutPoint()].state)
	require.Equal(t, &group, pending.params.ExclusiveGroup)
	require.True(t, pending.params.NoInputBatch)
	require.True(t, pending.params.ParentConfirmed)
	require.Equal(t, fn.Some[chainfee.SatPerKWeight](1000),
		pending.params.StartingFeeRate)
	require.Empty(t, pending.listeners)

	// A lower budget with an earlier deadline advances only the deadline.
	_, _, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			Budget:         1_000,
			DeadlineHeight: fn.Some[int32](105),
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, 25_330, pending.params.Budget)
	require.Equal(t, fn.Some[int32](105), pending.params.DeadlineHeight)
	require.EqualValues(t, 105, pending.DeadlineHeight)

	// An input registered without a deadline keeps its default deadline
	// unless the refresh deadline is earlier.
	defaultOp := createMockInput(t, s, Init).OutPoint()
	noDeadline := s.inputs[defaultOp]
	noDeadline.DeadlineHeight = 110
	_, _, err = s.handleUpdateReq(&updateReq{
		input: defaultOp,
		params: Params{
			StrengthenOnly: true,
			DeadlineHeight: fn.Some[int32](120),
		},
	})
	require.NoError(t, err)
	require.True(t, noDeadline.params.DeadlineHeight.IsNone())
	require.EqualValues(t, 110, noDeadline.DeadlineHeight)
	_, _, err = s.handleUpdateReq(&updateReq{
		input: defaultOp,
		params: Params{
			StrengthenOnly: true,
			DeadlineHeight: fn.Some[int32](100),
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, 100, noDeadline.DeadlineHeight)

	// Unknown inputs are reported as not ours.
	_, _, err = s.handleUpdateReq(&updateReq{
		input:  wire.OutPoint{Index: 9},
		params: Params{StrengthenOnly: true},
	})
	require.ErrorIs(t, err, lnwallet.ErrNotMine)
}

func pendingPublishFixture(t *testing.T) (*UtxoSweeper, *SweeperInput,
	*MockSweeperStore, *MockInputSet, *mockUtxoAggregator) {

	t.Helper()

	store := &MockSweeperStore{}
	t.Cleanup(func() { store.AssertExpectations(t) })
	set := &MockInputSet{}
	t.Cleanup(func() { set.AssertExpectations(t) })
	aggregator := &mockUtxoAggregator{}
	t.Cleanup(func() { aggregator.AssertExpectations(t) })

	s := New(&UtxoSweeperConfig{
		Store:      store,
		Aggregator: aggregator,
	})
	inp := createTestInput(330, input.CommitmentAnchor)
	op := inp.OutPoint()
	pi := &SweeperInput{
		Input:          &inp,
		state:          PendingPublish,
		params:         Params{Budget: 330},
		DeadlineHeight: 110,
	}
	s.inputs[op] = pi
	s.currentHeight = 100
	set.On("Inputs").Return([]input.Input{&inp})

	return s, pi, store, set, aggregator
}

func TestUpdateParamsPendingStrengthenPublished(t *testing.T) {
	t.Parallel()

	s, pi, store, set, aggregator := pendingPublishFixture(t)
	op := pi.OutPoint()

	params := Params{
		Budget:         25_330,
		StrengthenOnly: true,
		Immediate:      true,
	}
	listener, sweepNow, err := s.handleUpdateReq(&updateReq{
		input: op, params: params,
	})
	require.NoError(t, err)
	require.Nil(t, listener)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)
	require.NotContains(t, s.updateSweeperInputs(), op)

	// A second update merges into the same follow-up.
	_, sweepNow, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			DeadlineHeight: fn.Some[int32](105),
		},
	})
	require.NoError(t, err)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)

	result := &BumpResult{Event: TxPublished}
	result.Tx = &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}
	store.On("StoreTx", &TxRecord{
		Txid:      result.Tx.TxHash(),
		Published: true,
		Inputs:    []wire.OutPoint{op},
	}).Return(nil).Once()
	aggregator.On(
		"ClusterInputs", InputsMap{op: pi},
	).Return([]InputSet(nil)).Once()

	require.NoError(t, s.handleBumpEvent(&bumpResp{
		result: result,
		set:    set,
	}))
	require.Equal(t, Init, pi.state)
	require.EqualValues(t, 25_330, pi.params.Budget)
	require.EqualValues(t, 105, pi.DeadlineHeight)
	require.False(t, pi.refreshAfterPublish)
	require.False(t, pi.refreshImmediately)
	require.False(t, pi.manualUpdatePending)
	rate := pi.params.StartingFeeRate
	require.Equal(t, params.StartingFeeRate, rate)
	require.Contains(t, s.updateSweeperInputs(), op)
}

func TestUpdateParamsPendingStrengthenFailed(t *testing.T) {
	t.Parallel()

	s, pi, _, set, _ := pendingPublishFixture(t)
	op := pi.OutPoint()

	params := Params{
		Budget:         25_330,
		StrengthenOnly: true,
	}
	listener, sweepNow, err := s.handleUpdateReq(&updateReq{
		input: op, params: params,
	})
	require.NoError(t, err)
	require.Nil(t, listener)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)
	require.NotContains(t, s.updateSweeperInputs(), op)

	// A second update merges into the same follow-up.
	_, sweepNow, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			DeadlineHeight: fn.Some[int32](105),
		},
	})
	require.NoError(t, err)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)

	result := &BumpResult{Event: TxFailed, Err: errStartingFeeRateTooHigh}

	require.NoError(t, s.handleBumpEvent(&bumpResp{
		result: result,
		set:    set,
	}))
	require.Equal(t, PublishFailed, pi.state)
	require.EqualValues(t, 25_330, pi.params.Budget)
	require.EqualValues(t, 105, pi.DeadlineHeight)
	require.False(t, pi.refreshAfterPublish)
	require.False(t, pi.refreshImmediately)
	require.False(t, pi.manualUpdatePending)
	rate := pi.params.StartingFeeRate
	require.Equal(t, params.StartingFeeRate, rate)
	require.Contains(t, s.updateSweeperInputs(), op)
}

func TestUpdateParamsPendingManualPublished(t *testing.T) {
	t.Parallel()

	s, pi, store, set, aggregator := pendingPublishFixture(t)
	op := pi.OutPoint()

	params := Params{
		Budget:          25_330,
		Immediate:       true,
		StartingFeeRate: fn.Some(chainfee.SatPerKWeight(2_500)),
	}
	listener, sweepNow, err := s.handleUpdateReq(&updateReq{
		input: op, params: params,
	})
	require.NoError(t, err)
	require.Equal(t, []chan Result{listener}, pi.listeners)
	require.NotNil(t, listener)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)
	require.NotContains(t, s.updateSweeperInputs(), op)

	// A second update merges into the same follow-up.
	_, sweepNow, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			DeadlineHeight: fn.Some[int32](105),
		},
	})
	require.NoError(t, err)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)

	result := &BumpResult{Event: TxPublished}
	result.Tx = &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}
	store.On("StoreTx", &TxRecord{
		Txid:      result.Tx.TxHash(),
		Published: true,
		Inputs:    []wire.OutPoint{op},
	}).Return(nil).Once()
	aggregator.On(
		"ClusterInputs", InputsMap{op: pi},
	).Return([]InputSet(nil)).Once()

	require.NoError(t, s.handleBumpEvent(&bumpResp{
		result: result,
		set:    set,
	}))
	require.Equal(t, Init, pi.state)
	require.EqualValues(t, 25_330, pi.params.Budget)
	require.EqualValues(t, 105, pi.DeadlineHeight)
	require.False(t, pi.refreshAfterPublish)
	require.False(t, pi.refreshImmediately)
	require.False(t, pi.manualUpdatePending)
	rate := pi.params.StartingFeeRate
	require.Equal(t, params.StartingFeeRate, rate)
	require.Contains(t, s.updateSweeperInputs(), op)
}

func TestUpdateParamsPendingManualFailed(t *testing.T) {
	t.Parallel()

	s, pi, _, set, aggregator := pendingPublishFixture(t)
	op := pi.OutPoint()

	params := Params{
		Budget:          25_330,
		Immediate:       true,
		StartingFeeRate: fn.Some(chainfee.SatPerKWeight(2_500)),
	}
	listener, sweepNow, err := s.handleUpdateReq(&updateReq{
		input: op, params: params,
	})
	require.NoError(t, err)
	require.Equal(t, []chan Result{listener}, pi.listeners)
	require.NotNil(t, listener)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)
	require.NotContains(t, s.updateSweeperInputs(), op)

	// A second update merges into the same follow-up.
	_, sweepNow, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			DeadlineHeight: fn.Some[int32](105),
		},
	})
	require.NoError(t, err)
	require.False(t, sweepNow)
	require.Equal(t, PendingPublish, pi.state)

	result := &BumpResult{Event: TxFailed, Err: errStartingFeeRateTooHigh}
	aggregator.On(
		"ClusterInputs", InputsMap{op: pi},
	).Return([]InputSet(nil)).Once()

	require.NoError(t, s.handleBumpEvent(&bumpResp{
		result: result,
		set:    set,
	}))
	require.Equal(t, PublishFailed, pi.state)
	require.EqualValues(t, 25_330, pi.params.Budget)
	require.EqualValues(t, 105, pi.DeadlineHeight)
	require.False(t, pi.refreshAfterPublish)
	require.False(t, pi.refreshImmediately)
	require.False(t, pi.manualUpdatePending)
	rate := pi.params.StartingFeeRate
	require.Equal(t, params.StartingFeeRate, rate)
	require.Contains(t, s.updateSweeperInputs(), op)
}

func TestReofferedInputClearsDeferredUpdate(t *testing.T) {
	t.Parallel()

	s, pi, store, set, _ := pendingPublishFixture(t)
	op := pi.OutPoint()
	_, sweepNow, err := s.handleUpdateReq(&updateReq{
		input:  op,
		params: Params{Budget: 25_330, Immediate: true},
	})
	require.NoError(t, err)
	require.False(t, sweepNow)
	require.True(t, pi.refreshAfterPublish)
	require.True(t, pi.refreshImmediately)
	require.True(t, pi.manualUpdatePending)

	require.NoError(t, s.handleNewInput(&sweepInputMessage{
		input:      pi.Input,
		params:     Params{Budget: 500},
		resultChan: make(chan Result, 1),
	}))
	require.Equal(t, PendingPublish, pi.state)
	require.False(t, pi.refreshAfterPublish)
	require.False(t, pi.refreshImmediately)
	require.False(t, pi.manualUpdatePending)

	tx := &wire.MsgTx{TxIn: []*wire.TxIn{{PreviousOutPoint: op}}}
	store.On("StoreTx", &TxRecord{
		Txid:      tx.TxHash(),
		Published: true,
		Inputs:    []wire.OutPoint{op},
	}).Return(nil).Once()

	require.NoError(t, s.handleBumpEvent(&bumpResp{
		result: &BumpResult{Event: TxPublished, Tx: tx},
		set:    set,
	}))
	require.Equal(t, Published, pi.state)
	require.EqualValues(t, 500, pi.params.Budget)
}

// TestUpdateParamsPreservesUnspecified covers a manual fee-rate update
// prepared before a concurrent automatic refresh.
func TestUpdateParamsPreservesUnspecified(t *testing.T) {
	t.Parallel()

	s := New(&UtxoSweeperConfig{})
	op := createMockInput(t, s, Init).OutPoint()
	pi := s.inputs[op]
	pi.params.Budget = 10_000
	pi.params.DeadlineHeight = fn.Some[int32](120)
	pi.DeadlineHeight = 120

	rate := fn.Some(chainfee.SatPerKWeight(2_500))
	manual := &updateReq{
		input: op,
		params: Params{
			StartingFeeRate: rate,
		},
	}

	_, _, err := s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			StrengthenOnly: true,
			Budget:         25_000,
			DeadlineHeight: fn.Some[int32](110),
		},
	})
	require.NoError(t, err)

	_, _, err = s.handleUpdateReq(manual)
	require.NoError(t, err)
	require.EqualValues(t, 25_000, pi.params.Budget)
	require.Equal(t, fn.Some[int32](110), pi.params.DeadlineHeight)
	require.EqualValues(t, 110, pi.DeadlineHeight)
	require.Equal(t, rate, pi.params.StartingFeeRate)

	// A later manual update can explicitly override both limits and leave
	// the previously selected starting rate intact.
	_, _, err = s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			Budget:         15_000,
			DeadlineHeight: fn.Some[int32](115),
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, 15_000, pi.params.Budget)
	require.Equal(t, fn.Some[int32](115), pi.params.DeadlineHeight)
	require.EqualValues(t, 115, pi.DeadlineHeight)
	require.Equal(t, rate, pi.params.StartingFeeRate)
}

// TestRaiseAnchorParamsRetriesPublishedSweep checks that
// StrengthenOnly makes a published input eligible for another sweep when its
// limits strengthen, while leaving a published input untouched on a no-op.
func TestRaiseAnchorParamsRetriesPublishedSweep(t *testing.T) {
	t.Parallel()

	s := New(&UtxoSweeperConfig{})
	s.currentHeight = 450
	published := createTestInput(330, input.CommitmentAnchor)
	unchanged := createTestInput(330, input.CommitmentAnchor)

	s.inputs[published.OutPoint()] = &SweeperInput{
		Input:          &published,
		state:          Published,
		DeadlineHeight: 1_458,
		params:         Params{Budget: 330},
	}
	s.inputs[unchanged.OutPoint()] = &SweeperInput{
		Input:          &unchanged,
		state:          Published,
		DeadlineHeight: 500,
		params:         Params{Budget: 25_330},
	}

	raised := Params{
		StrengthenOnly: true,
		Budget:         25_330,
		DeadlineHeight: fn.Some[int32](500),
	}
	_, _, err := s.handleUpdateReq(&updateReq{
		input:  published.OutPoint(),
		params: raised,
	})
	require.NoError(t, err)
	_, _, err = s.handleUpdateReq(&updateReq{
		input:  unchanged.OutPoint(),
		params: raised,
	})
	require.NoError(t, err)

	inputs := s.updateSweeperInputs()
	require.Len(t, inputs, 1)
	require.Contains(t, inputs, published.OutPoint())
	require.NotContains(t, inputs, unchanged.OutPoint())
	require.Equal(t, Published, s.inputs[unchanged.OutPoint()].state)

	retry := inputs[published.OutPoint()]
	require.Equal(t, raised.Budget, retry.params.Budget)
	require.Equal(t, raised.DeadlineHeight, retry.params.DeadlineHeight)
	require.EqualValues(t, 500, retry.DeadlineHeight)
}

// TestRaiseAnchorParamsDoesNotSweep checks that a non-immediate StrengthenOnly
// update only updates limits so the regular blockbeat sweeps siblings together.
func TestRaiseAnchorParamsDoesNotSweep(t *testing.T) {
	t.Parallel()

	local := createTestInput(330, input.CommitmentAnchor)
	remote := createTestInput(330, input.CommitmentAnchor)
	aggregator := &mockUtxoAggregator{}
	estimator := &chainfee.MockEstimator{}
	estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Maybe()

	s := New(&UtxoSweeperConfig{
		Notifier:     NewMockNotifier(t),
		FeeEstimator: estimator,
		Aggregator:   aggregator,
	})
	require.NoError(t, s.Start(chainio.NewBeat(chainntnfs.BlockEpoch{
		Height: mockChainHeight,
	})))
	t.Cleanup(func() {
		require.NoError(t, s.Stop())
	})

	group := uint64(42)
	for _, inp := range []*input.BaseInput{&local, &remote} {
		_, err := s.SweepInput(inp, Params{
			Budget:         330,
			ExclusiveGroup: &group,
		})
		require.NoError(t, err)
	}

	raised := Params{
		Budget:         25_330,
		DeadlineHeight: fn.Some[int32](mockChainHeight + 10),
		StrengthenOnly: true,
	}
	_, err := s.UpdateParams(local.OutPoint(), raised)
	require.NoError(t, err)
	_, err = s.UpdateParams(remote.OutPoint(), raised)
	require.NoError(t, err)

	_, err = s.PendingInputs()
	require.NoError(t, err)
	aggregator.AssertNotCalled(t, "ClusterInputs", mock.Anything)
}

// TestStrengthenOnlyImmediateSweepsOnlyTargetInput verifies that an immediate
// StrengthenOnly update (from a live preimage notification between blocks)
// sweeps only the strengthened anchor without sweeping sibling anchors before
// their own updates arrive, and is a no-op when limits do not strengthen.
func TestStrengthenOnlyImmediateSweepsOnlyTargetInput(t *testing.T) {
	t.Parallel()

	local := createTestInput(330, input.CommitmentAnchor)
	remote := createTestInput(330, input.CommitmentAnchor)

	var clustered []InputsMap
	aggregator := &mockUtxoAggregator{}
	aggregator.On("ClusterInputs", mock.Anything).Run(
		func(args mock.Arguments) {
			inps, ok := args.Get(0).(InputsMap)
			require.True(t, ok)
			clustered = append(clustered, inps)
		},
	).Return([]InputSet(nil)).Once()
	defer aggregator.AssertExpectations(t)

	estimator := &chainfee.MockEstimator{}
	estimator.On("RelayFeePerKW").Return(chainfee.FeePerKwFloor).Maybe()

	s := New(&UtxoSweeperConfig{
		Notifier:     NewMockNotifier(t),
		FeeEstimator: estimator,
		Aggregator:   aggregator,
	})

	group := uint64(42)
	s.inputs[local.OutPoint()] = &SweeperInput{
		Input:          &local,
		state:          PublishFailed,
		DeadlineHeight: mockChainHeight + 100,
		params: Params{
			Budget:         330,
			ExclusiveGroup: &group,
		},
	}
	s.inputs[remote.OutPoint()] = &SweeperInput{
		Input:          &remote,
		state:          Init,
		DeadlineHeight: mockChainHeight + 100,
		params: Params{
			Budget:         330,
			ExclusiveGroup: &group,
		},
	}

	require.NoError(t, s.Start(chainio.NewBeat(
		chainntnfs.BlockEpoch{Height: mockChainHeight},
	)))
	t.Cleanup(func() {
		require.NoError(t, s.Stop())
	})

	// A non-strengthening immediate update must be a complete no-op.
	_, err := s.UpdateParams(local.OutPoint(), Params{
		Budget:         330,
		StrengthenOnly: true,
		Immediate:      true,
	})
	require.NoError(t, err)
	_, err = s.PendingInputs()
	require.NoError(t, err)
	require.Empty(t, clustered)

	// Strengthening local immediately sweeps only local (not remote).
	_, err = s.UpdateParams(local.OutPoint(), Params{
		Budget:         25_330,
		DeadlineHeight: fn.Some[int32](mockChainHeight + 10),
		StrengthenOnly: true,
		Immediate:      true,
	})
	require.NoError(t, err)
	pending, err := s.PendingInputs()
	require.NoError(t, err)
	require.Len(t, clustered, 1)
	require.Contains(t, clustered[0], local.OutPoint())
	require.NotContains(t, clustered[0], remote.OutPoint())
	require.True(t, pending[local.OutPoint()].Params.Immediate)
}

// TestHandleUpdateReqPreservesNoInputBatch checks that fee-bump parameter
// updates cannot remove an input's batching policy.
func TestHandleUpdateReqPreservesNoInputBatch(t *testing.T) {
	t.Parallel()

	s := New(&UtxoSweeperConfig{})
	inp := createMockInput(t, s, Published)
	op := inp.OutPoint()
	s.inputs[op].params.NoInputBatch = true

	_, _, err := s.handleUpdateReq(&updateReq{
		input: op,
		params: Params{
			Budget:         1000,
			DeadlineHeight: fn.Some[int32](200),
		},
	})
	require.NoError(t, err)
	require.True(t, s.inputs[op].params.NoInputBatch)
}

// TestHandleUnknownSpendTxOurs checks that `handleUnknownSpendTx` correctly
// marks an input as swept given the tx is ours.
func TestHandleUnknownSpendTxOurs(t *testing.T) {
	t.Parallel()

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: store,
	})

	// Create a mock input.
	inp := createMockInput(t, s, PublishFailed)
	op := inp.OutPoint()

	si, ok := s.inputs[op]
	require.True(t, ok)

	// Create a testing tx that spends the input.
	tx := &wire.MsgTx{
		LockTime: 1,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}
	txid := tx.TxHash()

	// Mock the store to return true when calling IsOurTx.
	store.On("IsOurTx", txid).Return(true).Once()

	// Call the method under test.
	s.handleUnknownSpendTx(si, tx)

	// Assert the state of the input is updated.
	require.Equal(t, Swept, s.inputs[op].state)
}

// TestHandleUnknownSpendTxThirdParty checks that `handleUnknownSpendTx`
// correctly marks an input as fatal given the tx is not ours.
func TestHandleInputSpendTxThirdParty(t *testing.T) {
	t.Parallel()

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: store,
	})

	// Create a mock input.
	inp := createMockInput(t, s, PublishFailed)
	op := inp.OutPoint()

	si, ok := s.inputs[op]
	require.True(t, ok)

	// Create a testing tx that spends the input.
	tx := &wire.MsgTx{
		LockTime: 1,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}
	txid := tx.TxHash()

	// Mock the store to return false when calling IsOurTx.
	store.On("IsOurTx", txid).Return(false).Once()

	// Mock `ListSweeps` to return an empty slice as we are testing the
	// workflow here, not the method `removeConflictSweepDescendants`.
	store.On("ListSweeps").Return([]chainhash.Hash{}, nil).Once()

	// Call the method under test.
	s.handleUnknownSpendTx(si, tx)

	// Assert the state of the input is updated.
	require.Equal(t, Fatal, s.inputs[op].state)
}

// TestHandleBumpEventTxUnknownSpendNoRetry checks the case when all the inputs
// are failed due to them being spent by another party.
func TestHandleBumpEventTxUnknownSpendNoRetry(t *testing.T) {
	t.Parallel()

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Store: store,
	})

	// Create a mock input.
	inp := createMockInput(t, s, PendingPublish)
	set.On("Inputs").Return([]input.Input{inp})

	op := inp.OutPoint()

	// Create a testing tx that spends the input.
	tx := &wire.MsgTx{
		LockTime: 1,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op},
		},
	}
	txid := tx.TxHash()

	// Create a testing bump result.
	br := &BumpResult{
		Tx:    tx,
		Event: TxUnknownSpend,
		SpentInputs: map[wire.OutPoint]*wire.MsgTx{
			op: tx,
		},
	}

	// Create a testing bump response.
	resp := &bumpResp{
		result: br,
		set:    set,
	}

	// Mock the store to return true when calling IsOurTx.
	store.On("IsOurTx", txid).Return(true).Once()

	// Call the method under test.
	s.handleBumpEventTxUnknownSpend(resp)

	// Assert the state of the input is updated.
	require.Equal(t, Swept, s.inputs[op].state)
}

// TestHandleBumpEventTxUnknownSpendWithRetry checks the case when some the
// inputs are retried after the bad inputs are filtered out.
func TestHandleBumpEventTxUnknownSpendWithRetry(t *testing.T) {
	t.Parallel()

	// Arrange one confirmed-spent input and a survivor; the result supplies
	// its next fee so retry must preserve the existing fee line.

	// Create a mock store.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)

	// Create a mock wallet and aggregator.
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)

	aggregator := &mockUtxoAggregator{}
	defer aggregator.AssertExpectations(t)

	publisher := &MockBumper{}
	defer publisher.AssertExpectations(t)

	// Create a test sweeper.
	s := New(&UtxoSweeperConfig{
		Wallet:     wallet,
		Aggregator: aggregator,
		Publisher:  publisher,
		GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
			address := testPubKey.SerializeCompressed()
			desc := lnwallet.AddrWithKey{DeliveryAddress: address}

			return fn.Ok(desc)
		},
		NoDeadlineConfTarget: uint32(DefaultDeadlineDelta),
		Store:                store,
	})

	// Create a mock input set.
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	// Create mock inputs - inp1 will be the bad input, and inp2 will be
	// retried.
	inp1 := createMockInput(t, s, PendingPublish)
	inp2 := createMockInput(t, s, PendingPublish)
	set.On("Inputs").Return([]input.Input{inp1, inp2}).Times(3)

	op1 := inp1.OutPoint()
	op2 := inp2.OutPoint()

	inp2.On("RequiredLockTime").Return(
		uint32(s.currentHeight), false).Once()
	inp2.On("BlocksToMaturity").Return(uint32(0)).Once()
	inp2.On("HeightHint").Return(uint32(s.currentHeight)).Once()

	// Create a testing tx that spends inp1.
	tx := &wire.MsgTx{
		LockTime: 1,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op1},
		},
	}
	txid := tx.TxHash()

	// Create a testing bump result.
	br := &BumpResult{
		Tx:      tx,
		Event:   TxUnknownSpend,
		FeeRate: chainfee.SatPerKWeight(1000),
		SpentInputs: map[wire.OutPoint]*wire.MsgTx{
			op1: tx,
		},
	}

	// Create a testing bump response.
	resp := &bumpResp{
		result: br,
		set:    set,
	}

	// Mock the store to return true when calling IsOurTx.
	store.On("IsOurTx", txid).Return(true).Once()

	// Mock the aggregator to return an empty slice as we are not testing
	// the actual sweeping behavior.
	aggregator.On("ClusterInputs", mock.Anything).Return(
		[]InputSet{},
	).Once()

	// Act by handling the spend through the ordinary survivor retry path.
	s.handleBumpEventTxUnknownSpend(resp)

	// Assert the spent input leaves while the survivor retains the supplied
	// next fee, keeping its confirmed-spend retry on the existing fee line.
	require.NotContains(t, s.inputs, op1)

	// Assert the state of the input is updated.
	require.Equal(t, PublishFailed, s.inputs[op2].state)
	require.Equal(
		t, fn.Some(br.FeeRate), s.inputs[op2].params.StartingFeeRate,
	)
}
