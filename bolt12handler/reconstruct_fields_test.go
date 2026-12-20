package bolt12handler

import (
	"strings"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestReconstruct_EnvelopeFields verifies that the rebuilt invoice carries the
// payer, the payer note, the creation time and the expiry of the envelope.
func TestReconstruct_EnvelopeFields(t *testing.T) {
	t.Parallel()

	r, nodeKey, offer := newTestReconstructor(t)

	created := uint64(time.Now().Unix())
	payerID := [33]byte{0x02, 0x11, 0x22}
	env := buildTestEnvelope(t, nodeKey, &envelope.Data{
		OfferHash: fn.Some(offer.Hash),
		PayerID:   payerID,
		CreatedAt: created,
		Amount:    testOfferPrice,
		PayerNote: []byte("thanks"),
	})

	inv, err := env.reconstruct(t, r)
	require.NoError(t, err)

	require.Equal(t, payerID[:], inv.InvreqPayerID)
	require.Equal(t, []byte("thanks"), inv.InvreqPayerNote)
	require.Equal(t, time.Unix(int64(created), 0).UTC(), inv.CreationDate)
	require.Equal(t, bolt12.DefaultInvoiceRelativeExpiry, inv.Terms.Expiry)
}

// TestReconstruct_MemoAtLimit verifies that a description of exactly the
// maximum memo size is kept whole.
func TestReconstruct_MemoAtLimit(t *testing.T) {
	t.Parallel()

	r, nodeKey, offer := newTestReconstructor(t)

	description := strings.Repeat("a", invoices.MaxMemoSize)
	decoded := testOffer(t, nodeKey, 1000)
	decoded.OfferDescription = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType10, tlv.Blob]{
			Val: []byte(description),
		},
	)
	encoded, err := bolt12.EncodeOfferString(decoded)
	require.NoError(t, err)
	offer.Encoded = encoded

	env := buildTestEnvelope(t, nodeKey, &envelope.Data{
		OfferHash: fn.Some(offer.Hash),
		CreatedAt: uint64(time.Now().Unix()),
		Amount:    testOfferPrice,
	})

	inv, err := env.reconstruct(t, r)
	require.NoError(t, err)
	require.Equal(t, description, string(inv.Memo))
}
