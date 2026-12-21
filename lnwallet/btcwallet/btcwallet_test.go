package btcwallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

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

// TestIsSyncedWalletNotSyncedSuccess verifies that checkWalletSynced reports
// unsynced wallets as false without querying the chain backend when a valid
// wallet timestamp is already recorded, and falls back to the chain tip header
// timestamp when the wallet timestamp is missing or epoch zero.
func TestIsSyncedWalletNotSyncedSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Configure lagging wallet snapshots with and without a
	// committed block timestamp.
	bestHash := chainhash.Hash{1}
	otherHash := chainhash.Hash{2}
	now := time.Unix(1_700_000_000, 0)
	tipTime := now.Add(time.Hour)

	testCases := []struct {
		name           string
		syncedTo       waddrmgr.BlockStamp
		expectChainRPC bool
		expTimestamp   int64
	}{
		{
			name: "lagging wallet skips chain RPCs",
			syncedTo: waddrmgr.BlockStamp{
				Hash:      otherHash,
				Height:    9,
				Timestamp: now,
			},
			expectChainRPC: false,
			expTimestamp:   now.Unix(),
		},
		{
			name: "zero timestamp falls back to chain tip",
			syncedTo: waddrmgr.BlockStamp{
				Height: -1,
			},
			expectChainRPC: true,
			expTimestamp:   tipTime.Unix(),
		},
		{
			name: "epoch-zero falls back to chain tip",
			syncedTo: waddrmgr.BlockStamp{
				Hash:      otherHash,
				Height:    0,
				Timestamp: time.Unix(0, 0),
			},
			expectChainRPC: true,
			expTimestamp:   tipTime.Unix(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Mock the chain tip lookup only if it is
			// needed, so that any other chain RPC fails the test.
			chainBackend := &lnmock.MockChain{}
			if tc.expectChainRPC {
				chainBackend.On("GetBestBlock").Return(
					&bestHash, int32(10), nil,
				).Once()
				chainBackend.On(
					"GetBlockHeader", &bestHash,
				).Return(
					&wire.BlockHeader{Timestamp: tipTime},
					nil,
				).Once()
			}

			info := &wallet.SyncInfo{
				Synced:   false,
				SyncedTo: tc.syncedTo,
			}

			// Act: Evaluate sync status from the controller's
			// live snapshot while the wallet lags behind the
			// chain tip.
			synced, bestTs, err := checkWalletSynced(
				info, chainBackend,
			)

			// Assert: Verify false is returned with the expected
			// timestamp.
			require.NoError(t, err)
			require.False(t, synced)
			require.Equal(t, tc.expTimestamp, bestTs)
			chainBackend.AssertExpectations(t)
		})
	}
}

// TestIsSyncedHeaderFreshnessSuccess ensures that checkWalletSynced evaluates
// the 2-hour freshness window directly from SyncedTo.Timestamp without calling
// GetBlockHeader when a valid timestamp is present, and falls back to
// GetBlockHeader(&SyncedTo.Hash) only when the timestamp is missing/epoch zero.
func TestIsSyncedHeaderFreshnessSuccess(t *testing.T) {
	t.Parallel()

	bestHash := chainhash.Hash{1}
	now := time.Now()

	testCases := []struct {
		name            string
		walletTimestamp time.Time
		hdrTime         time.Time
		expectHeaderRPC bool
		expSynced       bool
		expTimestamp    int64
	}{
		{
			name:            "fresh timestamp skips header RPC",
			walletTimestamp: now,
			expectHeaderRPC: false,
			expSynced:       true,
			expTimestamp:    now.Unix(),
		},
		{
			name:            "stale timestamp skips header RPC",
			walletTimestamp: now.Add(-3 * time.Hour),
			expectHeaderRPC: false,
			expSynced:       false,
			expTimestamp:    now.Add(-3 * time.Hour).Unix(),
		},
		{
			name:            "zero timestamp uses fresh header",
			walletTimestamp: time.Time{},
			hdrTime:         now,
			expectHeaderRPC: true,
			expSynced:       true,
			expTimestamp:    now.Unix(),
		},
		{
			name:            "epoch-zero uses stale header",
			walletTimestamp: time.Unix(0, 0),
			hdrTime:         now.Add(-3 * time.Hour),
			expectHeaderRPC: true,
			expSynced:       false,
			expTimestamp:    now.Add(-3 * time.Hour).Unix(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Mock GetBlockHeader on the synced tip hash
			// only if it is needed, to assert that no chain RPC is
			// issued otherwise.
			chainBackend := &lnmock.MockChain{}
			if tc.expectHeaderRPC {
				chainBackend.On(
					"GetBlockHeader", &bestHash,
				).Return(
					&wire.BlockHeader{
						Timestamp: tc.hdrTime,
					}, nil,
				).Once()
			}

			info := &wallet.SyncInfo{
				Synced: true,
				SyncedTo: waddrmgr.BlockStamp{
					Hash:      bestHash,
					Height:    10,
					Timestamp: tc.walletTimestamp,
				},
			}

			// Act: Evaluate sync status for the synced snapshot.
			synced, bestTs, err := checkWalletSynced(
				info, chainBackend,
			)

			// Assert: Verify freshness verdict and timestamp match
			// expectations.
			require.NoError(t, err)
			require.Equal(t, tc.expSynced, synced)
			require.Equal(t, tc.expTimestamp, bestTs)
			chainBackend.AssertExpectations(t)
		})
	}
}

// TestWalletTxDetailToLnwalletSuccess verifies that walletTxDetailToLnwallet
// preserves owned and foreign previous outpoint flags, output details, and
// optional confirmation block metadata.
func TestWalletTxDetailToLnwalletSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Pre-configure an unconfirmed mixed-ownership tx fixture
	// (whose fee is left zero by btcwallet when any input is foreign) and
	// a confirmed tx fixture whose block timestamp overrides receipt time.
	ourAddr, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	ourPkScript, err := txscript.PayToAddrScript(ourAddr)
	require.NoError(t, err)
	const ourOutType = txscript.WitnessV0PubKeyHashTy
	ourAddrs := []address.Address{ourAddr}

	in1Op := wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 0}
	in2Op := wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 1}
	mixedTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: in1Op},
			{PreviousOutPoint: in2Op},
		},
		TxOut: []*wire.TxOut{{
			Value:    42_000,
			PkScript: ourPkScript,
		}},
	}
	var rawMixed bytes.Buffer
	require.NoError(t, mixedTx.Serialize(&rawMixed))
	mixedRawTx := rawMixed.Bytes()
	mixedHash := mixedTx.TxHash()

	in3Op := wire.OutPoint{Hash: chainhash.Hash{0x03}, Index: 0}
	confirmedTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: in3Op},
		},
		TxOut: []*wire.TxOut{{
			Value:    10_000,
			PkScript: ourPkScript,
		}},
	}
	var rawConfirmed bytes.Buffer
	require.NoError(t, confirmedTx.Serialize(&rawConfirmed))
	confirmedRawTx := rawConfirmed.Bytes()
	confirmedHash := confirmedTx.TxHash()

	blockHash := chainhash.Hash{0xbb}
	receivedAt := time.Unix(1_700_000_000, 0)

	testCases := []struct {
		name      string
		detail    *wallet.TxDetail
		expResult *lnwallet.TransactionDetail
	}{
		{
			name: "unconfirmed mixed owned and foreign prevouts",
			detail: &wallet.TxDetail{
				Hash:         mixedHash,
				Value:        42_000,
				Fee:          0,
				ReceivedTime: receivedAt,
				RawTx:        mixedRawTx,
				Label:        "mixed-inputs",
				PrevOuts: []wallet.PrevOut{
					{
						OutPoint: in1Op,
						IsOurs:   true,
					},
					{
						OutPoint: in2Op,
						IsOurs:   false,
					},
				},
				Outputs: []wallet.Output{
					{
						Type:      ourOutType,
						Addresses: ourAddrs,
						Index:     0,
						Amount:    42_000,
						PkScript:  ourPkScript,
						IsOurs:    true,
					},
				},
			},
			expResult: &lnwallet.TransactionDetail{
				Hash:      mixedHash,
				Value:     42_000,
				TotalFees: 0,
				Timestamp: receivedAt.Unix(),
				RawTx:     mixedRawTx,
				Label:     "mixed-inputs",
				PreviousOutpoints: []lnwallet.PreviousOutPoint{
					{
						OutPoint:    in1Op.String(),
						IsOurOutput: true,
					},
					{
						OutPoint:    in2Op.String(),
						IsOurOutput: false,
					},
				},
				OutputDetails: []lnwallet.OutputDetail{
					{
						OutputType:   ourOutType,
						Addresses:    ourAddrs,
						OutputIndex:  0,
						Value:        42_000,
						PkScript:     ourPkScript,
						IsOurAddress: true,
					},
				},
			},
		},
		{
			name: "confirmed block overrides timestamp",
			detail: &wallet.TxDetail{
				Hash:          confirmedHash,
				Value:         10_000,
				Confirmations: 3,
				ReceivedTime:  receivedAt,
				RawTx:         confirmedRawTx,
				PrevOuts: []wallet.PrevOut{{
					OutPoint: in3Op,
					IsOurs:   false,
				}},
				Outputs: []wallet.Output{{
					Type:      ourOutType,
					Addresses: ourAddrs,
					Index:     0,
					Amount:    10_000,
					PkScript:  ourPkScript,
					IsOurs:    true,
				}},
				Block: &wallet.BlockDetails{
					Hash:      blockHash,
					Height:    120,
					Timestamp: 1_700_000_600,
				},
			},
			expResult: &lnwallet.TransactionDetail{
				Hash:             confirmedHash,
				Value:            10_000,
				NumConfirmations: 3,
				BlockHash:        &blockHash,
				BlockHeight:      120,
				Timestamp:        1_700_000_600,
				RawTx:            confirmedRawTx,
				PreviousOutpoints: []lnwallet.PreviousOutPoint{
					{
						OutPoint:    in3Op.String(),
						IsOurOutput: false,
					},
				},
				OutputDetails: []lnwallet.OutputDetail{{
					OutputType:   ourOutType,
					Addresses:    ourAddrs,
					OutputIndex:  0,
					Value:        10_000,
					PkScript:     ourPkScript,
					IsOurAddress: true,
				}},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Act: Convert the managed wallet detail into an
			// lnwallet.TransactionDetail.
			got := walletTxDetailToLnwallet(testCase.detail)

			// Assert: Verify per-input ownership flags, output
			// details, and confirmed block timestamp override match
			// expected values.
			require.Equal(t, testCase.expResult, got)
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

// walletInfoMock mocks ManagedWallet.Info for testing BtcWallet methods that
// inspect wallet metadata and sync state.
type walletInfoMock struct {
	*wallet.Wallet

	mock.Mock
}

// Info returns the mocked local wallet snapshot.
func (w *walletInfoMock) Info(ctx context.Context) (*wallet.Info, error) {
	args := w.Called(ctx)
	info, _ := args.Get(0).(*wallet.Info)

	return info, args.Error(1)
}

// TestBtcWalletBirthdaySuccess verifies that BtcWallet.Birthday returns the
// master key birthday stored on the managed wallet info snapshot.
func TestBtcWalletBirthdaySuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Configure a mock managed wallet returning a known birthday
	// timestamp from Info.
	expected := time.Unix(1_719_792_000, 0).UTC()
	walletMock := &walletInfoMock{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})
	walletMock.On("Info", mock.Anything).Return(
		&wallet.Info{Birthday: expected}, nil,
	).Once()

	w := &BtcWallet{wallet: walletMock}

	// Act: Query the wallet master key birthday via BtcWallet.Birthday.
	got := w.Birthday()

	// Assert: Verify the returned birthday matches the info snapshot.
	require.Equal(t, expected, got)
}

// TestBtcWalletBirthdayError verifies that BtcWallet.Birthday returns the zero
// time when querying the managed wallet info fails.
func TestBtcWalletBirthdayError(t *testing.T) {
	t.Parallel()

	// Arrange: Configure a mock managed wallet whose Info query fails.
	walletMock := &walletInfoMock{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})
	walletMock.On("Info", mock.Anything).Return(
		(*wallet.Info)(nil), errors.New("wallet stopped"),
	).Once()

	w := &BtcWallet{wallet: walletMock}

	// Act: Call BtcWallet.Birthday while the underlying Info query fails.
	got := w.Birthday()

	// Assert: Verify the zero time is returned when wallet info fails.
	require.True(t, got.IsZero())
}

// TestWaitForBlockSuccess verifies that BtcWallet.WaitForBlock returns nil
// immediately when the wallet tip already meets or exceeds the target block,
// and waits across poll ticks until Info reports the target height and hash.
func TestWaitForBlockSuccess(t *testing.T) {
	t.Parallel()

	hashA := chainhash.Hash{0xaa}
	hashB := chainhash.Hash{0xbb}

	testCases := []struct {
		name         string
		stamps       []waddrmgr.BlockStamp
		targetHeight int32
		targetHash   chainhash.Hash
	}{
		{
			name: "immediate hit at target height and hash",
			stamps: []waddrmgr.BlockStamp{
				{
					Height: 905,
					Hash:   hashA,
				},
			},
			targetHeight: 905,
			targetHash:   hashA,
		},
		{
			name: "already past target height",
			stamps: []waddrmgr.BlockStamp{
				{
					Height: 910,
					Hash:   hashB,
				},
			},
			targetHeight: 905,
			targetHash:   hashA,
		},
		{
			name: "catches up across poll ticks",
			stamps: []waddrmgr.BlockStamp{
				{
					Height: 904,
					Hash:   hashA,
				},
				{
					Height: 905,
					Hash:   hashB,
				},
			},
			targetHeight: 905,
			targetHash:   hashB,
		},
		{
			name: "waits for matching hash on same-height reorg",
			stamps: []waddrmgr.BlockStamp{
				{
					Height: 905,
					Hash:   hashA,
				},
				{
					Height: 905,
					Hash:   hashB,
				},
			},
			targetHeight: 905,
			targetHash:   hashB,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Arrange Info expectations returning each configured
			// synced block stamp in sequence.
			walletMock := &walletInfoMock{}
			t.Cleanup(func() {
				walletMock.AssertExpectations(t)
			})

			for _, stamp := range testCase.stamps {
				info := &wallet.Info{SyncedTo: stamp}
				walletMock.On(
					"Info", mock.Anything,
				).Return(info, nil).Once()
			}

			b := &BtcWallet{wallet: walletMock}

			ctx, cancel := context.WithTimeout(
				t.Context(), 2*time.Second,
			)
			defer cancel()

			// Wait for the target block through BtcWallet.
			err := b.WaitForBlock(
				ctx, testCase.targetHeight,
				testCase.targetHash,
			)

			// Assert WaitForBlock succeeds once Info reaches the
			// target block.
			require.NoError(t, err)
		})
	}
}

// TestWaitForBlockError verifies that BtcWallet.WaitForBlock returns context
// cancellation, deadline expiration, and store lookup errors without hanging.
func TestWaitForBlockError(t *testing.T) {
	t.Parallel()

	targetHash := chainhash.Hash{0xaa}

	t.Run("pre-canceled context", func(t *testing.T) {
		t.Parallel()

		// Arrange an already-canceled context and a mock with no Info
		// expectation so any store lookup fails AssertExpectations.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		walletMock := &walletInfoMock{}
		t.Cleanup(func() {
			walletMock.AssertExpectations(t)
		})

		b := &BtcWallet{wallet: walletMock}

		// Invoke WaitForBlock with the canceled context.
		err := b.WaitForBlock(ctx, 905, targetHash)

		// Assert cancellation is returned immediately.
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("deadline exceeded on stale hash at target height",
		func(t *testing.T) {
			t.Parallel()

			// Arrange a timeout long enough for multiple polls
			// while the wallet remains on an old block hash at the
			// target height.
			ctx, cancel := context.WithTimeout(
				t.Context(), 250*time.Millisecond,
			)
			defer cancel()

			walletMock := &walletInfoMock{}
			t.Cleanup(func() {
				walletMock.AssertExpectations(t)
			})

			staleInfo := &wallet.Info{
				SyncedTo: waddrmgr.BlockStamp{
					Height: 905,
					Hash:   chainhash.Hash{0xbb},
				},
			}
			walletMock.On(
				"Info", mock.Anything,
			).Return(staleInfo, nil)

			b := &BtcWallet{wallet: walletMock}

			// Wait until the context deadline expires.
			err := b.WaitForBlock(ctx, 905, targetHash)

			// Assert deadline expiration is surfaced cleanly.
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})

	t.Run("store lookup error", func(t *testing.T) {
		t.Parallel()

		// Arrange a failing local Info query.
		lookupErr := errors.New("store unavailable")
		walletMock := &walletInfoMock{}
		t.Cleanup(func() {
			walletMock.AssertExpectations(t)
		})

		walletMock.On(
			"Info", mock.Anything,
		).Return(nil, lookupErr).Once()

		b := &BtcWallet{wallet: walletMock}

		// Invoke WaitForBlock with a live context.
		err := b.WaitForBlock(t.Context(), 905, targetHash)

		// Assert the underlying store error is propagated.
		require.ErrorIs(t, err, lookupErr)
	})
}

// TestFetchTxSuccess verifies that FetchTx returns stored txns and maps
// wallet.ErrTxNotFound to (nil, nil).
func TestFetchTxSuccess(t *testing.T) {
	t.Parallel()

	foundTx := wire.NewMsgTx(2)
	foundTx.AddTxIn(&wire.TxIn{})
	foundTx.AddTxOut(wire.NewTxOut(1, nil))
	var raw bytes.Buffer
	require.NoError(t, foundTx.Serialize(&raw))
	testCases := []struct {
		name       string
		txHash     chainhash.Hash
		mockRes    *wallet.TxDetail
		mockErr    error
		expectedTx *wire.MsgTx
	}{
		{
			name:       "found tx",
			txHash:     chainhash.Hash{1},
			mockRes:    &wallet.TxDetail{RawTx: raw.Bytes()},
			expectedTx: foundTx,
		},
		{
			name:   "wrapped missing tx returns nil",
			txHash: chainhash.Hash{3},
			mockErr: fmt.Errorf(
				"missing: %w", wallet.ErrTxNotFound,
			),
			expectedTx: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: configure a mock wallet backend expecting a
			// single GetTx lookup for tc.txHash.
			backend := &publishLabelWallet{}
			defer backend.AssertExpectations(t)
			backend.On("GetTx", mock.Anything, tc.txHash).Return(
				tc.mockRes, tc.mockErr,
			).Once()
			bw := &BtcWallet{wallet: backend}

			// Act: query FetchTx with tc.txHash.
			got, err := bw.FetchTx(tc.txHash)

			// Assert: no error is returned and the returned tx
			// matches tc.expectedTx.
			require.NoError(t, err)
			if tc.expectedTx == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.expectedTx.TxHash(), got.TxHash())
		})
	}
}

// TestFetchTxError verifies that FetchTx propagates unexpected database errors.
func TestFetchTxError(t *testing.T) {
	t.Parallel()

	// Arrange: configure the mock wallet backend to fail with an unexpected
	// error unrelated to ErrTxNotFound on a single GetTx lookup.
	dbErr := errors.New("unexpected wallet db error")
	txHash := chainhash.Hash{4}
	backend := &publishLabelWallet{}
	defer backend.AssertExpectations(t)
	backend.On("GetTx", mock.Anything, txHash).Return(
		(*wallet.TxDetail)(nil), dbErr,
	).Once()
	bw := &BtcWallet{wallet: backend}

	// Act: query FetchTx with txHash.
	got, err := bw.FetchTx(txHash)

	// Assert: the unexpected error is propagated with a nil tx.
	require.ErrorIs(t, err, dbErr)
	require.Nil(t, got)
}
