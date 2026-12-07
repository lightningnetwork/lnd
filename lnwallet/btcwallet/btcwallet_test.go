package btcwallet

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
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
	*wallet.Wallet
}

// syncStateWallet is a minimal wallet backend for testing IsSynced.
type syncStateWallet struct {
	*wallet.Wallet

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

// derivePrivKeyByBIP32PathForTest resolves path via BtcWallet.resolveBIP32Path
// and derives the corresponding private key from the internal wallet for test
// fixtures.
func derivePrivKeyByBIP32PathForTest(w *BtcWallet,
	path []uint32) (*btcec.PrivateKey, error) {

	walletPath, err := w.resolveBIP32Path(path)
	if err != nil {
		return nil, err
	}

	return w.wallet.DerivePrivKey(context.Background(), walletPath)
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

// publishLabelWallet is a minimal mock ManagedWallet for testing post-broadcast
// label persistence in PublishTransaction.
type publishLabelWallet struct {
	*wallet.Wallet

	mock.Mock
}

// GetTx returns the mocked tx detail lookup result.
func (w *publishLabelWallet) GetTx(ctx context.Context,
	txid chainhash.Hash) (*wallet.TxDetail, error) {

	args := w.Called(ctx, txid)
	detail, _ := args.Get(0).(*wallet.TxDetail)

	return detail, args.Error(1)
}

// Broadcast returns the mocked network broadcast outcome.
func (w *publishLabelWallet) Broadcast(ctx context.Context, tx *wire.MsgTx,
	label string) error {

	args := w.Called(ctx, tx, label)

	return args.Error(0)
}

// LabelTx returns the mocked label update outcome.
func (w *publishLabelWallet) LabelTx(ctx context.Context, txid chainhash.Hash,
	label string) error {

	args := w.Called(ctx, txid, label)

	return args.Error(0)
}

// TestPublishTransactionLabelOnKnownTxSuccess verifies that PublishTransaction
// persists a non-empty label when Broadcast returns nil early without having
// stored the label on an already-known or already-confirmed tx.
func TestPublishTransactionLabelOnKnownTxSuccess(t *testing.T) {
	t.Parallel()

	// Arrange a valid funded tx that is already tracked without a label,
	// where Broadcast returns nil without setting the requested label so
	// PublishTransaction must call LabelTx afterward.
	const label = "channel-close"
	pkScript, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_0).
		AddData(make([]byte, 20)).
		Script()
	require.NoError(t, err)

	tx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{0x01},
				Index: 0,
			},
		}},
		TxOut: []*wire.TxOut{{
			Value:    50_000,
			PkScript: pkScript,
		}},
	}
	txHash := tx.TxHash()
	knownTx := &wallet.TxDetail{
		Hash:   txHash,
		Status: wallet.TxStatusPublished,
		Label:  "",
	}

	walletMock := &publishLabelWallet{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})

	walletMock.On("GetTx", mock.Anything, txHash).
		Return(knownTx, nil).Twice()
	walletMock.On("Broadcast", mock.Anything, tx, label).
		Return(nil).Once()
	walletMock.On("LabelTx", mock.Anything, txHash, label).
		Return(nil).Once()

	b := &BtcWallet{wallet: walletMock}

	// Act by publishing the tx with a non-empty label.
	err = b.PublishTransaction(tx, label)

	// Assert publication succeeds and mock cleanup verifies LabelTx ran.
	require.NoError(t, err)
}
