package bolt12handler

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/blindedpath"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestGenerateInvoice_HappyPath verifies that a valid invoice is generated from
// a well-formed invoice request.
func TestGenerateInvoice_HappyPath(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)

	var payerSeed [32]byte
	payerSeed[0] = 0xFF
	payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

	ir := testInvoiceRequest(t, offer, payerKey, 10000)

	result, err := GenerateInvoice(
		t.Context(), testInvoiceConfig(nodeKey), ir, [32]byte{},
		fn.None[KeyRef](),
	)
	require.NoError(t, err)

	require.NotEmpty(t, result.Encoded)
	require.NotEqual(t, lntypes.Preimage{}, result.Preimage)
	require.NotEqual(t, lntypes.Hash{}, result.PaymentHash)
	require.NotEqual(t, [32]byte{}, result.PathID)

	require.Equal(t, result.Preimage.Hash(), result.PaymentHash)

	// The string decodes through the reader gates, which include the
	// signature check.
	decoded, err := bolt12.DecodeInvoiceString(
		result.Encoded, time.Now(), testChainHash(),
	)
	require.NoError(t, err)

	// The payer checks the invoice against its own request and against
	// the issuer key of the offer.
	err = bolt12.ValidateInvoiceForPayment(
		decoded, ir, time.Now(), testChainHash(),
		bolt12.InvoiceKnownFeatures{
			Invoice: bolt12.Bolt12Features,
			Blinded: bolt12.Bolt12Features,
		},
		nodeKey.PubKey(),
	)
	require.NoError(t, err)

	require.EqualValues(t, 10000, decoded.InvoiceAmount.UnwrapOrFailV(t))
	require.EqualValues(
		t, testNow.Unix(), decoded.InvoiceCreatedAt.UnwrapOrFailV(t),
	)
	require.Equal(
		t, nodeKey.PubKey(), decoded.InvoiceNodeID.UnwrapOrFailV(t),
	)

	// Verify mirrored fields.
	require.Equal(
		t, "test offer",
		string(decoded.OfferDescription.UnwrapOrFailV(t)),
	)
	require.Equal(
		t, payerKey.PubKey(), decoded.InvreqPayerID.UnwrapOrFailV(t),
	)
}

// TestGenerateInvoiceAmount verifies that the invoice amount follows the
// precedence of computeInvoiceAmount.
func TestGenerateInvoiceAmount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		offerAmount  uint64
		invreqAmount uint64
		quantity     fn.Option[uint64]
		currency     string
		want         uint64
		wantErr      error
	}{
		{
			name:        "fixed offer amount",
			offerAmount: 10000,
			want:        10000,
		},
		{
			name:         "invreq amount above offer amount",
			offerAmount:  10000,
			invreqAmount: 15000,
			want:         15000,
		},
		{
			name:         "invreq amount without offer amount",
			invreqAmount: 25000,
			want:         25000,
		},
		{
			name:        "offer amount times quantity",
			offerAmount: 1000,
			quantity:    fn.Some[uint64](5),
			want:        5000,
		},
		{
			name:        "offer amount times quantity overflows",
			offerAmount: 1 << 63,
			quantity:    fn.Some[uint64](2),
			wantErr:     errAmountOverflow,
		},
		{
			name:         "explicit zero quantity",
			offerAmount:  1000,
			invreqAmount: 1000,
			quantity:     fn.Some[uint64](0),
			wantErr:      bolt12.ErrQuantityZero,
		},
		{
			name:        "currency offer amount without invreq",
			offerAmount: 5,
			currency:    "USD",
			wantErr:     errCurrencyConversion,
		},
		{
			name:    "no offer amount and no invreq amount",
			wantErr: bolt12.ErrMissingAmount,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nodeKey := testKey(t)
			offer := testOffer(t, nodeKey, tc.offerAmount)

			// The request copies the offer fields, so the quantity
			// cap must be on the offer before the request exists.
			// No validator runs on this fixture.
			if tc.quantity.IsSome() {
				setQuantityMax(offer, 10)
			}
			if tc.currency != "" {
				offer.OfferCurrency = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType6](
						tlv.Blob(tc.currency),
					),
				)
			}

			var payerSeed [32]byte
			payerSeed[0] = 0xFF
			payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

			ir := testInvoiceRequest(
				t, offer, payerKey, tc.invreqAmount,
			)
			tc.quantity.WhenSome(func(q uint64) {
				ir.InvreqQuantity = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType86](
						bolt12.TUint64(q),
					),
				)
			})

			result, err := GenerateInvoice(
				t.Context(), testInvoiceConfig(nodeKey), ir,
				[32]byte{}, fn.None[KeyRef](),
			)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			decoded, err := bolt12.DecodeInvoiceString(
				result.Encoded, time.Now(), testChainHash(),
			)
			require.NoError(t, err)

			require.EqualValues(
				t, tc.want,
				decoded.InvoiceAmount.UnwrapOrFailV(t),
			)
		})
	}
}

// TestGenerateInvoice_BlindedPath verifies that the generated invoice includes
// a blinded payment path with a path_id.
func TestGenerateInvoice_BlindedPath(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)

	var payerSeed [32]byte
	payerSeed[0] = 0xFF
	payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

	ir := testInvoiceRequest(t, offer, payerKey, 10000)

	result, err := GenerateInvoice(
		t.Context(), testInvoiceConfig(nodeKey), ir, [32]byte{},
		fn.None[KeyRef](),
	)
	require.NoError(t, err)

	decoded, err := bolt12.DecodeInvoiceString(
		result.Encoded, time.Now(), testChainHash(),
	)
	require.NoError(t, err)

	paths := decoded.InvoicePaths.UnwrapOrFailV(t).Paths
	require.Len(t, paths, 1)
	require.Len(t, paths[0].Hops, 1)

	// The single hop's encrypted data contains the path_id in encrypted
	// form.
	require.NotEmpty(t, paths[0].Hops[0].EncryptedData)

	require.Len(t, decoded.InvoiceBlindedPay.UnwrapOrFailV(t).Infos, 1)
}

// fakePathBuilder is a PaymentPathBuilder that returns a fixed result and
// records its arguments.
type fakePathBuilder struct {
	result *PaymentPathResult
	err    error

	// inbound is the result of TotalInbound. If it is unset, the
	// inbound has no limit.
	inbound fn.Option[lnwire.MilliSatoshi]

	// inboundErr is returned by TotalInbound in place of the inbound.
	inboundErr error

	gotCtxValue any
	gotAmount   uint64
	gotPathID   []byte
	gotEnvelope []byte
}

// BuildPaymentPaths returns the fixed result and error.
func (f *fakePathBuilder) BuildPaymentPaths(ctx context.Context,
	amountMsat uint64, pathID []byte,
	invoiceEnvelope []byte) (*PaymentPathResult, error) {

	f.gotCtxValue = ctx.Value(builderCtxKey{})
	f.gotAmount = amountMsat
	f.gotPathID = pathID
	f.gotEnvelope = invoiceEnvelope

	return f.result, f.err
}

// TotalInbound returns the inbound, or the maximum when unset, and inboundErr.
func (f *fakePathBuilder) TotalInbound() (lnwire.MilliSatoshi, error) {
	return f.inbound.UnwrapOr(lnwire.MaxMilliSatoshi), f.inboundErr
}

// TestGenerateInvoicePathBuilder verifies that GenerateInvoice uses the paths
// of the builder, and uses the single-hop path when the builder fails or
// returns no paths.
func TestGenerateInvoicePathBuilder(t *testing.T) {
	t.Parallel()

	// A fee that the single-hop fallback never sets marks the builder's
	// pay info.
	const builderFee = 7

	tests := []struct {
		name         string
		builderErr   error
		noResult     bool
		noPaths      bool
		wantFeeBase  uint32
		wantFallback bool
	}{
		{
			name:        "builder paths",
			wantFeeBase: builderFee,
		},
		{
			name:         "builder error",
			builderErr:   errors.New("no route"),
			wantFallback: true,
		},
		{
			name:         "builder without result",
			noResult:     true,
			wantFallback: true,
		},
		{
			name:         "builder with zero paths",
			noPaths:      true,
			wantFallback: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nodeKey := testKey(t)
			offer := testOffer(t, nodeKey, 10000)

			var payerSeed [32]byte
			payerSeed[0] = 0xFF
			payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

			ir := testInvoiceRequest(t, offer, payerKey, 0)

			path, err := buildSingleHopBlindedPath(
				nodeKey.PubKey(), []byte{1}, nil,
			)
			require.NoError(t, err)

			builder := &fakePathBuilder{err: tc.builderErr}
			if !tc.noResult {
				builder.result = &PaymentPathResult{
					Paths: []lnwire.BlindedPath{path},
					PayInfos: []bolt12.BlindedPayInfo{{
						FeeBaseMsat:     builderFee,
						HtlcMaximumMsat: 10000,
					}},
				}
			}
			if tc.noPaths {
				builder.result = &PaymentPathResult{}
			}

			cfg := testInvoiceConfig(nodeKey)
			cfg.PathBuilder = builder

			result, err := GenerateInvoice(
				t.Context(), cfg, ir, [32]byte{},
				fn.None[KeyRef](),
			)
			require.NoError(t, err)

			require.EqualValues(t, 10000, builder.gotAmount)
			require.Equal(t, result.PathID[:], builder.gotPathID)

			decoded, err := bolt12.DecodeInvoiceString(
				result.Encoded, time.Now(), testChainHash(),
			)
			require.NoError(t, err)

			payInfos := decoded.InvoiceBlindedPay.UnwrapOrFailV(t)
			infos := payInfos.Infos
			require.Len(t, infos, 1)
			require.Equal(t, tc.wantFeeBase, infos[0].FeeBaseMsat)

			if tc.wantFallback {
				wantDelta := testFinalCLTVDelta +
					routing.BlockPadding
				require.EqualValues(
					t, wantDelta, infos[0].CltvExpiryDelta,
				)
			}
		})
	}
}

// TestGenerateInvoiceIssuerID verifies the identity that signs the invoice of
// an offer with offer_paths. With offer_issuer_id it is the node key. Without
// it, it is the blinded node key of the arrival path.
func TestGenerateInvoiceIssuerID(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	pathKey := testSeededKey(t, 200).PubKey()
	blindedID, err := blindedNodeID(newPrivKeySigner(nodeKey), pathKey)
	require.NoError(t, err)

	tests := []struct {
		name      string
		issuerID  *btcec.PublicKey
		pathKey   *btcec.PublicKey
		noBuilder bool
		ownPath   bool
		peerPath  bool
		wantNode  *btcec.PublicKey
		wantErr   error
	}{
		// lnd never creates an offer with both fields, but another
		// implementation can. The issuer id then binds the invoice to
		// the node key, and the paths only route the request.
		{
			name:     "offer paths with issuer id",
			issuerID: nodeKey.PubKey(),
			wantNode: nodeKey.PubKey(),
		},
		{
			name:     "issuer id of another key",
			issuerID: testKey2(t).PubKey(),
			wantErr:  errIssuerIDMismatch,
		},
		{
			name:     "known path key",
			pathKey:  pathKey,
			peerPath: true,
			wantNode: blindedID,
		},
		{
			name:     "own path dropped",
			pathKey:  pathKey,
			ownPath:  true,
			peerPath: true,
			wantNode: blindedID,
		},
		{
			name:    "only own path",
			pathKey: pathKey,
			ownPath: true,
			wantErr: errNoBlindedOfferPath,
		},
		{
			name:    "unknown path key",
			wantErr: errNoArrivalPathKey,
		},
		{
			name:      "no multi-hop path",
			pathKey:   pathKey,
			noBuilder: true,
			wantErr:   errNoBlindedOfferPath,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			offer := testOffer(t, nodeKey, 10000)

			path, err := buildSingleHopBlindedPath(
				nodeKey.PubKey(), []byte{1}, nil,
			)
			require.NoError(t, err)

			offer.OfferPaths = tlv.SomeRecordT(
				tlv.NewRecordT[tlv.TlvType16](
					lnwire.BlindedPaths{
						Paths: []lnwire.BlindedPath{
							path,
						},
					},
				),
			)
			offer.OfferIssuerID = tlv.OptionalRecordT[
				tlv.TlvType22, *btcec.PublicKey,
			]{}
			if tc.issuerID != nil {
				offer.OfferIssuerID = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType22](
						tc.issuerID,
					),
				)
			}

			var payerSeed [32]byte
			payerSeed[0] = 0xFF
			payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])

			ir := testInvoiceRequest(t, offer, payerKey, 0)

			// The builder returns a path that starts at a peer, a
			// path that starts at our node, or both. Without a
			// blinded node, the path to our node is kept.
			peerPath, err := buildSingleHopBlindedPath(
				testKey2(t).PubKey(), []byte{1}, nil,
			)
			require.NoError(t, err)

			// Each path gets its own pay info, so that the test
			// sees whether a kept path keeps its own.
			pathResult := &PaymentPathResult{}
			maxMsat := make(map[string]uint64)
			addPath := func(p lnwire.BlindedPath) {
				limit := 10000 + uint64(len(pathResult.Paths))
				intro := string(p.IntroductionNode.Bytes())
				maxMsat[intro] = limit

				pathResult.Paths = append(pathResult.Paths, p)
				pathResult.PayInfos = append(
					pathResult.PayInfos,
					bolt12.BlindedPayInfo{
						HtlcMaximumMsat: limit,
					},
				)
			}
			if tc.ownPath || tc.pathKey == nil {
				addPath(path)
			}
			if tc.peerPath {
				addPath(peerPath)
			}

			cfg := testInvoiceConfig(nodeKey)
			if !tc.noBuilder {
				// A hidden node never checks the inbound,
				// so zero inbound changes no result.
				noInbound := fn.Some(lnwire.MilliSatoshi(0))
				cfg.PathBuilder = &fakePathBuilder{
					result:  pathResult,
					inbound: noInbound,
				}
			}

			result, err := GenerateInvoice(
				t.Context(), cfg, ir, [32]byte{},
				arrivalKeyRef(t, cfg.Signer, tc.pathKey),
			)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			require.Equal(
				t, tc.wantNode,
				result.Invoice.InvoiceNodeID.UnwrapOrFailV(t),
			)

			// A blinded invoice has no path from our node.
			paths := result.Invoice.InvoicePaths.UnwrapOrFailV(t)
			infos := result.Invoice.InvoiceBlindedPay.UnwrapOrFailV(
				t,
			)
			ourNode := nodeKey.PubKey().SerializeCompressed()
			for i, p := range paths.Paths {
				intro := p.IntroductionNode.Bytes()
				if tc.pathKey != nil {
					require.NotEqual(t, ourNode, intro)
				}

				require.Equal(
					t, maxMsat[string(intro)],
					infos.Infos[i].HtlcMaximumMsat,
				)
			}

			// The reader checks the signature against
			// invoice_node_id.
			_, err = bolt12.DecodeInvoiceString(
				result.Encoded, time.Now(), testChainHash(),
			)
			require.NoError(t, err)
		})
	}
}

// TestGenerateInvoiceMissingPayerID verifies that an invoice request without
// invreq_payer_id gets no invoice, so no envelope carries an empty payer id.
func TestGenerateInvoiceMissingPayerID(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)

	payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
	ir := testInvoiceRequest(t, offer, payerKey, 10000)
	ir.InvreqPayerID = tlv.OptionalRecordT[
		tlv.TlvType88, *btcec.PublicKey,
	]{}

	_, err := GenerateInvoice(
		t.Context(), testInvoiceConfig(nodeKey), ir, [32]byte{},
		fn.None[KeyRef](),
	)
	require.ErrorIs(t, err, errMissingPayerID)
}

// TestGenerateInvoiceEnvelope verifies that the path builder gets an envelope
// with the invoice state.
func TestGenerateInvoiceEnvelope(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)
	setQuantityMax(offer, 10)

	payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
	ir := testInvoiceRequest(t, offer, payerKey, 30000)
	ir.InvreqQuantity = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType86, bolt12.TUint64]{Val: 3},
	)

	builder := &fakePathBuilder{err: errors.New("no route")}
	cfg := testInvoiceConfig(nodeKey)
	cfg.PathBuilder = builder
	offerHash := [32]byte{0x09}

	result, err := GenerateInvoice(
		t.Context(), cfg, ir, offerHash, fn.None[KeyRef](),
	)
	require.NoError(t, err)

	data, err := envelope.Decode(builder.gotEnvelope)
	require.NoError(t, err)

	createdAt := result.Invoice.InvoiceCreatedAt.UnwrapOrFailV(t)
	require.Equal(t, &envelope.Data{
		OfferHash: fn.Some(offerHash),
		PayerID:   [33]byte(payerKey.PubKey().SerializeCompressed()),
		CreatedAt: uint64(createdAt),
		Amount:    30000,
		Quantity:  3,
	}, data)
}

// TestGenerateInvoicePathID verifies that the path id of the invoice
// authenticates its envelope and gives the preimage of the invoice.
func TestGenerateInvoicePathID(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)
	payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
	ir := testInvoiceRequest(t, offer, payerKey, 10000)

	builder := &fakePathBuilder{err: errors.New("no route")}
	cfg := testInvoiceConfig(nodeKey)
	cfg.PathBuilder = builder

	result, err := GenerateInvoice(
		t.Context(), cfg, ir, [32]byte{}, fn.None[KeyRef](),
	)
	require.NoError(t, err)
	require.Equal(t, result.PathID[:], builder.gotPathID)

	preimage, ok := cfg.PathIDKey.checkPaymentPathID(
		builder.gotPathID, EnvelopeBinding(builder.gotEnvelope),
	)
	require.True(t, ok)
	require.Equal(t, result.Preimage, preimage)
	require.Equal(t, preimage.Hash(), result.PaymentHash)
}

// TestGenerateInvoiceFallbackEnvelope verifies that the final hop of the
// single-hop fallback path carries the envelope.
func TestGenerateInvoiceFallbackEnvelope(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)
	payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
	ir := testInvoiceRequest(t, offer, payerKey, 10000)

	builder := &fakePathBuilder{err: errors.New("no route")}
	cfg := testInvoiceConfig(nodeKey)
	cfg.PathBuilder = builder

	result, err := GenerateInvoice(
		t.Context(), cfg, ir, [32]byte{}, fn.None[KeyRef](),
	)
	require.NoError(t, err)

	path := result.Invoice.InvoicePaths.UnwrapOrFailV(t).Paths[0]
	router := sphinx.NewRouter(
		&keychain.PrivKeyECDH{PrivKey: nodeKey}, nil,
	)
	plainText, err := router.DecryptBlindedHopData(
		path.BlindingPoint, path.Hops[0].EncryptedData,
	)
	require.NoError(t, err)

	routeData, err := record.DecodeBlindedRouteData(
		bytes.NewReader(plainText),
	)
	require.NoError(t, err)
	require.Equal(
		t, builder.gotEnvelope,
		routeData.InvoiceEnvelope.UnwrapOrFailV(t),
	)
}

// TestGenerateInvoiceFallbackInbound verifies that the single-hop fallback of a
// public node refuses an amount above our usable inbound. The payer must get
// no reject sentinel for that refusal.
func TestGenerateInvoiceFallbackInbound(t *testing.T) {
	t.Parallel()

	errInbound := errors.New("no channels")

	tests := []struct {
		name       string
		inbound    lnwire.MilliSatoshi
		inboundErr error
		wantErr    error
	}{
		{
			name:    "inbound below amount",
			inbound: 9_999,
			wantErr: blindedpath.ErrNotEnoughInbound,
		},
		{
			name:    "inbound equals amount",
			inbound: 10_000,
		},
		{
			name:       "inbound error",
			inbound:    10_000,
			inboundErr: errInbound,
			wantErr:    errInbound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nodeKey := testKey(t)
			offer := testOffer(t, nodeKey, 10000)
			payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
			ir := testInvoiceRequest(t, offer, payerKey, 10000)

			cfg := testInvoiceConfig(nodeKey)

			// The builder finds no path, so GenerateInvoice falls
			// back to the single-hop path of the public node.
			cfg.PathBuilder = &fakePathBuilder{
				err:        errors.New("no route"),
				inbound:    fn.Some(tc.inbound),
				inboundErr: tc.inboundErr,
			}

			result, err := GenerateInvoice(
				t.Context(), cfg, ir, [32]byte{},
				fn.None[KeyRef](),
			)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.NotContains(
					t, err.Error(), tc.inbound.String(),
				)
				requireNoRejectSentinel(t, err)

				return
			}
			require.NoError(t, err)

			infos := result.Invoice.InvoiceBlindedPay.UnwrapOrFailV(
				t,
			).Infos
			require.Len(t, infos, 1)
			require.EqualValues(t, 10000, infos[0].HtlcMaximumMsat)
		})
	}
}

// requireNoRejectSentinel checks that err wraps none of the reject sentinels,
// so the payer learns nothing from it.
func requireNoRejectSentinel(t *testing.T, err error) {
	t.Helper()

	for _, sentinel := range generateRejectErrors {
		require.NotErrorIs(t, err, sentinel)
	}
}

// TestGenerateInvoiceZeroPathIDKey verifies that GenerateInvoice refuses a
// config without a path id key.
func TestGenerateInvoiceZeroPathIDKey(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)
	payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
	ir := testInvoiceRequest(t, offer, payerKey, 10000)

	cfg := testInvoiceConfig(nodeKey)
	cfg.PathIDKey = PathIDKey{}

	_, err := GenerateInvoice(
		t.Context(), cfg, ir, [32]byte{}, fn.None[KeyRef](),
	)
	require.ErrorContains(t, err, "no path id key")
}

// TestGenerateInvoicePayerNote verifies that the envelope carries the payer
// note cut to the cap, and that the invoice mirrors the full note.
func TestGenerateInvoicePayerNote(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)
	payerKey, _ := btcec.PrivKeyFromBytes([]byte{0xFF})
	atCap := strings.Repeat("a", envelope.MaxPayerNoteLen)

	tests := []struct {
		name         string
		note         string
		wantEnvelope string
	}{
		{
			name:         "note at the cap",
			note:         atCap,
			wantEnvelope: atCap,
		},
		{
			name:         "note over the cap",
			note:         atCap + "b",
			wantEnvelope: atCap,
		},
		{
			// The two-byte rune would end at byte 65, so the cut
			// leaves it out.
			name:         "rune across the cap",
			note:         atCap[1:] + "\u00e9",
			wantEnvelope: atCap[1:],
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ir := testInvoiceRequest(t, offer, payerKey, 10000)
			ir.InvreqPayerNote = tlv.SomeRecordT(
				tlv.NewPrimitiveRecord[tlv.TlvType89](
					[]byte(tc.note),
				),
			)

			builder := &fakePathBuilder{err: errors.New("no route")}
			cfg := testInvoiceConfig(nodeKey)
			cfg.PathBuilder = builder

			result, err := GenerateInvoice(
				t.Context(), cfg, ir, [32]byte{},
				fn.None[KeyRef](),
			)
			require.NoError(t, err)

			data, err := envelope.Decode(builder.gotEnvelope)
			require.NoError(t, err)
			envNote := string(data.PayerNote)
			require.Equal(t, tc.wantEnvelope, envNote)
			require.True(t, utf8.ValidString(envNote))

			invNote := result.Invoice.InvreqPayerNote.UnwrapOrFailV
			require.Equal(t, tc.note, string(invNote(t)))
		})
	}
}

// builderCtxKey marks the context that a test passes to GenerateInvoice.
type builderCtxKey struct{}

// TestGenerateInvoiceContext verifies that GenerateInvoice passes its context
// to the path builder, and that it returns no invoice when the context ends
// during the path search.
func TestGenerateInvoiceContext(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	offer := testOffer(t, nodeKey, 10000)
	var payerSeed [32]byte
	payerSeed[0] = 0xFF
	payerKey, _ := btcec.PrivKeyFromBytes(payerSeed[:])
	ir := testInvoiceRequest(t, offer, payerKey, 0)

	ctx, cancel := context.WithCancel(
		context.WithValue(t.Context(), builderCtxKey{}, "request"),
	)
	builder := &fakePathBuilder{err: errors.New("no route")}
	cfg := testInvoiceConfig(nodeKey)
	cfg.PathBuilder = builder

	_, err := GenerateInvoice(ctx, cfg, ir, [32]byte{}, fn.None[KeyRef]())
	require.NoError(t, err)
	require.Equal(t, "request", builder.gotCtxValue)

	cancel()
	builder.err = ctx.Err()

	result, err := GenerateInvoice(
		ctx, cfg, ir, [32]byte{}, fn.None[KeyRef](),
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}
