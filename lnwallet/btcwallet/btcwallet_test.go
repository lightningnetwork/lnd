package btcwallet

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// lockedOutpointWallet simulates an output held by btcwallet's memory locker.
type lockedOutpointWallet struct {
	wallet.Interface
	leaseCalled bool
}

// syncStateWallet is a minimal wallet backend for testing IsSynced.
type syncStateWallet struct {
	wallet.Interface

	chainSynced bool
	syncState   waddrmgr.BlockStamp
}

// ChainSynced reports whether the chain backend has completed its initial
// synchronization.
func (w *syncStateWallet) ChainSynced() bool {
	return w.chainSynced
}

// SyncedTo returns the wallet's current processed block stamp.
func (w *syncStateWallet) SyncedTo() waddrmgr.BlockStamp {
	return w.syncState
}

// LockedOutpoint reports that the test output is already locked in memory.
func (w *lockedOutpointWallet) LockedOutpoint(wire.OutPoint) bool {
	return true
}

// LeaseOutput records an unexpected attempt to lease the locked output.
func (w *lockedOutpointWallet) LeaseOutput(wtxmgr.LockID, wire.OutPoint,
	time.Duration) (time.Time, error) {

	w.leaseCalled = true
	return time.Time{}, nil
}

// TestLeaseOutputRejectsInMemoryLock verifies that the legacy lease path
// preserves the in-memory double-lock guard.
func TestLeaseOutputRejectsInMemoryLock(t *testing.T) {
	t.Parallel()

	backend := &lockedOutpointWallet{}
	wallet := &BtcWallet{wallet: backend}

	_, err := wallet.LeaseOutput(
		wtxmgr.LockID{}, wire.OutPoint{}, time.Minute,
	)
	require.ErrorIs(t, err, wtxmgr.ErrOutputAlreadyLocked)
	require.False(t, backend.leaseCalled)
}

// TestIsSyncedBlockStamp ensures that IsSynced compares the complete wallet
// block stamp with the chain source, not only its height.
func TestIsSyncedBlockStamp(t *testing.T) {
	t.Parallel()

	bestHash := chainhash.Hash{1}
	otherHash := chainhash.Hash{2}

	testCases := []struct {
		name      string
		syncState waddrmgr.BlockStamp
		expSynced bool
	}{
		{
			name: "wallet behind",
			syncState: waddrmgr.BlockStamp{
				Hash:   otherHash,
				Height: 9,
			},
		},
		{
			name: "wallet ahead",
			syncState: waddrmgr.BlockStamp{
				Hash:   otherHash,
				Height: 11,
			},
		},
		{
			name: "competing tip",
			syncState: waddrmgr.BlockStamp{
				Hash:   otherHash,
				Height: 10,
			},
		},
		{
			name: "matching tip",
			syncState: waddrmgr.BlockStamp{
				Hash:      bestHash,
				Height:    10,
				Timestamp: time.Now(),
			},
			expSynced: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			chainBackend := &lnmock.MockChain{}
			chainBackend.On("GetBestBlock").Return(
				&bestHash, int32(10), nil,
			).Once()
			if testCase.expSynced {
				header := &wire.BlockHeader{
					Timestamp: time.Now(),
				}
				chainBackend.On(
					"GetBlockHeader", &bestHash,
				).Return(
					header, nil,
				).Once()
			}

			walletBackend := &syncStateWallet{
				chainSynced: true,
				syncState:   testCase.syncState,
			}
			wallet := &BtcWallet{
				wallet: walletBackend,
				cfg: &Config{
					ChainSource: chainBackend,
				},
			}

			synced, _, err := wallet.IsSynced()
			require.NoError(t, err)
			require.Equal(t, testCase.expSynced, synced)
			chainBackend.AssertExpectations(t)
		})
	}
}

type previousOutpointsTest struct {
	name     string
	tx       *wire.MsgTx
	myInputs []wallet.TransactionSummaryInput
	expRes   []lnwallet.PreviousOutPoint
}

var previousOutpointsTests = []previousOutpointsTest{{
	name: "both outpoints are wallet controlled",
	tx: &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{Index: 0},
		}, {
			PreviousOutPoint: wire.OutPoint{Index: 1},
		}},
	},
	myInputs: []wallet.TransactionSummaryInput{{
		Index: 0,
	}, {
		Index: 1,
	}},
	expRes: []lnwallet.PreviousOutPoint{{
		OutPoint:    wire.OutPoint{Index: 0}.String(),
		IsOurOutput: true,
	}, {
		OutPoint:    wire.OutPoint{Index: 1}.String(),
		IsOurOutput: true,
	}},
}, {
	name: "only one outpoint is wallet controlled",
	tx: &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{Index: 0},
		}, {
			PreviousOutPoint: wire.OutPoint{Index: 1},
		}},
	},
	myInputs: []wallet.TransactionSummaryInput{{
		Index: 0,
	}, {
		Index: 2,
	}},
	expRes: []lnwallet.PreviousOutPoint{{
		OutPoint:    wire.OutPoint{Index: 0}.String(),
		IsOurOutput: true,
	}, {
		OutPoint:    wire.OutPoint{Index: 1}.String(),
		IsOurOutput: false,
	}},
}, {
	name: "no outpoint is wallet controlled",
	tx: &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{Index: 0},
		}, {
			PreviousOutPoint: wire.OutPoint{Index: 1},
		}},
	},
	myInputs: []wallet.TransactionSummaryInput{{
		Index: 2,
	}, {
		Index: 3,
	}},
	expRes: []lnwallet.PreviousOutPoint{{
		OutPoint:    wire.OutPoint{Index: 0}.String(),
		IsOurOutput: false,
	}, {
		OutPoint:    wire.OutPoint{Index: 1}.String(),
		IsOurOutput: false,
	}},
}, {
	name: "tx is empty",
	tx: &wire.MsgTx{
		TxIn: []*wire.TxIn{},
	},
	myInputs: []wallet.TransactionSummaryInput{{
		Index: 2,
	}, {
		Index: 3,
	}},
	expRes: []lnwallet.PreviousOutPoint{},
}, {
	name: "wallet controlled input set is empty",
	tx: &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{Index: 0},
		}, {
			PreviousOutPoint: wire.OutPoint{Index: 1},
		}},
	},
	myInputs: []wallet.TransactionSummaryInput{},
	expRes: []lnwallet.PreviousOutPoint{{
		OutPoint:    wire.OutPoint{Index: 0}.String(),
		IsOurOutput: false,
	}, {
		OutPoint:    wire.OutPoint{Index: 1}.String(),
		IsOurOutput: false,
	}},
}}

// TestPreviousOutpoints tests if we are able to get the previous
// outpoints correctly.
func TestPreviousOutpoints(t *testing.T) {
	for _, test := range previousOutpointsTests {
		t.Run(test.name, func(t *testing.T) {
			respOutpoints := getPreviousOutpoints(
				test.tx, test.myInputs,
			)

			for idx, respOutpoint := range respOutpoints {
				expRes := test.expRes[idx]
				require.Equal(
					t, expRes.OutPoint,
					respOutpoint.OutPoint,
				)
				require.Equal(
					t, expRes.IsOurOutput,
					respOutpoint.IsOurOutput,
				)
			}
		})
	}
}

// TestTransactionDetailsPage verifies the bounds returned for transaction
// pagination, including requests that would overflow with uint32 addition.
func TestTransactionDetailsPage(t *testing.T) {
	t.Parallel()

	txDetails := []*lnwallet.TransactionDetail{{}, {}, {}, {}}

	testCases := []struct {
		name          string
		offset        uint32
		limit         uint32
		expectedPage  []*lnwallet.TransactionDetail
		expectedFirst uint64
		expectedLast  uint64
	}{
		{
			name:          "zero limit returns remainder",
			offset:        1,
			expectedPage:  txDetails[1:],
			expectedFirst: 1,
			expectedLast:  3,
		},
		{
			name:          "limit selects page",
			offset:        1,
			limit:         2,
			expectedPage:  txDetails[1:3],
			expectedFirst: 1,
			expectedLast:  2,
		},
		{
			name:          "limit exceeds remainder",
			offset:        2,
			limit:         10,
			expectedPage:  txDetails[2:],
			expectedFirst: 2,
			expectedLast:  3,
		},
		{
			name:          "offset plus limit exceeds uint32",
			offset:        1,
			limit:         math.MaxUint32,
			expectedPage:  txDetails[1:],
			expectedFirst: 1,
			expectedLast:  3,
		},
		{
			name:         "offset equals transaction count",
			offset:       uint32(len(txDetails)),
			limit:        1,
			expectedPage: []*lnwallet.TransactionDetail{},
		},
		{
			name:         "maximum offset",
			offset:       math.MaxUint32,
			limit:        1,
			expectedPage: []*lnwallet.TransactionDetail{},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			page, first, last := transactionDetailsPage(
				txDetails, testCase.offset, testCase.limit,
			)

			require.Equal(t, testCase.expectedPage, page)
			require.Equal(t, testCase.expectedFirst, first)
			require.Equal(t, testCase.expectedLast, last)
		})
	}
}

// TestCheckMempoolAcceptance asserts the CheckMempoolAcceptance behaves as
// expected.
func TestCheckMempoolAcceptance(t *testing.T) {
	t.Parallel()

	rt := require.New(t)

	// Create a mock chain.Interface.
	mockChain := &lnmock.MockChain{}
	defer mockChain.AssertExpectations(t)

	// Create a test tx and a test max feerate.
	tx := wire.NewMsgTx(2)
	maxFeeRate := float64(0)

	// Create a test wallet.
	wallet := &BtcWallet{
		chain: mockChain,
	}

	// Assert that when the chain backend doesn't support
	// `TestMempoolAccept`, an error is returned.
	//
	// Mock the chain backend to not support `TestMempoolAccept`.
	mockChain.On("TestMempoolAccept", []*wire.MsgTx{tx}, maxFeeRate).Return(
		nil, rpcclient.ErrBackendVersion).Once()

	err := wallet.CheckMempoolAcceptance(tx)
	rt.ErrorIs(err, rpcclient.ErrBackendVersion)

	// Assert that when the chain backend doesn't implement
	// `TestMempoolAccept`, an error is returned.
	//
	// Mock the chain backend to not support `TestMempoolAccept`.
	mockChain.On("TestMempoolAccept", []*wire.MsgTx{tx}, maxFeeRate).Return(
		nil, chain.ErrUnimplemented).Once()

	// Now call the method under test.
	err = wallet.CheckMempoolAcceptance(tx)
	rt.ErrorIs(err, chain.ErrUnimplemented)

	// Assert that when the returned results are not as expected, an error
	// is returned.
	//
	// Mock the chain backend to return more than one result.
	results := []*btcjson.TestMempoolAcceptResult{
		{Txid: "txid1", Allowed: true},
		{Txid: "txid2", Allowed: false},
	}
	mockChain.On("TestMempoolAccept", []*wire.MsgTx{tx}, maxFeeRate).Return(
		results, nil).Once()

	// Now call the method under test.
	err = wallet.CheckMempoolAcceptance(tx)
	rt.ErrorContains(err, "expected 1 result from TestMempoolAccept")

	// Assert that when the tx is rejected, the reason is converted to an
	// RPC error and returned.
	//
	// Mock the chain backend to return one result.
	results = []*btcjson.TestMempoolAcceptResult{{
		Txid:         tx.TxHash().String(),
		Allowed:      false,
		RejectReason: "insufficient fee",
	}}
	mockChain.On("TestMempoolAccept", []*wire.MsgTx{tx}, maxFeeRate).Return(
		results, nil).Once()
	mockChain.On("MapRPCErr", mock.Anything).Return(
		chain.ErrInsufficientFee).Once()

	// Now call the method under test.
	err = wallet.CheckMempoolAcceptance(tx)
	rt.ErrorIs(err, chain.ErrInsufficientFee)

	// Assert that when the tx is accepted, no error is returned.
	//
	// Mock the chain backend to return one result.
	results = []*btcjson.TestMempoolAcceptResult{
		{Txid: tx.TxHash().String(), Allowed: true},
	}
	mockChain.On("TestMempoolAccept", []*wire.MsgTx{tx}, maxFeeRate).Return(
		results, nil).Once()

	// Now call the method under test.
	err = wallet.CheckMempoolAcceptance(tx)
	rt.NoError(err)
}

// txLookupWalletMock mocks btcwallet.Interface transaction lookup methods for
// unit-testing BtcWallet.FetchTx and BtcWallet.GetTransactionDetails.
type txLookupWalletMock struct {
	wallet.Interface
	mock.Mock
}

// Compile-time check that txLookupWalletMock implements wallet.Interface.
var _ wallet.Interface = (*txLookupWalletMock)(nil)

// GetTransaction returns the mocked transaction lookup result for txHash.
func (m *txLookupWalletMock) GetTransaction(
	txHash chainhash.Hash) (*wallet.GetTransactionResult, error) {

	args := m.Called(txHash)
	res, _ := args.Get(0).(*wallet.GetTransactionResult)

	return res, args.Error(1)
}

// TestFetchTxSuccess verifies that BtcWallet.FetchTx maps wrapped
// wallet.ErrNoTx errors to (nil, nil) per the WalletController.FetchTx
// contract and returns the underlying transaction when found.
func TestFetchTxSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Prepare a missing tx hash with a wrapped ErrNoTx sentinel
	// and a decodable existing wallet tx keyed by its actual tx hash.
	missingHash := chainhash.Hash{0xaa}
	existingTx := wire.NewMsgTx(2)
	existingTx.AddTxIn(wire.NewTxIn(
		&wire.OutPoint{
			Hash:  chainhash.Hash{0x01},
			Index: 0,
		},
		nil, nil,
	))
	p2wpkhScript := make([]byte, 22)
	p2wpkhScript[0] = 0x00
	p2wpkhScript[1] = 0x14
	existingTx.AddTxOut(wire.NewTxOut(1000, p2wpkhScript))
	existingHash := existingTx.TxHash()
	missingErr := fmt.Errorf("%w: txid %v", wallet.ErrNoTx, missingHash)

	testCases := []struct {
		name   string
		txHash chainhash.Hash
		result *wallet.GetTransactionResult
		err    error
		expTx  *wire.MsgTx
	}{
		{
			name:   "missing tx maps ErrNoTx to nil",
			txHash: missingHash,
			result: nil,
			err:    missingErr,
			expTx:  nil,
		},
		{
			name:   "found tx returns summary tx",
			txHash: existingHash,
			result: &wallet.GetTransactionResult{
				Summary: wallet.TransactionSummary{
					Tx: existingTx,
				},
			},
			err:   nil,
			expTx: existingTx,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Wire BtcWallet with a mock expecting one
			// GetTransaction lookup for the test case's tx hash.
			mockWallet := &txLookupWalletMock{}
			defer mockWallet.AssertExpectations(t)

			mockWallet.On("GetTransaction", tc.txHash).Return(
				tc.result, tc.err,
			).Once()

			w := &BtcWallet{
				wallet: mockWallet,
			}

			// Act: Fetch the transaction through BtcWallet.FetchTx.
			gotTx, err := w.FetchTx(tc.txHash)

			// Assert: Confirm FetchTx succeeds with the expected
			// nil or non-nil transaction.
			require.NoError(t, err)
			require.Equal(t, tc.expTx, gotTx)
		})
	}
}

// TestFetchTxError verifies that BtcWallet.FetchTx propagates unexpected
// backend lookup errors unchanged.
func TestFetchTxError(t *testing.T) {
	t.Parallel()

	// Arrange: Configure the wallet mock to return a non-ErrNoTx database
	// error on GetTransaction.
	txHash := chainhash.Hash{0xbb}
	dbErr := errors.New("wallet database unavailable")

	mockWallet := &txLookupWalletMock{}
	defer mockWallet.AssertExpectations(t)

	mockWallet.On("GetTransaction", txHash).Return(
		nil, dbErr,
	).Once()

	w := &BtcWallet{
		wallet: mockWallet,
	}

	// Act: Fetch the transaction hash while the backend lookup fails.
	gotTx, err := w.FetchTx(txHash)

	// Assert: Verify the unexpected backend error is returned with a nil
	// transaction.
	require.Nil(t, gotTx)
	require.ErrorIs(t, err, dbErr)
}

// TestGetTransactionDetailsPreservesMinedBlockHash verifies that
// BtcWallet.GetTransactionDetails preserves mined BlockHash, BlockHeight, and
// the base wallet's non-negative confirmation count both when a mined tx is
// recorded ahead of the wallet's synced tip and when it has positive
// confirmations.
func TestGetTransactionDetailsPreservesMinedBlockHash(t *testing.T) {
	t.Parallel()

	// Arrange: Serialize a valid mined transaction with a standard P2WPKH
	// output so minedTransactionsToDetails can decode it cleanly.
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(
		&wire.OutPoint{
			Hash:  chainhash.Hash{0x01},
			Index: 0,
		},
		nil, nil,
	))

	p2wpkhScript := make([]byte, 22)
	p2wpkhScript[0] = 0x00
	p2wpkhScript[1] = 0x14
	tx.AddTxOut(wire.NewTxOut(1000, p2wpkhScript))

	var rawTx bytes.Buffer
	require.NoError(t, tx.Serialize(&rawTx))

	txHash := tx.TxHash()
	blockHash := chainhash.Hash{0x02}

	testCases := []struct {
		name             string
		height           int32
		confirmations    int32
		expHeight        int32
		expConfirmations int32
	}{
		{
			name:             "mined two heights ahead of tip",
			height:           202,
			confirmations:    0,
			expHeight:        202,
			expConfirmations: 0,
		},
		{
			name:             "confirmed transaction",
			height:           200,
			confirmations:    6,
			expHeight:        200,
			expConfirmations: 6,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Configure the wallet mock to return the
			// mined GetTransactionResult for this confirmation
			// state.
			mockWallet := &txLookupWalletMock{}
			defer mockWallet.AssertExpectations(t)

			result := &wallet.GetTransactionResult{
				Summary: wallet.TransactionSummary{
					Hash:        &txHash,
					Tx:          tx,
					Transaction: rawTx.Bytes(),
				},
				Height:        tc.height,
				BlockHash:     &blockHash,
				Confirmations: tc.confirmations,
			}

			mockWallet.On("GetTransaction", txHash).Return(
				result, nil,
			).Once()

			w := &BtcWallet{
				wallet:    mockWallet,
				netParams: &chaincfg.RegressionNetParams,
			}

			// Act: Fetch transaction details for the mined tx.
			detail, err := w.GetTransactionDetails(&txHash)

			// Assert: Confirm mined block metadata and the base
			// wallet's non-negative confirmation count are
			// preserved.
			require.NoError(t, err)
			require.Equal(t, &blockHash, detail.BlockHash)
			require.Equal(t, tc.expHeight, detail.BlockHeight)
			require.Equal(
				t, tc.expConfirmations, detail.NumConfirmations,
			)
		})
	}
}
