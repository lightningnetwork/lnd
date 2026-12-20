//go:build walletrpc
// +build walletrpc

package walletrpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

var (
	// errKeyReached is returned by the test key ring and wallet, so a test
	// can tell that a call got past the permission check.
	errKeyReached = errors.New("reached the key ring")

	// onchainWrite and signerGenerate are permissions that an app
	// typically holds.
	onchainWrite   = bakery.Op{Entity: "onchain", Action: "write"}
	signerGenerate = bakery.Op{Entity: "signer", Action: "generate"}
)

// newReceiveKeyMacService returns an unlocked macaroon service on a fresh
// store.
func newReceiveKeyMacService(t *testing.T) *macaroons.Service {
	t.Helper()

	db, err := kvdb.Create(
		kvdb.BoltBackendName, filepath.Join(t.TempDir(), "mac.db"),
		true, kvdb.DefaultDBTimeout, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	rootKeyStore, err := macaroons.NewRootKeyStorage(db)
	require.NoError(t, err)

	svc, err := macaroons.NewService(rootKeyStore, "lnd", false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })

	pw := []byte("password")
	require.NoError(t, svc.CreateUnlock(&pw))

	return svc
}

// receiveKeyMacContext returns an incoming gRPC context that carries a
// macaroon with the given operations.
func receiveKeyMacContext(t *testing.T, svc *macaroons.Service,
	ops ...bakery.Op) context.Context {

	t.Helper()

	mac, err := svc.NewMacaroon(
		t.Context(), macaroons.DefaultRootKeyID, ops...,
	)
	require.NoError(t, err)
	macBytes, err := mac.M().MarshalBinary()
	require.NoError(t, err)

	md := metadata.New(map[string]string{
		"macaroon": hex.EncodeToString(macBytes),
	})

	return metadata.NewIncomingContext(t.Context(), md)
}

// familyKeyRing is a key ring that records the key families it is asked for.
type familyKeyRing struct {
	mock.SecretKeyRing

	families []keychain.KeyFamily
}

// DeriveNextKey records the family.
func (r *familyKeyRing) DeriveNextKey(
	fam keychain.KeyFamily) (keychain.KeyDescriptor, error) {

	r.families = append(r.families, fam)

	return keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{Family: fam},
		PubKey:     r.RootKey.PubKey(),
	}, nil
}

// DeriveKey records the family.
func (r *familyKeyRing) DeriveKey(
	loc keychain.KeyLocator) (keychain.KeyDescriptor, error) {

	r.families = append(r.families, loc.Family)

	return keychain.KeyDescriptor{
		KeyLocator: loc,
		PubKey:     r.RootKey.PubKey(),
	}, nil
}

// psbtWallet is a wallet that fails every PSBT signing with errKeyReached.
type psbtWallet struct {
	mock.WalletController

	calls int
}

// SignPsbt counts the call and fails with errKeyReached.
func (w *psbtWallet) SignPsbt(*psbt.Packet) ([]uint32, error) {
	w.calls++

	return nil, errKeyReached
}

// FinalizePsbt counts the call and fails with errKeyReached.
func (w *psbtWallet) FinalizePsbt(*psbt.Packet, string) error {
	w.calls++

	return errKeyReached
}

// lndPath returns the BIP32 path of the lnd key at index 1 of the family.
func lndPath(fam keychain.KeyFamily) []uint32 {
	return []uint32{
		keychain.BIP0043Purpose + hdkeychain.HardenedKeyStart,
		hdkeychain.HardenedKeyStart,
		uint32(fam) + hdkeychain.HardenedKeyStart,
		0, 1,
	}
}

// testPsbt returns a serialized PSBT with one input whose BIP32 derivation
// (or Taproot BIP32 derivation) names the lnd key of the family.
func testPsbt(t *testing.T, fam keychain.KeyFamily, taproot bool) []byte {
	t.Helper()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(&wire.TxOut{Value: 1000, PkScript: []byte{0x51}})

	packet, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	pkScript := append([]byte{0x00, 0x14}, bytes.Repeat([]byte{1}, 20)...)
	packet.Inputs[0].WitnessUtxo = &wire.TxOut{
		Value:    2000,
		PkScript: pkScript,
	}

	if taproot {
		packet.Inputs[0].TaprootBip32Derivation = []*psbt.
			TaprootBip32Derivation{{
			XOnlyPubKey: priv.PubKey().SerializeCompressed()[1:],
			Bip32Path:   lndPath(fam),
		}}
	} else {
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey:    priv.PubKey().SerializeCompressed(),
			Bip32Path: lndPath(fam),
		}}
	}

	var buf bytes.Buffer
	require.NoError(t, packet.Serialize(&buf))

	return buf.Bytes()
}

// walletGuardedCall is one wallet kit RPC that names a key family.
type walletGuardedCall struct {
	name string
	call func(ctx context.Context, w *WalletKit,
		fam keychain.KeyFamily) error
}

// walletGuardedCalls returns every wallet kit RPC that lets the caller name a
// key family.
func walletGuardedCalls(t *testing.T) []walletGuardedCall {
	return []walletGuardedCall{{
		name: "DeriveNextKey",
		call: func(ctx context.Context, w *WalletKit,
			fam keychain.KeyFamily) error {

			_, err := w.DeriveNextKey(ctx, &KeyReq{
				KeyFamily: int32(fam),
			})

			return err
		},
	}, {
		name: "DeriveKey",
		call: func(ctx context.Context, w *WalletKit,
			fam keychain.KeyFamily) error {

			_, err := w.DeriveKey(ctx, &signrpc.KeyLocator{
				KeyFamily: int32(fam),
				KeyIndex:  1,
			})

			return err
		},
	}, {
		name: "SignPsbt",
		call: func(ctx context.Context, w *WalletKit,
			fam keychain.KeyFamily) error {

			_, err := w.SignPsbt(ctx, &SignPsbtRequest{
				FundedPsbt: testPsbt(t, fam, false),
			})

			return err
		},
	}, {
		name: "SignPsbt taproot",
		call: func(ctx context.Context, w *WalletKit,
			fam keychain.KeyFamily) error {

			_, err := w.SignPsbt(ctx, &SignPsbtRequest{
				FundedPsbt: testPsbt(t, fam, true),
			})

			return err
		},
	}, {
		name: "FinalizePsbt",
		call: func(ctx context.Context, w *WalletKit,
			fam keychain.KeyFamily) error {

			_, err := w.FinalizePsbt(ctx, &FinalizePsbtRequest{
				FundedPsbt: testPsbt(t, fam, false),
			})

			return err
		},
	}}
}

// newFamilyWalletKit returns a wallet kit whose key ring and wallet record the
// calls that reach them.
func newFamilyWalletKit(t *testing.T, svc *macaroons.Service) (*WalletKit,
	func() int) {

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	keyRing := &familyKeyRing{
		SecretKeyRing: mock.SecretKeyRing{RootKey: priv},
	}
	wallet := &psbtWallet{
		WalletController: mock.WalletController{RootKey: priv},
	}

	w := &WalletKit{cfg: &Config{
		MacService: svc,
		KeyRing:    keyRing,
		Wallet:     wallet,
	}}

	return w, func() int {
		return len(keyRing.families) + wallet.calls
	}
}

// requireReceiveKeyDenied asserts that err is the refusal of the reserved key
// family.
func requireReceiveKeyDenied(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(err), err)
	require.Contains(t, err.Error(), "receivekey")
}

// requireReceiveKeyAllowed asserts that err shows a call that got past the
// check.
func requireReceiveKeyAllowed(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		require.ErrorIs(t, err, errKeyReached)
	}
}

// TestWalletKitReservedKeyFamily verifies that every wallet kit RPC that names
// a key family refuses the receive secret family to a caller without the
// receive key permission, and allows it to a caller with it.
func TestWalletKitReservedKeyFamily(t *testing.T) {
	t.Parallel()

	reservedFam := keychain.KeyFamilyReceiveSecret
	for _, tc := range walletGuardedCalls(t) {
		t.Run(tc.name, func(t *testing.T) {
			svc := newReceiveKeyMacService(t)

			// An app macaroon is refused.
			w, reached := newFamilyWalletKit(t, svc)
			ctx := receiveKeyMacContext(
				t, svc, onchainWrite, signerGenerate,
			)
			requireReceiveKeyDenied(t, tc.call(ctx, w, reservedFam))
			require.Zero(t, reached())

			// Another family needs no extra permission.
			requireReceiveKeyAllowed(
				t, tc.call(ctx, w, keychain.KeyFamilyMultiSig),
			)
			require.Equal(t, 1, reached())

			// The receive key permission allows the family.
			w, reached = newFamilyWalletKit(t, svc)
			ctx = receiveKeyMacContext(
				t, svc, onchainWrite,
				signrpc.ReceiveKeyPermission,
			)
			requireReceiveKeyAllowed(
				t, tc.call(ctx, w, reservedFam),
			)
			require.Equal(t, 1, reached())

			// So does the in-process grant, without a macaroon.
			w, reached = newFamilyWalletKit(t, svc)
			ctx = signrpc.ContextWithReceiveKeyAccess(t.Context())
			requireReceiveKeyAllowed(
				t, tc.call(ctx, w, reservedFam),
			)
			require.Equal(t, 1, reached())
		})
	}
}

// TestPsbtInputKeyFamilies verifies that the families of the lnd purpose paths
// of the inputs are found, and that other paths are ignored.
func TestPsbtInputKeyFamilies(t *testing.T) {
	t.Parallel()

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(testPsbt(t, keychain.KeyFamilyReceiveSecret,
			false)), false,
	)
	require.NoError(t, err)

	// A BIP84 path is not an lnd key.
	packet.Inputs[0].Bip32Derivation = append(
		packet.Inputs[0].Bip32Derivation, &psbt.Bip32Derivation{
			Bip32Path: []uint32{
				84 + hdkeychain.HardenedKeyStart,
				hdkeychain.HardenedKeyStart,
				10 + hdkeychain.HardenedKeyStart,
				0, 0,
			},
		},
	)

	require.Equal(
		t, []keychain.KeyFamily{keychain.KeyFamilyReceiveSecret},
		psbtInputKeyFamilies(packet),
	)
}
