package itest

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

func breachRetributionTestCase(ht *lntest.HarnessTest,
	commitType lnrpc.CommitmentType) {

	const (
		chanAmt     = funding.MaxBtcFundingAmount
		paymentAmt  = 10000
		numInvoices = 6
	)

	// Carol will be the breached party. We set --nolisten to ensure Bob
	// won't be able to connect to her and trigger the channel data
	// protection logic automatically. We also can't have Carol
	// automatically re-connect too early, otherwise DLP would be initiated
	// instead of the breach we want to provoke.
	nodeArgs := lntest.NodeArgsForCommitType(commitType)
	carol := ht.NewNode(
		"Carol",
		append(
			nodeArgs,
			[]string{"--hodl.exit-settle", "--nolisten",
				"--minbackoff=1h"}...,
		),
	)

	// We must let Bob communicate with Carol before they are able to open
	// channel, so we connect Bob and Carol,
	bob := ht.NewNode("Bob", nodeArgs)
	ht.ConnectNodes(carol, bob)

	// Before we make a channel, we'll load up Carol with some coins sent
	// directly from the miner.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)

	// In order to test Carol's response to an uncooperative channel
	// closure by Bob, we'll first open up a channel between them with a
	// 0.5 BTC value.
	privateChan := commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT ||
		commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL
	chanPoint := ht.OpenChannel(
		carol, bob, lntest.OpenChannelParams{
			CommitmentType: commitType,
			Amt:            chanAmt,
			Private:        privateChan,
		},
	)

	// With the channel open, we'll create a few invoices for Bob that
	// Carol will pay to in order to advance the state of the channel.
	bobPayReqs, _, _ := ht.CreatePayReqs(bob, paymentAmt, numInvoices)

	// Send payments from Carol to Bob using 3 of Bob's payment hashes
	// generated above.
	ht.CompletePaymentRequests(carol, bobPayReqs[:numInvoices/2])

	// Next query for Bob's channel state, as we sent 3 payments of 10k
	// satoshis each, Bob should now see his balance as being 30k satoshis.
	bobChan := ht.AssertChannelLocalBalance(bob, chanPoint, 30_000)

	// Grab Bob's current commitment height (update number), we'll later
	// revert him to this state after additional updates to force him to
	// broadcast this soon to be revoked state.
	bobStateNumPreCopy := bobChan.NumUpdates

	// With the temporary file created, copy Bob's current state into the
	// temporary file we created above. Later after more updates, we'll
	// restore this state.
	ht.BackupDB(bob)

	// Reconnect the peers after the restart that was needed for the db
	// backup.
	ht.EnsureConnected(carol, bob)

	// Because Bob has been restarted, we need to make sure Carol has
	// remarked the channel as active after that.
	ht.AssertChannelExists(carol, chanPoint)

	// Finally, send payments from Carol to Bob, consuming Bob's remaining
	// payment hashes.
	ht.CompletePaymentRequests(carol, bobPayReqs[numInvoices/2:])

	// Now we shutdown Bob, copying over the his temporary database state
	// which has the *prior* channel state over his current most up to date
	// state. With this, we essentially force Bob to travel back in time
	// within the channel's history.
	ht.RestartNodeAndRestoreDB(bob)

	// Now query for Bob's channel state, it should show that he's at a
	// state number in the past, not the *latest* state.
	ht.AssertChannelCommitHeight(bob, chanPoint, int(bobStateNumPreCopy))

	// Now force Bob to execute a *force* channel closure by unilaterally
	// broadcasting his current channel state. This is actually the
	// commitment transaction of a prior *revoked* state, so he'll soon
	// feel the wrath of Carol's retribution.
	_, breachCloseUpd := ht.CloseChannelAssertPending(bob, chanPoint, true)
	closeUpd := breachCloseUpd.GetClosePending()
	require.NotNil(ht, closeUpd)
	breachTXID, err := chainhash.NewHash(closeUpd.Txid)
	require.NoError(ht, err)

	// Here, Carol sees Bob's breach transaction in the mempool, but is
	// waiting for it to confirm before continuing her retribution. We
	// restart Carol to ensure that she is persisting her retribution state
	// and continues watching for the breach transaction to confirm even
	// after her node restarts.
	ht.RestartNode(carol)

	// Finally, generate a single block, wait for the final close status
	// update, then ensure that the closing transaction was included in the
	// block.
	block := ht.MineBlocksAndAssertNumTxes(1, 1)[0]
	ht.AssertTxInBlock(block, *breachTXID)

	// Identify Bob's revoked to_local output (30k sats) and Carol's own
	// to_remote output (~0.5 BTC) on Bob's breach transaction. Anchors
	// are 330 sats each, so the two largest outputs are to_remote and
	// to_local.
	breachTx := ht.GetRawTransaction(*breachTXID).MsgTx()
	toRemoteOp, toLocalOp := breachOutpoints(ht, breachTx, *breachTXID)

	// Carol offers Bob's revoked to_local output to UtxoSweeper with
	// Immediate=true and NoInputBatch=true, so it enters the mempool
	// right after the breach confirms without batching Carol's to_remote.
	justiceTx := ht.AssertOutpointInMempool(toLocalOp)
	for _, txIn := range justiceTx.TxIn {
		require.Equal(ht, *breachTXID, txIn.PreviousOutPoint.Hash,
			"justice tx not spending commitment utxo")
		require.NotEqual(ht, toRemoteOp, txIn.PreviousOutPoint,
			"justice tx must not batch to_remote with revoked "+
				"output")
	}

	// Restart Carol while the justice sweep is unconfirmed to verify she
	// persists retribution state across restarts and continues watching
	// until every breached output settles.
	ht.RestartNode(carol)

	// Confirm the immediate revoked to_local justice sweep and Carol's
	// separate 1-CSV to_remote sweep (which may enter the mempool on
	// startup after restart or on the next block epoch).
	minedBlocks := confirmSeparateBreachSweeps(
		ht, toLocalOp, toRemoteOp,
	)

	ht.AssertNodeNumChannels(carol, 0)

	// For anchor channels, only the uneconomical anchor remains pending in
	// Carol's sweeper after both commitment outputs confirm.
	if lntest.CommitTypeHasAnchors(commitType) {
		ht.AssertNumPendingSweeps(carol, 1)
	}

	// Mine enough blocks for Bob's channel arbitrator to wrap up the
	// references to the breached channel.
	remainingBlocks := int(defaultCSV) - 1 - minedBlocks
	if remainingBlocks > 0 {
		ht.MineBlocks(remainingBlocks)
	}

	ht.AssertNumPendingForceClose(bob, 0)
}

// testRevokedCloseRetribution tests that Carol is able carry out retribution
// in the event that she fails immediately after detecting Bob's breach txn in
// the mempool.
func testRevokedCloseRetribution(ht *lntest.HarnessTest) {
	for _, commitType := range []lnrpc.CommitmentType{
		lnrpc.CommitmentType_SIMPLE_TAPROOT,
		lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL,
	} {
		testName := fmt.Sprintf("%v", commitType.String())
		ht.Run(testName, func(t *testing.T) {
			st := ht.Subtest(t)
			breachRetributionTestCase(st, commitType)
		})
	}
}

func revokedCloseRetributionZeroValueRemoteOutputCase(ht *lntest.HarnessTest,
	commitType lnrpc.CommitmentType) {

	const (
		chanAmt     = funding.MaxBtcFundingAmount
		paymentAmt  = 10000
		numInvoices = 6
	)

	// Since we'd like to test some multi-hop failure scenarios, we'll
	// introduce another node into our test network: Carol.
	nodeArgs := lntest.NodeArgsForCommitType(commitType)
	carol := ht.NewNode(
		"Carol",
		append(nodeArgs, []string{"--hodl.exit-settle"}...),
	)

	// Dave will be the breached party. We set --nolisten to ensure Carol
	// won't be able to connect to him and trigger the channel data
	// protection logic automatically. We also can't have Dave automatically
	// re-connect too early, otherwise DLP would be initiated instead of the
	// breach we want to provoke.
	dave := ht.NewNode(
		"Dave",
		append(
			nodeArgs,
			[]string{"--hodl.exit-settle", "--nolisten",
				"--minbackoff=1h"}...),
	)

	// We must let Dave have an open channel before he can send a node
	// announcement, so we open a channel with Carol,
	ht.ConnectNodes(dave, carol)

	// Before we make a channel, we'll load up Dave with some coins sent
	// directly from the miner.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, dave)

	// In order to test Dave's response to an uncooperative channel
	// closure by Carol, we'll first open up a channel between them with a
	// 0.5 BTC value.
	privateChan := commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT ||
		commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL
	chanPoint := ht.OpenChannel(
		dave, carol, lntest.OpenChannelParams{
			CommitmentType: commitType,
			Amt:            chanAmt,
			Private:        privateChan,
		},
	)

	// With the channel open, we'll create a few invoices for Carol that
	// Dave will pay to in order to advance the state of the channel.
	carolPayReqs, _, _ := ht.CreatePayReqs(carol, paymentAmt, numInvoices)

	// Next query for Carol's channel state, as we sent 0 payments, Carol
	// should now see her balance as being 0 satoshis.
	carolChan := ht.AssertChannelLocalBalance(carol, chanPoint, 0)

	// Grab Carol's current commitment height (update number), we'll later
	// revert her to this state after additional updates to force her to
	// broadcast this soon to be revoked state.
	carolStateNumPreCopy := int(carolChan.NumUpdates)

	// With the temporary file created, copy Carol's current state into the
	// temporary file we created above. Later after more updates, we'll
	// restore this state.
	ht.BackupDB(carol)

	// Reconnect the peers after the restart that was needed for the db
	// backup.
	ht.EnsureConnected(dave, carol)

	// Once connected, wait for both channel links to be active again.
	ht.AssertChannelInGraph(dave, chanPoint)
	ht.AssertChannelActive(dave, chanPoint)
	ht.AssertChannelActive(carol, chanPoint)

	// Finally, send payments from Dave to Carol, consuming Carol's
	// remaining payment hashes.
	ht.CompletePaymentRequestsNoWait(dave, carolPayReqs, chanPoint)

	// Now we shutdown Carol, copying over the her temporary database state
	// which has the *prior* channel state over her current most up to date
	// state. With this, we essentially force Carol to travel back in time
	// within the channel's history.
	ht.RestartNodeAndRestoreDB(carol)

	// Now query for Carol's channel state, it should show that she's at a
	// state number in the past, not the *latest* state.
	ht.AssertChannelCommitHeight(carol, chanPoint, carolStateNumPreCopy)

	// Now force Carol to execute a *force* channel closure by unilaterally
	// broadcasting her current channel state. This is actually the
	// commitment transaction of a prior *revoked* state, so she'll soon
	// feel the wrath of Dave's retribution.
	stream, closeUpdate := ht.CloseChannelAssertPending(
		carol, chanPoint, true,
	)

	// Finally, generate a single block, wait for the final close status
	// update, then ensure that the closing transaction was included in the
	// block.
	ht.MineBlocksAndAssertNumTxes(1, 1)

	// Here, Dave receives a confirmation of Carol's breach transaction.
	// We restart Dave to ensure that he is persisting his retribution
	// state and continues exacting justice after his node restarts.
	ht.RestartNode(dave)

	closeTxID := closeUpdate.GetClosePending().Txid

	// The breachTXID should match the above closeTxID.
	breachTXID := ht.WaitForChannelCloseEvent(stream)
	require.EqualValues(ht, breachTXID[:], closeTxID)

	// Construct to_local output which pays to Dave. Based on the output
	// ordering, the first output in this breach tx is the to_local
	// output.
	toLocalOp := wire.OutPoint{
		Hash:  breachTXID,
		Index: 0,
	}

	// If this is an anchor-enabled channel, we usaually have two anchors,
	// one for local and one for remote. However, since the to_remote
	// balance is zero, the remote anchor won't be created, thus the
	// to_local output is the second output.
	if lntest.CommitTypeHasAnchors(commitType) {
		toLocalOp.Index = 1
	}

	// Carol's revoked commitment has zero balance for Carol, leaving only
	// Dave's own to_remote output (1-CSV on taproot) offered to
	// UtxoSweeper with Immediate=false. Mine one block so the 1-CSV
	// to_remote output matures and the sweeper broadcasts it.
	ht.MineEmptyBlocks(1)

	justiceTx := ht.AssertOutpointInMempool(toLocalOp)

	// Assert that all the inputs of this transaction are spending outputs
	// generated by Carol's breach transaction above.
	for _, txIn := range justiceTx.TxIn {
		require.Equal(ht, breachTXID[:], txIn.PreviousOutPoint.Hash[:],
			"justice tx not spending commitment utxo ")
	}

	// We restart Dave here to ensure that he persists his retribution state
	// and successfully continues exacting retribution after restarting.
	ht.RestartNode(dave)

	// Now mine a block and verify Dave's sweep spending toLocalOp confirms
	// (restarting may RBF-replace the unconfirmed sweep txid).
	block := ht.MineBlocksAndAssertNumTxes(1, 1)[0]
	_, spent := findOutpointSpenderInBlock(block, toLocalOp)
	require.True(ht, spent, "expected block to spend to_local output")

	// At this point, Dave should have no pending channels and only the
	// uneconomical anchor remains pending in the sweeper.
	ht.AssertNodeNumChannels(dave, 0)
	if lntest.CommitTypeHasAnchors(commitType) {
		ht.AssertNumPendingSweeps(dave, 1)
	}
}

// testRevokedCloseRetributionZeroValueRemoteOutput tests that Dave is able
// carry out retribution in the event that he fails in state where the remote
// commitment output has zero-value.
func testRevokedCloseRetributionZeroValueRemoteOutput(ht *lntest.HarnessTest) {
	for _, commitType := range []lnrpc.CommitmentType{
		lnrpc.CommitmentType_SIMPLE_TAPROOT,
		lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL,
	} {
		testName := fmt.Sprintf("%v", commitType.String())
		ht.Run(testName, func(t *testing.T) {
			st := ht.Subtest(t)
			revokedCloseRetributionZeroValueRemoteOutputCase(
				st, commitType,
			)
		})
	}
}

func revokedCloseRetributionRemoteHodlCase(ht *lntest.HarnessTest,
	commitType lnrpc.CommitmentType) {

	const (
		chanAmt     = funding.MaxBtcFundingAmount
		pushAmt     = 200000
		paymentAmt  = 10000
		numInvoices = 6
	)

	// Since this test will result in the counterparty being left in a
	// weird state, we will introduce another node into our test network:
	// Carol.
	nodeArgs := lntest.NodeArgsForCommitType(commitType)
	carol := ht.NewNode(
		"Carol",
		append(nodeArgs, []string{"--hodl.exit-settle"}...),
	)

	// We'll also create a new node Dave, who will have a channel with
	// Carol, and also use similar settings so we can broadcast a commit
	// with active HTLCs. Dave will be the breached party. We set
	// --nolisten to ensure Carol won't be able to connect to him and
	// trigger the channel data protection logic automatically.
	dave := ht.NewNode(
		"Dave",
		append(
			nodeArgs,
			[]string{"--hodl.exit-settle", "--nolisten"}...,
		),
	)

	// We must let Dave communicate with Carol before they are able to open
	// channel, so we connect Dave and Carol,
	ht.ConnectNodes(dave, carol)

	// Before we make a channel, we'll load up Dave with some coins sent
	// directly from the miner.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, dave)

	// In order to test Dave's response to an uncooperative channel closure
	// by Carol, we'll first open up a channel between them with a
	// funding.MaxBtcFundingAmount (2^24) satoshis value.
	privateChan := commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT ||
		commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL
	chanPoint := ht.OpenChannel(
		dave, carol, lntest.OpenChannelParams{
			Amt:            chanAmt,
			PushAmt:        pushAmt,
			Private:        privateChan,
			CommitmentType: commitType,
		},
	)

	// With the channel open, we'll create a few invoices for Carol that
	// Dave will pay to in order to advance the state of the channel.
	carolPayReqs, _, _ := ht.CreatePayReqs(carol, paymentAmt, numInvoices)

	// We'll introduce an closure to validate that Carol's current
	// number of updates is at least as large as the provided minimum
	// number.
	checkCarolNumUpdatesAtLeast := func(carolChan *lnrpc.Channel,
		minimum int) {

		require.GreaterOrEqual(ht, int(carolChan.NumUpdates), minimum,
			"carol's numupdates is incorrect")
	}

	// Ensure that carol's balance starts with the amount we pushed to her.
	ht.AssertChannelLocalBalance(carol, chanPoint, pushAmt)

	// Send payments from Dave to Carol using 3 of Carol's payment hashes
	// generated above.
	ht.CompletePaymentRequestsNoWait(
		dave, carolPayReqs[:numInvoices/2], chanPoint,
	)

	// At this point, we'll also send over a set of HTLC's from Carol to
	// Dave. This ensures that the final revoked transaction has HTLC's in
	// both directions.
	davePayReqs, _, _ := ht.CreatePayReqs(dave, paymentAmt, numInvoices)

	// Send payments from Carol to Dave using 3 of Dave's payment hashes
	// generated above.
	ht.CompletePaymentRequestsNoWait(
		carol, davePayReqs[:numInvoices/2], chanPoint,
	)

	// Next query for Carol's channel state, as we sent 3 payments of 10k
	// satoshis each, however Carol should now see her balance as being
	// equal to the push amount in satoshis since she has not settled.

	// Ensure that carol's balance still reflects the original amount we
	// pushed to her, minus the HTLCs she just sent to Dave.
	carolChan := ht.AssertChannelLocalBalance(
		carol, chanPoint, pushAmt-3*paymentAmt,
	)

	// Grab Carol's current commitment height (update number), we'll later
	// revert her to this state after additional updates to force her to
	// broadcast this soon to be revoked state.
	carolStateNumPreCopy := int(carolChan.NumUpdates)

	// Since Carol has not settled, she should only see at least one update
	// to her channel.
	checkCarolNumUpdatesAtLeast(carolChan, 1)

	// With the temporary file created, copy Carol's current state into the
	// temporary file we created above. Later after more updates, we'll
	// restore this state.
	ht.BackupDB(carol)

	// Reconnect the peers after the restart that was needed for the db
	// backup.
	ht.EnsureConnected(dave, carol)

	// Once connected, wait for both channel links to be active again.
	ht.AssertChannelInGraph(dave, chanPoint)
	ht.AssertChannelActive(dave, chanPoint)
	ht.AssertChannelActive(carol, chanPoint)

	// Finally, send payments from Dave to Carol, consuming Carol's
	// remaining payment hashes.
	ht.CompletePaymentRequestsNoWait(
		dave, carolPayReqs[numInvoices/2:], chanPoint,
	)

	// Ensure that carol's balance still shows the amount we originally
	// pushed to her (minus the HTLCs she sent to Bob), and that at least
	// one more update has occurred.
	carolChan = ht.AssertChannelLocalBalance(
		carol, chanPoint, pushAmt-3*paymentAmt,
	)
	checkCarolNumUpdatesAtLeast(carolChan, carolStateNumPreCopy+1)

	// Suspend Dave, such that Carol won't reconnect at startup, triggering
	// the data loss protection.
	restartDave := ht.SuspendNode(dave)

	// Now we shutdown Carol, copying over the her temporary database state
	// which has the *prior* channel state over her current most up to date
	// state. With this, we essentially force Carol to travel back in time
	// within the channel's history.
	ht.RestartNodeAndRestoreDB(carol)

	// Ensure that Carol's view of the channel is consistent with the state
	// of the channel just before it was snapshotted.
	carolChan = ht.AssertChannelLocalBalance(
		carol, chanPoint, pushAmt-3*paymentAmt,
	)
	checkCarolNumUpdatesAtLeast(carolChan, 1)

	// Now query for Carol's channel state, it should show that she's at a
	// state number in the past, *not* the latest state.
	ht.AssertChannelCommitHeight(carol, chanPoint, carolStateNumPreCopy)

	// Now force Carol to execute a *force* channel closure by unilaterally
	// broadcasting her current channel state. This is actually the
	// commitment transaction of a prior *revoked* state, so she'll soon
	// feel the wrath of Dave's retribution.
	closeUpdates, closeUpd := ht.CloseChannelAssertPending(
		carol, chanPoint, true,
	)
	pendingCloseUpd := closeUpd.GetClosePending()
	require.NotNil(ht, pendingCloseUpd)
	closeTxID, err := chainhash.NewHash(pendingCloseUpd.Txid)
	require.NoError(ht, err)

	// Generate a single block to mine the breach transaction.
	block := ht.MineBlocksAndAssertNumTxes(1, 1)[0]

	// We resurrect Dave to ensure he will be exacting justice after his
	// node restarts.
	require.NoError(ht, restartDave(), "unable to restart Dave's node")

	// Finally, wait for the final close status update, then ensure that
	// the closing transaction was included in the block.
	breachTXID := ht.WaitForChannelCloseEvent(closeUpdates)
	require.Equal(ht, closeTxID[:], breachTXID[:],
		"expected breach ID to be equal to close ID")
	ht.AssertTxInBlock(block, breachTXID)

	// Under UtxoSweeper, Dave isolates every revoked output into its own
	// sweep transaction while sweeping his own to_remote separately. Wait
	// for Carol's revoked to_local sweep to enter the mempool immediately
	// after Dave restarts and detects the confirmed breach.
	breachTx := ht.GetRawTransaction(breachTXID).MsgTx()
	_, toLocalOp := breachOutpoints(ht, breachTx, breachTXID)
	initialJusticeTx := ht.AssertOutpointInMempool(toLocalOp)
	require.Len(ht, initialJusticeTx.TxIn, 1)

	// Restart Dave while the initial justice sweep is unconfirmed to
	// verify he persists retribution state across restarts and finishes
	// sweeping every remaining commitment and HTLC output.
	ht.RestartNode(dave)

	// secondLevelParentOutpoint checks that childOp's matching input in the
	// second-level HTLC transaction spends directly from the breach
	// commitment transaction and returns that parent outpoint from a single
	// lookup. Pairing childOp.Index with TxIn[childOp.Index] handles both
	// single-HTLC transactions and SIGHASH_SINGLE|ANYONECANPAY Taproot
	// second-level sweeps that aggregate HTLCs or attach funding inputs.
	secondLevelParentOutpoint := func(commitTxid chainhash.Hash,
		childOp wire.OutPoint) (wire.OutPoint, bool) {

		secondLevel := ht.GetRawTransaction(childOp.Hash).MsgTx()
		if int(childOp.Index) >= len(secondLevel.TxIn) {
			return wire.OutPoint{}, false
		}

		parentOp := secondLevel.TxIn[childOp.Index].PreviousOutPoint
		if !bytes.Equal(parentOp.Hash[:], commitTxid[:]) {
			return wire.OutPoint{}, false
		}

		return parentOp, true
	}

	expectedPendingSweeps := 0
	if lntest.CommitTypeHasAnchors(commitType) {
		expectedPendingSweeps = 1
	}

	// Enumerate every expected non-anchor outpoint on the breach
	// commitment transaction (to_local, to_remote, and all 6 HTLCs).
	expectedOps := make(map[wire.OutPoint]struct{}, 2+numInvoices)
	for idx, txOut := range breachTx.TxOut {
		if lntest.CommitTypeHasAnchors(commitType) &&
			btcutil.Amount(txOut.Value) == lnwallet.AnchorSize {

			continue
		}

		expectedOps[wire.OutPoint{
			Hash:  breachTXID,
			Index: uint32(idx),
		}] = struct{}{}
	}
	require.Len(ht, expectedOps, 2+numInvoices)

	// recordDaveSweeps credits an expected breach outpoint only when a
	// confirmed sweep transaction owned by Dave (reported by ListSweeps)
	// spends that outpoint directly or spends its second-level child.
	recoveredOps := make(map[wire.OutPoint]struct{}, len(expectedOps))
	recordDaveSweeps := func() {
		sweepsResp := dave.RPC.ListSweeps(&walletrpc.ListSweepsRequest{
			Verbose:     true,
			StartHeight: 0,
		})
		txns := sweepsResp.GetTransactionDetails().Transactions
		for _, sweepTx := range txns {
			if sweepTx.NumConfirmations <= 0 {
				continue
			}

			for _, prevOut := range sweepTx.PreviousOutpoints {
				prev, err := wire.NewOutPointFromString(
					prevOut.Outpoint,
				)
				require.NoError(ht, err)

				if _, ok := expectedOps[*prev]; ok {
					recoveredOps[*prev] = struct{}{}

					continue
				}

				parentOp, ok := secondLevelParentOutpoint(
					breachTXID, *prev,
				)
				if !ok {
					continue
				}

				if _, ok := expectedOps[parentOp]; ok {
					recoveredOps[parentOp] = struct{}{}
				}
			}
		}
	}

	// Mine blocks until Dave's confirmed sweeps cover every expected
	// commitment and HTLC output (including any HTLCs Carol took to the
	// second level) and only the uneconomical anchor remains pending.
	err = wait.NoError(func() error {
		if !maps.Equal(recoveredOps, expectedOps) ||
			len(ht.GetRawMempool()) > 0 {

			// Wait for Dave to catch up before checking his
			// sweeps. Otherwise a slow backend can mine past
			// the block budget while processing earlier blocks.
			block := ht.Miner().MineBlocks(1)[0]
			ht.WaitForBlockchainSyncTo(dave, block.BlockHash())
		}

		recordDaveSweeps()
		if !maps.Equal(recoveredOps, expectedOps) {
			return fmt.Errorf("dave recovered %d of %d breach "+
				"outputs", len(recoveredOps), len(expectedOps))
		}

		pending := dave.RPC.PendingChannels()
		open := dave.RPC.ListChannels(&lnrpc.ListChannelsRequest{})
		if len(pending.WaitingCloseChannels) > 0 ||
			len(pending.PendingForceClosingChannels) > 0 ||
			len(open.Channels) > 0 {

			return errors.New("dave still has unresolved breach")
		}

		pendingSweeps := len(dave.RPC.PendingSweeps().PendingSweeps)
		if pendingSweeps > expectedPendingSweeps {
			return fmt.Errorf("dave still has %d pending sweeps",
				pendingSweeps)
		}

		return nil
	}, defaultTimeout)
	require.NoError(ht, err, "timeout waiting for breach resolution")

	// Dave should have no open channels and only the uneconomical anchor
	// left pending in his sweeper.
	ht.AssertNodeNumChannels(dave, 0)
	if lntest.CommitTypeHasAnchors(commitType) {
		ht.AssertNumPendingSweeps(dave, 1)
	}
}

// testRevokedCloseRetributionRemoteHodl tests that Dave properly responds to a
// channel breach made by the remote party, specifically in the case that the
// remote party breaches before settling extended HTLCs.
func testRevokedCloseRetributionRemoteHodl(ht *lntest.HarnessTest) {
	for _, commitType := range []lnrpc.CommitmentType{
		lnrpc.CommitmentType_SIMPLE_TAPROOT,
		lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL,
	} {
		testName := fmt.Sprintf("%v", commitType.String())
		ht.Run(testName, func(t *testing.T) {
			st := ht.Subtest(t)
			revokedCloseRetributionRemoteHodlCase(st, commitType)
		})
	}
}

// testRevokedCloseRetributionFeeBump verifies that a revoked to_local output
// offered to UtxoSweeper bumps its fee across unconfirmed blocks before and
// after a node restart while staying within DefaultBudgetConfig's
// DeadlineHTLCRatio budget.
func testRevokedCloseRetributionFeeBump(ht *lntest.HarnessTest) {
	const (
		chanAmt    = btcutil.Amount(1_000_000)
		pushAmt    = btcutil.Amount(200_000)
		paymentAmt = 50_000
		remoteCSV  = 10
	)

	commitType := lnrpc.CommitmentType_ANCHORS
	baseArgs := lntest.NodeArgsForCommitType(commitType)

	// Alice is the breached victim with a 10-block remote CSV delay so the
	// deadline fee curve advances noticeably on each unconfirmed block.
	aliceArgs := append(
		append([]string(nil), baseArgs...),
		"--nolisten", "--minbackoff=1h",
		fmt.Sprintf("--bitcoin.defaultremotedelay=%d", remoteCSV),
	)
	alice := ht.NewNode("Alice", aliceArgs)
	mallory := ht.NewNode("Mallory", baseArgs)

	ht.FundCoins(btcutil.SatoshiPerBitcoin, alice)
	ht.ConnectNodes(alice, mallory)

	chanPoint := ht.OpenChannel(
		alice, mallory, lntest.OpenChannelParams{
			Amt:            chanAmt,
			PushAmt:        pushAmt,
			CommitmentType: commitType,
		},
	)
	ht.AssertChannelLocalBalance(mallory, chanPoint, int64(pushAmt))

	// Snapshot Mallory's state while she holds pushAmt, then advance the
	// channel state so the snapshot becomes revoked.
	revokedStateNum := ht.QueryChannelByChanPoint(
		mallory, chanPoint,
	).NumUpdates
	ht.BackupDB(mallory)
	ht.EnsureConnected(alice, mallory)
	ht.AssertChannelExists(alice, chanPoint)

	alicePayReqs, _, _ := ht.CreatePayReqs(alice, paymentAmt, 1)
	ht.CompletePaymentRequests(mallory, alicePayReqs)
	ht.AssertChannelLocalBalance(
		mallory, chanPoint, int64(pushAmt)-paymentAmt,
	)

	// Restore Mallory's revoked state and broadcast the breach commitment.
	ht.RestartNodeAndRestoreDB(mallory)
	ht.AssertChannelCommitHeight(mallory, chanPoint, int(revokedStateNum))

	_, closeUpd := ht.CloseChannelAssertPending(mallory, chanPoint, true)
	pendingClose := closeUpd.GetClosePending()
	require.NotNil(ht, pendingClose)
	breachTxid, err := chainhash.NewHash(pendingClose.Txid)
	require.NoError(ht, err)

	block := ht.MineBlocksAndAssertNumTxes(1, 1)[0]
	ht.AssertTxInBlock(block, *breachTxid)

	// Identify Alice's to_remote (~800k) and Mallory's revoked to_local
	// (200k).
	breachTx := ht.GetRawTransaction(*breachTxid).MsgTx()
	toRemoteOp, toLocalOp := breachOutpoints(ht, breachTx, *breachTxid)
	revokedValue := btcutil.Amount(breachTx.TxOut[toLocalOp.Index].Value)
	maxBudget := revokedValue.MulF64(
		contractcourt.DefaultBudgetConfig().DeadlineHTLCRatio,
	)

	// Wait for the initial immediate justice sweep of toLocalOp.
	tx0 := ht.AssertOutpointInMempool(toLocalOp)
	fee0 := ht.CalculateTxFee(tx0)
	require.Greater(ht, fee0, btcutil.Amount(0))
	require.LessOrEqual(ht, fee0, maxBudget)

	waitReplacement := func(prevTxid chainhash.Hash,
		prevFee btcutil.Amount) (*wire.MsgTx, btcutil.Amount) {

		var (
			nextTx  *wire.MsgTx
			nextFee btcutil.Amount
		)
		err := wait.NoError(func() error {
			tx := ht.AssertOutpointInMempool(toLocalOp)
			if tx.TxHash() == prevTxid {
				return errors.New("waiting for RBF replacement")
			}

			fee := ht.CalculateTxFee(tx)
			if fee <= prevFee {
				return fmt.Errorf("expected fee > %v, got %v",
					prevFee, fee)
			}

			nextTx = tx
			nextFee = fee

			return nil
		}, defaultTimeout)
		require.NoError(ht, err)
		require.LessOrEqual(ht, nextFee, maxBudget)

		return nextTx, nextFee
	}

	// Mine an empty block without confirming tx0 and assert UtxoSweeper
	// fee-bumps the revoked to_local sweep within budget.
	ht.MineEmptyBlocks(1)
	tx1, fee1 := waitReplacement(tx0.TxHash(), fee0)

	// Restart Alice mid-bumping, mine empty block(s), and assert she
	// resumes RBF fee progression within the same budget cap.
	ht.RestartNode(alice)
	ht.AssertNumPendingSweeps(alice, 3)
	if ht.IsNeutrinoBackend() {
		// Neutrino has no mempool to inspect tx1's fee rate across
		// restart, so the restarted linear fee curve starts from the
		// initial estimate and needs an extra block to overtake tx1.
		ht.MineEmptyBlocks(2)
	} else {
		ht.MineEmptyBlocks(1)
	}
	tx2, _ := waitReplacement(tx1.TxHash(), fee1)

	// Confirm the bumped justice sweep and Alice's separate to_remote
	// sweep, then verify the breached channel is fully closed.
	ht.AssertOutpointInMempool(toRemoteOp)
	block = ht.MineBlocksAndAssertNumTxes(1, 2)[0]
	ht.AssertTxInBlock(block, tx2.TxHash())

	ht.AssertNodeNumChannels(alice, 0)
	ht.AssertNumPendingForceClose(alice, 0)
	ht.AssertNumPendingSweeps(alice, 1)
}

// breachOutpoints returns the largest and second-largest outpoints on a breach
// commitment transaction so callers can identify the two commitment outputs
// independently of anchor or HTLC ordering.
func breachOutpoints(ht *lntest.HarnessTest, tx *wire.MsgTx,
	txid chainhash.Hash) (wire.OutPoint, wire.OutPoint) {

	require.GreaterOrEqual(ht, len(tx.TxOut), 2)

	var first, second int
	if tx.TxOut[1].Value > tx.TxOut[0].Value {
		first, second = 1, 0
	}
	for i := 2; i < len(tx.TxOut); i++ {
		switch {
		case tx.TxOut[i].Value > tx.TxOut[first].Value:
			first, second = i, first
		case tx.TxOut[i].Value > tx.TxOut[second].Value:
			second = i
		}
	}

	return wire.OutPoint{Hash: txid, Index: uint32(first)},
		wire.OutPoint{Hash: txid, Index: uint32(second)}
}

// findOutpointSpenderInBlock returns the txid of the transaction in block that
// spends target, if present.
func findOutpointSpenderInBlock(block *wire.MsgBlock,
	target wire.OutPoint) (chainhash.Hash, bool) {

	for _, tx := range block.Transactions {
		for _, txIn := range tx.TxIn {
			if txIn.PreviousOutPoint == target {
				return tx.TxHash(), true
			}
		}
	}

	return chainhash.Hash{}, false
}

// confirmSeparateBreachSweeps mines a block confirming a sweep of toLocalOp
// and ensures toRemoteOp is confirmed in a distinct transaction, whether
// UtxoSweeper published toRemoteOp before the first mined block or on its
// epoch. It returns the number of blocks mined.
func confirmSeparateBreachSweeps(ht *lntest.HarnessTest,
	toLocalOp, toRemoteOp wire.OutPoint) int {

	block := ht.Miner().MineBlocks(1)[0]
	localTxid, localConfirmed := findOutpointSpenderInBlock(
		block, toLocalOp,
	)
	require.True(ht, localConfirmed, "expected block to spend to_local")

	if remoteTxid, ok := findOutpointSpenderInBlock(
		block, toRemoteOp,
	); ok {
		require.NotEqual(ht, localTxid, remoteTxid)

		return 1
	}

	remoteSweepTx := ht.AssertOutpointInMempool(toRemoteOp)
	require.NotEqual(ht, localTxid, remoteSweepTx.TxHash())
	block = ht.MineBlocksAndAssertNumTxes(1, 1)[0]
	ht.AssertTxInBlock(block, remoteSweepTx.TxHash())

	return 2
}
