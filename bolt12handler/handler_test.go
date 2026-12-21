package bolt12handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
		testBestHeight, testChainHash(), testFinalCLTVDelta,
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

	// err, if set, is the error of each offer lookup.
	err error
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

	if m.err != nil {
		return nil, m.err
	}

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

// mockReplier captures reply invocations and returns err for an invoice.
type mockReplier struct {
	replies [][]byte
	err     error

	// errorPayloads are the sent invoice_error payloads, and errorTexts
	// their error texts.
	errorPayloads [][]byte
	errorTexts    []string
}

func (m *mockReplier) SendInvoiceError(_ context.Context, errBytes []byte,
	_ *sphinx.BlindedPath) error {

	ie, err := bolt12.DecodeInvoiceError(errBytes)
	if err != nil {
		return err
	}

	m.errorPayloads = append(m.errorPayloads, errBytes)
	m.errorTexts = append(m.errorTexts, ie.ErrorMessage())

	return nil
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

	// The offer paths of a new offer are made under the current key.
	offer := &offers.Offer{
		Hash:     offerHash,
		Encoded:  encoded,
		KeyEpoch: CurrentPathIDEpoch,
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

// TestHandleInvoiceRequestErrors verifies that the handler returns the error of
// each step that refuses a request, and that it answers a rejected request with
// one invoice_error.
func TestHandleInvoiceRequestErrors(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)

	var payerSeed [32]byte
	payerSeed[0] = 0xFF
	payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

	errReply := errors.New("reply failed")
	errDisk := errors.New("disk full")

	now := time.Unix(4102444800, 0)

	tests := []struct {
		name         string
		invreqAmount uint64
		noReplyPath  bool
		undecodable  bool

		// unsigned sends a placeholder signature, because the codec
		// refuses to sign a request that breaks a reader rule.
		unsigned    bool
		wrongSigner bool
		otherChain  bool
		quantityMax uint64
		evenFeature bool
		currency    bool

		// overflow asks for 2 items of an offer for 2^63 msat with no
		// quantity limit and no invreq_amount.
		overflow bool

		storeErr error
		disabled bool
		expired  bool
		replyErr error
		wantErr  error

		// wantText is the text of the sent invoice_error, if any.
		wantText string
	}{
		{
			name:         "no reply path",
			invreqAmount: 10000,
			noReplyPath:  true,
			wantErr:      errNoReplyPath,
		},
		{
			name:        "undecodable",
			undecodable: true,
		},
		{
			name:         "amount",
			invreqAmount: 5000,
			unsigned:     true,
			wantErr:      bolt12.ErrAmountBelowExpected,
			wantText: bolt12.ErrAmountBelowExpected.Error() +
				": invreq_amount 5000 below expected 10000",
		},
		{
			name:         "quantity",
			invreqAmount: 10000,
			unsigned:     true,
			quantityMax:  5,
			wantErr:      bolt12.ErrQuantityMissing,
			wantText:     bolt12.ErrQuantityMissing.Error(),
		},
		{
			name:         "chain",
			invreqAmount: 10000,
			otherChain:   true,
			wantErr:      bolt12.ErrUnsupportedChain,
			wantText:     bolt12.ErrUnsupportedChain.Error(),
		},
		{
			name:         "signature",
			invreqAmount: 10000,
			wrongSigner:  true,
			wantErr:      bolt12.ErrInvalidSignature,
			wantText:     bolt12.ErrInvalidSignature.Error(),
		},
		{
			name:         "features",
			invreqAmount: 10000,
			unsigned:     true,
			evenFeature:  true,
			wantErr:      bolt12.ErrUnknownEvenFeature,
			wantText: bolt12.ErrUnknownEvenFeature.Error() +
				": bit 100",
		},
		{
			name:         "store error",
			invreqAmount: 10000,
			storeErr: fmt.Errorf("db at /secret/path: %w",
				errDisk),
			wantErr:  errDisk,
			wantText: textInternalError,
		},
		{
			name:         "offer disabled",
			invreqAmount: 10000,
			disabled:     true,
			wantErr:      ErrOfferDisabled,
			wantText:     ErrOfferDisabled.Error(),
		},
		{
			name:         "offer expired",
			invreqAmount: 10000,
			expired:      true,
			wantErr:      bolt12.ErrOfferExpired,
			wantText:     bolt12.ErrOfferExpired.Error(),
		},
		{
			name:         "currency",
			invreqAmount: 10000,
			currency:     true,
			wantErr:      errCurrencyConversion,
			wantText:     errCurrencyConversion.Error(),
		},
		{
			name:     "amount overflow",
			overflow: true,
			wantErr:  errAmountOverflow,
			wantText: errAmountOverflow.Error(),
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
			store.err = tc.storeErr
			replier := &mockReplier{err: tc.replyErr}
			chain := testChainHash()
			if tc.otherChain {
				chain = [32]byte{1}
			}
			handler, err := NewHandler(
				store, replier, newPrivKeySigner(nodeKey),
				testPathIDKey(nodeKey), nil,
				clock.NewTestClock(now), testBestHeight, chain,
				testFinalCLTVDelta,
			)
			require.NoError(t, err)

			offerAmount := uint64(10000)
			if tc.overflow {
				offerAmount = 1 << 63
			}
			offer := testOffer(t, nodeKey, offerAmount)
			if tc.overflow {
				setQuantityMax(offer, 0)
			}
			if tc.expired {
				expiry := bolt12.TUint64(now.Unix() - 1)
				offer.OfferAbsoluteExpiry = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType14](
						expiry,
					),
				)
			}
			if tc.quantityMax > 0 {
				setQuantityMax(offer, tc.quantityMax)
			}
			if tc.currency {
				offer.OfferCurrency = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType6](
						tlv.Blob("USD"),
					),
				)
			}
			stored := storeOffer(t, store, offer)
			stored.IsDisabled = tc.disabled

			ir := testInvoiceRequest(
				t, offer, payerKey, tc.invreqAmount,
			)
			if tc.overflow {
				ir.InvreqQuantity = tlv.SomeRecordT(
					tlv.RecordT[
						tlv.TlvType86, bolt12.TUint64,
					]{Val: 2},
				)
			}
			if tc.evenFeature {
				features := lnwire.NewRawFeatureVector(100)
				ir.InvreqFeatures = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType84](
						*features,
					),
				)
			}

			// The reader checks the signature last, so a
			// placeholder signature reaches the other rules.
			var sig [64]byte
			signer := payerKey
			if tc.wrongSigner {
				signer = nodeKey
			}
			if !tc.unsigned {
				var err error
				sig, err = bolt12.SignInvoiceRequest(
					ir, signer,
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
			invreq := buf.Bytes()
			if tc.undecodable {
				invreq = []byte{0xff}
			}

			replyPath := &sphinx.BlindedPath{
				IntroductionPoint: nodeKey.PubKey(),
			}
			if tc.noReplyPath {
				replyPath = nil
			}
			err = handler.HandleInvoiceRequest(
				t.Context(), invreq, replyPath, nil, nil,
			)
			if tc.undecodable {
				require.Error(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}

			// The failed invoice send is the only case that sends
			// an invoice.
			if tc.replyErr == nil {
				require.Empty(t, replier.replies)
			}

			if tc.wantText == "" {
				require.Empty(t, replier.errorTexts)

				return
			}
			require.Equal(
				t, []string{tc.wantText}, replier.errorTexts,
			)

			// The store error stays on this node.
			require.NotContains(
				t, string(replier.errorPayloads[0]), "secret",
			)
		})
	}
}

// TestHandleInvoiceRequestUnknownOfferSilent verifies that an unknown offer and
// a request that arrived on a path that is not the offer's get no
// invoice_error, so a prober cannot tell which check failed. This holds also
// when the request breaks a reader rule.
func TestHandleInvoiceRequestUnknownOfferSilent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// handle sends a request that the handler rejects.
		handle func(t *testing.T, r *requestSetup) error
		err    error
	}{
		{
			name: "unknown offer",
			handle: func(t *testing.T, r *requestSetup) error {
				delete(r.store.offers, r.stored.Hash)

				return r.handle(t, r.pathID)
			},
			err: offers.ErrOfferNotFound,
		},
		{
			name: "wrong path id",
			handle: func(t *testing.T, r *requestSetup) error {
				other := testPathIDKey(testKey(t)).New(
					PathIDOffer, [32]byte{9},
				)

				return r.handle(t, other[:])
			},
			err: ErrWrongArrivalPath,
		},
		{
			name: "no arrival path",
			handle: func(t *testing.T, r *requestSetup) error {
				r.pathKey = nil

				return r.handle(t, r.pathID)
			},
			err: ErrWrongArrivalPath,
		},
		{
			name: "unknown offer on another chain",
			handle: func(t *testing.T, r *requestSetup) error {
				delete(r.store.offers, r.stored.Hash)
				r.handler.activeChain = [32]byte{1}

				return r.handle(t, r.pathID)
			},
			err: offers.ErrOfferNotFound,
		},
		{
			name: "wrong path id on another chain",
			handle: func(t *testing.T, r *requestSetup) error {
				r.handler.activeChain = [32]byte{1}
				other := testPathIDKey(testKey(t)).New(
					PathIDOffer, [32]byte{9},
				)

				return r.handle(t, other[:])
			},
			err: ErrWrongArrivalPath,
		},
	}

	for _, tc := range tests {
		r := newRequestSetup(t, true)
		require.ErrorIs(t, tc.handle(t, r), tc.err, tc.name)
		require.Empty(t, r.replier.replies, tc.name)
		require.Empty(t, r.replier.errorPayloads, tc.name)
	}

	// An offer without offer_paths ignores a request that arrived on a
	// path of this node.
	r := newRequestSetup(t, false)
	own := r.handler.pathIDKeys.New(PathIDOffer, [32]byte{9})
	require.ErrorIs(t, r.handle(t, own[:]), ErrArrivedOnBlindedPath)
	require.Empty(t, r.replier.errorPayloads)
}

// TestNewHandlerZeroPathIDKey verifies that a handler refuses the zero path id
// key, because anybody can compute path ids under it.
func TestNewHandlerZeroPathIDKey(t *testing.T) {
	t.Parallel()

	_, err := NewHandler(
		newMockOfferStore(), &mockReplier{},
		newPrivKeySigner(testKey(t)), PathIDKeyRing{}, nil,
		clock.NewDefaultClock(), testBestHeight, testChainHash(),
		testFinalCLTVDelta,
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

	// nodeKey is the node key, and offerHash the offer hash without
	// offer_paths that the offer path ids bind to.
	nodeKey   *btcec.PrivateKey
	offerHash [32]byte

	// store holds the offer, and stored is its store record.
	store  *mockOfferStore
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
		clock.NewDefaultClock(), testBestHeight, testChainHash(),
		testFinalCLTVDelta,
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
		nodeKey:   nodeKey,
		offerHash: offerHash,
		store:     store,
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
	require.Empty(t, r.replier.errorPayloads)
}

// TestHandleInvoiceRequestNoBlindedOfferPath verifies that the handler answers
// a request for an offer with offer_paths with the text of
// errNoBlindedOfferPath when it finds no multi-hop payment path.
func TestHandleInvoiceRequestNoBlindedOfferPath(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, true)
	r.handler.paymentPathBuilder = &fakePathBuilder{
		err: errors.New("no paths"),
	}

	require.ErrorIs(t, r.handle(t, r.pathID), errNoBlindedOfferPath)
	require.Empty(t, r.replier.replies)
	require.Equal(
		t, []string{errNoBlindedOfferPath.Error()},
		r.replier.errorTexts,
	)
}

// TestHandleInvoiceRequestErrorTextOnly verifies that the invoice_error sets
// only the error text, and neither erroneous_field nor suggested_value.
func TestHandleInvoiceRequestErrorTextOnly(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, false)
	r.stored.IsDisabled = true
	require.ErrorIs(t, r.handle(t, nil), ErrOfferDisabled)
	require.Len(t, r.replier.errorPayloads, 1)

	ie, err := bolt12.DecodeInvoiceError(r.replier.errorPayloads[0])
	require.NoError(t, err)
	require.True(t, ie.ErroneousField.IsNone())
	require.True(t, ie.SuggestedValue.IsNone())
}

// TestHandleInvoiceRequestLegacyOffer verifies that an offer made before the
// receive key family existed, whose offer path ids came from the legacy key
// and which the migration gave key epoch 0, is still answered, and that its
// invoice uses the current key.
func TestHandleInvoiceRequestLegacyOffer(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, true)
	r.stored.KeyEpoch = LegacyPathIDEpoch
	legacyID := testLegacyPathIDKey(r.nodeKey).New(PathIDOffer, r.offerHash)

	require.NoError(t, r.handle(t, legacyID[:]))
	require.Len(t, r.replier.replies, 1)

	// The new invoice of the legacy offer is made under the current key.
	builder, ok := r.handler.paymentPathBuilder.(*fakePathBuilder)
	require.True(t, ok)
	_, epoch, ok := r.handler.pathIDKeys.checkPaymentPathID(
		builder.gotPathID, EnvelopeBinding(builder.gotEnvelope),
	)
	require.True(t, ok)
	require.Equal(t, CurrentPathIDEpoch, epoch)
}

// TestHandleInvoiceRequestNewOfferEpoch verifies that a new offer, stored with
// the current key epoch, is answered on a path id of the current key.
func TestHandleInvoiceRequestNewOfferEpoch(t *testing.T) {
	t.Parallel()

	r := newRequestSetup(t, true)
	require.Equal(t, CurrentPathIDEpoch, r.stored.KeyEpoch)

	currentID := testCurrentPathIDKey(r.nodeKey).New(
		PathIDOffer, r.offerHash,
	)
	require.Equal(t, currentID[:], r.pathID)

	require.NoError(t, r.handle(t, r.pathID))
	require.Len(t, r.replier.replies, 1)
}

// TestHandleInvoiceRequestWrongKeyEpoch verifies that an offer path id is
// checked under the key of the epoch stored with the offer only: a path id
// that another key of the ring made for the same offer is a wrong path and
// gets no reply.
func TestHandleInvoiceRequestWrongKeyEpoch(t *testing.T) {
	t.Parallel()

	legacyID := func(r *requestSetup) []byte {
		id := testLegacyPathIDKey(r.nodeKey).New(
			PathIDOffer, r.offerHash,
		)

		return id[:]
	}

	tests := []struct {
		name   string
		stored uint32
		pathID func(r *requestSetup) []byte
	}{{
		name:   "legacy path id, current offer",
		stored: CurrentPathIDEpoch,
		pathID: legacyID,
	}, {
		name:   "current path id, legacy offer",
		stored: LegacyPathIDEpoch,
		pathID: func(r *requestSetup) []byte { return r.pathID },
	}, {
		name:   "epoch the ring does not hold",
		stored: 7,
		pathID: func(r *requestSetup) []byte { return r.pathID },
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newRequestSetup(t, true)
			r.stored.KeyEpoch = tc.stored

			err := r.handle(t, tc.pathID(r))
			require.ErrorIs(t, err, ErrWrongArrivalPath)
			require.Empty(t, r.replier.replies)
			require.Empty(t, r.replier.errorPayloads)
		})
	}
}
