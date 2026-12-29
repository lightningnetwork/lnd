//go:build walletrpc
// +build walletrpc

package walletrpc

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwallet/chanfunding"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// TestMarshallLeasesIncludesSpendProgress verifies that lease responses
// report the no-expiry lifetime alongside the stored spend height.
func TestMarshallLeasesIncludesSpendProgress(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		depth       uint32
		spendHeight int32
		noExpiry    bool
	}{
		{
			depth:       0,
			spendHeight: 0,
			noExpiry:    false,
		},
		{
			depth:       1,
			spendHeight: 123,
			noExpiry:    true,
		},
	}
	for _, testCase := range testCases {
		testName := fmt.Sprintf("depth %d", testCase.depth)
		t.Run(testName, func(t *testing.T) {
			t.Parallel()

			// Arrange timed and no-expiry wallet lifetimes so their
			// response flags can distinguish them without a count.
			lockedOutput := &wtxmgr.LockedOutput{
				Outpoint:               wire.OutPoint{Index: 2},
				LockID:                 wtxmgr.LockID{1},
				Expiration:             time.Unix(123, 0),
				ReleaseAfterSpendConfs: testCase.depth,
				ConfirmedSpendHeight:   testCase.spendHeight,
			}
			locks := []*wallet.ListLeasedOutputResult{{
				LockedOutput: lockedOutput,
				Value:        1000,
				PkScript:     []byte{0x51},
			}}

			// Act by converting the same lease metadata returned by
			// funding and listing through their shared marshaller.
			rpcLocks := marshallLeases(locks)

			// Assert the boolean reports the lifetime and preserves
			// the independent spend-height readback.
			require.Len(t, rpcLocks, 1)
			require.Equal(
				t, testCase.noExpiry, rpcLocks[0].NoExpiry,
			)
			require.Equal(
				t, testCase.spendHeight,
				rpcLocks[0].ConfirmedSpendHeight,
			)
		})
	}
}

// TestWitnessTypeMapping tests that the two witness type enums in the `input`
// package and the `walletrpc` package remain equal.
func TestWitnessTypeMapping(t *testing.T) {
	t.Parallel()

	// Tests that both enum types have the same length except the
	// UNKNOWN_WITNESS type which is only present in the walletrpc
	// witness type enum.
	require.Equal(
		t, len(allWitnessTypes), len(WitnessType_name)-1,
		"number of witness types should match proto definition",
	)

	// Tests that the string representations of both enum types are
	// equivalent.
	for witnessType, witnessTypeProto := range allWitnessTypes {
		// Redeclare to avoid loop variables being captured
		// by func literal.

		t.Run(witnessType.String(), func(tt *testing.T) {
			tt.Parallel()

			witnessTypeName := witnessType.String()
			witnessTypeName = strings.ToUpper(witnessTypeName)
			witnessTypeProtoName := witnessTypeProto.String()
			witnessTypeProtoName = strings.ReplaceAll(
				witnessTypeProtoName, "_", "",
			)

			require.Equal(
				t, witnessTypeName, witnessTypeProtoName,
				"mapped witness types should be named the same",
			)
		})
	}
}

type mockCoinSelectionLocker struct {
	fail bool
}

// noExpiryLeaseWallet checks lease acquisition and renewal through the public
// handler without substituting another implementation of lease lifetime rules.
type noExpiryLeaseWallet struct {
	lnwallet.WalletController
	testifymock.Mock
}

var _ lnwallet.OutputLeaserWithOptions = (*noExpiryLeaseWallet)(nil)

// LeaseOutput models renewal through the existing zero-option wallet path.
func (w *noExpiryLeaseWallet) LeaseOutput(id wtxmgr.LockID, op wire.OutPoint,
	duration time.Duration) (time.Time, error) {

	args := w.Called(id, op, duration)
	expiration, _ := args.Get(0).(time.Time)
	return expiration, args.Error(1)
}

// LeaseOutputWithOptions checks the persisted lifetime requested by the RPC.
func (w *noExpiryLeaseWallet) LeaseOutputWithOptions(id wtxmgr.LockID,
	op wire.OutPoint, duration time.Duration,
	opts lnwallet.LeaseOutputOptions) (time.Time, error) {

	args := w.Called(id, op, duration, opts)
	expiration, _ := args.Get(0).(time.Time)
	return expiration, args.Error(1)
}

// ListLeasedOutputs provides the effective policy after a same-owner renewal.
func (w *noExpiryLeaseWallet) ListLeasedOutputs() (
	[]*wallet.ListLeasedOutputResult, error) {

	args := w.Called()
	leases, _ := args.Get(0).([]*wallet.ListLeasedOutputResult)
	return leases, args.Error(1)
}

// TestLeaseOutputNoExpiry verifies the explicit flag acquires the wallet's
// no-timeout lifetime and reports that policy to clients.
func TestLeaseOutputNoExpiry(t *testing.T) {
	t.Parallel()

	// Arrange an exact wallet expectation and use the real coin-selection
	// mutex so only the optional wallet capability needs to be mocked.
	id := wtxmgr.LockID{1}
	op := wire.OutPoint{Index: 1}
	controller := &noExpiryLeaseWallet{}
	defer controller.AssertExpectations(t)
	controller.On(
		"LeaseOutputWithOptions", id, op,
		chanfunding.DefaultLockDuration,
		lnwallet.LeaseOutputOptions{ReleaseAfterSpendConfs: 1},
	).Return(time.Unix(123, 0), nil).Once()
	server := &WalletKit{cfg: &Config{
		Wallet:              controller,
		CoinSelectionLocker: &lnwallet.LightningWallet{},
	}}

	// Act with no duration: the flag alone chooses the
	// persisted reservation, without requiring a user-supplied count.
	resp, err := server.LeaseOutput(t.Context(), &LeaseOutputRequest{
		Id: id[:],
		Outpoint: &lnrpc.OutPoint{
			TxidBytes:   op.Hash[:],
			OutputIndex: op.Index,
		},
		NoExpiry: true,
	})

	// Assert the new response field acknowledges the installed policy;
	// deferred mock verification checks the exact owner and lifetime once.
	require.NoError(t, err)
	require.True(t, resp.NoExpiry)
}

// TestLeaseOutputRejectsNoExpiryConflicts verifies both lease RPCs reject
// competing lifetime settings before touching wallet state.
func TestLeaseOutputRejectsNoExpiryConflicts(t *testing.T) {
	t.Parallel()

	// Arrange without a wallet so validation must reject the conflicting
	// lifetimes before either handler can acquire a reservation.
	server := &WalletKit{cfg: &Config{}}

	// Act through both public request forms with a duration that cannot
	// apply to the explicitly requested no-expiry lifetime.
	_, leaseErr := server.LeaseOutput(t.Context(), &LeaseOutputRequest{
		Id: bytes.Repeat([]byte{1}, 32),
		Outpoint: &lnrpc.OutPoint{
			TxidBytes: make([]byte, 32),
		},
		NoExpiry:          true,
		ExpirationSeconds: 1,
	})
	_, fundErr := server.FundPsbt(t.Context(), &FundPsbtRequest{
		InputLeaseNoExpiry:    true,
		LockExpirationSeconds: 1,
	})

	// Assert both handlers expose the shared identity, so clients and
	// regression coverage do not depend on diagnostic wording.
	require.ErrorIs(t, leaseErr, errLeaseLifetimeConflict)
	require.ErrorIs(t, fundErr, errLeaseLifetimeConflict)
}

// TestLeaseOutputRejectsRetiredSpendConfs verifies old protobuf requests
// fail explicitly at both lease entry points instead of selecting timed locks.
func TestLeaseOutputRejectsRetiredSpendConfs(t *testing.T) {
	t.Parallel()

	// Arrange the old count value at each retired wire number. Ordinary
	// decoding retains these bytes even though the fields are now reserved;
	// no wallet is configured: rejection must need no acquisition.
	leaseReq := &LeaseOutputRequest{}
	leaseWire := protowire.AppendTag(nil, 4, protowire.VarintType)
	leaseWire = protowire.AppendVarint(leaseWire, 3)
	require.NoError(t, proto.Unmarshal(leaseWire, leaseReq))
	fundReq := &FundPsbtRequest{}
	fundWire := protowire.AppendTag(nil, 15, protowire.VarintType)
	fundWire = protowire.AppendVarint(fundWire, 3)
	require.NoError(t, proto.Unmarshal(fundWire, fundReq))
	server := &WalletKit{cfg: &Config{}}

	// Act through both public handlers with the decoded old requests, as
	// gRPC would deliver them from clients using the removed parameters.
	_, leaseErr := server.LeaseOutput(t.Context(), leaseReq)
	_, fundErr := server.FundPsbt(t.Context(), fundReq)

	// Assert the shared migration error before other validation or wallet
	// work; error identity keeps this independent of diagnostic wording.
	require.ErrorIs(t, leaseErr, errLeaseSpendConfsUnsupported)
	require.ErrorIs(t, fundErr, errLeaseSpendConfsUnsupported)
}

// WithCoinSelectLock runs the callback and optionally returns a test error.
func (m *mockCoinSelectionLocker) WithCoinSelectLock(f func() error) error {
	if err := f(); err != nil {
		return err
	}

	if m.fail {
		return fmt.Errorf("kek")
	}

	return nil
}

// TestLeaseOutputRejectsUnsupportedOptions verifies WalletKit does not
// silently downgrade an option-bearing request to a time-only lease.
func TestLeaseOutputRejectsUnsupportedOptions(t *testing.T) {
	t.Parallel()

	// Arrange a concrete wallet with no underlying optional leaser. The
	// existing resolver must reject it without invoking a wallet method.
	rpcServer := &WalletKit{cfg: &Config{
		Wallet:              &lnwallet.LightningWallet{},
		CoinSelectionLocker: &lnwallet.LightningWallet{},
	}}

	// Act with only the no-expiry flag so a competing duration cannot
	// obscure the missing wallet capability.
	_, err := rpcServer.LeaseOutput(t.Context(), &LeaseOutputRequest{
		Id: bytes.Repeat([]byte{1}, 32),
		Outpoint: &lnrpc.OutPoint{
			TxidBytes:   make([]byte, 32),
			OutputIndex: 1,
		},
		NoExpiry: true,
	})

	// Assert the capability error rather than accepting a timed fallback;
	// the unconfigured wallet would fail if the handler called through it.
	require.ErrorIs(t, err, errOutputLeaseOptionsUnsupported)
}

// TestLeaseOutputReturnsEffectiveRenewalDepth verifies a same-owner renewal
// acknowledges the timed or no-expiry lifetime preserved by the wallet.
func TestLeaseOutputReturnsEffectiveRenewalDepth(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		depth    uint32
		noExpiry bool
	}{
		{
			depth:    1,
			noExpiry: true,
		},
		{
			depth:    0,
			noExpiry: false,
		},
	}
	for _, testCase := range testCases {
		name := fmt.Sprintf("depth %d", testCase.depth)
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Arrange a zero-option renewal and one readback of its
			// stored lifetime, with the real coin-selection mutex.
			lockID := wtxmgr.LockID{1}
			outpoint := wire.OutPoint{Index: 1}
			controller := &noExpiryLeaseWallet{}
			defer controller.AssertExpectations(t)
			controller.On(
				"LeaseOutput", lockID, outpoint, time.Minute,
			).Return(time.Unix(123, 0), nil).Once()
			lockedOutput := &wtxmgr.LockedOutput{
				Outpoint:               outpoint,
				LockID:                 lockID,
				ReleaseAfterSpendConfs: testCase.depth,
			}
			leases := []*wallet.ListLeasedOutputResult{
				{
					LockedOutput: lockedOutput,
				},
			}
			controller.On("ListLeasedOutputs").Return(
				leases, nil,
			).Once()
			locker := &lnwallet.LightningWallet{}
			server := &WalletKit{cfg: &Config{
				Wallet:              controller,
				CoinSelectionLocker: locker,
			}}

			// Act without a new policy: the existing lease
			// must keep its persisted lifetime on this renewal.
			resp, err := server.LeaseOutput(
				t.Context(), &LeaseOutputRequest{
					Id: lockID[:],
					Outpoint: &lnrpc.OutPoint{
						TxidBytes:   outpoint.Hash[:],
						OutputIndex: outpoint.Index,
					},
					ExpirationSeconds: 60,
				},
			)

			// Assert the boolean describes the retained lifetime,
			// even though the renewal omitted the no-expiry flag.
			require.NoError(t, err)
			require.Equal(t, testCase.noExpiry, resp.NoExpiry)
		})
	}
}

// TestLeaseOutputIgnoresRenewalDepthReadError verifies that failed policy
// readback cannot turn successful lease acquisition into an RPC failure.
func TestLeaseOutputIgnoresRenewalDepthReadError(t *testing.T) {
	t.Parallel()

	// Arrange a successful renewal followed by failed policy readback.
	// Reuse the wallet mock so both calls are checked without another
	// implementation of the wallet interface.
	lockID := wtxmgr.LockID{1}
	outpoint := wire.OutPoint{}
	controller := &noExpiryLeaseWallet{}
	defer controller.AssertExpectations(t)
	controller.On(
		"LeaseOutput", lockID, outpoint, time.Minute,
	).Return(time.Unix(123, 0), nil).Once()
	controller.On("ListLeasedOutputs").Return(
		[]*wallet.ListLeasedOutputResult(nil),
		errors.New("list leases failed"),
	).Once()
	rpcServer := &WalletKit{cfg: &Config{
		Wallet:              controller,
		CoinSelectionLocker: &lnwallet.LightningWallet{},
	}}

	// Act through the timed renewal path, which reads the retained policy
	// after the wallet has successfully acquired or extended the lease.
	resp, err := rpcServer.LeaseOutput(t.Context(), &LeaseOutputRequest{
		Id: lockID[:],
		Outpoint: &lnrpc.OutPoint{
			TxidBytes: outpoint.Hash[:],
		},
		ExpirationSeconds: 60,
	})

	// Assert acquisition still succeeds without claiming an unverified
	// no-expiry policy; deferred verification checks each wallet call once.
	require.NoError(t, err)
	require.False(t, resp.NoExpiry)
}

// TestFundPsbtRequiresCustomLockID verifies no-expiry input
// leases require an external, caller-specific owner ID.
func TestFundPsbtRequiresCustomLockID(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		lockID   []byte
		expected error
	}{
		{
			name:     "missing",
			expected: errMissingCustomLockID,
		},
		{
			name:     "all zero",
			lockID:   make([]byte, 32),
			expected: errZeroCustomLockID,
		},
		{
			name:     "reserved internal",
			lockID:   chanfunding.LndInternalLockID[:],
			expected: errReservedCustomLockID,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a no-expiry request with an unsafe owner and
			// no wallet, requiring rejection before acquisition.
			server := &WalletKit{cfg: &Config{}}
			req := &FundPsbtRequest{
				InputLeaseNoExpiry: true,
				CustomLockId:       testCase.lockID,
			}

			// Act before template validation or funding can obscure
			// the owner-ID rejection.
			_, err := server.FundPsbt(t.Context(), req)

			// Assert each invalid identity is rejected, requiring a
			// caller-specific owner for a persistent reservation.
			// Compare identities without matching message text.
			require.ErrorIs(t, err, testCase.expected)
		})
	}
}

// TestFundPsbtCoinSelect tests that the coin selection for a PSBT template
// works as expected.
func TestFundPsbtCoinSelect(t *testing.T) {
	t.Parallel()

	const fundAmt = 50_000
	var (
		p2wkhDustLimit = lnwallet.DustLimitForSize(input.P2WPKHSize)
		p2trDustLimit  = lnwallet.DustLimitForSize(input.P2TRSize)
		p2wkhScript, _ = input.WitnessPubKeyHash([]byte{})
		p2trScript, _  = txscript.PayToTaprootScript(
			&input.TaprootNUMSKey,
		)
	)

	makePacket := func(outs ...*wire.TxOut) *psbt.Packet {
		p := &psbt.Packet{
			UnsignedTx: &wire.MsgTx{},
		}

		for _, out := range outs {
			p.UnsignedTx.TxOut = append(p.UnsignedTx.TxOut, out)
			p.Outputs = append(p.Outputs, psbt.POutput{})
		}

		return p
	}
	updatePacket := func(p *psbt.Packet,
		f func(*psbt.Packet) *psbt.Packet) *psbt.Packet {

		return f(p)
	}
	calcFee := func(p2trIn, p2wkhIn, p2trOut, p2wkhOut int,
		dust btcutil.Amount) btcutil.Amount {

		estimator := input.TxWeightEstimator{}
		for i := 0; i < p2trIn; i++ {
			estimator.AddTaprootKeySpendInput(
				txscript.SigHashDefault,
			)
		}
		for i := 0; i < p2wkhIn; i++ {
			estimator.AddP2WKHInput()
		}
		for i := 0; i < p2trOut; i++ {
			estimator.AddP2TROutput()
		}
		for i := 0; i < p2wkhOut; i++ {
			estimator.AddP2WKHOutput()
		}

		weight := estimator.Weight()
		fee := chainfee.FeePerKwFloor.FeeForWeight(weight)

		return fee + dust
	}

	testCases := []struct {
		name        string
		utxos       []*lnwallet.Utxo
		packet      *psbt.Packet
		changeIndex int32
		changeType  chanfunding.ChangeAddressType
		feeRate     chainfee.SatPerKWeight

		// expectedUtxoIndexes is the list of utxo indexes that are
		// expected to be used for funding the psbt.
		expectedUtxoIndexes []int

		// expectChangeOutputIndex is the expected output index that is
		// returned from the tested method.
		expectChangeOutputIndex int32

		// expectedChangeOutputAmount is the expected final total amount
		// of the output marked as the change output. This will only be
		// checked if the expected amount is non-zero.
		expectedChangeOutputAmount btcutil.Amount

		// expectedFee is the total amount of fees paid by the funded
		// packet in bytes.
		expectedFee btcutil.Amount

		// maxFeeRatio is the maximum fee to total output amount ratio
		// that we consider valid.
		maxFeeRatio float64

		// expectedErr is the expected concrete error. If not nil, then
		// the error must match exactly.
		expectedErr error

		// expectedContainedErrStr is the expected string to be
		// contained in the returned error.
		expectedContainedErrStr string

		// expectedErrType is the expected error type. If not nil, then
		// the error must be of this type.
		expectedErrType error
	}{{
		name:  "no utxos",
		utxos: []*lnwallet.Utxo{},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:     -1,
		feeRate:         chainfee.FeePerKwFloor,
		maxFeeRatio:     chanfunding.DefaultMaxFeeRatio,
		expectedErrType: &chanfunding.ErrInsufficientFunds{},
	}, {
		name: "1 p2wpkh utxo, add p2wkh change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    100_000,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 1,
		expectedFee:             calcFee(0, 1, 1, 1, 0),
	}, {
		name: "1 p2wpkh utxo, add p2tr change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    100_000,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.P2TRChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 1,
		expectedFee:             calcFee(0, 1, 2, 0, 0),
	}, {
		name: "1 p2wpkh utxo, no change, exact amount",
		utxos: []*lnwallet.Utxo{
			{
				Value:    fundAmt + 123,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: -1,
		expectedFee:             calcFee(0, 1, 1, 0, 0),
	}, {
		name: "1 p2wpkh utxo, no change, p2wpkh change dust to fee",
		utxos: []*lnwallet.Utxo{
			{
				Value: fundAmt + calcFee(
					0, 1, 1, 0, p2wkhDustLimit-1,
				),
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.P2WKHChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: -1,
		expectedFee:             calcFee(0, 1, 1, 0, p2wkhDustLimit-1),
	}, {
		name: "1 p2wpkh utxo, no change, p2tr change dust to fee",
		utxos: []*lnwallet.Utxo{
			{
				Value: fundAmt + calcFee(
					0, 1, 1, 0, p2trDustLimit-1,
				),
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.P2TRChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: -1,
		expectedFee:             calcFee(0, 1, 1, 0, p2trDustLimit-1),
	}, {
		name: "1 p2wpkh utxo, existing p2tr change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    fundAmt + 50_000,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(0, 1, 1, 0, 0),
	}, {
		name: "1 p2wpkh utxo, existing p2wkh change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    fundAmt + 50_000,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2wkhScript,
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(0, 1, 0, 1, 0),
	}, {
		name: "1 p2wpkh utxo, existing p2wkh change, dust change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    fundAmt + calcFee(0, 1, 0, 1, 0) + 50,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2wkhScript,
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(0, 1, 0, 1, 0),
	}, {
		name: "1 p2wpkh + 1 p2tr utxo, existing p2tr input, existing " +
			"p2tr change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    fundAmt / 2,
				PkScript: p2wkhScript,
			}, {
				Value:    fundAmt / 2,
				PkScript: p2trScript,
			},
		},
		packet: updatePacket(makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}), func(p *psbt.Packet) *psbt.Packet {
			p.UnsignedTx.TxIn = append(
				p.UnsignedTx.TxIn, &wire.TxIn{
					PreviousOutPoint: wire.OutPoint{
						Hash: chainhash.Hash{1, 2, 3},
					},
				},
			)
			p2TrDerivations := []*psbt.TaprootBip32Derivation{
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						&input.TaprootNUMSKey,
					),
					Bip32Path: []uint32{1, 2, 3},
				},
			}
			p.Inputs = append(p.Inputs, psbt.PInput{
				WitnessUtxo: &wire.TxOut{
					Value:    1000,
					PkScript: p2trScript,
				},
				SighashType:            txscript.SigHashSingle,
				TaprootBip32Derivation: p2TrDerivations,
			})

			return p
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0, 1},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(2, 1, 1, 0, 0),
	}, {
		name: "1 p2wpkh + 1 p2tr utxo, existing p2tr input, add p2tr " +
			"change",
		utxos: []*lnwallet.Utxo{
			{
				Value:    fundAmt / 2,
				PkScript: p2wkhScript,
			}, {
				Value:    fundAmt / 2,
				PkScript: p2trScript,
			},
		},
		packet: updatePacket(makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}), func(p *psbt.Packet) *psbt.Packet {
			p.UnsignedTx.TxIn = append(
				p.UnsignedTx.TxIn, &wire.TxIn{
					PreviousOutPoint: wire.OutPoint{
						Hash: chainhash.Hash{1, 2, 3},
					},
				},
			)
			p2TrDerivations := []*psbt.TaprootBip32Derivation{
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						&input.TaprootNUMSKey,
					),
					Bip32Path: []uint32{1, 2, 3},
				},
			}
			p.Inputs = append(p.Inputs, psbt.PInput{
				WitnessUtxo: &wire.TxOut{
					Value:    1000,
					PkScript: p2trScript,
				},
				SighashType:            txscript.SigHashSingle,
				TaprootBip32Derivation: p2TrDerivations,
			})

			return p
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.P2TRChangeAddress,
		expectedUtxoIndexes:     []int{0, 1},
		expectChangeOutputIndex: 1,
		expectedFee:             calcFee(2, 1, 2, 0, 0),
	}, {
		name: "large existing p2tr input, fee estimation p2wpkh " +
			"change",
		utxos: []*lnwallet.Utxo{},
		packet: updatePacket(makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}), func(p *psbt.Packet) *psbt.Packet {
			p.UnsignedTx.TxIn = append(
				p.UnsignedTx.TxIn, &wire.TxIn{
					PreviousOutPoint: wire.OutPoint{
						Hash: chainhash.Hash{1, 2, 3},
					},
				},
			)
			p2TrDerivations := []*psbt.TaprootBip32Derivation{
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						&input.TaprootNUMSKey,
					),
					Bip32Path: []uint32{1, 2, 3},
				},
			}
			p.Inputs = append(p.Inputs, psbt.PInput{
				WitnessUtxo: &wire.TxOut{
					Value:    fundAmt * 3,
					PkScript: p2trScript,
				},
				TaprootBip32Derivation: p2TrDerivations,
			})

			return p
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.P2WKHChangeAddress,
		expectedUtxoIndexes:     []int{},
		expectChangeOutputIndex: 1,
		expectedChangeOutputAmount: fundAmt*3 - fundAmt -
			calcFee(1, 0, 1, 1, 0),
		expectedFee: calcFee(1, 0, 1, 1, 0),
	}, {
		name:  "large existing p2tr input, fee estimation no change",
		utxos: []*lnwallet.Utxo{},
		packet: updatePacket(makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}), func(p *psbt.Packet) *psbt.Packet {
			p.UnsignedTx.TxIn = append(
				p.UnsignedTx.TxIn, &wire.TxIn{
					PreviousOutPoint: wire.OutPoint{
						Hash: chainhash.Hash{1, 2, 3},
					},
				},
			)
			p2TrDerivations := []*psbt.TaprootBip32Derivation{
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						&input.TaprootNUMSKey,
					),
					Bip32Path: []uint32{1, 2, 3},
				},
			}
			p.Inputs = append(p.Inputs, psbt.PInput{
				WitnessUtxo: &wire.TxOut{
					Value: fundAmt +
						int64(calcFee(1, 0, 1, 0, 0)),
					PkScript: p2trScript,
				},
				TaprootBip32Derivation: p2TrDerivations,
			})

			return p
		}),
		changeIndex:             -1,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.P2TRChangeAddress,
		expectedUtxoIndexes:     []int{},
		expectChangeOutputIndex: -1,
		expectedFee:             calcFee(1, 0, 1, 0, 0),
	}, {
		name: "1 p2wpkh utxo, existing p2wkh change, invalid fee ratio",
		utxos: []*lnwallet.Utxo{
			{
				Value:    250,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    50,
			PkScript: p2wkhScript,
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio,
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(0, 1, 0, 1, 0),

		expectedContainedErrStr: "fee 0.00000111 BTC exceeds max fee " +
			"(0.00000027 BTC) on total output value",
	}, {
		name: "1 p2wpkh utxo, existing p2wkh change, negative feeratio",
		utxos: []*lnwallet.Utxo{
			{
				Value:    250,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    50,
			PkScript: p2wkhScript,
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             chanfunding.DefaultMaxFeeRatio * (-1),
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(0, 1, 0, 1, 0),

		expectedContainedErrStr: "maxFeeRatio must be between 0.00 " +
			"and 5.00, got -0.20",
	}, {
		name: "1 p2wpkh utxo, existing p2wkh change, big fee ratio",
		utxos: []*lnwallet.Utxo{
			{
				Value:    250,
				PkScript: p2wkhScript,
			},
		},
		packet: makePacket(&wire.TxOut{
			Value:    50,
			PkScript: p2wkhScript,
		}),
		changeIndex:             0,
		feeRate:                 chainfee.FeePerKwFloor,
		maxFeeRatio:             0.85,
		changeType:              chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:     []int{0},
		expectChangeOutputIndex: 0,
		expectedFee:             calcFee(0, 1, 0, 1, 0),
	}, {
		name: "large existing p2tr input, fee estimation existing " +
			"change output",
		utxos: []*lnwallet.Utxo{},
		packet: updatePacket(makePacket(&wire.TxOut{
			Value:    fundAmt,
			PkScript: p2trScript,
		}), func(p *psbt.Packet) *psbt.Packet {
			p.UnsignedTx.TxIn = append(
				p.UnsignedTx.TxIn, &wire.TxIn{
					PreviousOutPoint: wire.OutPoint{
						Hash: chainhash.Hash{1, 2, 3},
					},
				},
			)
			p2TrDerivations := []*psbt.TaprootBip32Derivation{
				{
					XOnlyPubKey: schnorr.SerializePubKey(
						&input.TaprootNUMSKey,
					),
					Bip32Path: []uint32{1, 2, 3},
				},
			}
			p.Inputs = append(p.Inputs, psbt.PInput{
				WitnessUtxo: &wire.TxOut{
					Value:    fundAmt * 2,
					PkScript: p2trScript,
				},
				TaprootBip32Derivation: p2TrDerivations,
			})

			return p
		}),
		changeIndex:                0,
		feeRate:                    chainfee.FeePerKwFloor,
		maxFeeRatio:                chanfunding.DefaultMaxFeeRatio,
		changeType:                 chanfunding.ExistingChangeAddress,
		expectedUtxoIndexes:        []int{},
		expectChangeOutputIndex:    0,
		expectedChangeOutputAmount: fundAmt*2 - calcFee(1, 0, 1, 0, 0),
		expectedFee:                calcFee(1, 0, 1, 0, 0),
	}}

	for _, tc := range testCases {

		privKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		walletMock := &mock.WalletController{
			RootKey: privKey,
			Utxos:   tc.utxos,
		}
		rpcServer, _, err := New(&Config{
			Wallet:                walletMock,
			CoinSelectionLocker:   &mockCoinSelectionLocker{},
			CoinSelectionStrategy: wallet.CoinSelectionLargest,
		})
		require.NoError(t, err)

		t.Run(tc.name, func(tt *testing.T) {
			// To avoid our packet being mutated, we'll make a deep
			// copy of it, so we can still use the original in the
			// test case to compare the results to.
			var buf bytes.Buffer
			err := tc.packet.Serialize(&buf)
			require.NoError(tt, err)

			copiedPacket, err := psbt.NewFromRawBytes(&buf, false)
			require.NoError(tt, err)

			resp, err := rpcServer.fundPsbtCoinSelect(
				"", tc.changeIndex, copiedPacket, 0,
				tc.changeType, tc.feeRate,
				rpcServer.cfg.CoinSelectionStrategy,
				tc.maxFeeRatio, nil, 0, 0,
			)

			switch {
			case tc.expectedErr != nil:
				require.Error(tt, err)
				require.ErrorIs(tt, err, tc.expectedErr)

				return

			case tc.expectedErrType != nil:
				require.Error(tt, err)
				require.ErrorAs(tt, err, &tc.expectedErr)

				return
			case tc.expectedContainedErrStr != "":
				require.ErrorContains(
					tt, err, tc.expectedContainedErrStr,
				)

				return
			}

			require.NoError(tt, err)
			require.NotNil(tt, resp)

			resultPacket, err := psbt.NewFromRawBytes(
				bytes.NewReader(resp.FundedPsbt), false,
			)
			require.NoError(tt, err)
			resultTx := resultPacket.UnsignedTx

			expectedNumInputs := len(tc.expectedUtxoIndexes) +
				len(tc.packet.Inputs)
			require.Len(tt, resultPacket.Inputs, expectedNumInputs)
			require.Len(tt, resultTx.TxIn, expectedNumInputs)
			require.Equal(
				tt, tc.expectChangeOutputIndex,
				resp.ChangeOutputIndex,
			)

			fee, err := resultPacket.GetTxFee()
			require.NoError(tt, err)
			require.EqualValues(tt, tc.expectedFee, fee)

			if tc.expectedChangeOutputAmount != 0 {
				changeIdx := resp.ChangeOutputIndex
				require.GreaterOrEqual(tt, changeIdx, int32(-1))
				require.Less(
					tt, changeIdx,
					int32(len(resultTx.TxOut)),
				)

				changeOut := resultTx.TxOut[changeIdx]

				require.EqualValues(
					tt, tc.expectedChangeOutputAmount,
					changeOut.Value,
				)
			}
		})
	}
}

// taprootChangeWallet is a wallet mock whose change address is a BIP-0086
// address with a known derivation.
type taprootChangeWallet struct {
	*mock.WalletController

	addrInfo *wallet.AddressInfo
}

// NewAddress returns the wallet's only address.
func (w *taprootChangeWallet) NewAddress(lnwallet.AddressType, bool,
	string) (address.Address, error) {

	return w.addrInfo.Addr, nil
}

// AddressInfo returns the metadata of the wallet's only address.
func (w *taprootChangeWallet) AddressInfo(
	address.Address) (*wallet.AddressInfo, error) {

	return w.addrInfo, nil
}

// TestFundPsbtTaprootChangeFingerprintWireOrder verifies that the derivation
// records of a new Taproot change output serialize the wallet's master key
// fingerprint in BIP-0032 byte order. The funded PSBT bytes are inspected
// directly, since the PSBT codec undoes a reversed fingerprint when it parses
// the packet again.
func TestFundPsbtTaprootChangeFingerprintWireOrder(t *testing.T) {
	t.Parallel()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	internalKey := privKey.PubKey()
	changeAddr, err := address.NewAddressTaproot(
		schnorr.SerializePubKey(
			txscript.ComputeTaprootKeyNoScript(internalKey),
		), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	// The wallet reports the fingerprint bytes d90c6a4f, those of the
	// BIP-0174 test vector master key, as a big-endian integer.
	fingerprint := []byte{0xd9, 0x0c, 0x6a, 0x4f}
	fp := wallet.MasterFingerprint(binary.BigEndian.Uint32(fingerprint))
	derivation := &wallet.AddressDerivation{
		KeyScope:             waddrmgr.KeyScopeBIP0086,
		Branch:               1,
		MasterKeyFingerprint: &fp,
	}

	p2wkhScript, err := input.WitnessPubKeyHash([]byte{})
	require.NoError(t, err)
	rpcServer, _, err := New(&Config{
		Wallet: &taprootChangeWallet{
			WalletController: &mock.WalletController{
				RootKey: privKey,
				Utxos: []*lnwallet.Utxo{{
					Value:    100_000,
					PkScript: p2wkhScript,
				}},
			},
			addrInfo: &wallet.AddressInfo{
				Addr:       changeAddr,
				PubKey:     internalKey,
				Derivation: derivation,
			},
		},
		CoinSelectionLocker:   &mockCoinSelectionLocker{},
		CoinSelectionStrategy: wallet.CoinSelectionLargest,
	})
	require.NoError(t, err)

	packet := &psbt.Packet{
		UnsignedTx: &wire.MsgTx{
			TxOut: []*wire.TxOut{{
				Value:    50_000,
				PkScript: p2wkhScript,
			}},
		},
		Outputs: []psbt.POutput{{}},
	}
	resp, err := rpcServer.fundPsbtCoinSelect(
		"", -1, packet, 0, chanfunding.P2TRChangeAddress,
		chainfee.FeePerKwFloor, rpcServer.cfg.CoinSelectionStrategy,
		chanfunding.DefaultMaxFeeRatio, nil, 0, 0,
	)
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.ChangeOutputIndex)

	// Both records are a key holding the type and public key, followed by
	// a value that starts with the fingerprint. The BIP-0371 value has the
	// number of leaf hashes in front of it, zero for a key spend.
	bip32Record := slices.Concat(
		[]byte{34, byte(psbt.Bip32DerivationOutputType)},
		internalKey.SerializeCompressed(),
		[]byte{24}, fingerprint,
	)
	taprootRecord := slices.Concat(
		[]byte{33, byte(psbt.TaprootBip32DerivationOutputType)},
		schnorr.SerializePubKey(internalKey),
		[]byte{25, 0}, fingerprint,
	)
	require.Contains(t, hex.EncodeToString(resp.FundedPsbt),
		hex.EncodeToString(bip32Record))
	require.Contains(t, hex.EncodeToString(resp.FundedPsbt),
		hex.EncodeToString(taprootRecord))
}

// walletAccountMock mocks account import and address listing calls on
// lnwallet.WalletController for public WalletKit RPC unit tests.
type walletAccountMock struct {
	lnwallet.WalletController
	testifymock.Mock
}

// ImportAccount records an account import invocation on the mock wallet.
func (w *walletAccountMock) ImportAccount(name string,
	accountPubKey *hdkeychain.ExtendedKey, masterKeyFingerprint uint32,
	addrType *waddrmgr.AddressType, dryRun bool) (*wallet.AccountInfo,
	[]address.Address, []address.Address, error) {

	args := w.Called(
		name, accountPubKey, masterKeyFingerprint, addrType, dryRun,
	)
	props, _ := args.Get(0).(*wallet.AccountInfo)
	extAddrs, _ := args.Get(1).([]address.Address)
	intAddrs, _ := args.Get(2).([]address.Address)

	return props, extAddrs, intAddrs, args.Error(3)
}

// ListAddresses records an address-listing invocation on the mock wallet.
func (w *walletAccountMock) ListAddresses(accountName string,
	showCustomAccounts bool) (lnwallet.AccountAddressMap, error) {

	args := w.Called(accountName, showCustomAccounts)
	addrs, _ := args.Get(0).(lnwallet.AccountAddressMap)

	return addrs, args.Error(1)
}

// ListAccounts records an account-listing invocation on the mock wallet.
func (w *walletAccountMock) ListAccounts(name string,
	keyScope *waddrmgr.KeyScope) ([]*wallet.AccountInfo, error) {

	args := w.Called(name, keyScope)
	accts, _ := args.Get(0).([]*wallet.AccountInfo)

	return accts, args.Error(1)
}

// Birthday records a master-key birthday lookup on the mock wallet.
func (w *walletAccountMock) Birthday() time.Time {
	args := w.Called()
	birthday, _ := args.Get(0).(time.Time)

	return birthday
}

// cloneKeyWithHDVersion clones an extended key with the supplied HD version.
func cloneKeyWithHDVersion(t *testing.T, key *hdkeychain.ExtendedKey,
	ver waddrmgr.HDVersion) *hdkeychain.ExtendedKey {

	t.Helper()

	var verBytes [4]byte
	binary.BigEndian.PutUint32(verBytes[:], uint32(ver))
	cloned, err := key.CloneWithVersion(verBytes[:])
	require.NoError(t, err)

	return cloned
}

// TestImportAccountHybridBIP49Normalization verifies that WalletKit's public
// ImportAccount RPC normalizes network-matching BIP-0044 extended public keys
// to SLIP-0132 BIP-0049 versions for hybrid nested-SegWit imports while
// leaving SLIP-0132 BIP-0049/BIP-0084 keys and non-hybrid imports untouched.
func TestImportAccountHybridBIP49Normalization(t *testing.T) {
	t.Parallel()

	// Arrange: Derive a hardened account-level key (m/49'/0'/0') and its
	// neutered extended public key so each test case supplies a realistic
	// account key string with a distinct HD version prefix.
	seed := bytes.Repeat([]byte{0x01}, 32)
	masterKey, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	require.NoError(t, err)

	purposeKey, err := masterKey.Derive(hdkeychain.HardenedKeyStart + 49)
	require.NoError(t, err)
	coinKey, err := purposeKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctPrivKey, err := coinKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctPubKey, err := acctPrivKey.Neuter()
	require.NoError(t, err)

	hybridAddrType := AddressType_HYBRID_NESTED_WITNESS_PUBKEY_HASH

	testCases := []struct {
		name        string
		chainParams *chaincfg.Params
		addrType    AddressType
		inputKey    *hdkeychain.ExtendedKey
		expVersion  uint32
		expScope    waddrmgr.KeyScope
	}{
		{
			name:        "mainnet bip44 xpub maps to bip49",
			chainParams: &chaincfg.MainNetParams,
			addrType:    hybridAddrType,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionMainNetBIP0044,
			),
			expVersion: uint32(waddrmgr.HDVersionMainNetBIP0049),
			expScope:   waddrmgr.KeyScopeBIP0049Plus,
		},
		{
			name:        "simnet bip44 spub maps to mainnet bip49",
			chainParams: &chaincfg.SimNetParams,
			addrType:    hybridAddrType,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionSimNetBIP0044,
			),
			expVersion: uint32(waddrmgr.HDVersionMainNetBIP0049),
			expScope:   waddrmgr.KeyScopeBIP0049Plus,
		},
		{
			name:        "testnet bip44 tpub maps to testnet bip49",
			chainParams: &chaincfg.TestNet3Params,
			addrType:    hybridAddrType,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionTestNetBIP0044,
			),
			expVersion: uint32(waddrmgr.HDVersionTestNetBIP0049),
			expScope:   waddrmgr.KeyScopeBIP0049Plus,
		},
		{
			name:        "bip49 ypub stays unchanged",
			chainParams: &chaincfg.MainNetParams,
			addrType:    hybridAddrType,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionMainNetBIP0049,
			),
			expVersion: uint32(waddrmgr.HDVersionMainNetBIP0049),
			expScope:   waddrmgr.KeyScopeBIP0049Plus,
		},
		{
			name:        "bip84 zpub stays unchanged",
			chainParams: &chaincfg.MainNetParams,
			addrType:    hybridAddrType,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionMainNetBIP0084,
			),
			expVersion: uint32(waddrmgr.HDVersionMainNetBIP0084),
			expScope:   waddrmgr.KeyScopeBIP0084,
		},
		{
			name:        "non-hybrid witness import keeps xpub",
			chainParams: &chaincfg.MainNetParams,
			addrType:    AddressType_WITNESS_PUBKEY_HASH,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionMainNetBIP0044,
			),
			expVersion: uint32(waddrmgr.HDVersionMainNetBIP0044),
			expScope:   waddrmgr.KeyScopeBIP0084,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Configure a mock wallet controller on the
			// case's network that asserts the exact normalized HD
			// version prefix forwarded by WalletKit.ImportAccount.
			walletMock := &walletAccountMock{}
			defer walletMock.AssertExpectations(t)

			expKey := cloneKeyWithHDVersion(
				t, tc.inputKey,
				waddrmgr.HDVersion(tc.expVersion),
			)
			expAddrType := waddrmgr.WitnessPubKey
			expInfo := &wallet.AccountInfo{
				KeyScope:    tc.expScope,
				AddrSchema:  waddrmgr.ScopeAddrMap[tc.expScope],
				AccountName: "watchonly",
				PublicKey:   []byte(expKey.String()),
				IsImported:  true,
				IsWatchOnly: true,
			}

			keyMatches := testifymock.MatchedBy(
				func(key *hdkeychain.ExtendedKey) bool {
					return key.String() == expKey.String()
				},
			)
			walletMock.On(
				"ImportAccount", "watchonly", keyMatches,
				uint32(0), &expAddrType, false,
			).Return(expInfo, nil, nil, nil).Once()

			server := &WalletKit{
				cfg: &Config{
					Wallet:      walletMock,
					ChainParams: tc.chainParams,
				},
			}

			// Act: Call the public ImportAccount RPC handler with
			// the encoded extended key and target address type.
			resp, rpcErr := server.ImportAccount(
				t.Context(),
				&ImportAccountRequest{
					Name:              "watchonly",
					ExtendedPublicKey: tc.inputKey.String(),
					AddressType:       tc.addrType,
				},
			)

			// Assert: Confirm the RPC succeeds and returns the
			// watch-only account with the expected normalized key
			// while deferred mock verification checks the exact
			// forwarded extended public key.
			require.NoError(t, rpcErr)
			require.Equal(t, "watchonly", resp.Account.Name)
			require.True(t, resp.Account.WatchOnly)
			require.Equal(
				t, expKey.String(),
				resp.Account.ExtendedPublicKey,
			)
		})
	}
}

// TestImportAccountHybridBIP49Error verifies that WalletKit.ImportAccount
// leaves extended private keys and wrong-network BIP-0044 keys unmodified so
// the wallet rejects them with its original validation errors.
func TestImportAccountHybridBIP49Error(t *testing.T) {
	t.Parallel()

	// Arrange: Derive a realistic hardened account key pair and prepare
	// private-key and cross-network BIP-0044 inputs that must bypass
	// version rewriting so btcwallet rejects them.
	seed := bytes.Repeat([]byte{0x03}, 32)
	masterKey, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	require.NoError(t, err)

	purposeKey, err := masterKey.Derive(hdkeychain.HardenedKeyStart + 49)
	require.NoError(t, err)
	coinKey, err := purposeKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctPrivKey, err := coinKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctPubKey, err := acctPrivKey.Neuter()
	require.NoError(t, err)

	privateVer := binary.BigEndian.Uint32(
		chaincfg.MainNetParams.HDPrivateKeyID[:],
	)
	hybridAddrType := AddressType_HYBRID_NESTED_WITNESS_PUBKEY_HASH
	privKeyErr := errors.New("private keys cannot be imported")
	wrongNetErr := errors.New("expected extended public key for network")

	testCases := []struct {
		name        string
		chainParams *chaincfg.Params
		inputKey    *hdkeychain.ExtendedKey
		expVersion  uint32
		walletErr   error
	}{
		{
			name:        "extended private key stays unchanged",
			chainParams: &chaincfg.MainNetParams,
			inputKey:    acctPrivKey,
			expVersion:  privateVer,
			walletErr:   privKeyErr,
		},
		{
			name:        "mainnet xpub on simnet stays unchanged",
			chainParams: &chaincfg.SimNetParams,
			inputKey: cloneKeyWithHDVersion(
				t, acctPubKey, waddrmgr.HDVersionMainNetBIP0044,
			),
			expVersion: uint32(waddrmgr.HDVersionMainNetBIP0044),
			walletErr:  wrongNetErr,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Configure the mock wallet to verify the
			// unmodified key prefix arrives and return the
			// realistic wallet validation error.
			walletMock := &walletAccountMock{}
			defer walletMock.AssertExpectations(t)

			expAddrType := waddrmgr.WitnessPubKey
			keyMatches := testifymock.MatchedBy(
				func(key *hdkeychain.ExtendedKey) bool {
					gotVer := binary.BigEndian.Uint32(
						key.Version(),
					)

					return gotVer == tc.expVersion
				},
			)
			walletMock.On(
				"ImportAccount", "watchonly", keyMatches,
				uint32(0), &expAddrType, false,
			).Return(nil, nil, nil, tc.walletErr).Once()

			server := &WalletKit{
				cfg: &Config{
					Wallet:      walletMock,
					ChainParams: tc.chainParams,
				},
			}

			// Act: Call ImportAccount for a hybrid BIP-0049 import
			// with the rejected key input.
			resp, rpcErr := server.ImportAccount(
				t.Context(),
				&ImportAccountRequest{
					Name:              "watchonly",
					ExtendedPublicKey: tc.inputKey.String(),
					AddressType:       hybridAddrType,
				},
			)

			// Assert: Confirm the RPC returns nil and propagates
			// the wallet's validation error without rewriting the
			// rejected key.
			require.Nil(t, resp)
			require.ErrorIs(t, rpcErr, tc.walletErr)
		})
	}
}

// TestListAddressesSortsEqualAccountNumbersByName verifies that
// WalletKit.ListAddresses breaks ties deterministically by AccountName when
// multiple accounts share the same key scope and account number.
func TestListAddressesSortsEqualAccountNumbersByName(t *testing.T) {
	t.Parallel()

	// Arrange: Build two accounts with identical KeyScope and
	// AccountNumber but distinct names, and configure the mock wallet to
	// return both entries from ListAddresses.
	walletMock := &walletAccountMock{}
	defer walletMock.AssertExpectations(t)

	seed := bytes.Repeat([]byte{0x02}, 32)
	masterKey, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	require.NoError(t, err)
	acctPrivKey, err := masterKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctPubKey, err := acctPrivKey.Neuter()
	require.NoError(t, err)

	acctZero := wallet.AccountNumber(0)
	bip49Schema := waddrmgr.ScopeAddrMap[waddrmgr.KeyScopeBIP0049Plus]
	zetaAccount := &wallet.AccountInfo{
		KeyScope:      waddrmgr.KeyScopeBIP0049Plus,
		AddrSchema:    bip49Schema,
		AccountNumber: &acctZero,
		AccountName:   "zeta",
		PublicKey:     []byte(acctPubKey.String()),
	}
	alphaAccount := &wallet.AccountInfo{
		KeyScope:      waddrmgr.KeyScopeBIP0049Plus,
		AddrSchema:    bip49Schema,
		AccountNumber: &acctZero,
		AccountName:   "alpha",
		PublicKey:     []byte(acctPubKey.String()),
	}

	addrMap := lnwallet.AccountAddressMap{
		zetaAccount:  nil,
		alphaAccount: nil,
	}
	walletMock.On("ListAddresses", "", true).Return(addrMap, nil).Once()

	server := &WalletKit{
		cfg: &Config{
			Wallet:      walletMock,
			ChainParams: &chaincfg.MainNetParams,
		},
	}

	// Act: Call the public ListAddresses RPC handler across all accounts.
	resp, rpcErr := server.ListAddresses(
		t.Context(),
		&ListAddressesRequest{
			ShowCustomAccounts: true,
		},
	)

	// Assert: Verify the returned accounts are sorted alphabetically by
	// AccountName when their KeyScope and AccountNumber are equal.
	require.NoError(t, rpcErr)
	require.Len(t, resp.AccountWithAddresses, 2)
	require.Equal(t, "alpha", resp.AccountWithAddresses[0].Name)
	require.Equal(t, "zeta", resp.AccountWithAddresses[1].Name)
}

// compactMessageSignerMock mocks the optional addressMessageSigner capability
// on a WalletController for SignMessageWithAddr unit tests.
type compactMessageSignerMock struct {
	lnwallet.WalletController
	testifymock.Mock
}

// Compile-time assertion ensuring compactMessageSignerMock stays aligned with
// addressMessageSigner.
var _ addressMessageSigner = (*compactMessageSignerMock)(nil)

// SignCompactWithAddr records a compact address signing call on the mock.
func (m *compactMessageSignerMock) SignCompactWithAddr(addr address.Address,
	digest []byte) ([]byte, error) {

	args := m.Called(addr, digest)
	sig, _ := args.Get(0).([]byte)

	return sig, args.Error(1)
}

// TestSignMessageWithAddrSuccess verifies that WalletKit.SignMessageWithAddr
// resolves the compact address signing capability through a
// WalletControllerWrapper, forwards the Bitcoin Signed Message double-SHA256
// digest, and returns the base64-encoded signature.
func TestSignMessageWithAddrSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Construct a valid mainnet P2WKH address, message payload,
	// expected Bitcoin Signed Message digest, deterministic signature
	// bytes, and a LightningWallet adapter wrapping the compact signer mock
	// so ResolveWalletCapability must unwrap WalletControllerWrapper.
	addr, err := address.NewAddressWitnessPubKeyHash(
		bytes.Repeat([]byte{0x11}, 20), &chaincfg.MainNetParams,
	)
	require.NoError(t, err)

	msg := []byte("hello lightning")
	expDigest, err := doubleHashMessage(msgSignaturePrefix, string(msg))
	require.NoError(t, err)

	rawSig := bytes.Repeat([]byte{0x22}, 65)
	expSig := base64.StdEncoding.EncodeToString(rawSig)

	signerMock := &compactMessageSignerMock{}
	defer signerMock.AssertExpectations(t)

	signerMock.On(
		"SignCompactWithAddr", addr, expDigest,
	).Return(rawSig, nil).Once()

	wrapped := &lnwallet.LightningWallet{
		WalletController: signerMock,
	}
	server := &WalletKit{
		cfg: &Config{
			Wallet:      wrapped,
			ChainParams: &chaincfg.MainNetParams,
		},
	}

	// Act: Invoke SignMessageWithAddr through the wrapped wallet adapter.
	resp, rpcErr := server.SignMessageWithAddr(
		t.Context(),
		&SignMessageWithAddrRequest{
			Msg:  msg,
			Addr: addr.EncodeAddress(),
		},
	)

	// Assert: Verify capability resolution succeeded across the wrapper
	// and produced the expected base64 signature while deferred mock
	// verification checks the exact address and digest arguments.
	require.NoError(t, rpcErr)
	require.Equal(t, expSig, resp.Signature)
}

// TestSignMessageWithAddrError verifies that WalletKit.SignMessageWithAddr
// returns an error when the wallet does not implement addressMessageSigner and
// propagates errors returned by SignCompactWithAddr.
func TestSignMessageWithAddrError(t *testing.T) {
	t.Parallel()

	// Arrange: Build a valid mainnet P2WKH address, message payload, and
	// expected digest shared by the capability-missing and signer-failure
	// error subtests.
	addr, err := address.NewAddressWitnessPubKeyHash(
		bytes.Repeat([]byte{0x33}, 20), &chaincfg.MainNetParams,
	)
	require.NoError(t, err)

	msg := []byte("error test")
	expDigest, err := doubleHashMessage(msgSignaturePrefix, string(msg))
	require.NoError(t, err)

	t.Run("unsupported wallet capability", func(t *testing.T) {
		t.Parallel()

		// Arrange: Configure WalletKit with a controller that does not
		// implement addressMessageSigner or WalletControllerWrapper.
		walletMock := &walletAccountMock{}
		defer walletMock.AssertExpectations(t)

		server := &WalletKit{
			cfg: &Config{
				Wallet:      walletMock,
				ChainParams: &chaincfg.MainNetParams,
			},
		}

		// Act: Invoke SignMessageWithAddr on the unsupported wallet.
		resp, rpcErr := server.SignMessageWithAddr(
			t.Context(),
			&SignMessageWithAddrRequest{
				Msg:  msg,
				Addr: addr.EncodeAddress(),
			},
		)

		// Assert: Verify nil response and the unsupported-capability
		// sentinel error.
		require.Nil(t, resp)
		require.ErrorIs(t, rpcErr, errAddressMessageSigningUnsupported)
	})

	t.Run("signer error propagated", func(t *testing.T) {
		t.Parallel()

		// Arrange: Configure compactMessageSignerMock to fail with a
		// sentinel error on the single expected signing call.
		signerMock := &compactMessageSignerMock{}
		defer signerMock.AssertExpectations(t)

		signErr := errors.New("key unavailable")
		signerMock.On(
			"SignCompactWithAddr", addr, expDigest,
		).Return(nil, signErr).Once()

		server := &WalletKit{
			cfg: &Config{
				Wallet:      signerMock,
				ChainParams: &chaincfg.MainNetParams,
			},
		}

		// Act: Invoke SignMessageWithAddr when the signer fails.
		resp, rpcErr := server.SignMessageWithAddr(
			t.Context(),
			&SignMessageWithAddrRequest{
				Msg:  msg,
				Addr: addr.EncodeAddress(),
			},
		)

		// Assert: Confirm the underlying signer error is propagated
		// verbatim with a nil response.
		require.Nil(t, resp)
		require.ErrorIs(t, rpcErr, signErr)
	})
}

// TestListAccountsBirthday makes sure ListAccounts reports the birthday of the
// wallet's master key. The exported accounts are extended public keys, which
// carry no creation time of their own, so this timestamp is the only thing that
// lets an importing watch-only wallet start its rescan at the right height
// instead of at lnd's default birthday.
func TestListAccountsBirthday(t *testing.T) {
	t.Parallel()

	birthday := time.Unix(1719792000, 0)
	preEpochBirthday := time.Unix(1, 0).Add(-48 * time.Hour)

	testCases := []struct {
		name     string
		birthday time.Time
		expected uint64
	}{
		{
			name:     "birthday is reported in unix seconds",
			birthday: birthday,
			expected: uint64(birthday.Unix()),
		},
		{
			// A wallet without a birthday must report zero, which
			// is what InitWallet already reads as "unknown".
			name:     "wallet without a birthday reports zero",
			birthday: time.Time{},
			expected: 0,
		},
		{
			// A non-zero pre-epoch time (for example an extended
			// key restored with birthday 1 minus btcwallet's 48h
			// safety margin) has a negative Unix timestamp and must
			// still collapse to zero rather than wrapping into a
			// huge uint64 if the positivity guard were refactored
			// to IsZero.
			name:     "pre-epoch non-zero birthday reports zero",
			birthday: preEpochBirthday,
			expected: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(tt *testing.T) {
			tt.Parallel()

			// Arrange: Set up a mocked wallet controller expecting
			// one unfiltered ListAccounts call and one Birthday
			// lookup returning the case's configured timestamp.
			walletMock := &walletAccountMock{}
			defer walletMock.AssertExpectations(tt)

			var nilScope *waddrmgr.KeyScope
			var nilAccts []*wallet.AccountInfo
			walletMock.On(
				"ListAccounts", "", nilScope,
			).Return(nilAccts, nil).Once()
			walletMock.On("Birthday").Return(tc.birthday).Once()

			rpcServer, _, err := New(&Config{
				Wallet:      walletMock,
				ChainParams: &chaincfg.RegressionNetParams,
			})
			require.NoError(tt, err)

			// Act: Call ListAccounts on the WalletKit RPC server
			// with an empty request to fetch accounts and the
			// master key birthday.
			resp, err := rpcServer.ListAccounts(
				tt.Context(), &ListAccountsRequest{},
			)

			// Assert: Confirm the RPC succeeds and returns the
			// expected master key birthday timestamp in seconds.
			require.NoError(tt, err)
			require.Equal(
				tt, tc.expected,
				resp.MasterKeyBirthdayTimestamp,
			)
		})
	}
}

// TestBumpFeeSatPerByte checks that BumpFee rejects the removed fee field
// before parsing the outpoint or accessing the chain backend.
func TestBumpFeeSatPerByte(t *testing.T) {
	t.Parallel()

	w := &WalletKit{}
	_, err := w.BumpFee(t.Context(), &BumpFeeRequest{SatPerByte: 1})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, lnrpc.ErrSatPerByteRemoved.Error())

	// The same fee rate expressed via sat_per_vbyte is accepted and yields
	// a starting fee rate.
	valid := &BumpFeeRequest{
		ManualFeeRate: &BumpFeeRequest_SatPerVbyte{
			SatPerVbyte: 1,
		},
	}
	feeRate, _, err := validateBumpFeeRequest(valid, nil)
	require.NoError(t, err)
	require.False(t, feeRate.IsNone())
}
