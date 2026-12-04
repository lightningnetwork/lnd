package bolt12handler

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/offers"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestHandleInvoiceRequest_FullFlow verifies that the handler replies with a
// signed invoice for the offer, with a blinded path whose envelope names the
// offer.
func TestHandleInvoiceRequest_FullFlow(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	store := newMockOfferStore()
	replier := &mockReplier{}

	// The builder records the path id and fails, so the handler uses the
	// single-hop path.
	builder := &fakePathBuilder{err: errors.New("no paths")}

	handler, err := NewHandler(
		store, replier, newPrivKeySigner(nodeKey),
		testPathIDKey(nodeKey), builder, clock.NewDefaultClock(),
		testChainHash(),
		testFinalCLTVDelta,
	)
	require.NoError(t, err)

	// Create and store an offer.
	offer, stored := addOffer(t, store, nodeKey, 10000)

	// Build a signed invoice request.
	var payerSeed [32]byte
	payerSeed[0] = 0xFF
	payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

	invreqBytes := buildSignedInvreqBytes(
		t, offer, payerKey, 10000,
	)

	// Create a dummy reply path.
	replyPath := &sphinx.BlindedPath{
		IntroductionPoint: nodeKey.PubKey(),
	}

	// Handle the request.
	ctx := t.Context()
	err = handler.HandleInvoiceRequest(
		ctx, invreqBytes, replyPath, nil, nil,
	)
	require.NoError(t, err)

	require.Len(t, replier.replies, 1)
	sent, err := bolt12.DecodeInvoice(replier.replies[0])
	require.NoError(t, err)

	amount := sent.InvoiceAmount.UnwrapOrFailV(t)
	require.EqualValues(t, 10000, amount)

	features := sent.InvoiceFeatures.UnwrapOrFailV(t)
	require.True(t, features.IsSet(lnwire.MPPOptional))

	require.True(t, sent.InvoiceRelativeExp.IsNone())

	// The single-hop path asks the payer for the delta plus the padding.
	payInfos := sent.InvoiceBlindedPay.UnwrapOrFailV(t).Infos
	require.Len(t, payInfos, 1)
	require.Equal(t,
		testFinalCLTVDelta+routing.BlockPadding,
		payInfos[0].CltvExpiryDelta,
	)
	require.Len(t, builder.gotPathID, 32)

	// The envelope binds the invoice to the offer it answers.
	data, err := envelope.Decode(builder.gotEnvelope)
	require.NoError(t, err)
	require.Equal(t, fn.Some(stored.Hash), data.OfferHash)

	payerID := sent.InvreqPayerID.UnwrapOrFailV(t)
	require.Equal(t,
		payerKey.PubKey().SerializeCompressed(),
		payerID.SerializeCompressed(),
	)
}

// mockOfferStore implements offers.Store for testing.
type mockOfferStore struct {
	offers map[[32]byte]*offers.Offer
}

func newMockOfferStore() *mockOfferStore {
	return &mockOfferStore{
		offers: make(map[[32]byte]*offers.Offer),
	}
}

func (m *mockOfferStore) InsertOffer(_ context.Context, offer *offers.Offer) (
	int64, error) {

	m.offers[offer.Hash] = offer
	offer.ID = int64(len(m.offers))

	return offer.ID, nil
}

func (m *mockOfferStore) GetOfferByHash(_ context.Context,
	offerHash [32]byte) (*offers.Offer, error) {

	if o, ok := m.offers[offerHash]; ok {
		return o, nil
	}

	return nil, offers.ErrOfferNotFound
}

// ListOffers returns no offers.
func (m *mockOfferStore) ListOffers(_ context.Context, _ int64,
	_ uint32) ([]*offers.Offer, error) {

	return nil, nil
}

func (m *mockOfferStore) DisableOffer(_ context.Context,
	offerHash [32]byte) error {

	o, ok := m.offers[offerHash]
	if !ok {
		return offers.ErrOfferNotFound
	}
	o.IsDisabled = true

	return nil
}

func (m *mockOfferStore) EnableOffer(_ context.Context,
	offerHash [32]byte) error {

	o, ok := m.offers[offerHash]
	if !ok {
		return offers.ErrOfferNotFound
	}
	o.IsDisabled = false

	return nil
}

// mockReplier captures reply invocations and returns err.
type mockReplier struct {
	replies [][]byte
	err     error
}

func (m *mockReplier) SendInvoiceReply(_ context.Context, invoiceBytes []byte,
	_ *sphinx.BlindedPath) error {

	m.replies = append(m.replies, invoiceBytes)

	return m.err
}

// addOffer creates a bolt12 offer and stores it in the mock store. It returns
// the codec offer and the stored record.
func addOffer(t *testing.T, store *mockOfferStore, nodeKey *btcec.PrivateKey,
	amountMsat uint64) (*bolt12.Offer, *offers.Offer) {

	t.Helper()

	b12Offer := testOffer(t, nodeKey, amountMsat)

	return b12Offer, storeOffer(t, store, b12Offer)
}

// storeOffer stores the codec offer in the mock store and returns the stored
// record.
func storeOffer(t *testing.T, store *mockOfferStore,
	b12Offer *bolt12.Offer) *offers.Offer {

	t.Helper()

	encoded, err := bolt12.EncodeOfferString(b12Offer)
	require.NoError(t, err)

	offerHash, err := bolt12.OfferHash(b12Offer)
	require.NoError(t, err)

	offer := &offers.Offer{
		Hash:    offerHash,
		Encoded: encoded,
	}

	_, err = store.InsertOffer(t.Context(), offer)
	require.NoError(t, err)

	return offer
}

// buildSignedInvreqBytes constructs a signed invoice request and returns the
// raw TLV bytes.
func buildSignedInvreqBytes(t *testing.T, offer *bolt12.Offer,
	payerKey *btcec.PrivateKey, invreqAmount uint64) []byte {

	t.Helper()

	ir := testInvoiceRequest(t, offer, payerKey, invreqAmount)

	sig, err := bolt12.SignInvoiceRequest(ir, payerKey)
	require.NoError(t, err)

	ir.Signature = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType240, [64]byte]{
			Val: sig,
		},
	)

	finalBytes, err := ir.EncodeSigned()
	require.NoError(t, err)

	return finalBytes
}

// TestHandleInvoiceRequestErrors verifies that the handler returns the error
// of each step that refuses a request. The reader checks the quantity and the
// amount, so one reader rule shows that the handler runs the reader.
func TestHandleInvoiceRequestErrors(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)

	var payerSeed [32]byte
	payerSeed[0] = 0xFF
	payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

	errReply := errors.New("reply failed")

	now := time.Unix(4102444800, 0)

	tests := []struct {
		name         string
		invreqAmount uint64
		noReplyPath  bool
		unsigned     bool
		unstored     bool
		disabled     bool
		expired      bool
		replyErr     error
		wantErr      error
	}{
		{
			name:         "no reply path",
			invreqAmount: 10000,
			noReplyPath:  true,
			wantErr:      errNoReplyPath,
		},
		{
			name:         "reader rule",
			invreqAmount: 5000,
			unsigned:     true,
			wantErr:      bolt12.ErrAmountBelowExpected,
		},
		{
			name:         "offer not found",
			invreqAmount: 10000,
			unstored:     true,
			wantErr:      offers.ErrOfferNotFound,
		},
		{
			name:         "offer disabled",
			invreqAmount: 10000,
			disabled:     true,
			wantErr:      ErrOfferDisabled,
		},
		{
			name:         "offer expired",
			invreqAmount: 10000,
			expired:      true,
			wantErr:      bolt12.ErrOfferExpired,
		},
		{
			name:         "reply fails",
			invreqAmount: 10000,
			replyErr:     errReply,
			wantErr:      errReply,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := newMockOfferStore()
			replier := &mockReplier{err: tc.replyErr}
			handler, err := NewHandler(
				store, replier, newPrivKeySigner(nodeKey),
				testPathIDKey(nodeKey), nil,
				clock.NewTestClock(now), testChainHash(),
				testFinalCLTVDelta,
			)
			require.NoError(t, err)

			offer := testOffer(t, nodeKey, 10000)
			if tc.expired {
				expiry := bolt12.TUint64(now.Unix() - 1)
				offer.OfferAbsoluteExpiry = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType14](
						expiry,
					),
				)
			}
			if !tc.unstored {
				stored := storeOffer(t, store, offer)
				stored.IsDisabled = tc.disabled
			}

			ir := testInvoiceRequest(
				t, offer, payerKey, tc.invreqAmount,
			)

			// The codec refuses to sign a request that breaks a
			// reader rule, so encode the records directly. The
			// reader checks the signature after the amount, so a
			// placeholder signature reaches the amount rule.
			var sig [64]byte
			if !tc.unsigned {
				var err error
				sig, err = bolt12.SignInvoiceRequest(
					ir, payerKey,
				)
				require.NoError(t, err)
			}
			ir.Signature = tlv.SomeRecordT(
				tlv.RecordT[tlv.TlvType240, [64]byte]{
					Val: sig,
				},
			)

			var buf bytes.Buffer
			err = lnwire.EncodePureTLVMessage(ir, &buf)
			require.NoError(t, err)

			replyPath := &sphinx.BlindedPath{
				IntroductionPoint: nodeKey.PubKey(),
			}
			if tc.noReplyPath {
				replyPath = nil
			}
			err = handler.HandleInvoiceRequest(
				t.Context(), buf.Bytes(), replyPath, nil, nil,
			)
			require.ErrorIs(t, err, tc.wantErr)

			// A rejected request sends no reply.
			if tc.replyErr == nil {
				require.Empty(t, replier.replies)
			}
		})
	}
}

// TestNewHandlerZeroPathIDKey verifies that a handler refuses the zero path id
// key, because anybody can compute path ids under it.
func TestNewHandlerZeroPathIDKey(t *testing.T) {
	t.Parallel()

	_, err := NewHandler(
		newMockOfferStore(), &mockReplier{},
		newPrivKeySigner(testKey(t)), PathIDKey{}, nil,
		clock.NewDefaultClock(), testChainHash(), testFinalCLTVDelta,
	)
	require.ErrorContains(t, err, "no path id key")
}

// ecdhCountingSigner counts the ECDH calls, which a remote signer serves with
// one RPC each.
type ecdhCountingSigner struct {
	*privKeySigner

	ecdhCalls int
}

// ECDH counts the call and returns the shared secret.
func (s *ecdhCountingSigner) ECDH(pub *btcec.PublicKey) ([32]byte, error) {
	s.ecdhCalls++

	return s.privKeySigner.ECDH(pub)
}

// requestSetup is a handler with a stored offer and a request for it that
// arrived under pathKey.
type requestSetup struct {
	handler *Handler
	signer  *ecdhCountingSigner
	replier *mockReplier

	invreq    []byte
	replyPath *sphinx.BlindedPath
	pathKey   *btcec.PublicKey

	// arrivalID is the blinded node id of the offer path that the request
	// arrived on, and pathID is the path id of that path, if the offer has
	// paths.
	arrivalID *btcec.PublicKey
	pathID    []byte

	// stored is the store record of the offer.
	stored *offers.Offer
}

// newRequestSetup returns a setup for an offer. The offer names the node only
// by the blinded node id of its path if withPaths is set, and by its node key
// otherwise.
func newRequestSetup(t *testing.T, withPaths bool) *requestSetup {
	t.Helper()

	nodeKey := testKey(t)
	signer := &ecdhCountingSigner{privKeySigner: newPrivKeySigner(nodeKey)}
	pathIDKey := testPathIDKey(nodeKey)

	pathKey := newPathKey(t)
	arrivalID, err := blindedNodeID(signer.privKeySigner, pathKey)
	require.NoError(t, err)

	offer := testOffer(t, nodeKey, 10000)
	if withPaths {
		introNode, err := lnwire.NewPubkeyIntro(testKey2(t).PubKey())
		require.NoError(t, err)

		offer.OfferIssuerID = tlv.OptionalRecordT[
			tlv.TlvType22, *btcec.PublicKey,
		]{}
		offer.OfferPaths = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType16](lnwire.BlindedPaths{
				Paths: []lnwire.BlindedPath{{
					IntroductionNode: introNode,
					BlindingPoint:    newPathKey(t),
					Hops: []lnwire.BlindedHop{{
						BlindedNodeID: arrivalID,
					}},
				}},
			}),
		)
	}
	store := newMockOfferStore()
	stored := storeOffer(t, store, offer)

	offerHash, err := bolt12.OfferHashWithoutPaths(offer)
	require.NoError(t, err)
	pathID := pathIDKey.New(PathIDOffer, offerHash)

	// The payment path starts at a peer, so the invoice does not name the
	// node.
	peerPath, err := buildSingleHopBlindedPath(
		testKey2(t).PubKey(), []byte{1}, nil,
	)
	require.NoError(t, err)
	builder := &fakePathBuilder{result: &PaymentPathResult{
		Paths: []lnwire.BlindedPath{peerPath},
		PayInfos: []bolt12.BlindedPayInfo{{
			HtlcMaximumMsat: 10000,
		}},
	}}

	replier := &mockReplier{}
	handler, err := NewHandler(
		store, replier, signer, pathIDKey, builder,
		clock.NewDefaultClock(), testChainHash(), testFinalCLTVDelta,
	)
	require.NoError(t, err)

	payerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	// An offer without offer_paths is requested without a path id.
	var arrivalPathID []byte
	if withPaths {
		arrivalPathID = pathID[:]
	}

	return &requestSetup{
		handler: handler,
		signer:  signer,
		replier: replier,
		invreq:  buildSignedInvreqBytes(t, offer, payerKey, 0),
		replyPath: &sphinx.BlindedPath{
			IntroductionPoint: payerKey.PubKey(),
		},
		pathKey:   pathKey,
		arrivalID: arrivalID,
		pathID:    arrivalPathID,
		stored:    stored,
	}
}

// handle passes the request to the handler under the given path id.
func (r *requestSetup) handle(t *testing.T, pathID []byte) error {
	t.Helper()

	return r.handler.HandleInvoiceRequest(
		t.Context(), r.invreq, r.replyPath, r.pathKey, pathID,
	)
}

// TestHandleInvoiceRequestOneECDH verifies that the handler derives the key of
// the arrival path with one ECDH call for an offer with offer_paths, and with
// none for an offer without them.
func TestHandleInvoiceRequestOneECDH(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		withPaths bool
		wantCalls int
	}{
		{
			name:      "offer paths",
			withPaths: true,
			wantCalls: 1,
		},
		{
			name: "no offer paths",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newRequestSetup(t, tc.withPaths)
			require.NoError(t, r.handle(t, r.pathID))
			require.Equal(t, tc.wantCalls, r.signer.ecdhCalls)
		})
	}
}

// TestHandleInvoiceRequestBlindedIdentity verifies that the handler signs the
// invoice of an offer with offer_paths under the blinded node id of the path
// that the request arrived on.
func TestHandleInvoiceRequestBlindedIdentity(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, true)
	require.NoError(t, r.handle(t, r.pathID))

	require.Len(t, r.replier.replies, 1)
	invoice, err := bolt12.DecodeInvoice(r.replier.replies[0])
	require.NoError(t, err)
	require.True(t, r.arrivalID.IsEqual(
		invoice.InvoiceNodeID.UnwrapOrFailV(t),
	))
}

// TestHandleInvoiceRequestWrongPathID verifies that the handler sends no
// invoice for an offer with offer_paths when the request arrived with the path
// id of another offer.
func TestHandleInvoiceRequestWrongPathID(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, true)
	other := testPathIDKey(testKey(t)).New(PathIDOffer, [32]byte{9})

	require.ErrorIs(t, r.handle(t, other[:]), ErrWrongArrivalPath)
	require.Empty(t, r.replier.replies)
}

// TestHandleInvoiceRequestWrongPathDisabled verifies that the handler checks
// the arrival path before the offer state. Otherwise the disabled state of a
// blinded offer tells a prober that this node issued the offer.
func TestHandleInvoiceRequestWrongPathDisabled(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, true)
	r.stored.IsDisabled = true
	other := testPathIDKey(testKey(t)).New(PathIDOffer, [32]byte{9})

	err := r.handle(t, other[:])
	require.ErrorIs(t, err, ErrWrongArrivalPath)
	require.NotErrorIs(t, err, ErrOfferDisabled)
	require.Empty(t, r.replier.replies)
}
