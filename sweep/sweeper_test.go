package sweep

import (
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
	s.markInputsPublishFailed(set, fn.Some(fn.Some(feeRate)))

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
			//nolint:ll
			return fn.Ok(lnwallet.AddrWithKey{
				DeliveryAddress: testPubKey.SerializeCompressed(),
			})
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
		).Once()
		inp.On("SignDesc").Return(&input.SignDescriptor{
			Output: &wire.TxOut{Value: 10_000},
		}).Once()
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

	// Mock an error returned when deleting the old tx record.
	store.On("DeleteTx", tx.TxHash()).Return(dummyErr).Once()

	// Call the method under test and assert the error is returned.
	err = s.handleBumpEventTxReplaced(resp)
	require.ErrorIs(t, err, dummyErr)

	// Mock the store to return the old tx record and delete it without
	// error.
	store.On("GetTx", tx.TxHash()).Return(&TxRecord{
		Txid: tx.TxHash(),
	}, nil).Once()
	store.On("DeleteTx", tx.TxHash()).Return(nil).Once()

	// Mock the store to save the new tx record.
	store.On("StoreTx", &TxRecord{
		Txid:      replacementTx.TxHash(),
		Published: true,
	}).Return(nil).Once()

	// We expect to cancel rebroadcasting the replaced tx.
	wallet.On("CancelRebroadcast", tx.TxHash()).Once()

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
	}).Return(nil).Once()

	// Call the method under test.
	err := s.handleBumpEventTxPublished(resp)
	require.NoError(t, err)

	// Assert the state of the input is updated.
	require.Equal(t, Published, s.inputs[op].state)
}

// newSweepTestTx constructs a structurally valid RBF-signaling test sweep tx
// spending the provided outpoints to a standard P2WPKH output so fixtures pass
// blockchain.CheckTransactionSanity.
func newSweepTestTx(lockTime uint32, ops ...wire.OutPoint) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.LockTime = lockTime

	// Signal BIP-125 RBF opt-in on each input via sequence < 0xfffffffe.
	for _, op := range ops {
		txIn := wire.NewTxIn(&op, nil, nil)
		txIn.Sequence = wire.MaxTxInSequenceNum - 2
		tx.AddTxIn(txIn)
	}

	// Build a standard 22-byte P2WPKH output (OP_0 + 20-byte witness
	// program) whose non-dust value drops with lockTime so higher-numbered
	// replacements pay the incremental RBF relay fee.
	p2wpkhScript := make([]byte, 22)
	p2wpkhScript[0] = 0x00
	p2wpkhScript[1] = 0x14
	outValue := int64(5000) - int64(lockTime)*400
	tx.AddTxOut(wire.NewTxOut(outValue, p2wpkhScript))

	return tx
}

// TestHandleBumpEventTxReplacedPrunesSupersededSuccess verifies that when a
// replacement sweep is active in the mempool, handleBumpEventTxReplaced prunes
// both the unconfirmed predecessor and an unconfirmed UpdateParams sibling
// without duplicating CancelRebroadcast for the predecessor.
func TestHandleBumpEventTxReplacedPrunesSupersededSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Wire store, wallet, mempool, and input-set mocks for one
	// tracked input with predecessor tx1, sibling tx2, and active tx3.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)
	mempool := chainntnfs.NewMockMempoolWatcher()
	defer mempool.AssertExpectations(t)
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{
		Store:   store,
		Wallet:  wallet,
		Mempool: mempool,
	})
	inp := createMockInput(t, s, Published)
	set.On("Inputs").Return([]input.Input{inp}).Once()
	op := inp.OutPoint()

	tx1 := newSweepTestTx(1, op)
	tx1Hash := tx1.TxHash()
	tx2 := newSweepTestTx(2, op)
	tx2Hash := tx2.TxHash()
	tx3 := newSweepTestTx(3, op)
	tx3Hash := tx3.TxHash()

	// Expect base GetTx + CancelRebroadcast(tx1), mempool confirmation for
	// tx3, removal of both unconfirmed tx1 and tx2, and CancelRebroadcast
	// for tx2 only (tx1 is skipped via alreadyCancelled), all before
	// DeleteTx(tx1) and StoreTx(tx3).
	store.On("GetTx", tx1Hash).Return(&TxRecord{
		Txid: tx1Hash,
	}, nil).Once()
	cancelTx1 := wallet.On("CancelRebroadcast", tx1Hash).Once()
	mempool.On("LookupInputMempoolSpend", op).Return(fn.Some(*tx3)).Once()
	store.On("ListSweeps").Return(
		[]chainhash.Hash{tx1Hash, tx2Hash}, nil,
	).Once()

	wallet.On("FetchTx", tx1Hash).Return(tx1, nil).Once()
	wallet.On("GetTransactionDetails", &tx1Hash).Return(
		&lnwallet.TransactionDetail{
			BlockHash: nil,
		}, nil,
	).Once()
	removeTx1 := wallet.On("RemoveDescendants", tx1).Return(nil).Once()

	wallet.On("FetchTx", tx2Hash).Return(tx2, nil).Once()
	wallet.On("GetTransactionDetails", &tx2Hash).Return(
		&lnwallet.TransactionDetail{
			BlockHash: nil,
		}, nil,
	).Once()
	removeTx2 := wallet.On("RemoveDescendants", tx2).Return(nil).Once()
	cancelTx2 := wallet.On("CancelRebroadcast", tx2Hash).Once()

	deleteTx1 := store.On("DeleteTx", tx1Hash).Return(nil).Once()
	deleteTx1.NotBefore(cancelTx1, removeTx1, removeTx2, cancelTx2)
	store.On("StoreTx", &TxRecord{
		Txid:      tx3Hash,
		Published: true,
	}).Return(nil).Once().NotBefore(deleteTx1)

	resp := &bumpResp{
		result: &BumpResult{
			Tx:         tx3,
			ReplacedTx: tx1,
			Event:      TxReplaced,
		},
		set: set,
	}

	// Act: Handle the TxReplaced event for tx3 replacing tx1.
	err := s.handleBumpEventTxReplaced(resp)

	// Assert: Verify handling succeeds and input remains Published.
	require.NoError(t, err)
	require.Equal(t, Published, s.inputs[op].state)
}

// TestHandleBumpEventTxReplacedRetainsMempoolWinner verifies that a delayed
// TxReplaced event for tx3 does not prune newer active mempool winner tx4
// while still cancelling predecessor tx1 rebroadcasting.
func TestHandleBumpEventTxReplacedRetainsMempoolWinner(t *testing.T) {
	t.Parallel()

	// Arrange: Wire mocks with mempool returning tx4 as the active spender
	// while processing a delayed TxReplaced for tx3 replacing tx1.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)
	mempool := chainntnfs.NewMockMempoolWatcher()
	defer mempool.AssertExpectations(t)
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{
		Store:   store,
		Wallet:  wallet,
		Mempool: mempool,
	})
	inp := createMockInput(t, s, Published)
	set.On("Inputs").Return([]input.Input{inp}).Once()
	op := inp.OutPoint()

	tx1 := newSweepTestTx(1, op)
	tx1Hash := tx1.TxHash()
	tx3 := newSweepTestTx(3, op)
	tx3Hash := tx3.TxHash()
	tx4 := newSweepTestTx(4, op)

	// Expect unconditional CancelRebroadcast(tx1) and store updates, while
	// mempool mismatch skips ListSweeps and any wallet deletion.
	store.On("GetTx", tx1Hash).Return(&TxRecord{
		Txid: tx1Hash,
	}, nil).Once()
	wallet.On("CancelRebroadcast", tx1Hash).Once()
	mempool.On("LookupInputMempoolSpend", op).Return(fn.Some(*tx4)).Once()
	store.On("DeleteTx", tx1Hash).Return(nil).Once()
	store.On("StoreTx", &TxRecord{
		Txid:      tx3Hash,
		Published: true,
	}).Return(nil).Once()

	resp := &bumpResp{
		result: &BumpResult{
			Tx:         tx3,
			ReplacedTx: tx1,
			Event:      TxReplaced,
		},
		set: set,
	}

	// Act: Handle the delayed TxReplaced event while tx4 holds mempool.
	err := s.handleBumpEventTxReplaced(resp)

	// Assert: Verify handling succeeds; deferred mock expectations fail if
	// ListSweeps, RemoveDescendants, or CancelRebroadcast(tx4) are called.
	require.NoError(t, err)
	require.Equal(t, Published, s.inputs[op].state)
}

// TestHandleBumpEventTxPublishedPrunesSupersededSuccess verifies that
// handleBumpEventTxPublished prunes unconfirmed sweeps spending the active
// tracked input while skipping itself, tip-lagged mined sweeps (BlockHash set
// with zero confirmations), and sweeps sharing only an untracked wallet UTXO.
func TestHandleBumpEventTxPublishedPrunesSupersededSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Wire mocks with one tracked input, one untracked wallet
	// UTXO, and one unrelated outpoint.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)
	mempool := chainntnfs.NewMockMempoolWatcher()
	defer mempool.AssertExpectations(t)
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{
		Store:   store,
		Wallet:  wallet,
		Mempool: mempool,
	})
	inp := createMockInput(t, s, PendingPublish)
	set.On("Inputs").Return([]input.Input{inp}).Once()

	op := inp.OutPoint()
	walletOp := wire.OutPoint{
		Hash:  chainhash.Hash{0x11},
		Index: 1,
	}
	otherOp := wire.OutPoint{
		Hash:  chainhash.Hash{0x22},
		Index: 2,
	}

	replacementTx := newSweepTestTx(10, op, walletOp)
	replacementHash := replacementTx.TxHash()
	supersededTx := newSweepTestTx(1, op)
	supersededHash := supersededTx.TxHash()
	minedTx := newSweepTestTx(2, op)
	minedHash := minedTx.TxHash()
	minedBlockHash := chainhash.Hash{0xaa}
	sharedWalletTx := newSweepTestTx(3, otherOp, walletOp)
	sharedWalletHash := sharedWalletTx.TxHash()

	// Confirm replacementTx is active for tracked op, prune supersededTx,
	// skip tip-lagged minedTx via BlockHash != nil, and skip sharedWalletTx
	// before GetTransactionDetails.
	mempool.On("LookupInputMempoolSpend", op).Return(
		fn.Some(*replacementTx),
	).Once()
	store.On("ListSweeps").Return([]chainhash.Hash{
		replacementHash,
		supersededHash,
		minedHash,
		sharedWalletHash,
	}, nil).Once()

	wallet.On("FetchTx", supersededHash).Return(supersededTx, nil).Once()
	wallet.On("GetTransactionDetails", &supersededHash).Return(
		&lnwallet.TransactionDetail{
			BlockHash: nil,
		}, nil,
	).Once()
	wallet.On("RemoveDescendants", supersededTx).Return(nil).Once()
	wallet.On("CancelRebroadcast", supersededHash).Once()

	wallet.On("FetchTx", minedHash).Return(minedTx, nil).Once()
	wallet.On("GetTransactionDetails", &minedHash).Return(
		&lnwallet.TransactionDetail{
			BlockHash:        &minedBlockHash,
			BlockHeight:      201,
			NumConfirmations: 0,
		}, nil,
	).Once()

	wallet.On("FetchTx", sharedWalletHash).Return(
		sharedWalletTx, nil,
	).Once()

	store.On("StoreTx", &TxRecord{
		Txid:      replacementHash,
		Published: true,
	}).Return(nil).Once()

	resp := &bumpResp{
		result: &BumpResult{
			Tx:    replacementTx,
			Event: TxPublished,
		},
		set: set,
	}

	// Act: Handle TxPublished for replacementTx.
	err := s.handleBumpEventTxPublished(resp)

	// Assert: Verify publish succeeds and marks the input Published.
	require.NoError(t, err)
	require.Equal(t, Published, s.inputs[op].state)
}

// TestHandleBumpEventTxPublishedSkipsDetailError verifies that a
// GetTransactionDetails error fails safe by skipping RemoveDescendants and
// CancelRebroadcast while still publishing the new sweep.
func TestHandleBumpEventTxPublishedSkipsDetailError(t *testing.T) {
	t.Parallel()

	// Arrange: Wire mocks with mempool confirming replacementTx and
	// GetTransactionDetails failing on the prior sweep.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)
	mempool := chainntnfs.NewMockMempoolWatcher()
	defer mempool.AssertExpectations(t)
	set := &MockInputSet{}
	defer set.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{
		Store:   store,
		Wallet:  wallet,
		Mempool: mempool,
	})
	inp := createMockInput(t, s, PendingPublish)
	set.On("Inputs").Return([]input.Input{inp}).Once()
	op := inp.OutPoint()

	replacementTx := newSweepTestTx(2, op)
	replacementHash := replacementTx.TxHash()
	supersededTx := newSweepTestTx(1, op)
	supersededHash := supersededTx.TxHash()

	mempool.On("LookupInputMempoolSpend", op).Return(
		fn.Some(*replacementTx),
	).Once()
	store.On("ListSweeps").Return(
		[]chainhash.Hash{supersededHash}, nil,
	).Once()
	wallet.On("FetchTx", supersededHash).Return(supersededTx, nil).Once()
	wallet.On("GetTransactionDetails", &supersededHash).Return(
		nil, errDummy,
	).Once()
	store.On("StoreTx", &TxRecord{
		Txid:      replacementHash,
		Published: true,
	}).Return(nil).Once()

	resp := &bumpResp{
		result: &BumpResult{
			Tx:    replacementTx,
			Event: TxPublished,
		},
		set: set,
	}

	// Act: Handle TxPublished while GetTransactionDetails returns an error.
	err := s.handleBumpEventTxPublished(resp)

	// Assert: Verify publish succeeds; deferred mock expectations fail if
	// RemoveDescendants or CancelRebroadcast is called after lookup error.
	require.NoError(t, err)
	require.Equal(t, Published, s.inputs[op].state)
}

// TestRemoveConflictSweepDescendantsSkipsPrunedAndFetchError verifies that the
// unified conflict scan cancels rebroadcast on (nil, nil) pruned lookups,
// continues past per-tx FetchTx errors, and prunes subsequent unconfirmed
// conflicting sweeps.
func TestRemoveConflictSweepDescendantsSkipsPrunedAndFetchError(t *testing.T) {
	t.Parallel()

	// Arrange: Configure ListSweeps with a pruned hash, a failing FetchTx
	// hash, and a live unconfirmed conflicting sweep.
	store := &MockSweeperStore{}
	defer store.AssertExpectations(t)
	wallet := &MockWallet{}
	defer wallet.AssertExpectations(t)

	s := New(&UtxoSweeperConfig{
		Store:  store,
		Wallet: wallet,
	})
	op := wire.OutPoint{
		Hash:  chainhash.Hash{0x33},
		Index: 0,
	}
	outpoints := map[wire.OutPoint]struct{}{
		op: {},
	}

	prunedHash := chainhash.Hash{0x44}
	fetchErrHash := chainhash.Hash{0x55}
	conflictTx := newSweepTestTx(1, op)
	conflictHash := conflictTx.TxHash()

	store.On("ListSweeps").Return([]chainhash.Hash{
		prunedHash,
		fetchErrHash,
		conflictHash,
	}, nil).Once()

	wallet.On("FetchTx", prunedHash).Return(nil, nil).Once()
	wallet.On("CancelRebroadcast", prunedHash).Once()
	wallet.On("FetchTx", fetchErrHash).Return(nil, errDummy).Once()
	wallet.On("FetchTx", conflictHash).Return(conflictTx, nil).Once()
	wallet.On("GetTransactionDetails", &conflictHash).Return(
		&lnwallet.TransactionDetail{
			BlockHash: nil,
		}, nil,
	).Once()
	wallet.On("RemoveDescendants", conflictTx).Return(nil).Once()
	wallet.On("CancelRebroadcast", conflictHash).Once()

	// Act: Run the direct conflict scan with no skip or cancel overrides.
	err := s.removeConflictSweepDescendants(
		outpoints, fn.None[chainhash.Hash](),
		fn.None[chainhash.Hash](),
	)

	// Assert: Verify the scan succeeds; deferred mock expectations prove
	// prunedHash was cancelled and conflictTx was pruned after fetchErr.
	require.NoError(t, err)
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
				s.monitorFeeBumpResult(set, resultChan, nil)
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

// TestHandleUpdateReqPreservesNoInputBatch checks that fee-bump parameter
// updates cannot remove an input's batching policy.
func TestHandleUpdateReqPreservesNoInputBatch(t *testing.T) {
	t.Parallel()

	s := New(&UtxoSweeperConfig{})
	inp := createMockInput(t, s, Published)
	op := inp.OutPoint()
	s.inputs[op].params.NoInputBatch = true

	_, err := s.handleUpdateReq(&updateReq{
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
			//nolint:ll
			return fn.Ok(lnwallet.AddrWithKey{
				DeliveryAddress: testPubKey.SerializeCompressed(),
			})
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
