package invoices_test

import (
	"database/sql"
	"encoding/hex"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/require"
)

// TestAMPRowKeyKnownAnswer pins the derivation of the row key of a
// spontaneous AMP invoice, since rows in existing databases are stored under
// it: SHA256("lnd/invoices/amp-row-key" || payAddr).
func TestAMPRowKeyKnownAnswer(t *testing.T) {
	t.Parallel()

	var counting [32]byte
	for i := range counting {
		counting[i] = byte(i + 1)
	}

	tests := []struct {
		name    string
		payAddr [32]byte
		want    string
	}{
		{
			name: "zero address",
			want: "24ae818644791acb321ab0311d759abb" +
				"acfc0bcb98803f3a9f6592c8b2c59046",
		},
		{
			name:    "counting address",
			payAddr: counting,
			want: "e2340a9be0b3a405532b533b81d25050" +
				"35d3035edbcd424f0facd204881b67d0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			key := invpkg.AMPRowKey(tc.payAddr)
			require.Equal(t, tc.want, hex.EncodeToString(key[:]))
		})
	}

	// Different addresses give different keys.
	require.NotEqual(
		t, invpkg.AMPRowKey([32]byte{}), invpkg.AMPRowKey(counting),
	)
}

// sendAMPShard sends one spontaneous AMP HTLC of amt to the registry of ctx
// and returns its resolution and hodl channel.
func sendAMPShard(t *testing.T, ctx *testContext, hash lntypes.Hash,
	amt, total lnwire.MilliSatoshi, payAddr, setID [32]byte,
	share [32]byte, childIndex uint32, htlcID uint64) (
	invpkg.HtlcResolution, chan interface{}) {

	t.Helper()

	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		hash, amt, uint32(testCurrentHeight+20), testCurrentHeight,
		getCircuitKey(htlcID), hodlChan, nil, &mockPayload{
			mpp: record.NewMPP(total, payAddr),
			amp: record.NewAMP(share, setID, childIndex),
		},
	)
	require.NoError(t, err)

	return resolution, hodlChan
}

// newAMPRowKeyContext returns a registry test context that accepts
// spontaneous AMP payments.
func newAMPRowKeyContext(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB,
		*clock.TestClock)) *testContext {

	t.Helper()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = true

	return newTestContext(t, &cfg, makeDB)
}

// requireNoSingleUpdate asserts that sub receives no update for a short while.
func requireNoSingleUpdate(t *testing.T,
	sub *invpkg.SingleInvoiceSubscription) {

	t.Helper()

	select {
	case inv := <-sub.Updates:
		t.Fatalf("unexpected update for invoice in state %v",
			inv.State)

	case <-time.After(100 * time.Millisecond):
	}
}

// receiveSingleUpdate returns the next update that sub receives.
func receiveSingleUpdate(t *testing.T,
	sub *invpkg.SingleInvoiceSubscription) *invpkg.Invoice {

	t.Helper()

	select {
	case inv := <-sub.Updates:
		return inv

	case <-time.After(testTimeout):
		t.Fatal("no invoice update")

		return nil
	}
}

// testAMPRowKeySettles checks that an honest spontaneous AMP payment of three
// shards settles with its invoice stored under the AMP row key of its payment
// address and under no HTLC hash, and that single invoice subscribers of the
// row key, not of an HTLC hash, receive its events.
func testAMPRowKeySettles(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newAMPRowKeyContext(t, makeDB)
	ctxb := t.Context()

	const numShards = 3
	total := lnwire.MilliSatoshi(numShards * 1000)
	payAddr := [32]byte{0xab}
	setID := [32]byte{0xcd}
	rowKey := invpkg.AMPRowKey(payAddr)

	var sharer amp.Sharer
	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)

	children := make([]*amp.Child, numShards)
	for i := range numShards {
		child := sharer.Child(uint32(i))
		if i < numShards-1 {
			var left amp.Sharer
			left, sharer, err = sharer.Split()
			require.NoError(t, err)
			child = left.Child(uint32(i))
		}
		children[i] = child
	}

	keySub, err := ctx.registry.SubscribeSingleInvoice(ctxb, rowKey)
	require.NoError(t, err)
	t.Cleanup(keySub.Cancel)
	hashSub, err := ctx.registry.SubscribeSingleInvoice(
		ctxb, children[0].Hash,
	)
	require.NoError(t, err)
	t.Cleanup(hashSub.Cancel)

	var (
		hodlChans []chan interface{}
		last      invpkg.HtlcResolution
	)
	for i, child := range children {
		res, hodlChan := sendAMPShard(
			t, ctx, child.Hash, total/numShards, total, payAddr,
			setID, child.Share, uint32(i), uint64(10+i),
		)
		if i < numShards-1 {
			require.Nil(t, res)
			hodlChans = append(hodlChans, hodlChan)

			continue
		}
		last = res
	}

	checkSettleResolution(t, last, children[numShards-1].Preimage)
	for i, ch := range hodlChans {
		checkSettleResolution(
			t, receiveResolution(t, ch), children[i].Preimage,
		)
	}

	// The subscriber of the row key sees the new invoice and the settled
	// set. The subscriber of the first HTLC hash sees nothing.
	added := receiveSingleUpdate(t, keySub)
	require.True(t, added.IsAMP())
	require.Equal(t, payAddr, added.Terms.PaymentAddr)

	settled := receiveSingleUpdate(t, keySub)
	require.Equal(t, invpkg.HtlcStateSettled, settled.AMPState[setID].State)
	requireNoSingleUpdate(t, hashSub)

	byKey, err := ctx.idb.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(rowKey),
	)
	require.NoError(t, err)
	require.True(t, byKey.IsAMP())
	require.Equal(t, invpkg.HtlcStateSettled, byKey.AMPState[setID].State)

	byAddr, err := ctx.idb.LookupInvoice(
		ctxb, invpkg.InvoiceRefByAddr(payAddr),
	)
	require.NoError(t, err)
	require.Equal(t, byKey.AddIndex, byAddr.AddIndex)

	// No HTLC hash names the invoice.
	for _, child := range children {
		_, err := ctx.idb.LookupInvoice(
			ctxb, invpkg.InvoiceRefByHash(child.Hash),
		)
		require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
	}
}

// testAMPRowKeyHashStaysFree checks that a spontaneous AMP payment leaves the
// payment hash of its first HTLC free for an invoice that we add later, and
// that both invoices keep their identity. In the other order, an AMP payment
// whose HTLC hash names an existing invoice still fails without creating an
// AMP invoice.
func testAMPRowKeyHashStaysFree(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newAMPRowKeyContext(t, makeDB)
	ctxb := t.Context()

	preimage := lntypes.Preimage{0x61}
	hash := preimage.Hash()
	ampAddr := [32]byte{0xee}

	// One AMP part under hash is held.
	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	res, _ := sendAMPShard(
		t, ctx, hash, testInvoiceAmount/2, testInvoiceAmount,
		ampAddr, [32]byte{0xef}, sharer.Child(0).Share, 0, 100,
	)
	require.Nil(t, res)

	// An invoice under the same hash can be added.
	inv := newInvoice(t, false, false)
	inv.Terms.PaymentPreimage = &preimage
	inv.Terms.PaymentAddr = [32]byte{0x01}
	_, err = ctx.registry.AddInvoice(ctxb, inv, hash)
	require.NoError(t, err)

	byHash, err := ctx.registry.LookupInvoice(ctxb, hash)
	require.NoError(t, err)
	require.False(t, byHash.IsAMP())
	require.Equal(t, inv.Terms.PaymentAddr, byHash.Terms.PaymentAddr)

	byAddr, err := ctx.idb.LookupInvoice(
		ctxb, invpkg.InvoiceRefByAddr(ampAddr),
	)
	require.NoError(t, err)
	require.True(t, byAddr.IsAMP())
	require.Len(t, byAddr.Htlcs, 1)

	// The other order: an AMP part under the hash of the invoice above,
	// for a new payment address, fails and creates no invoice.
	otherAddr := [32]byte{0xed}
	res, _ = sendAMPShard(
		t, ctx, hash, testInvoiceAmount/2, testInvoiceAmount,
		otherAddr, [32]byte{0xec}, sharer.Child(1).Share, 1, 101,
	)
	checkFailResolution(t, res, invpkg.ResultInvoiceNotFound)

	_, err = ctx.idb.LookupInvoice(
		ctxb, invpkg.InvoiceRefByAddr(otherAddr),
	)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
	_, err = ctx.idb.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(invpkg.AMPRowKey(otherAddr)),
	)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
}

// testAMPRowKeyExpiry checks that the expiry of a spontaneous AMP invoice
// cancels that invoice and not an invoice that holds the payment hash of the
// AMP payment's first HTLC. The registry adds the expiry entry of the new AMP
// invoice, and the expiry watcher cancels by hash, so the entry must name the
// AMP row key. Keyed by the HTLC hash, the one hour AMP expiry cancels the
// other invoice, whose own expiry is two days, and leaves the AMP invoice
// open.
func testAMPRowKeyExpiry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newAMPRowKeyContext(t, makeDB)
	ctxb := t.Context()

	preimage := lntypes.Preimage{0x77}
	hash := preimage.Hash()
	ampAddr := [32]byte{0xee}

	// One AMP part under hash is held. Its invoice expires after the
	// default hour.
	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	res, _ := sendAMPShard(
		t, ctx, hash, testInvoiceAmount/2, testInvoiceAmount,
		ampAddr, [32]byte{0xef}, sharer.Child(0).Share, 0, 100,
	)
	require.Nil(t, res)

	// An invoice under hash that expires in two days.
	inv := newInvoice(t, false, false)
	inv.CreationDate = ctx.clock.Now()
	inv.Terms.Expiry = 48 * time.Hour
	inv.Terms.PaymentPreimage = &preimage
	inv.Terms.PaymentAddr = [32]byte{0x01}
	_, err = ctx.registry.AddInvoice(ctxb, inv, hash)
	require.NoError(t, err)

	ctx.clock.SetTime(ctx.clock.Now().Add(2 * time.Hour))

	// The AMP invoice is canceled at its expiry.
	require.Eventually(t, func() bool {
		ampInv, err := ctx.idb.LookupInvoice(
			ctxb, invpkg.InvoiceRefByAddr(ampAddr),
		)

		return err == nil && ampInv.State == invpkg.ContractCanceled
	}, testTimeout, 10*time.Millisecond)

	// The invoice under the HTLC hash is still open.
	got, err := ctx.registry.LookupInvoice(ctxb, hash)
	require.NoError(t, err)
	require.False(t, got.IsAMP())
	require.Equal(t, invpkg.ContractOpen, got.State)
}

// spontaneousAMPInvoice returns an invoice like the one that the registry adds
// for the first HTLC of a spontaneous AMP payment to payAddr.
func spontaneousAMPInvoice(payAddr [32]byte) *invpkg.Invoice {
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

// TestMigrateKVSpontaneousAMPToSQL checks that the KV to SQL invoice migration
// stores a spontaneous AMP invoice, which the KV store keeps under the payment
// hash of its first HTLC, under the AMP row key of its payment address, with
// its HTLC, and that it copies an AMP invoice added over RPC and an ordinary
// invoice under their own hashes.
func TestMigrateKVSpontaneousAMPToSQL(t *testing.T) {
	t.Parallel()

	ctxb := t.Context()

	kvDB, err := channeldb.MakeTestDB(t)
	require.NoError(t, err)

	// A spontaneous AMP invoice under the hash of its first HTLC, as the
	// registry stored it before, with that HTLC held.
	spontAddr := [32]byte{0xa1}
	htlcHash := lntypes.Hash{0xa2}
	setID := [32]byte{0xa3}
	_, err = kvDB.AddInvoice(
		ctxb, spontaneousAMPInvoice(spontAddr), htlcHash,
	)
	require.NoError(t, err)

	heldHtlc := &invpkg.HtlcAcceptDesc{
		AcceptHeight:  100,
		Amt:           testInvoiceAmount / 2,
		MppTotalAmt:   testInvoiceAmount,
		Expiry:        200,
		CustomRecords: record.CustomSet{},
		AMP: &invpkg.InvoiceHtlcAMPData{
			Record: *record.NewAMP([32]byte{0xa4}, setID, 0),
			Hash:   htlcHash,
		},
	}
	addHeldHtlc := func(*invpkg.Invoice) (*invpkg.InvoiceUpdateDesc,
		error) {

		return &invpkg.InvoiceUpdateDesc{
			UpdateType: invpkg.AddHTLCsUpdate,
			AddHtlcs: map[invpkg.CircuitKey]*invpkg.HtlcAcceptDesc{
				getCircuitKey(1): heldHtlc,
			},
		}, nil
	}
	_, err = kvDB.UpdateInvoice(
		ctxb, invpkg.InvoiceRefByAddr(spontAddr),
		(*invpkg.SetID)(&setID), addHeldHtlc,
	)
	require.NoError(t, err)

	// An AMP invoice added over RPC, with a payment request.
	rpcAddr := [32]byte{0xb1}
	rpcHash := lntypes.Hash{0xb2}
	rpcAMP := spontaneousAMPInvoice(rpcAddr)
	rpcAMP.PaymentRequest = []byte("lnbcrt1rpcamp")
	_, err = kvDB.AddInvoice(ctxb, rpcAMP, rpcHash)
	require.NoError(t, err)

	// An ordinary invoice.
	plain := newInvoice(t, false, false)
	plain.Terms.PaymentAddr = [32]byte{0xc1}
	plainHash := plain.Terms.PaymentPreimage.Hash()
	_, err = kvDB.AddInvoice(ctxb, plain, plainHash)
	require.NoError(t, err)

	db := sqldb.NewTestSqliteDB(t).BaseDB
	genericExecutor := sqldb.NewTransactionExecutor(
		db, func(tx *sql.Tx) *sqlc.Queries {
			return db.WithTx(tx)
		},
	)
	err = genericExecutor.ExecTx(
		ctxb, sqldb.WriteTxOpt(), func(tx *sqlc.Queries) error {
			return invpkg.MigrateInvoicesToSQL(
				ctxb, kvDB.Backend, kvDB, tx, 2,
			)
		}, sqldb.NoOpReset,
	)
	require.NoError(t, err)

	store := invpkg.NewSQLStore(
		sqldb.NewTransactionExecutor(
			db, func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
				return db.WithTx(tx)
			},
		), clock.NewTestClock(testTime),
	)

	// The spontaneous AMP invoice is under its row key, with its HTLC,
	// and the HTLC hash is free.
	spont, err := store.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(invpkg.AMPRowKey(spontAddr)),
	)
	require.NoError(t, err)
	require.True(t, spont.IsAMP())
	require.Equal(t, spontAddr, spont.Terms.PaymentAddr)
	require.Len(t, spont.Htlcs, 1)
	require.Equal(t, htlcHash, spont.Htlcs[getCircuitKey(1)].AMP.Hash)

	_, err = store.LookupInvoice(ctxb, invpkg.InvoiceRefByHash(htlcHash))
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	byAddr, err := store.LookupInvoice(
		ctxb, invpkg.InvoiceRefByAddr(spontAddr),
	)
	require.NoError(t, err)
	require.Equal(t, spont.AddIndex, byAddr.AddIndex)

	// The RPC AMP invoice and the ordinary invoice keep their hashes.
	rpcInv, err := store.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(rpcHash),
	)
	require.NoError(t, err)
	require.Equal(t, rpcAddr, rpcInv.Terms.PaymentAddr)
	_, err = store.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(invpkg.AMPRowKey(rpcAddr)),
	)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	plainInv, err := store.LookupInvoice(
		ctxb, invpkg.InvoiceRefByHash(plainHash),
	)
	require.NoError(t, err)
	require.Equal(t, plain.Terms.PaymentAddr, plainInv.Terms.PaymentAddr)
}
