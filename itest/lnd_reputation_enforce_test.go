package itest

import (
	"fmt"
	"regexp"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/stretchr/testify/require"
)

// reputationDecisionRe matches the per forward decision line and captures the
// bucket, the forward verdict and the accountable signal.
var reputationDecisionRe = regexp.MustCompile(
	`reputation decision: chan=\S+ htlc=\(Chan ID=\S+ HTLC ID=\d+\) ` +
		`in_isolation=\S+ with_in_flight=\S+ bucket=(\S+) ` +
		`forward=(\S+) accountable=(\S+) enforce=true`,
)

// lastReputationDecision returns the bucket, verdict and accountable signal
// of the last decision the node logged.
func lastReputationDecision(ht *lntest.HarnessTest,
	hn *node.HarnessNode) (string, string, string) {

	matches := ht.NodeLogSubmatches(hn, reputationDecisionRe)
	require.NotEmpty(ht, matches, "no reputation decision logged")

	last := matches[len(matches)-1]

	return last[1], last[2], last[3]
}

// accountableRecords is the first hop custom record that marks a payment as
// accountable with the experimental signal.
var accountableRecords = map[uint64][]byte{
	uint64(lnwire.ExperimentalAccountableType): {
		lnwire.ExperimentalAccountable,
	},
}

// generalPairSlots returns how many HTLCs of the given amount a single pair
// of channels may hold in the general bucket of the channel with the given
// local constraints, following the sizing of the reputation package with the
// default 40% general share.
func generalPairSlots(ht *lntest.HarnessTest,
	constraints *lnrpc.ChannelConstraints, amtMsat uint64) int {

	generalSlots := constraints.MaxAcceptedHtlcs * 40 / 100
	generalLiquidity := constraints.MaxPendingAmtMsat * 40 / 100

	allocation := generalSlots * 5 / 100
	if allocation < 5 {
		allocation = 5
	}

	// Every HTLC of the test must take exactly one slot.
	slotLiquidity := generalLiquidity / uint64(generalSlots)
	require.LessOrEqual(ht, amtMsat, slotLiquidity,
		"payment takes more than one general slot")

	return int(allocation)
}

// testLocalReputationEnforcement verifies that a forwarding node with
// reputation enforcement on fails the HTLCs the spec says it must and
// forwards the rest: an accountable HTLC to a peer without reputation is
// failed, a pair of channels gets its share of the general bucket and no
// more, and a peer that built reputation is forwarded accountable HTLCs
// from the protected bucket.
func testLocalReputationEnforcement(ht *lntest.HarnessTest) {
	const (
		chanAmt    = btcutil.Amount(1_000_000)
		paymentAmt = btcutil.Amount(1_000)

		// buildAmt and buildPayments are the payments that earn Carol
		// her reputation. Each must fit one general slot, since Carol
		// has no reputation yet, and Bob charges 1% on it. The
		// accountable payment of the last step is kept small because
		// its risk is a few hundred times its fee: it could be held
		// for some 50 blocks against a 90s resolution period.
		buildAmt       = btcutil.Amount(1_500)
		buildPayments  = 30
		accountableAmt = btcutil.Amount(50)
	)

	// Alice -> Bob -> Carol, with Dave -> Bob as a second source of
	// traffic. Bob enforces the reputation decisions, charges a
	// proportional fee only and uses the smallest cltv delta allowed so
	// the risk of an accountable HTLC stays small.
	alice := ht.NewNodeWithCoins("Alice", nil)
	dave := ht.NewNodeWithCoins("Dave", nil)
	bob := ht.NewNodeWithCoins("Bob", []string{
		"--routing.reputation.enforce",
		"--bitcoin.basefee=0",
		"--bitcoin.feerate=10000",
		"--bitcoin.timelockdelta=24",
	})
	carol := ht.NewNode("Carol", nil)

	ht.ConnectNodes(alice, bob)
	ht.ConnectNodes(dave, bob)
	ht.ConnectNodes(bob, carol)

	chanPointAB := ht.OpenChannel(
		alice, bob, lntest.OpenChannelParams{Amt: chanAmt},
	)
	chanPointDB := ht.OpenChannel(
		dave, bob, lntest.OpenChannelParams{Amt: chanAmt},
	)
	chanPointBC := ht.OpenChannel(
		bob, carol, lntest.OpenChannelParams{Amt: chanAmt},
	)
	ht.AssertChannelInGraph(alice, chanPointBC)
	ht.AssertChannelInGraph(dave, chanPointBC)

	ht.AssertNodeLogContains(bob, "Reputation manager starting (enforcing)")

	// 1. An accountable HTLC to Carol, who has no reputation yet, is
	// failed by Bob with temporary_channel_failure. Alice has no other
	// route, so the payment fails.
	payReqs, _, _ := ht.CreatePayReqs(carol, paymentAmt, 1)
	ht.SendPaymentAssertFail(alice, &routerrpc.SendPaymentRequest{
		PaymentRequest:        payReqs[0],
		FeeLimitMsat:          noFeeLimitMsat,
		FirstHopCustomRecords: accountableRecords,
	}, lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE)
	ht.AssertLastHTLCError(alice, lnrpc.Failure_TEMPORARY_CHANNEL_FAILURE)

	bucket, forward, accountable := lastReputationDecision(ht, bob)
	require.Equal(ht, "none", bucket)
	require.Equal(ht, "false", forward)
	require.Equal(ht, "true", accountable)

	// Bob's failure is remembered by Alice's mission control, which must
	// not get in the way of the later steps.
	alice.RPC.ResetMissionControl()

	// 2. The pair of Alice's and Carol's channels is assigned a few slots
	// of the general bucket of Alice's channel. Unaccountable HTLCs held
	// at Carol fill them, and the next one is failed.
	channel := ht.QueryChannelByChanPoint(bob, chanPointAB)
	slots := generalPairSlots(
		ht, channel.LocalConstraints, uint64(paymentAmt)*1000,
	)
	generalPairSlots(ht, channel.LocalConstraints, uint64(buildAmt)*1000)

	var held []lntypes.Hash
	for i := range slots {
		preimage, payReq := addHoldInvoice(ht, carol, int64(paymentAmt))
		held = append(held, preimage.Hash())

		req := &routerrpc.SendPaymentRequest{
			PaymentRequest: payReq,
			FeeLimitMsat:   noFeeLimitMsat,
		}
		ht.SendPaymentAndAssertStatus(
			alice, req, lnrpc.Payment_IN_FLIGHT,
		)

		bucket, forward, _ := lastReputationDecision(ht, bob)
		require.Equal(ht, "general", bucket, "htlc %d", i)
		require.Equal(ht, "true", forward, "htlc %d", i)
	}
	ht.AssertNumActiveHtlcs(bob, 2*slots)

	payReqs, _, _ = ht.CreatePayReqs(carol, paymentAmt, 1)
	ht.SendPaymentAssertFail(alice, &routerrpc.SendPaymentRequest{
		PaymentRequest: payReqs[0],
		FeeLimitMsat:   noFeeLimitMsat,
	}, lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE)
	ht.AssertLastHTLCError(alice, lnrpc.Failure_TEMPORARY_CHANNEL_FAILURE)

	bucket, forward, _ = lastReputationDecision(ht, bob)
	require.Equal(ht, "none", bucket)
	require.Equal(ht, "false", forward)

	// Cancelling the held invoices frees the slots again.
	for _, hash := range held {
		carol.RPC.CancelInvoice(hash[:])
		ht.AssertPaymentStatus(alice, hash, lnrpc.Payment_FAILED)
	}
	ht.AssertNumActiveHtlcs(bob, 0)
	alice.RPC.ResetMissionControl()

	payReqs, _, _ = ht.CreatePayReqs(carol, paymentAmt, 1)
	ht.CompletePaymentRequests(alice, payReqs)

	bucket, forward, _ = lastReputationDecision(ht, bob)
	require.Equal(ht, "general", bucket)
	require.Equal(ht, "true", forward)

	// 3. Carol builds reputation with Bob through payments from Dave,
	// which leave the revenue of Alice's channel, and so her threshold,
	// untouched.
	settledBefore, _ := countReputationChanges(ht, bob)
	payReqs, _, _ = ht.CreatePayReqs(carol, buildAmt, buildPayments)
	for _, payReq := range payReqs {
		ht.CompletePaymentRequests(dave, []string{payReq})
	}
	err := waitForReputationChangesAtLeast(
		ht, bob, settledBefore+buildPayments,
	)
	require.NoError(ht, err, "reputation not built")

	// 4. With reputation, the same accountable HTLC that was failed in
	// the first step is forwarded from the protected bucket. The invoice
	// asks for the smallest final cltv delta, since the risk of the HTLC
	// grows with the time it could be held.
	invoice := carol.RPC.AddInvoice(&lnrpc.Invoice{
		Value:      int64(accountableAmt),
		CltvExpiry: routing.MinCLTVDelta,
	})
	ht.SendPaymentAndAssertStatus(alice, &routerrpc.SendPaymentRequest{
		PaymentRequest:        invoice.PaymentRequest,
		FeeLimitMsat:          noFeeLimitMsat,
		FirstHopCustomRecords: accountableRecords,
	}, lnrpc.Payment_SUCCEEDED)

	bucket, forward, accountable = lastReputationDecision(ht, bob)
	require.Equal(ht, "protected", bucket)
	require.Equal(ht, "true", forward)
	require.Equal(ht, "true", accountable)

	ht.CloseChannel(alice, chanPointAB)
	ht.CloseChannel(dave, chanPointDB)
	ht.CloseChannel(bob, chanPointBC)
}

// waitForReputationChangesAtLeast waits until the node has logged at least
// the given number of settled reputation changes.
func waitForReputationChangesAtLeast(ht *lntest.HarnessTest,
	hn *node.HarnessNode, wantSettled int) error {

	return wait.NoError(func() error {
		settled, _ := countReputationChanges(ht, hn)
		if settled >= wantSettled {
			return nil
		}

		return fmt.Errorf("reputation changes: settled=%d, want at "+
			"least %d", settled, wantSettled)
	}, lntest.DefaultTimeout)
}
