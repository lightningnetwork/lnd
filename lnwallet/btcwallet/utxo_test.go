package btcwallet

import (
	"context"
	"math"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// utxoTestWallet is a mock of btcwallet's ManagedWallet covering only UTXO
// listing and address info lookups.
type utxoTestWallet struct {
	*base.Wallet

	mock.Mock
}

// ListUnspent returns the expected UTXOs configured for q.
//
// TODO(yy): remove it once kvdb is deprecated.
func (w *utxoTestWallet) ListUnspent(ctx context.Context,
	q base.UtxoQuery) ([]*base.Utxo, error) {

	args := w.Called(ctx, q)
	utxos, _ := args.Get(0).([]*base.Utxo)

	return utxos, args.Error(1)
}

// GetAddressInfo returns the expected address metadata configured for query.
//
// TODO(yy): remove it once kvdb is deprecated.
func (w *utxoTestWallet) GetAddressInfo(ctx context.Context,
	query base.GetAddressInfoQuery) (base.AddressInfo, error) {

	args := w.Called(ctx, query)
	info, _ := args.Get(0).(base.AddressInfo)

	return info, args.Error(1)
}

// makeP2WPKHTestAddr builds a fresh regtest P2WPKH address and script.
func makeP2WPKHTestAddr(t *testing.T) (address.Address, []byte) {
	t.Helper()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	pubKeyHash := address.Hash160(privKey.PubKey().SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(
		pubKeyHash, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	return addr, pkScript
}

// TestListUnspentWitnessExcludesKVDBInternalScope verifies that KVDB
// ListUnspentWitness excludes purpose-1017 P2WPKH credits while retaining
// default-scope P2WPKH credits.
//
// TODO(yy): remove it once kvdb is deprecated.
func TestListUnspentWitnessExcludesKVDBInternalScope(t *testing.T) {
	t.Parallel()

	// Arrange a KVDB wallet returning one purpose-1017 P2WPKH UTXO and
	// one BIP-0084 default-scope P2WPKH UTXO.
	internalAddr, internalScript := makeP2WPKHTestAddr(t)
	defaultAddr, defaultScript := makeP2WPKHTestAddr(t)

	internalOp := wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 0}
	defaultOp := wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 1}
	internalScope := waddrmgr.KeyScope{
		Purpose: keychain.BIP0043Purpose,
		Coin:    1,
	}

	walletMock := &utxoTestWallet{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})

	utxos := []*base.Utxo{
		{
			OutPoint:      internalOp,
			Address:       internalAddr,
			PkScript:      internalScript,
			Amount:        50_000,
			Confirmations: 6,
		},
		{
			OutPoint:      defaultOp,
			Address:       defaultAddr,
			PkScript:      defaultScript,
			Amount:        75_000,
			Confirmations: 6,
		},
	}
	expectedQuery := base.UtxoQuery{
		MinConfs: 0,
		MaxConfs: math.MaxInt32,
	}
	walletMock.On(
		"ListUnspent", mock.Anything, expectedQuery,
	).Return(utxos, nil).Once()

	internalQuery := base.GetAddressInfoQuery{
		Addr:        internalAddr,
		SkipBalance: true,
	}
	internalInfo := base.AddressInfo{
		Addr: internalAddr,
		Derivation: &base.AddressDerivation{
			KeyScope: internalScope,
		},
	}
	walletMock.On(
		"GetAddressInfo", mock.Anything, internalQuery,
	).Return(internalInfo, nil).Once()

	defaultQuery := base.GetAddressInfoQuery{
		Addr:        defaultAddr,
		SkipBalance: true,
	}
	defaultInfo := base.AddressInfo{
		Addr: defaultAddr,
		Derivation: &base.AddressDerivation{
			KeyScope: waddrmgr.KeyScopeBIP0084,
		},
	}
	walletMock.On(
		"GetAddressInfo", mock.Anything, defaultQuery,
	).Return(defaultInfo, nil).Once()

	w := &BtcWallet{
		wallet:  walletMock,
		backend: base.DBBackendKVDB,
	}

	// Act by querying spendable witness UTXOs on the KVDB backend.
	gotUtxos, err := w.ListUnspentWitness(0, math.MaxInt32, "")

	// Assert only the default-scope credit is returned and mock
	// expectations are verified in cleanup.
	require.NoError(t, err)
	require.Len(t, gotUtxos, 1)
	require.Equal(t, defaultOp, gotUtxos[0].OutPoint)
}
