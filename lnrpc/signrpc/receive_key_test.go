//go:build signrpc
// +build signrpc

package signrpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

var (
	// signerGenerate and signerRead are the permissions of the default
	// signer macaroon.
	signerGenerate = bakery.Op{Entity: "signer", Action: "generate"}
	signerRead     = bakery.Op{Entity: "signer", Action: "read"}

	// musig2V1 is the MuSig2 version of the test sessions.
	musig2V1 = MuSig2Version_MUSIG2_VERSION_V100RC2

	// errReached is returned by the test key ring and signer, so a test
	// can tell that a call got past the permission check.
	errReached = errors.New("reached the key ring")
)

// newTestMacService returns an unlocked macaroon service on a fresh store.
func newTestMacService(t *testing.T) *macaroons.Service {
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

// macContext returns an incoming gRPC context that carries a macaroon with the
// given operations.
func macContext(t *testing.T, svc *macaroons.Service,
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

// recordingKeyRing is a secret key ring that records the key families it is
// asked for and then fails with errReached. ECDH computes the real value
// with the root key, so a test can compare it.
type recordingKeyRing struct {
	mock.SecretKeyRing

	families []keychain.KeyFamily
}

// ECDH records the family and returns the ECDH of the root key.
func (r *recordingKeyRing) ECDH(desc keychain.KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	r.families = append(r.families, desc.Family)

	return (&keychain.PrivKeyECDH{PrivKey: r.RootKey}).ECDH(pub)
}

// SignMessage records the family and fails with errReached.
func (r *recordingKeyRing) SignMessage(loc keychain.KeyLocator, _ []byte,
	_ bool) (*ecdsa.Signature, error) {

	r.families = append(r.families, loc.Family)

	return nil, errReached
}

// recordingSigner is a signer that records the key families it is asked for
// and then fails with errReached.
type recordingSigner struct {
	*input.MockSigner

	families []keychain.KeyFamily
}

// SignOutputRaw records the family and fails with errReached.
func (r *recordingSigner) SignOutputRaw(_ *wire.MsgTx,
	desc *input.SignDescriptor) (input.Signature, error) {

	r.families = append(r.families, desc.KeyDesc.Family)

	return nil, errReached
}

// MuSig2CreateSession records the family and fails with errReached.
func (r *recordingSigner) MuSig2CreateSession(_ input.MuSig2Version,
	loc keychain.KeyLocator, _ []*btcec.PublicKey, _ *input.MuSig2Tweaks,
	_ [][musig2.PubNonceSize]byte,
	_ *musig2.Nonces) (*input.MuSig2SessionInfo, error) {

	r.families = append(r.families, loc.Family)

	return nil, errReached
}

// guardedCall is one RPC of the signer server that names a key family.
type guardedCall struct {
	name   string
	method string
	call   func(ctx context.Context, s *Server,
		fam keychain.KeyFamily) error
}

// guardedCalls returns every signer RPC that lets the caller name a key
// family.
func guardedCalls(t *testing.T) []guardedCall {
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	other, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(&wire.TxOut{Value: 1000, PkScript: []byte{0x51}})
	var txBuf bytes.Buffer
	require.NoError(t, tx.Serialize(&txBuf))

	// A P2WKH script; the program does not matter here.
	pkScript := append([]byte{0x00, 0x14}, bytes.Repeat([]byte{1}, 20)...)

	return []guardedCall{{
		name:   "DeriveSharedKey key_desc",
		method: "/signrpc.Signer/DeriveSharedKey",
		call: func(ctx context.Context, s *Server,
			fam keychain.KeyFamily) error {

			_, err := s.DeriveSharedKey(ctx, &SharedKeyRequest{
				EphemeralPubkey: other.PubKey().
					SerializeCompressed(),
				KeyDesc: &KeyDescriptor{
					KeyLoc: &KeyLocator{
						KeyFamily: int32(fam),
						KeyIndex:  1,
					},
				},
			})

			return err
		},
	}, {
		name:   "DeriveSharedKey key_loc",
		method: "/signrpc.Signer/DeriveSharedKey",
		call: func(ctx context.Context, s *Server,
			fam keychain.KeyFamily) error {

			_, err := s.DeriveSharedKey(ctx, &SharedKeyRequest{
				EphemeralPubkey: other.PubKey().
					SerializeCompressed(),
				KeyLoc: &KeyLocator{
					KeyFamily: int32(fam),
					KeyIndex:  1,
				},
			})

			return err
		},
	}, {
		name:   "DeriveSharedKey raw key",
		method: "/signrpc.Signer/DeriveSharedKey",
		call: func(ctx context.Context, s *Server,
			fam keychain.KeyFamily) error {

			_, err := s.DeriveSharedKey(ctx, &SharedKeyRequest{
				EphemeralPubkey: other.PubKey().
					SerializeCompressed(),
				KeyDesc: &KeyDescriptor{
					RawKeyBytes: priv.PubKey().
						SerializeCompressed(),
					KeyLoc: &KeyLocator{
						KeyFamily: int32(fam),
					},
				},
			})

			return err
		},
	}, {
		name:   "SignMessage",
		method: "/signrpc.Signer/SignMessage",
		call: func(ctx context.Context, s *Server,
			fam keychain.KeyFamily) error {

			_, err := s.SignMessage(ctx, &SignMessageReq{
				Msg: []byte("msg"),
				KeyLoc: &KeyLocator{
					KeyFamily: int32(fam),
					KeyIndex:  1,
				},
			})

			return err
		},
	}, {
		name:   "SignOutputRaw",
		method: "/signrpc.Signer/SignOutputRaw",
		call: func(ctx context.Context, s *Server,
			fam keychain.KeyFamily) error {

			_, err := s.SignOutputRaw(ctx, &SignReq{
				RawTxBytes: txBuf.Bytes(),
				SignDescs: []*SignDescriptor{{
					KeyDesc: &KeyDescriptor{
						KeyLoc: &KeyLocator{
							KeyFamily: int32(fam),
							KeyIndex:  1,
						},
					},
					WitnessScript: pkScript,
					Output: &TxOut{
						Value:    1000,
						PkScript: pkScript,
					},
				}},
			})

			return err
		},
	}, {
		name:   "MuSig2CreateSession",
		method: "/signrpc.Signer/MuSig2CreateSession",
		call: func(ctx context.Context, s *Server,
			fam keychain.KeyFamily) error {

			_, err := s.MuSig2CreateSession(
				ctx, &MuSig2SessionRequest{
					KeyLoc: &KeyLocator{
						KeyFamily: int32(fam),
						KeyIndex:  1,
					},
					AllSignerPubkeys: [][]byte{
						priv.PubKey().
							SerializeCompressed(),
						other.PubKey().
							SerializeCompressed(),
					},
					Version: musig2V1,
				},
			)

			return err
		},
	}}
}

// newRecordingServer returns a signer server whose key ring and signer record
// the key families that reach them.
func newRecordingServer(t *testing.T,
	svc *macaroons.Service) (*Server, func() []keychain.KeyFamily) {

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	keyRing := &recordingKeyRing{
		SecretKeyRing: mock.SecretKeyRing{RootKey: priv},
	}
	signer := &recordingSigner{
		MockSigner: input.NewMockSigner(
			[]*btcec.PrivateKey{priv},
			&chaincfg.RegressionNetParams,
		),
	}

	s := &Server{cfg: &Config{
		MacService: svc,
		KeyRing:    keyRing,
		Signer:     signer,
	}}

	reached := func() []keychain.KeyFamily {
		return append(keyRing.families, signer.families...)
	}

	return s, reached
}

// requireDenied asserts that err is the refusal of the reserved key family.
func requireDenied(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(err), err)
	require.Contains(t, err.Error(), "receivekey")
}

// requireAllowed asserts that err shows a call that got past the check.
func requireAllowed(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		require.ErrorIs(t, err, errReached)
	}
}

// TestSignerReservedKeyFamily verifies that every signer RPC that names a key
// family refuses the receive secret family to a caller without the receive
// key permission, and allows it to a caller with it.
func TestSignerReservedKeyFamily(t *testing.T) {
	t.Parallel()

	reservedFam := keychain.KeyFamilyReceiveSecret
	for _, tc := range guardedCalls(t) {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestMacService(t)

			// The default signer macaroon is refused.
			s, reached := newRecordingServer(t, svc)
			ctx := macContext(t, svc, signerGenerate, signerRead)
			requireDenied(t, tc.call(ctx, s, reservedFam))
			require.Empty(t, reached())

			// A macaroon scoped to the method is refused too.
			uriOp := bakery.Op{
				Entity: macaroons.PermissionEntityCustomURI,
				Action: tc.method,
			}
			ctx = macContext(t, svc, uriOp)
			requireDenied(t, tc.call(ctx, s, reservedFam))
			require.Empty(t, reached())

			// No macaroon at all is refused.
			requireDenied(t, tc.call(t.Context(), s, reservedFam))
			require.Empty(t, reached())

			// Another family needs no extra permission.
			ctx = macContext(t, svc, signerGenerate)
			requireAllowed(
				t, tc.call(ctx, s, keychain.KeyFamilyNodeKey),
			)
			require.Equal(
				t, []keychain.KeyFamily{
					keychain.KeyFamilyNodeKey,
				}, reached(),
			)

			// The receive key permission allows the family.
			s, reached = newRecordingServer(t, svc)
			ctx = macContext(
				t, svc, signerGenerate, ReceiveKeyPermission,
			)
			requireAllowed(t, tc.call(ctx, s, reservedFam))
			require.Equal(
				t, []keychain.KeyFamily{reservedFam}, reached(),
			)

			// So does the in-process grant, without a macaroon.
			s, reached = newRecordingServer(t, svc)
			ctx = ContextWithReceiveKeyAccess(t.Context())
			requireAllowed(t, tc.call(ctx, s, reservedFam))
			require.Equal(
				t, []keychain.KeyFamily{reservedFam}, reached(),
			)

			// With macaroons disabled every caller has every
			// permission.
			s, reached = newRecordingServer(t, nil)
			requireAllowed(t, tc.call(t.Context(), s, reservedFam))
			require.Equal(
				t, []keychain.KeyFamily{reservedFam}, reached(),
			)
		})
	}
}

// TestDeriveSharedKeyReceiveRoot verifies that a caller with the default
// signer macaroon cannot compute the receive root through DeriveSharedKey,
// while the same macaroon still computes the ECDH of the node key. The receive
// root comes from an ECDH of the reserved family with a public point, so
// DeriveSharedKey is the only RPC that could give it out.
func TestDeriveSharedKeyReceiveRoot(t *testing.T) {
	t.Parallel()

	svc := newTestMacService(t)
	s, _ := newRecordingServer(t, svc)
	ctx := macContext(t, svc, signerGenerate, signerRead)

	req := func(fam keychain.KeyFamily) *SharedKeyRequest {
		return &SharedKeyRequest{
			EphemeralPubkey: keychain.ReceiveSecretPoint.
				SerializeCompressed(),
			KeyDesc: &KeyDescriptor{
				KeyLoc: &KeyLocator{
					KeyFamily: int32(fam),
					KeyIndex: int32(
						keychain.ReceiveRootFirstEpoch,
					),
				},
			},
		}
	}

	// The node key family answers.
	_, err := s.DeriveSharedKey(ctx, req(keychain.KeyFamilyNodeKey))
	require.NoError(t, err)

	// The receive secret family does not.
	_, err = s.DeriveSharedKey(ctx, req(keychain.KeyFamilyReceiveSecret))
	requireDenied(t, err)

	// The remote signer macaroon gets the input of the receive root.
	ctx = macContext(t, svc, signerGenerate, ReceiveKeyPermission)
	resp, err := s.DeriveSharedKey(
		ctx, req(keychain.KeyFamilyReceiveSecret),
	)
	require.NoError(t, err)
	require.Len(t, resp.SharedKey, 32)
}
