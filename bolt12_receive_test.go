package lnd

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightningnetwork/lnd/bolt12handler"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/offers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// receiveTestKeyRing is a key ring of one private key. It refuses the receive
// key family with refusal when refusal is set, as a remote signer does for a
// macaroon without signer:receivekey.
type receiveTestKeyRing struct {
	keychain.MessageSignerRing

	priv    *btcec.PrivateKey
	refusal error
}

// ECDH returns the ECDH of the private key with pub, or the refusal for the
// receive key family.
func (r *receiveTestKeyRing) ECDH(desc keychain.KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	if desc.Family == keychain.KeyFamilyReceiveSecret &&
		r.refusal != nil {

		return [32]byte{}, r.refusal
	}

	return (&keychain.PrivKeyECDH{PrivKey: r.priv}).ECDH(pub)
}

// stubOfferStore is an offer store that the setup only checks for nil.
type stubOfferStore struct {
	offers.Store
}

// setupReceiveTest runs setupBolt12Receive with a key ring that refuses the
// receive key family with refusal, when it is set. It returns the server, the
// registry config and the log.
func setupReceiveTest(t *testing.T, refusal error) (*server,
	*invoices.RegistryConfig, *bytes.Buffer) {

	t.Helper()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	var logBuf bytes.Buffer
	logger := btclog.NewSLogger(btclog.NewDefaultHandler(&logBuf))

	s := &server{offerStore: stubOfferStore{}}
	registryConfig := &invoices.RegistryConfig{
		Clock: clock.NewDefaultClock(),
	}
	err = s.setupBolt12Receive(&bolt12ReceiveConfig{
		keyRing:     &receiveTestKeyRing{priv: priv, refusal: refusal},
		nodeKeyECDH: &keychain.PrivKeyECDH{PrivKey: priv},
		bestHeight: func() (uint32, error) {
			return 800_000, nil
		},
		finalCLTVDelta: 80,
		logger:         logger,
	}, registryConfig)
	require.NoError(t, err)

	return s, registryConfig, &logBuf
}

// TestSetupBolt12ReceiveRefused verifies that a node whose signer refuses the
// receive key family runs on with BOLT 12 receive turned off: it answers no
// invoice request, rebuilds no BOLT 12 invoice, refuses new offers with the
// reason, and logs a warning that says how to fix it.
func TestSetupBolt12ReceiveRefused(t *testing.T) {
	t.Parallel()

	refusal := status.Error(codes.PermissionDenied, "key family 10 is "+
		"reserved for the receive secrets of the node and needs the "+
		"signer:receivekey permission")
	s, registryConfig, logBuf := setupReceiveTest(t, refusal)

	require.ErrorIs(t, s.bolt12ReceiveErr, errBolt12ReceiveOff)
	require.ErrorIs(t, s.bolt12ReceiveErr, refusal)
	require.Nil(t, s.bolt12Handler)
	require.Nil(t, registryConfig.Bolt12Reconstructor)
	require.True(t, s.bolt12PathIDKeys.IsZero())

	// The warning names the reason and the fix.
	logged := logBuf.String()
	require.Contains(t, logged, "[WRN]")
	require.Contains(t, logged, "BOLT 12 receive is turned off")
	require.Contains(t, logged, "lncli bakemacaroon ... signer:receivekey")

	// CreateOffer refuses before it touches the rest of the server.
	_, err := s.CreateOffer(
		t.Context(), "offer", 1000, 0, fn.None[uint64](), true, nil,
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "BOLT 12 receive is turned off")
	require.ErrorContains(t, err, "signer:receivekey")
}

// TestSetupBolt12ReceiveRuns verifies that a node that derives its receive
// keys sets up the handler and the reconstructor, and logs no warning.
func TestSetupBolt12ReceiveRuns(t *testing.T) {
	t.Parallel()

	s, registryConfig, logBuf := setupReceiveTest(t, nil)

	require.NoError(t, s.bolt12ReceiveErr)
	require.NoError(t, s.bolt12ReceiveStatus())
	require.NotNil(t, s.bolt12Handler)
	require.NotNil(t, registryConfig.Bolt12Reconstructor)
	require.Equal(
		t, bolt12handler.CurrentPathIDEpoch,
		s.bolt12PathIDKeys.CurrentEpoch(),
	)
	require.Empty(t, logBuf.String())
}
