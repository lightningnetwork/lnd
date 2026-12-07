package btcwallet

import (
	"bytes"
	"context"
	"errors"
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

// TestIsSyncedWalletNotSyncedSuccess verifies that checkWalletSynced reports
// unsynced wallets as false and returns the chain tip header timestamp for
// catch-up progress reporting.
func TestIsSyncedWalletNotSyncedSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Configure a lagging wallet snapshot and mock the chain tip
	// lookup needed during catch-up.
	bestHash := chainhash.Hash{1}
	otherHash := chainhash.Hash{2}
	now := time.Unix(1_700_000_000, 0)
	tipTime := now.Add(time.Hour)

	chainBackend := &lnmock.MockChain{}
	chainBackend.On("GetBestBlock").Return(
		&bestHash, int32(10), nil,
	).Once()
	chainBackend.On("GetBlockHeader", &bestHash).Return(
		&wire.BlockHeader{Timestamp: tipTime}, nil,
	).Once()

	info := &wallet.SyncInfo{
		Synced: false,
		SyncedTo: waddrmgr.BlockStamp{
			Hash:      otherHash,
			Height:    9,
			Timestamp: now,
		},
	}

	// Act: Evaluate sync status from the controller's live snapshot
	// while the wallet lags behind the chain tip.
	synced, bestTs, err := checkWalletSynced(info, chainBackend)

	// Assert: Verify false is returned with the chain tip timestamp.
	require.NoError(t, err)
	require.False(t, synced)
	require.Equal(t, tipTime.Unix(), bestTs)
	chainBackend.AssertExpectations(t)
}

// TestIsSyncedHeaderFreshnessSuccess ensures that checkWalletSynced checks the
// 2-hour freshness window directly against SyncedTo.Hash without issuing a
// duplicate GetBestBlock call when the controller already reports synced.
func TestIsSyncedHeaderFreshnessSuccess(t *testing.T) {
	t.Parallel()

	bestHash := chainhash.Hash{1}
	now := time.Now()

	testCases := []struct {
		name      string
		hdrTime   time.Time
		expSynced bool
	}{
		{
			name:      "fresh header reports synced",
			hdrTime:   now,
			expSynced: true,
		},
		{
			name:      "stale header reports unsynced",
			hdrTime:   now.Add(-3 * time.Hour),
			expSynced: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Mock only GetBlockHeader on the synced tip
			// hash to assert no duplicate GetBestBlock is called.
			chainBackend := &lnmock.MockChain{}
			chainBackend.On("GetBlockHeader", &bestHash).Return(
				&wire.BlockHeader{Timestamp: tc.hdrTime}, nil,
			).Once()

			info := &wallet.SyncInfo{
				Synced: true,
				SyncedTo: waddrmgr.BlockStamp{
					Hash:      bestHash,
					Height:    10,
					Timestamp: tc.hdrTime,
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
			require.Equal(t, tc.hdrTime.Unix(), bestTs)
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
