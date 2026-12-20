//go:build signrpc
// +build signrpc

package bolt12handler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// locatorKeyRing is an ECDH ring with one private key per key locator, like
// the wallet.
type locatorKeyRing struct{}

// privKey returns the private key of the locator.
func (locatorKeyRing) privKey(loc keychain.KeyLocator) *btcec.PrivateKey {
	var buf [8]byte
	binary.BigEndian.PutUint32(buf[:4], uint32(loc.Family))
	binary.BigEndian.PutUint32(buf[4:], loc.Index)
	seed := sha256.Sum256(buf[:])
	priv, _ := btcec.PrivKeyFromBytes(seed[:])

	return priv
}

// ECDH returns the ECDH of the key of the locator with pub.
func (r locatorKeyRing) ECDH(desc keychain.KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	return (&keychain.PrivKeyECDH{
		PrivKey: r.privKey(desc.KeyLocator),
	}).ECDH(pub)
}

// rpcECDHRing is the ECDH of an app that calls signrpc.DeriveSharedKey with
// its macaroon.
type rpcECDHRing struct {
	// ctx carries the macaroon of the app, since ECDH takes no context.
	//
	//nolint:containedctx
	ctx    context.Context
	server *signrpc.Server
}

// ECDH calls DeriveSharedKey for the locator.
func (r *rpcECDHRing) ECDH(desc keychain.KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	resp, err := r.server.DeriveSharedKey(r.ctx, &signrpc.SharedKeyRequest{
		EphemeralPubkey: pub.SerializeCompressed(),
		KeyDesc: &signrpc.KeyDescriptor{
			KeyLoc: &signrpc.KeyLocator{
				KeyFamily: int32(desc.Family),
				KeyIndex:  int32(desc.Index),
			},
		},
	})
	if err != nil {
		return [32]byte{}, err
	}

	return [32]byte(resp.SharedKey), nil
}

// TestSignerMacaroonPathIDKeys characterises what an app with the default
// signer macaroon (signer:generate, signer:read) can derive. It reproduces
// the legacy path id key, which is why that key only verifies the path ids
// that the node made before the upgrade. It cannot derive the current key,
// because signrpc refuses the receive secret family to it, and so it cannot
// compute the path ids and preimages of new invoices.
func TestSignerMacaroonPathIDKeys(t *testing.T) {
	t.Parallel()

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

	// The node's signer server writes the default signer macaroon.
	netDir := t.TempDir()
	keyRing := locatorKeyRing{}
	// The server only needs the ECDH of the key ring here.
	server, _, err := signrpc.New(&signrpc.Config{
		NetworkDir: netDir,
		MacService: svc,
		KeyRing:    &ecdhOnlyKeyRing{locatorKeyRing: keyRing},
	})
	require.NoError(t, err)

	macBytes, err := os.ReadFile(
		filepath.Join(netDir, signrpc.DefaultSignerMacFilename),
	)
	require.NoError(t, err)
	appCtx := metadata.NewIncomingContext(t.Context(), metadata.New(
		map[string]string{"macaroon": hex.EncodeToString(macBytes)},
	))
	app := &rpcECDHRing{ctx: appCtx, server: server}

	// The node derives its ring from its own key ring.
	nodeLoc := keychain.KeyLocator{Family: keychain.KeyFamilyNodeKey}
	nodeECDH := keychain.NewPubKeyECDH(
		keychain.KeyDescriptor{KeyLocator: nodeLoc}, keyRing,
	)
	ring, err := DerivePathIDKeyRing(keyRing, nodeECDH)
	require.NoError(t, err)

	// The app reproduces the legacy key: DeriveSharedKey of the node key
	// with the public point gives the same ECDH value.
	appNodeECDH := keychain.NewPubKeyECDH(
		keychain.KeyDescriptor{KeyLocator: nodeLoc}, app,
	)
	appLegacy, err := DeriveLegacyPathIDKey(appNodeECDH)
	require.NoError(t, err)
	legacy, ok := ring.keyForEpoch(LegacyPathIDEpoch)
	require.True(t, ok)
	require.Equal(t, legacy, appLegacy)

	// The app cannot derive the current key.
	_, err = DerivePathIDKeyRing(app, appNodeECDH)
	require.Error(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(err), err)

	// With the legacy key alone, the app neither verifies nor gets the
	// preimage of the path id of a new invoice.
	binding := [32]byte{5}
	newID, err := ring.newPaymentPathID(binding)
	require.NoError(t, err)
	_, ok = appLegacy.checkPaymentPathID(newID[:], binding)
	require.False(t, ok)

	// The macaroon of a remote signer connection gets the current key.
	rsMac, err := svc.NewMacaroon(
		t.Context(), macaroons.DefaultRootKeyID,
		signrpc.ReceiveKeyPermission,
	)
	require.NoError(t, err)
	rsBytes, err := rsMac.M().MarshalBinary()
	require.NoError(t, err)
	rsCtx := metadata.NewIncomingContext(t.Context(), metadata.New(
		map[string]string{"macaroon": hex.EncodeToString(rsBytes)},
	))
	rsRing, err := DerivePathIDKeyRing(
		&rpcECDHRing{ctx: rsCtx, server: server}, appNodeECDH,
	)
	require.NoError(t, err)
	require.Equal(t, ring, rsRing)
}

// ecdhOnlyKeyRing is a secret key ring that only implements ECDH. Its other
// methods are never called here.
type ecdhOnlyKeyRing struct {
	keychain.SecretKeyRing

	locatorKeyRing
}

// ECDH returns the ECDH of the key of the locator with pub.
func (r *ecdhOnlyKeyRing) ECDH(desc keychain.KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	return r.locatorKeyRing.ECDH(desc, pub)
}
