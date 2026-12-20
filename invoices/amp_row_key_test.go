package invoices_test

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/amp"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// ampRowKeyTag tags the row key of a spontaneous AMP invoice.
const ampRowKeyTag = "lnd/invoices/amp-row-key"

// ampRowKey returns a row key for a spontaneous AMP invoice that depends only
// on its payment address. The input is longer than 32 bytes, so the key is
// not the hash of any 32 byte preimage unless SHA256 collides.
func ampRowKey(payAddr [32]byte) lntypes.Hash {
	h := sha256.New()
	h.Write([]byte(ampRowKeyTag))
	h.Write(payAddr[:])

	return lntypes.Hash(h.Sum(nil))
}

// addrKeyedAMPStore sketches, in tests only, a store that keys each new
// spontaneous AMP invoice by ampRowKey of its payment address instead of the
// payment hash of its first HTLC. The registry is unchanged: it still passes
// the HTLC hash, and the store swaps it. AMP invoices are looked up by
// payment address and set ID, so no other store call needs the swap, except
// the delete that undoes a refused insert.
type addrKeyedAMPStore struct {
	invpkg.InvoiceDB
}

// isSpontaneousAMP reports whether inv is the placeholder that the registry
// adds for a spontaneous AMP payment: AMP, no preimage, no payment request.
func isSpontaneousAMP(inv *invpkg.Invoice) bool {
	return inv.IsAMP() && inv.Terms.PaymentPreimage == nil &&
		len(inv.PaymentRequest) == 0
}

// AddInvoice keys a spontaneous AMP invoice by its payment address.
func (s *addrKeyedAMPStore) AddInvoice(ctx context.Context,
	inv *invpkg.Invoice, hash lntypes.Hash) (uint64, error) {

	if isSpontaneousAMP(inv) {
		hash = ampRowKey(inv.Terms.PaymentAddr)
	}

	return s.InvoiceDB.AddInvoice(ctx, inv, hash)
}

// DeleteInvoice swaps the hash of a reference to a spontaneous AMP invoice,
// which the registry gives by the HTLC hash.
func (s *addrKeyedAMPStore) DeleteInvoice(ctx context.Context,
	refs []invpkg.InvoiceDeleteRef) error {

	swapped := make([]invpkg.InvoiceDeleteRef, len(refs))
	for i, ref := range refs {
		swapped[i] = ref
		if ref.PayAddr == nil {
			continue
		}

		inv, err := s.InvoiceDB.LookupInvoice(
			ctx, invpkg.InvoiceRefByAddr(*ref.PayAddr),
		)
		if err == nil && isSpontaneousAMP(&inv) {
			swapped[i].PayHash = ampRowKey(*ref.PayAddr)
		}
	}

	return s.InvoiceDB.DeleteInvoice(ctx, swapped)
}

// wrapAddrKeyed returns the store wrapped in addrKeyedAMPStore.
func wrapAddrKeyed(db invpkg.InvoiceDB) invpkg.InvoiceDB {
	return &addrKeyedAMPStore{InvoiceDB: db}
}

// spontaneousAMPPlaceholder returns an invoice like the one that the registry
// adds for the first HTLC of a spontaneous AMP payment.
func spontaneousAMPPlaceholder(payAddr [32]byte) *invpkg.Invoice {
	return &invpkg.Invoice{
		CreationDate: testTime,
		Terms: invpkg.ContractTerm{
			FinalCltvDelta: 18,
			Value:          testInvoiceAmount,
			PaymentAddr:    payAddr,
			Features: lnwire.NewFeatureVector(
				lnwire.NewRawFeatureVector(
					lnwire.TLVOnionPayloadRequired,
					lnwire.PaymentAddrOptional,
					lnwire.AMPRequired,
				),
				lnwire.Features,
			),
		},
	}
}

// TestAMPRowKeyStore shows, on the SQLite store and without a schema change,
// that a spontaneous AMP row keyed by its payment address leaves the payment
// hash of its first HTLC free for another invoice, and that the AMP row stays
// reachable by payment address. Keyed by the HTLC hash, the second insert
// fails with ErrDuplicateInvoice, whichever row comes first.
func TestAMPRowKeyStore(t *testing.T) {
	t.Parallel()

	ctx, _, _, _ := newBolt12RegistryContext(t)
	db := ctx.idb
	ctxb := t.Context()

	htlcHash := lntypes.Hash{0x51}
	ampAddr := [32]byte{0xee}

	// Another invoice holds the HTLC hash.
	other := newInvoice(t, false, false)
	_, err := db.AddInvoice(ctxb, other, htlcHash)
	require.NoError(t, err)

	// Keyed by the HTLC hash, the AMP row collides.
	_, err = db.AddInvoice(
		ctxb, spontaneousAMPPlaceholder(ampAddr), htlcHash,
	)
	require.ErrorIs(t, err, invpkg.ErrDuplicateInvoice)

	// Keyed by its payment address, it does not.
	_, err = db.AddInvoice(
		ctxb, spontaneousAMPPlaceholder(ampAddr), ampRowKey(ampAddr),
	)
	require.NoError(t, err)

	byHash, err := db.LookupInvoice(ctxb, invpkg.InvoiceRefByHash(htlcHash))
	require.NoError(t, err)
	require.False(t, byHash.IsAMP())
	require.Equal(t, other.Terms.PaymentAddr, byHash.Terms.PaymentAddr)

	byAddr, err := db.LookupInvoice(ctxb, invpkg.InvoiceRefByAddr(ampAddr))
	require.NoError(t, err)
	require.True(t, byAddr.IsAMP())

	byKey, err := db.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(ampRowKey(ampAddr)),
	)
	require.NoError(t, err)
	require.True(t, byKey.IsAMP())

	// The other order: the AMP row first, then an invoice under the HTLC
	// hash that its HTLC carried.
	ampAddr2 := [32]byte{0xed}
	htlcHash2 := lntypes.Hash{0x52}
	_, err = db.AddInvoice(
		ctxb, spontaneousAMPPlaceholder(ampAddr2), ampRowKey(ampAddr2),
	)
	require.NoError(t, err)
	_, err = db.AddInvoice(ctxb, newInvoice(t, true, false), htlcHash2)
	require.NoError(t, err)

	// The payment address stays unique: a second AMP row for the same
	// address fails, as today.
	_, err = db.AddInvoice(
		ctxb, spontaneousAMPPlaceholder(ampAddr), ampRowKey(ampAddr),
	)
	require.Error(t, err)
}

// TestAMPRowKeyRegistryBolt12 runs a spontaneous AMP HTLC under the payment
// hash of a BOLT 12 invoice before the BOLT 12 payment, then the two BOLT 12
// parts. With the AMP row keyed by the HTLC hash the BOLT 12 parts fail. With
// the AMP row keyed by its payment address the BOLT 12 payment settles and
// the AMP row stays, open, under its own key.
func TestAMPRowKeyRegistryBolt12(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		wrap    func(invpkg.InvoiceDB) invpkg.InvoiceDB
		settles bool
	}{
		{name: "keyed by htlc hash", wrap: nil, settles: false},
		{name: "keyed by pay addr", wrap: wrapAddrKeyed, settles: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			acceptAMP := func(cfg *invpkg.RegistryConfig) {
				cfg.AcceptAMP = true
			}
			ctx, _, preimage, pathID :=
				newBolt12RegistryContextWrap(
					t, tc.wrap, acceptAMP,
				)
			hash := preimage.Hash()
			ampAddr := [32]byte{0xee}

			// One AMP part under the BOLT 12 hash is held.
			sharer, err := amp.NewSeedSharer()
			require.NoError(t, err)
			res, err := ctx.registry.NotifyExitHopHtlc(
				hash, testInvoiceAmount/2, testHtlcExpiry,
				testCurrentHeight, getCircuitKey(100),
				make(chan interface{}, 1), nil, &mockPayload{
					mpp: record.NewMPP(
						testInvoiceAmount, ampAddr,
					),
					amp: record.NewAMP(
						sharer.Child(0).Share,
						[32]byte{0xef}, 0,
					),
				},
			)
			require.NoError(t, err)
			require.Nil(t, res)

			ampRow, err := ctx.idb.LookupInvoice(
				t.Context(), invpkg.InvoiceRefByAddr(ampAddr),
			)
			require.NoError(t, err)
			require.True(t, ampRow.IsAMP())

			res1, hodl1, err := notifyBolt12ShardErr(
				t, ctx, preimage, pathID, 1,
			)
			require.NoError(t, err)

			if !tc.settles {
				checkFailResolution(
					t, res1, invpkg.ResultInvoiceNotFound,
				)

				return
			}

			require.Nil(t, res1)
			res2, _, err := notifyBolt12ShardErr(
				t, ctx, preimage, pathID, 2,
			)
			require.NoError(t, err)
			checkSettleResolution(t, res2, preimage)
			checkSettleResolution(
				t, receiveResolution(t, hodl1), preimage,
			)
			requirePendingSettleRow(t, ctx, hash, 1, 2)

			// The AMP row is still there, under its own key, with
			// its held part.
			byKey, err := ctx.idb.LookupInvoice(
				t.Context(),
				invpkg.InvoiceRefByHash(ampRowKey(ampAddr)),
			)
			require.NoError(t, err)
			require.True(t, byKey.IsAMP())
			require.Len(t, byKey.Htlcs, 1)
		})
	}
}

// TestAMPRowKeyRegistrySettles checks that an honest spontaneous AMP payment
// still settles when its row is keyed by its payment address, and that the
// row carries that key and not the hash of any HTLC.
func TestAMPRowKeyRegistrySettles(t *testing.T) {
	t.Parallel()

	ctx, _, _, _ := newBolt12RegistryContextWrap(
		t, wrapAddrKeyed, func(cfg *invpkg.RegistryConfig) {
			cfg.AcceptAMP = true
		},
	)

	const numShards = 3
	total := lnwire.MilliSatoshi(numShards * 1000)
	payAddr := [32]byte{0xab}
	setID := [32]byte{0xcd}

	var sharer amp.Sharer
	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)

	var (
		hodlChans []chan interface{}
		children  []*amp.Child
		last      invpkg.HtlcResolution
	)
	for i := range numShards {
		child := sharer.Child(uint32(i))
		if i < numShards-1 {
			var left amp.Sharer
			left, sharer, err = sharer.Split()
			require.NoError(t, err)
			child = left.Child(uint32(i))
		}
		children = append(children, child)

		hodlChan := make(chan interface{}, 1)
		res, err := ctx.registry.NotifyExitHopHtlc(
			child.Hash, total/numShards, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(uint64(10+i)),
			hodlChan, nil, &mockPayload{
				mpp: record.NewMPP(total, payAddr),
				amp: record.NewAMP(
					child.Share, setID, uint32(i),
				),
			},
		)
		require.NoError(t, err)

		if i < numShards-1 {
			require.Nil(t, res)
			hodlChans = append(hodlChans, hodlChan)
		} else {
			last = res
		}
	}

	checkSettleResolution(t, last, children[numShards-1].Preimage)
	for i, ch := range hodlChans {
		checkSettleResolution(
			t, receiveResolution(t, ch), children[i].Preimage,
		)
	}

	byKey, err := ctx.idb.LookupInvoice(
		t.Context(), invpkg.InvoiceRefByHash(ampRowKey(payAddr)),
	)
	require.NoError(t, err)
	require.True(t, byKey.IsAMP())
	require.Equal(t, invpkg.HtlcStateSettled, byKey.AMPState[setID].State)

	// No HTLC hash names the row.
	for _, child := range children {
		_, err := ctx.idb.LookupInvoice(
			t.Context(), invpkg.InvoiceRefByHash(child.Hash),
		)
		require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
	}
}

// TestAMPRowKeyStoreOnlyExpiry pins what the store sketch above does not
// cover. The registry adds the expiry entry of a new spontaneous AMP invoice
// under the HTLC hash, and the expiry watcher cancels by hash. With the AMP
// row under its own key, that entry names whichever invoice holds the HTLC
// hash when it fires: here an invoice added later, which is canceled at the
// AMP expiry instead of its own, while the AMP row stays open. A full change
// must key the expiry entry, the notifications and the cleanup delete by the
// row key too; this test then flips.
func TestAMPRowKeyStoreOnlyExpiry(t *testing.T) {
	t.Parallel()

	ctx, _, _, _ := newBolt12RegistryContextWrap(
		t, wrapAddrKeyed, func(cfg *invpkg.RegistryConfig) {
			cfg.AcceptAMP = true
		},
	)

	preimage := lntypes.Preimage{0x77}
	hash := preimage.Hash()
	ampAddr := [32]byte{0xee}

	// One AMP part under hash is held. Its row is under its own key and
	// expires after the default hour.
	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	res, err := ctx.registry.NotifyExitHopHtlc(
		hash, testInvoiceAmount/2, testHtlcExpiry, testCurrentHeight,
		getCircuitKey(100), make(chan interface{}, 1), nil,
		&mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, ampAddr),
			amp: record.NewAMP(
				sharer.Child(0).Share, [32]byte{0xef}, 0,
			),
		},
	)
	require.NoError(t, err)
	require.Nil(t, res)

	// An invoice under hash that expires in two days.
	inv := newInvoice(t, false, false)
	inv.CreationDate = ctx.clock.Now()
	inv.Terms.Expiry = 48 * time.Hour
	inv.Terms.PaymentPreimage = &preimage
	_, err = ctx.registry.AddInvoice(t.Context(), inv, hash)
	require.NoError(t, err)

	ctx.clock.SetTime(ctx.clock.Now().Add(2 * time.Hour))

	require.Eventually(t, func() bool {
		got, err := ctx.registry.LookupInvoice(t.Context(), hash)
		return err == nil && got.State == invpkg.ContractCanceled
	}, testTimeout, 10*time.Millisecond)

	ampRow, err := ctx.idb.LookupInvoice(
		t.Context(), invpkg.InvoiceRefByAddr(ampAddr),
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, ampRow.State)
}
