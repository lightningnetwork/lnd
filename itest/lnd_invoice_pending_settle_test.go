package itest

import (
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// testInvoicePendingSettleCompat checks that a node running without
// invoices.usestatuspendingsettle keeps the pending-settle states out of its
// invoice RPCs, so clients that don't know them keep working.
func testInvoicePendingSettleCompat(ht *lntest.HarnessTest) {
	const amt = btcutil.Amount(10_000)

	// Bob runs without the option, which is the default.
	_, nodes := ht.CreateSimpleNetwork(
		[][]string{nil, nil}, lntest.OpenChannelParams{Amt: 100_000},
	)
	alice, bob := nodes[0], nodes[1]

	// A hold invoice lets us take Alice offline before Bob releases the
	// preimage, so Bob's invoice stays pending settlement.
	preimage := lntypes.Preimage(ht.Random32Bytes())
	hash := preimage.Hash()
	invoice := bob.RPC.AddHoldInvoice(&invoicesrpc.AddHoldInvoiceRequest{
		Hash:  hash[:],
		Value: int64(amt),
	})
	invoiceStream := bob.RPC.SubscribeSingleInvoice(hash[:])

	payStream := alice.RPC.SendPayment(&routerrpc.SendPaymentRequest{
		PaymentRequest: invoice.PaymentRequest,
		FeeLimitMsat:   noFeeLimitMsat,
	})
	ht.AssertPaymentStatusFromStream(payStream, lnrpc.Payment_IN_FLIGHT)
	ht.AssertInvoiceState(invoiceStream, lnrpc.Invoice_ACCEPTED)

	// With Alice offline the settle can't be locked in, so the invoice is
	// pending settlement. Bob reports it as accepted, with its HTLC still
	// accepted.
	restartAlice := ht.SuspendNode(alice)
	bob.RPC.SettleInvoice(preimage[:])

	pending := bob.RPC.LookupInvoice(hash[:])
	require.Equal(ht, lnrpc.Invoice_ACCEPTED, pending.State)
	require.True(ht, pending.PreimageReleased)
	require.Len(ht, pending.Htlcs, 1)
	require.Equal(
		ht, lnrpc.InvoiceHTLCState_ACCEPTED, pending.Htlcs[0].State,
	)

	// A client joining during pending settlement gets the current state
	// immediately, even though Alice cannot acknowledge the settlement.
	lateStream := bob.RPC.SubscribeSingleInvoice(hash[:])
	initial := ht.ReceiveSingleInvoice(lateStream)
	require.Equal(ht, lnrpc.Invoice_ACCEPTED, initial.State)

	// Once Alice is back, the original subscriber must receive the final
	// settlement as its next update. A pending event would instead appear
	// as another ACCEPTED before settlement.
	require.NoError(ht, restartAlice())
	ht.EnsureConnected(alice, bob)

	settled := ht.ReceiveSingleInvoice(invoiceStream)
	require.Equal(ht, lnrpc.Invoice_SETTLED, settled.State)
	require.Len(ht, settled.Htlcs, 1)
	require.Equal(
		ht, lnrpc.InvoiceHTLCState_SETTLED, settled.Htlcs[0].State,
	)

	ht.AssertPaymentStatus(alice, hash, lnrpc.Payment_SUCCEEDED)
}
