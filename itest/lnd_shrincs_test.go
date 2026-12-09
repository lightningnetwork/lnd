package itest

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

// shrincsTestCases are the end to end tests of channels with SHRINCS funding
// keys: channels whose funding output and commitment outputs are P2MR outputs
// that only SHRINCS signatures spend.
var shrincsTestCases = []*lntest.TestCase{
	{
		Name:     "normal operation",
		TestFunc: testShrincsNormalOperation,
	},
	{
		Name:     "open rejected",
		TestFunc: testShrincsOpenRejected,
	},
	{
		Name:     "wallet addresses",
		TestFunc: testShrincsWalletAddresses,
	},
	{
		Name:     "coop close with htlcs",
		TestFunc: testShrincsCoopCloseWithHtlcs,
	},
	{
		Name:     "coop close with htlcs restart",
		TestFunc: testShrincsCoopCloseWithHtlcsRestart,
	},
	{
		Name:     "force close",
		TestFunc: testShrincsForceClose,
	},
	{
		Name:     "force close with htlcs",
		TestFunc: testShrincsForceCloseWithHtlcs,
	},
	{
		Name:     "force close with htlcs restart",
		TestFunc: testShrincsForceCloseWithHtlcsRestart,
	},
	{
		Name:     "local claim outgoing htlc",
		TestFunc: testShrincsLocalClaimOutgoingHTLC,
	},
	{
		Name:     "receiver preimage claim",
		TestFunc: testShrincsReceiverPreimageClaim,
	},
	{
		Name:     "local force close before timeout",
		TestFunc: testShrincsLocalForceCloseBeforeTimeout,
	},
	{
		Name:     "remote force close before timeout",
		TestFunc: testShrincsRemoteForceCloseBeforeTimeout,
	},
	{
		Name:     "local claim incoming htlc",
		TestFunc: testShrincsLocalClaimIncomingHTLC,
	},
	{
		Name:     "local preimage claim",
		TestFunc: testShrincsLocalPreimageClaim,
	},
	{
		Name:     "htlc aggregation",
		TestFunc: testShrincsHtlcAggregation,
	},
	{
		Name:     "revoked close retribution",
		TestFunc: testShrincsRevokedCloseRetribution,
	},
	{
		Name:     "revoked close retribution zero value remote",
		TestFunc: testShrincsRevokedCloseRetributionZeroValueRemote,
	},
	{
		Name:     "revoked close retribution remote hodl",
		TestFunc: testShrincsRevokedCloseRetributionRemoteHodl,
	},
	{
		Name:     "bump force close fee",
		TestFunc: testShrincsBumpForceCloseFee,
	},
	{
		Name:     "commit sweep fee bump",
		TestFunc: testShrincsCommitSweepFeeBump,
	},
	{
		Name:     "key reserve close",
		TestFunc: testShrincsKeyReserveClose,
	},
	{
		Name:     "key exhaustion",
		TestFunc: testShrincsKeyExhaustion,
	},
	{
		Name:     "restore from seed and backup",
		TestFunc: testShrincsRestore,
	},
}

const (
	// shrincsItestTreeDepth is the depth of the stateful tree of the
	// SHRINCS funding keys that node.CfgShrincs asks for.
	shrincsItestTreeDepth = 10

	// shrincsControlBlockSize is the size of the control block of a leaf
	// in a tree of two leaves: the control byte and one sibling hash.
	shrincsControlBlockSize = 33

	// shrincsControlByte is the control byte of a 0xc2 leaf of a P2MR
	// output.
	shrincsControlByte = 0xc3

	// shrincsSweepWait is how long a sweep gets to show up in the mempool
	// after a block, before the next block is mined.
	shrincsSweepWait = 5 * time.Second
)

// shrincsChanParams are the parameters to open a channel with SHRINCS funding
// keys with.
func shrincsChanParams(amt, pushAmt btcutil.Amount) lntest.OpenChannelParams {
	return lntest.OpenChannelParams{
		Amt:            amt,
		PushAmt:        pushAmt,
		CommitmentType: lnrpc.CommitmentType_SHRINCS,
		Private:        true,
	}
}

// shrincsSigSize is the size of a stateful signature of a SHRINCS key with a
// tree of the given depth, as it's found in a witness: with its sighash byte.
func shrincsSigSize(treeDepth int) int {
	return input.ShrincsStatefulSigSize(uint8(treeDepth)) + 1
}

// shrincsSpend is an input that spends a P2MR output through a leaf with
// SHRINCS keys.
type shrincsSpend struct {
	// keys are the SHRINCS keys of the leaf, in the order of the script.
	keys [][]byte

	// sigs are the signatures of the keys, in the same order, without
	// their sighash byte.
	sigs [][]byte

	// leaf is the leaf script.
	leaf []byte

	// extra are the witness items that are no signatures.
	extra [][]byte
}

// parseShrincsSpend parses the witness of an input that spends the given P2MR
// output through a leaf with SHRINCS keys. It asserts that the leaf is
// committed to by the output, and that every key of the leaf has a signature
// with SIGHASH_ALL.
func parseShrincsSpend(ht *lntest.HarnessTest, pkScript []byte,
	witness wire.TxWitness) *shrincsSpend {

	ht.Helper()

	require.True(ht, txscript.IsPayToMerkleRoot(pkScript),
		"output %x is not a P2MR output", pkScript)
	require.GreaterOrEqual(ht, len(witness), 3)

	leaf := witness[len(witness)-2]
	controlBlock := witness[len(witness)-1]
	require.Len(ht, controlBlock, shrincsControlBlockSize)
	require.EqualValues(ht, shrincsControlByte, controlBlock[0])

	ctrl, err := txscript.ParseP2MRControlBlock(controlBlock)
	require.NoError(ht, err)
	require.Equal(ht, pkScript[2:], ctrl.RootHash(leaf))

	spend := &shrincsSpend{leaf: leaf}

	// The keys of the leaf are its pushes of the SHRINCS flag byte and a
	// key.
	tokenizer := txscript.MakeScriptTokenizer(0, leaf)
	for tokenizer.Next() {
		data := tokenizer.Data()
		if len(data) == 1+shrincs.PublicKeySize && data[0] == 0x01 {
			spend.keys = append(spend.keys, data[1:])
		}
	}
	require.NoError(ht, tokenizer.Err())
	require.NotEmpty(ht, spend.keys)

	// The signatures come first on the stack, the one of the last key of
	// the script at the bottom.
	stack := witness[:len(witness)-2]
	require.GreaterOrEqual(ht, len(stack), len(spend.keys))
	for i := range spend.keys {
		sig := stack[len(spend.keys)-1-i]
		require.NotEmpty(ht, sig)
		require.EqualValues(ht, txscript.SigHashAll, sig[len(sig)-1])

		spend.sigs = append(spend.sigs, sig[:len(sig)-1])
	}
	spend.extra = stack[len(spend.keys):]

	return spend
}

// shrincsOneTimeKeys tracks the one-time keys that the SHRINCS signatures of
// a test were made with. A one-time key that signs two messages gives its
// secret away, which is the one thing a stateful signer must never do.
type shrincsOneTimeKeys struct {
	seen map[string][]byte
}

// newShrincsOneTimeKeys returns an empty tracker.
func newShrincsOneTimeKeys() *shrincsOneTimeKeys {
	return &shrincsOneTimeKeys{seen: make(map[string][]byte)}
}

// add records the signatures of a spend, and fails the test if a one-time key
// of one of its SHRINCS keys made another signature before.
func (s *shrincsOneTimeKeys) add(ht *lntest.HarnessTest, spend *shrincsSpend) {
	ht.Helper()

	for i, sig := range spend.sigs {
		height, index, ok := txscript.ShrincsStatefulLeaf(sig)
		if !ok {
			// A stateless signature has no one-time key of the
			// stateful tree.
			require.True(ht, txscript.IsStatelessShrincsSig(sig))
			continue
		}

		id := fmt.Sprintf("%x/%d/%d", spend.keys[i], height, index)
		if prev, ok := s.seen[id]; ok {
			require.Equalf(ht, prev, sig, "one-time key %v "+
				"signed twice", id)
		}
		s.seen[id] = sig
	}
}

// assertShrincsFundingSpend asserts that the given transaction spends the
// funding output of a channel with a stateful SHRINCS signature of both
// channel parties, and nothing else.
func assertShrincsFundingSpend(ht *lntest.HarnessTest, tx *wire.MsgTx,
	fundingOp wire.OutPoint, treeDepth int) *shrincsSpend {

	ht.Helper()

	fundingTx := ht.GetRawTransaction(fundingOp.Hash).MsgTx()
	fundingOutput := fundingTx.TxOut[fundingOp.Index]

	require.Len(ht, tx.TxIn, 1)
	require.Equal(ht, fundingOp, tx.TxIn[0].PreviousOutPoint)

	spend := parseShrincsSpend(
		ht, fundingOutput.PkScript, tx.TxIn[0].Witness,
	)
	require.Len(ht, spend.leaf, input.ShrincsFundingLeafScriptSize)
	require.Len(ht, spend.keys, 2)
	require.NotEqual(ht, spend.keys[0], spend.keys[1])
	require.Empty(ht, spend.extra)

	for _, sig := range spend.sigs {
		require.Len(ht, sig, shrincsSigSize(treeDepth)-1)
	}

	return spend
}

// shrincsCommitOutputs are the outputs of a commitment transaction of a
// channel with SHRINCS funding keys.
type shrincsCommitOutputs struct {
	// commitTx is the commitment transaction.
	commitTx *wire.MsgTx

	// toLocal is the delayed output of the party that published the
	// commitment.
	toLocal wire.OutPoint

	// toRemote is the output of the other party.
	toRemote wire.OutPoint
}

// pkScript returns the script of the given output of the commitment.
func (s *shrincsCommitOutputs) pkScript(op wire.OutPoint) []byte {
	return s.commitTx.TxOut[op.Index].PkScript
}

// assertShrincsCommitTx asserts that a commitment transaction without HTLCs
// has two anchors and two P2MR outputs, and returns the P2MR outputs: the one
// with the given value is the one of the party that published the commitment.
func assertShrincsCommitTx(ht *lntest.HarnessTest, commitTx *wire.MsgTx,
	toLocalValue, toRemoteValue int64) *shrincsCommitOutputs {

	ht.Helper()

	require.NotEqual(ht, toLocalValue, toRemoteValue)
	require.Len(ht, commitTx.TxOut, 4)

	var (
		commitTxid = commitTx.TxHash()
		outputs    = &shrincsCommitOutputs{commitTx: commitTx}
		numAnchors int
		numP2MR    int
	)
	for i, txOut := range commitTx.TxOut {
		op := wire.OutPoint{Hash: commitTxid, Index: uint32(i)}

		switch {
		case txOut.Value == int64(anchorSize):
			require.True(
				ht, txscript.IsPayToWitnessScriptHash(
					txOut.PkScript,
				),
			)
			numAnchors++

		case txOut.Value == toLocalValue:
			require.True(
				ht, txscript.IsPayToMerkleRoot(txOut.PkScript),
			)
			outputs.toLocal = op
			numP2MR++

		case txOut.Value == toRemoteValue:
			require.True(
				ht, txscript.IsPayToMerkleRoot(txOut.PkScript),
			)
			outputs.toRemote = op
			numP2MR++

		default:
			require.Failf(ht, "unknown output", "output %d of %v "+
				"has value %d", i, commitTxid, txOut.Value)
		}
	}
	require.Equal(ht, 2, numAnchors)
	require.Equal(ht, 2, numP2MR)

	return outputs
}

// shrincsCommitSpendType is the leaf that a commitment output is spent with.
type shrincsCommitSpendType uint8

const (
	// shrincsSpendDelay is the spend of the delayed output by its owner.
	shrincsSpendDelay shrincsCommitSpendType = iota

	// shrincsSpendRemote is the spend of the output of the party that
	// didn't publish the commitment.
	shrincsSpendRemote

	// shrincsSpendRevoke is the spend of the delayed output of a revoked
	// commitment by the other party.
	shrincsSpendRevoke
)

// findSpendingInput returns the index of the input of the transaction that
// spends the given outpoint.
func findSpendingInput(ht *lntest.HarnessTest, tx *wire.MsgTx,
	op wire.OutPoint) int {

	ht.Helper()

	for i, txIn := range tx.TxIn {
		if txIn.PreviousOutPoint == op {
			return i
		}
	}

	require.Failf(ht, "outpoint not spent", "tx %v doesn't spend %v",
		tx.TxHash(), op)

	return 0
}

// assertShrincsCommitSpend asserts that the given transaction spends a
// commitment output through the expected leaf, with a single stateful
// signature of a SHRINCS commitment key.
func assertShrincsCommitSpend(ht *lntest.HarnessTest, tx *wire.MsgTx,
	op wire.OutPoint, pkScript []byte,
	spendType shrincsCommitSpendType) *shrincsSpend {

	ht.Helper()

	txIn := tx.TxIn[findSpendingInput(ht, tx, op)]
	spend := parseShrincsSpend(ht, pkScript, txIn.Witness)

	require.Len(ht, spend.keys, 1)
	require.Len(ht, spend.sigs[0], input.ShrincsCommitSigSize-1)

	switch spendType {
	case shrincsSpendDelay:
		// The size of the leaf depends on the size of its delay.
		require.LessOrEqual(
			ht, len(spend.leaf), input.ShrincsToLocalScriptSize,
		)
		require.False(ht, input.IsShrincsCommitRemoteLeaf(spend.leaf))
		require.Empty(ht, spend.extra)
		require.EqualValues(ht, node.DefaultCSV, txIn.Sequence)

	case shrincsSpendRemote:
		require.Len(ht, spend.leaf, input.ShrincsToRemoteScriptSize)
		require.True(ht, input.IsShrincsCommitRemoteLeaf(spend.leaf))
		require.Empty(ht, spend.extra)
		require.EqualValues(ht, 1, txIn.Sequence)

	case shrincsSpendRevoke:
		require.Len(
			ht, spend.leaf, input.ShrincsToLocalRevokeScriptSize,
		)

		// The revocation leaf takes the per-commitment secret of the
		// revoked commitment, which the leaf commits to by its hash.
		require.Len(ht, spend.extra, 1)
		require.Len(ht, spend.extra[0], 32)
		revHash := input.ShrincsRevocationHash(spend.extra[0])
		require.Contains(ht, string(spend.leaf), string(revHash[:]))
	}

	return spend
}

// assertShrincsJusticeTx asserts that the justice transaction of a breached
// channel with SHRINCS funding keys takes the commitment outputs of the
// revoked commitment with the SHRINCS commitment key of the breached party:
// its own output, and the delayed output of the cheater through the
// revocation leaf.
func assertShrincsJusticeTx(ht *lntest.HarnessTest, justiceTx *wire.MsgTx,
	breachTxid chainhash.Hash, numCommitOutputs int) {

	ht.Helper()

	breachTx := ht.GetRawTransaction(breachTxid).MsgTx()

	var (
		oneTimeKeys = newShrincsOneTimeKeys()
		numRevoked  int
		numRemote   int
		commitKeys  = make(map[string]struct{})
	)
	for _, txIn := range justiceTx.TxIn {
		op := txIn.PreviousOutPoint
		if op.Hash != breachTxid {
			continue
		}

		// The HTLC outputs of the commitment are no P2MR outputs.
		pkScript := breachTx.TxOut[op.Index].PkScript
		if !txscript.IsPayToMerkleRoot(pkScript) {
			continue
		}

		spend := parseShrincsSpend(ht, pkScript, txIn.Witness)
		spendType := shrincsSpendRevoke
		if input.IsShrincsCommitRemoteLeaf(spend.leaf) {
			spendType = shrincsSpendRemote
			numRemote++
		} else {
			numRevoked++
		}

		spend = assertShrincsCommitSpend(
			ht, justiceTx, op, pkScript, spendType,
		)
		oneTimeKeys.add(ht, spend)
		commitKeys[string(spend.keys[0])] = struct{}{}
	}

	// The revoked output is always taken. The own output is there unless
	// the breached party had no balance in the revoked state.
	require.Equal(ht, 1, numRevoked)
	require.Equal(ht, numCommitOutputs-1, numRemote)

	// Both are signed with the one commitment key of the breached party,
	// and with another one-time key each.
	require.Len(ht, commitKeys, 1)
	require.Len(ht, oneTimeKeys.seen, numCommitOutputs)
}

// assertShrincsOutputs asserts that every output of a transaction is a P2MR
// output: the wallet of a node with SHRINCS channels pays its own funds to
// P2MR addresses.
func assertShrincsOutputs(ht *lntest.HarnessTest, tx *wire.MsgTx) {
	ht.Helper()

	require.NotEmpty(ht, tx.TxOut)
	for i, txOut := range tx.TxOut {
		require.Truef(ht, txscript.IsPayToMerkleRoot(txOut.PkScript),
			"output %d of %v is no P2MR output: %x", i,
			tx.TxHash(), txOut.PkScript)
	}
}

// assertShrincsWalletSpends asserts that every input of a transaction spends
// a P2MR output of a wallet, with a single stateful signature of the SHRINCS
// key of its address. It returns the spends.
func assertShrincsWalletSpends(ht *lntest.HarnessTest,
	tx *wire.MsgTx) []*shrincsSpend {

	ht.Helper()

	spends := make([]*shrincsSpend, 0, len(tx.TxIn))
	for _, txIn := range tx.TxIn {
		op := txIn.PreviousOutPoint
		prevTx := ht.GetRawTransaction(op.Hash).MsgTx()

		spend := parseShrincsSpend(
			ht, prevTx.TxOut[op.Index].PkScript, txIn.Witness,
		)
		require.Len(ht, spend.keys, 1)
		require.Len(ht, spend.sigs[0], input.ShrincsWalletSigSize-1)
		require.Len(ht, spend.leaf, input.ShrincsWalletScriptSize)
		require.Empty(ht, spend.extra)
		require.EqualValues(
			ht, input.ShrincsWalletWitnessSize,
			txIn.Witness.SerializeSize(),
		)

		spends = append(spends, spend)
	}

	return spends
}

// testShrincsWalletAddresses checks that the on-chain funds of a node with
// SHRINCS channels can stay in P2MR outputs all the way: the node is funded
// through a P2MR address, opens a channel from those coins with P2MR change,
// gets its funds back in P2MR outputs from a cooperative close and from the
// sweeps of a force close, spends such outputs again for another channel, and
// finally sends everything out of the wallet.
func testShrincsWalletAddresses(ht *lntest.HarnessTest) {
	const (
		fundAmt  = btcutil.Amount(5_000_000)
		chanAmt  = btcutil.Amount(1_000_000)
		pushAmt  = btcutil.Amount(300_000)
		chan2Amt = btcutil.Amount(200_000)
	)

	// Alice commits to the address that a cooperative close pays her to
	// when a channel opens. Bob picks his when the channel closes.
	aliceCfg := append(
		[]string{"--enable-upfront-shutdown"}, node.CfgShrincs...,
	)
	alice := ht.NewNode("Alice", aliceCfg)
	bob := ht.NewNode("Bob", node.CfgShrincs)
	ht.ConnectNodes(alice, bob)
	oneTimeKeys := newShrincsOneTimeKeys()

	// upfrontShutdownScript returns the output script that Alice committed
	// to for the cooperative close of a channel, which must be the one of
	// a P2MR address.
	upfrontShutdownScript := func(chanPoint *lnrpc.ChannelPoint) []byte {
		ht.Helper()

		channel := ht.QueryChannelByChanPoint(alice, chanPoint)
		require.NotEmpty(ht, channel.CloseAddress)

		addr := ht.DecodeAddress(channel.CloseAddress)
		require.IsType(ht, &address.AddressP2MR{}, addr)

		return ht.PayToAddrScript(addr)
	}

	// walletUtxos returns the outputs of the wallet of a node, all of
	// which must be P2MR outputs.
	walletUtxos := func(hn *node.HarnessNode) []*lnrpc.Utxo {
		ht.Helper()

		resp := hn.RPC.ListUnspent(&walletrpc.ListUnspentRequest{
			UnconfirmedOnly: false,
			MaxConfs:        math.MaxInt32,
		})
		for _, utxo := range resp.Utxos {
			require.Equal(
				ht, lnrpc.AddressType_SHRINCS_MERKLE_ROOT,
				utxo.AddressType,
			)
			pkScript, err := hex.DecodeString(utxo.PkScript)
			require.NoError(ht, err)
			require.True(ht, txscript.IsPayToMerkleRoot(pkScript))
		}

		return resp.Utxos
	}

	// Alice only ever gets coins in a P2MR output.
	ht.FundCoinsP2MR(fundAmt, alice)
	require.Len(ht, walletUtxos(alice), 1)

	// She opens a channel from it. The funding transaction spends her
	// output with a SHRINCS signature, and both the funding output and
	// her change are P2MR outputs.
	chanPoint := ht.OpenChannel(
		alice, bob, shrincsChanParams(chanAmt, pushAmt),
	)
	fundingOp := ht.OutPointFromChannelPoint(chanPoint)
	fundingTx := ht.GetRawTransaction(fundingOp.Hash).MsgTx()
	require.Len(ht, fundingTx.TxIn, 1)
	for _, spend := range assertShrincsWalletSpends(ht, fundingTx) {
		oneTimeKeys.add(ht, spend)
	}
	require.Len(ht, fundingTx.TxOut, 2)
	assertShrincsOutputs(ht, fundingTx)
	require.Len(ht, walletUtxos(alice), 1)
	aliceCloseScript := upfrontShutdownScript(chanPoint)

	shrincsPayBothWays(ht, alice, bob, 2)

	// A cooperative close pays both parties to P2MR addresses: Alice to
	// the one she committed to as the funder of the channel.
	closeTxid := ht.CloseChannel(alice, chanPoint)
	closeTx := ht.GetRawTransaction(closeTxid).MsgTx()
	oneTimeKeys.add(ht, assertShrincsFundingSpend(
		ht, closeTx, fundingOp, shrincsItestTreeDepth,
	))
	require.Len(ht, closeTx.TxOut, 2)
	assertShrincsOutputs(ht, closeTx)
	require.Contains(ht, [][]byte{
		closeTx.TxOut[0].PkScript, closeTx.TxOut[1].PkScript,
	}, aliceCloseScript)

	// Bob has nothing but his output of the close. He can spend it: he
	// opens a channel to Alice with it.
	require.Len(ht, walletUtxos(bob), 1)
	chanPoint2 := ht.OpenChannel(
		bob, alice, shrincsChanParams(chan2Amt, chan2Amt/2),
	)
	fundingOp2 := ht.OutPointFromChannelPoint(chanPoint2)
	fundingTx2 := ht.GetRawTransaction(fundingOp2.Hash).MsgTx()
	require.Len(ht, fundingTx2.TxIn, 1)
	require.Equal(ht, closeTxid, fundingTx2.TxIn[0].PreviousOutPoint.Hash)
	for _, spend := range assertShrincsWalletSpends(ht, fundingTx2) {
		oneTimeKeys.add(ht, spend)
	}
	assertShrincsOutputs(ht, fundingTx2)

	// As the fundee of this channel, Alice committed to a P2MR address
	// as well.
	upfrontShutdownScript(chanPoint2)

	// Bob force closes that channel. Both parties sweep their outputs of
	// the commitment to P2MR addresses.
	channel := ht.QueryChannelByChanPoint(bob, chanPoint2)
	_, closeUpdate := ht.CloseChannelAssertPending(bob, chanPoint2, true)
	commitTxid, err := chainhash.NewHash(closeUpdate.GetClosePending().Txid)
	require.NoError(ht, err)
	commitTx := ht.AssertTxInMempool(*commitTxid)
	outputs := assertShrincsCommitTx(
		ht, commitTx, channel.LocalBalance, channel.RemoteBalance,
	)
	ht.MineBlocksAndAssertNumTxes(1, 1)

	forceClose := &shrincsForceClose{
		closer:        bob,
		other:         alice,
		outputs:       outputs,
		toLocalValue:  channel.LocalBalance,
		toRemoteValue: channel.RemoteBalance,
		oneTimeKeys:   oneTimeKeys,
	}
	forceClose.sweepToRemote(ht)
	forceClose.waitToLocalSweep(ht)
	ht.MineBlocksAndAssertNumTxes(1, 1)
	ht.AssertNumPendingForceClose(bob, 0)

	// All of that left both wallets with P2MR outputs only.
	aliceUtxos := walletUtxos(alice)
	require.NotEmpty(ht, aliceUtxos)
	require.NotEmpty(ht, walletUtxos(bob))

	// Alice sends everything out of her wallet: every output she has is
	// spent with the SHRINCS key of its address.
	minerAddr := ht.NewMinerAddress()
	alice.RPC.SendCoins(&lnrpc.SendCoinsRequest{
		Addr:       minerAddr.String(),
		SendAll:    true,
		TargetConf: 6,
	})
	sweepAllTx := ht.GetNumTxsFromMempool(1)[0]
	require.Len(ht, sweepAllTx.TxIn, len(aliceUtxos))
	for _, spend := range assertShrincsWalletSpends(ht, sweepAllTx) {
		oneTimeKeys.add(ht, spend)
	}
	ht.MineBlocksAndAssertNumTxes(1, 1)

	require.Empty(ht, walletUtxos(alice))
	require.Zero(ht, alice.RPC.WalletBalance().TotalBalance)
}

// findSpendInMempool returns the transaction in the mempool that spends the
// given outpoint, if there is one.
func findSpendInMempool(ht *lntest.HarnessTest,
	op wire.OutPoint) (*wire.MsgTx, error) {

	for _, txid := range ht.GetRawMempool() {
		tx := ht.GetRawTransaction(txid).MsgTx()
		for _, txIn := range tx.TxIn {
			if txIn.PreviousOutPoint == op {
				return tx, nil
			}
		}
	}

	return nil, fmt.Errorf("no spend of %v in the mempool", op)
}

// mineUntilSpendInMempool mines empty blocks until a transaction that spends
// the given outpoint shows up in the mempool, and returns that transaction.
func mineUntilSpendInMempool(ht *lntest.HarnessTest, op wire.OutPoint,
	maxBlocks int) *wire.MsgTx {

	ht.Helper()

	for i := 0; ; i++ {
		var spendTx *wire.MsgTx
		err := wait.NoError(func() error {
			tx, err := findSpendInMempool(ht, op)
			spendTx = tx

			return err
		}, shrincsSweepWait)
		if err == nil {
			return spendTx
		}

		require.Lessf(ht, i, maxBlocks, "no spend of %v after %d "+
			"blocks", op, maxBlocks)

		ht.MineEmptyBlocks(1)
	}
}

// assertShrincsPendingSweep asserts that the node has offered the given
// outpoint to its sweeper with the expected witness type.
func assertShrincsPendingSweep(ht *lntest.HarnessTest, hn *node.HarnessNode,
	op wire.OutPoint, witnessType walletrpc.WitnessType) {

	ht.Helper()

	err := wait.NoError(func() error {
		for _, sweep := range hn.RPC.PendingSweeps().PendingSweeps {
			if sweep.Outpoint.TxidStr != op.Hash.String() ||
				sweep.Outpoint.OutputIndex != op.Index {

				continue
			}

			if sweep.WitnessType != witnessType {
				return fmt.Errorf("sweep of %v has witness "+
					"type %v, want %v", op,
					sweep.WitnessType, witnessType)
			}

			return nil
		}

		return fmt.Errorf("%v has no pending sweep of %v", hn.Name(),
			op)
	}, wait.DefaultTimeout)
	require.NoError(ht, err)
}

// assertWalletBalanceAtLeast asserts that the confirmed wallet balance of the
// node reaches the given amount.
func assertWalletBalanceAtLeast(ht *lntest.HarnessTest, hn *node.HarnessNode,
	minBalance int64) {

	ht.Helper()

	err := wait.NoError(func() error {
		balance := hn.RPC.WalletBalance().ConfirmedBalance
		if balance < minBalance {
			return fmt.Errorf("%v has a balance of %d, want at "+
				"least %d", hn.Name(), balance, minBalance)
		}

		return nil
	}, wait.DefaultTimeout)
	require.NoError(ht, err)
}

// shrincsPayBothWays sends payments over the channel in both directions, which
// moves both commitments a couple of states ahead.
func shrincsPayBothWays(ht *lntest.HarnessTest, alice, bob *node.HarnessNode,
	numPayments int) {

	const paymentAmt = 20_000

	payReqs, _, _ := ht.CreatePayReqs(bob, paymentAmt, numPayments)
	ht.CompletePaymentRequests(alice, payReqs)

	payReqs, _, _ = ht.CreatePayReqs(alice, paymentAmt/2, numPayments)
	ht.CompletePaymentRequests(bob, payReqs)
}

// testShrincsNormalOperation runs a channel with SHRINCS funding keys through
// its normal life: it's opened, used in both directions, survives a restart
// of both nodes, and is closed cooperatively. The funding output must be a
// P2MR output that is spent with the SHRINCS signatures of both parties.
func testShrincsNormalOperation(ht *lntest.HarnessTest) {
	const (
		chanAmt = btcutil.Amount(1_000_000)
		pushAmt = btcutil.Amount(300_000)
	)

	alice := ht.NewNodeWithCoins("Alice", node.CfgShrincs)
	bob := ht.NewNode("Bob", node.CfgShrincs)
	ht.ConnectNodes(alice, bob)

	chanPoint := ht.OpenChannel(
		alice, bob, shrincsChanParams(chanAmt, pushAmt),
	)

	// The funding output is a P2MR output: a witness program of version 2
	// that holds nothing but the root of a script tree.
	fundingOp := ht.OutPointFromChannelPoint(chanPoint)
	fundingTx := ht.GetRawTransaction(fundingOp.Hash).MsgTx()
	fundingOutput := fundingTx.TxOut[fundingOp.Index]
	require.True(ht, txscript.IsPayToMerkleRoot(fundingOutput.PkScript))
	require.EqualValues(ht, chanAmt, fundingOutput.Value)

	// Both nodes know the channel as a private channel of the new type.
	for _, hn := range []*node.HarnessNode{alice, bob} {
		channel := ht.QueryChannelByChanPoint(hn, chanPoint)
		require.Equal(
			ht, lnrpc.CommitmentType_SHRINCS,
			channel.CommitmentType,
		)
		require.True(ht, channel.Private)
	}

	// Payments flow in both directions.
	shrincsPayBothWays(ht, alice, bob, 3)
	ht.AssertChannelLocalBalance(bob, chanPoint, int64(pushAmt)+30_000)

	// Both nodes restart. The state of their SHRINCS keys is on disk, so
	// the channel goes on from where it was.
	ht.RestartNode(alice)
	ht.RestartNode(bob)
	ht.EnsureConnected(alice, bob)
	ht.AssertChannelActive(alice, chanPoint)
	ht.AssertChannelActive(bob, chanPoint)

	shrincsPayBothWays(ht, alice, bob, 3)
	bobChan := ht.AssertChannelLocalBalance(
		bob, chanPoint, int64(pushAmt)+60_000,
	)
	require.NotZero(ht, bobChan.NumUpdates)

	// The fundee closes the channel cooperatively. The closing
	// transaction spends the funding output through its SHRINCS leaf,
	// with a signature of each party.
	closeTxid := ht.CloseChannel(bob, chanPoint)
	closeTx := ht.GetRawTransaction(closeTxid).MsgTx()
	assertShrincsFundingSpend(
		ht, closeTx, fundingOp, shrincsItestTreeDepth,
	)

	// The funds are back in the wallets of both nodes, in P2MR outputs
	// again: nothing of the channel ever sat behind an elliptic curve
	// key.
	require.Len(ht, closeTx.TxOut, 2)
	for _, txOut := range closeTx.TxOut {
		require.True(ht, txscript.IsPayToMerkleRoot(txOut.PkScript))
	}

	ht.AssertNodeNumChannels(alice, 0)
	ht.AssertNodeNumChannels(bob, 0)
	assertWalletBalanceAtLeast(ht, bob, int64(pushAmt))
}

// testShrincsOpenRejected checks the ways in which a channel with SHRINCS
// funding keys can't be opened: as a public channel, with a peer that doesn't
// know the channel type, and by a node that didn't turn the channel type on.
func testShrincsOpenRejected(ht *lntest.HarnessTest) {
	const chanAmt = btcutil.Amount(1_000_000)

	alice := ht.NewNodeWithCoins("Alice", node.CfgShrincs)
	bob := ht.NewNodeWithCoins("Bob", nil)
	ht.ConnectNodes(alice, bob)

	// The gossip protocol can't announce a P2MR funding output, so a
	// public channel is refused.
	params := shrincsChanParams(chanAmt, 0)
	params.Private = false
	ht.OpenChannelAssertErr(
		alice, bob, params, errors.New("channels with shrincs "+
			"funding keys must be private"),
	)

	// Bob doesn't signal the feature bit of the channel type.
	unsupported := errors.New("requested channel type not supported")
	ht.OpenChannelAssertErr(
		alice, bob, shrincsChanParams(chanAmt, 0), unsupported,
	)

	// And Bob can't open such a channel himself.
	ht.OpenChannelAssertErr(
		bob, alice, shrincsChanParams(chanAmt, 0), unsupported,
	)

	// Nothing of that left a channel behind.
	ht.AssertNodeNumChannels(alice, 0)
	ht.AssertNodeNumChannels(bob, 0)
	require.Empty(ht, alice.RPC.PendingChannels().PendingOpenChannels)
}

// shrincsCoopCloseFlags is the config of the coop close with HTLCs tests for
// channels with SHRINCS funding keys.
func shrincsCoopCloseFlags() flagCombo {
	return flagCombo{
		testName:   "shrincs",
		flags:      node.CfgShrincs,
		commitType: lnrpc.CommitmentType_SHRINCS,
		private:    true,
	}
}

// testShrincsCoopCloseWithHtlcs runs `runCoopCloseWithHTLCsScenario` with a
// channel with SHRINCS funding keys: a cooperative close that is asked for
// while an HTLC is in flight happens once the HTLC is settled.
func testShrincsCoopCloseWithHtlcs(ht *lntest.HarnessTest) {
	testCase := shrincsCoopCloseFlags()

	alice := ht.NewNodeWithCoins("Alice", testCase.flags)
	bob := ht.NewNodeWithCoins("bob", testCase.flags)

	runCoopCloseWithHTLCsScenario(ht, alice, bob, testCase)
}

// testShrincsCoopCloseWithHtlcsRestart runs
// `runCoopCloseWithHTLCsWithRestartScenario` with a channel with SHRINCS
// funding keys.
func testShrincsCoopCloseWithHtlcsRestart(ht *lntest.HarnessTest) {
	testCase := shrincsCoopCloseFlags()

	alice := ht.NewNodeWithCoins("Alice", testCase.flags)
	bob := ht.NewNodeWithCoins("bob", testCase.flags)

	runCoopCloseWithHTLCsWithRestartScenario(ht, alice, bob, testCase)
}

// testShrincsForceClose force closes a channel with SHRINCS funding keys
// that has no HTLCs, once by its funder and once by its fundee. The
// commitment must spend the funding output with SHRINCS signatures only, its
// two balance outputs must be P2MR outputs, and both parties must sweep theirs
// with a signature of their SHRINCS commitment key.
func testShrincsForceClose(ht *lntest.HarnessTest) {
	for _, funderCloses := range []bool{true, false} {
		name := "fundee closes"
		if funderCloses {
			name = "funder closes"
		}

		ht.Run(name, func(t *testing.T) {
			st := ht.Subtest(t)
			runShrincsForceClose(st, funderCloses)
		})
	}
}

// shrincsForceClose is the state of a test after one party of a channel with
// SHRINCS funding keys has published its commitment.
type shrincsForceClose struct {
	// closer is the node that published its commitment, and other the
	// other node of the channel.
	closer, other *node.HarnessNode

	// outputs are the balance outputs of the commitment.
	outputs *shrincsCommitOutputs

	// toLocalValue and toRemoteValue are the values of those outputs.
	toLocalValue, toRemoteValue int64

	// oneTimeKeys has the signatures that were seen so far.
	oneTimeKeys *shrincsOneTimeKeys
}

// startShrincsForceClose opens a channel between two new nodes, moves its
// state ahead, lets one of the nodes force close it and confirms the
// commitment.
func startShrincsForceClose(ht *lntest.HarnessTest,
	funderCloses bool) *shrincsForceClose {

	const (
		chanAmt = btcutil.Amount(1_000_000)
		pushAmt = btcutil.Amount(300_000)
	)

	alice := ht.NewNodeWithCoins("Alice", node.CfgShrincs)
	bob := ht.NewNode("Bob", node.CfgShrincs)
	ht.ConnectNodes(alice, bob)

	chanPoint := ht.OpenChannel(
		alice, bob, shrincsChanParams(chanAmt, pushAmt),
	)
	fundingOp := ht.OutPointFromChannelPoint(chanPoint)

	// Move the channel a few states ahead, so the commitment that is
	// published is not the first one: its revocation hash went over the
	// wire in a revoke_and_ack.
	shrincsPayBothWays(ht, alice, bob, 2)

	closer, other := alice, bob
	if !funderCloses {
		closer, other = bob, alice
	}

	// The balances that the closer reports are the values of the two
	// balance outputs of its commitment.
	channel := ht.QueryChannelByChanPoint(closer, chanPoint)

	_, closeUpdate := ht.CloseChannelAssertPending(closer, chanPoint, true)
	commitTxid, err := chainhash.NewHash(closeUpdate.GetClosePending().Txid)
	require.NoError(ht, err)
	commitTx := ht.AssertTxInMempool(*commitTxid)

	// The commitment spends the funding output with the SHRINCS
	// signatures of both parties.
	oneTimeKeys := newShrincsOneTimeKeys()
	oneTimeKeys.add(ht, assertShrincsFundingSpend(
		ht, commitTx, fundingOp, shrincsItestTreeDepth,
	))

	// Its balance outputs are P2MR outputs.
	outputs := assertShrincsCommitTx(
		ht, commitTx, channel.LocalBalance, channel.RemoteBalance,
	)

	ht.MineBlocksAndAssertNumTxes(1, 1)

	return &shrincsForceClose{
		closer:        closer,
		other:         other,
		outputs:       outputs,
		toLocalValue:  channel.LocalBalance,
		toRemoteValue: channel.RemoteBalance,
		oneTimeKeys:   oneTimeKeys,
	}
}

// sweepToRemote waits for the sweep of the output of the party that didn't
// publish the commitment, checks it and confirms it.
func (s *shrincsForceClose) sweepToRemote(ht *lntest.HarnessTest) {
	balance := s.other.RPC.WalletBalance().ConfirmedBalance

	// The output has a delay of a single block, so it's swept right after
	// the commitment confirmed.
	toRemote := s.outputs.toRemote
	sweepTx := mineUntilSpendInMempool(ht, toRemote, 2)
	assertShrincsPendingSweep(
		ht, s.other, toRemote,
		walletrpc.WitnessType_SHRINCS_REMOTE_COMMIT_SPEND,
	)
	s.oneTimeKeys.add(ht, assertShrincsCommitSpend(
		ht, sweepTx, toRemote, s.outputs.pkScript(toRemote),
		shrincsSpendRemote,
	))
	assertShrincsOutputs(ht, sweepTx)

	ht.MineBlocksAndAssertNumTxes(1, 1)
	ht.AssertNumPendingForceClose(s.other, 0)

	// Most of the output arrives in the wallet: the rest is the fee of
	// the sweep.
	assertWalletBalanceAtLeast(ht, s.other, balance+s.toRemoteValue*3/4)
}

// waitToLocalSweep waits for the sweep of the delayed output of the party
// that published the commitment and checks it.
func (s *shrincsForceClose) waitToLocalSweep(ht *lntest.HarnessTest) (
	*wire.MsgTx, *shrincsSpend) {

	toLocal := s.outputs.toLocal
	sweepTx := mineUntilSpendInMempool(ht, toLocal, node.DefaultCSV+2)
	assertShrincsPendingSweep(
		ht, s.closer, toLocal,
		walletrpc.WitnessType_SHRINCS_LOCAL_COMMIT_SPEND,
	)
	spend := assertShrincsCommitSpend(
		ht, sweepTx, toLocal, s.outputs.pkScript(toLocal),
		shrincsSpendDelay,
	)
	s.oneTimeKeys.add(ht, spend)
	assertShrincsOutputs(ht, sweepTx)

	return sweepTx, spend
}

// runShrincsForceClose force closes a channel without HTLCs and follows the
// funds of both parties into their wallets.
func runShrincsForceClose(ht *lntest.HarnessTest, funderCloses bool) {
	s := startShrincsForceClose(ht, funderCloses)

	// The other party takes its output first.
	s.sweepToRemote(ht)

	// The closer has to wait for the delay of its output.
	balance := s.closer.RPC.WalletBalance().ConfirmedBalance
	s.waitToLocalSweep(ht)

	ht.MineBlocksAndAssertNumTxes(1, 1)
	ht.AssertNumPendingForceClose(s.closer, 0)
	assertWalletBalanceAtLeast(ht, s.closer, balance+s.toLocalValue*3/4)

	// The two parties signed with a commitment key each: the two sweeps
	// and the two signatures of the commitment came from four one-time
	// keys of four SHRINCS keys.
	require.Len(ht, s.oneTimeKeys.seen, 4)
}

// testShrincsCommitSweepFeeBump bumps the fee of the sweep of a delayed
// commitment output of a channel with SHRINCS funding keys. The replacement
// is another transaction, so it needs another signature, which must come from
// another one-time key of the SHRINCS commitment key.
func testShrincsCommitSweepFeeBump(ht *lntest.HarnessTest) {
	// The mempool of a neutrino node can't be queried.
	if ht.IsNeutrinoBackend() {
		ht.Skipf("skipping fee bump test for neutrino backend")
	}

	s := startShrincsForceClose(ht, true)

	// Bob takes his output first, which leaves the mempool to the sweep
	// of Alice.
	s.sweepToRemote(ht)

	sweepTx, spend := s.waitToLocalSweep(ht)
	sweepTxid := sweepTx.TxHash()
	feeRate := ht.CalculateTxFeeRate(sweepTx)

	toLocal := s.outputs.toLocal
	lnrpcOutpoint := &lnrpc.OutPoint{
		TxidBytes:   toLocal.Hash[:],
		OutputIndex: toLocal.Index,
	}

	// Ask for a higher fee rate a few times. Every replacement is signed
	// again.
	for i := 1; i <= 3; i++ {
		newFeeRate := feeRate * 2
		s.closer.RPC.BumpFee(&walletrpc.BumpFeeRequest{
			Outpoint:    lnrpcOutpoint,
			Immediate:   true,
			SatPerVbyte: uint64(newFeeRate.FeePerVByte()),
			Budget:      uint64(s.toLocalValue / 2),
		})

		// The old sweep is replaced.
		ht.AssertTxNotInMempool(sweepTxid)
		newSweepTx := ht.AssertOutpointInMempool(toLocal)
		require.NotEqual(ht, sweepTxid, newSweepTx.TxHash())

		newFeeRate = ht.CalculateTxFeeRate(newSweepTx)
		require.Greater(ht, newFeeRate, feeRate)

		// It has a valid signature of the same key, from a one-time
		// key that didn't sign before. The tracker fails the test if
		// a one-time key shows up with two signatures.
		newSpend := assertShrincsCommitSpend(
			ht, newSweepTx, toLocal, s.outputs.pkScript(toLocal),
			shrincsSpendDelay,
		)
		require.Equal(ht, spend.keys[0], newSpend.keys[0])
		require.NotEqual(ht, spend.sigs[0], newSpend.sigs[0])

		numSeen := len(s.oneTimeKeys.seen)
		s.oneTimeKeys.add(ht, newSpend)
		require.Len(ht, s.oneTimeKeys.seen, numSeen+1)

		spend = newSpend
		sweepTxid, feeRate = newSweepTx.TxHash(), newFeeRate
	}

	// The last replacement confirms and resolves the channel.
	block := ht.MineBlocksAndAssertNumTxes(1, 1)[0]
	ht.AssertTxInBlock(block, sweepTxid)
	ht.AssertNumPendingForceClose(s.closer, 0)
}

// testShrincsBumpForceCloseFee runs `runBumpForceCloseFee` with a channel
// with SHRINCS funding keys: the fee of a published commitment is bumped
// through its anchor, twice.
func testShrincsBumpForceCloseFee(ht *lntest.HarnessTest) {
	runBumpForceCloseFee(ht, node.CfgShrincs, shrincsChanParams(0, 0))
}

// shrincsHodlCfgs returns the configs of the given number of nodes that open
// channels with SHRINCS funding keys, the last of which doesn't settle the
// HTLCs it receives.
func shrincsHodlCfgs(numNodes int) [][]string {
	cfgs := make([][]string, 0, numNodes)
	for range numNodes - 1 {
		cfgs = append(cfgs, node.CfgShrincs)
	}

	return append(cfgs, append(
		[]string{"--hodl.exit-settle"}, node.CfgShrincs...,
	))
}

// shrincsCfgs returns the configs of the given number of nodes that open
// channels with SHRINCS funding keys.
func shrincsCfgs(numNodes int) [][]string {
	cfgs := make([][]string, 0, numNodes)
	for range numNodes {
		cfgs = append(cfgs, node.CfgShrincs)
	}

	return cfgs
}

// testShrincsForceCloseWithHtlcs runs `runChannelForceClosureTest` with a
// channel with SHRINCS funding keys: a force close with HTLCs in flight, whose
// outputs time out and go through the second level.
func testShrincsForceCloseWithHtlcs(ht *lntest.HarnessTest) {
	runChannelForceClosureTest(
		ht, shrincsHodlCfgs(2), shrincsChanParams(chanAmt, pushAmt),
	)
}

// testShrincsForceCloseWithHtlcsRestart runs
// `runChannelForceClosureTestRestart` with a channel with SHRINCS funding
// keys: the same force close, with a restart of the node between every step.
func testShrincsForceCloseWithHtlcsRestart(ht *lntest.HarnessTest) {
	runChannelForceClosureTestRestart(
		ht, shrincsHodlCfgs(2), shrincsChanParams(chanAmt, pushAmt),
	)
}

// testShrincsLocalClaimOutgoingHTLC runs `runLocalClaimOutgoingHTLC` with
// channels with SHRINCS funding keys.
func testShrincsLocalClaimOutgoingHTLC(ht *lntest.HarnessTest) {
	runLocalClaimOutgoingHTLC(
		ht, shrincsHodlCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsReceiverPreimageClaim runs `runMultiHopReceiverPreimageClaim`
// with channels with SHRINCS funding keys.
func testShrincsReceiverPreimageClaim(ht *lntest.HarnessTest) {
	runMultiHopReceiverPreimageClaim(
		ht, shrincsCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsLocalForceCloseBeforeTimeout runs
// `runLocalForceCloseBeforeHtlcTimeout` with channels with SHRINCS funding
// keys.
func testShrincsLocalForceCloseBeforeTimeout(ht *lntest.HarnessTest) {
	runLocalForceCloseBeforeHtlcTimeout(
		ht, shrincsHodlCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsRemoteForceCloseBeforeTimeout runs
// `runRemoteForceCloseBeforeHtlcTimeout` with channels with SHRINCS funding
// keys.
func testShrincsRemoteForceCloseBeforeTimeout(ht *lntest.HarnessTest) {
	runRemoteForceCloseBeforeHtlcTimeout(
		ht, shrincsHodlCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsLocalClaimIncomingHTLC runs `runLocalClaimIncomingHTLC` with
// channels with SHRINCS funding keys.
func testShrincsLocalClaimIncomingHTLC(ht *lntest.HarnessTest) {
	runLocalClaimIncomingHTLC(
		ht, shrincsCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsLocalPreimageClaim runs `runLocalPreimageClaim` with channels
// with SHRINCS funding keys.
func testShrincsLocalPreimageClaim(ht *lntest.HarnessTest) {
	runLocalPreimageClaim(
		ht, shrincsCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsHtlcAggregation runs `runHtlcAggregation` with channels with
// SHRINCS funding keys.
func testShrincsHtlcAggregation(ht *lntest.HarnessTest) {
	runHtlcAggregation(
		ht, shrincsCfgs(3), shrincsChanParams(chanAmt, 0),
	)
}

// testShrincsRevokedCloseRetribution runs `breachRetributionTestCase` with a
// channel with SHRINCS funding keys: a revoked commitment is published, and
// the breached party takes both of its balance outputs.
func testShrincsRevokedCloseRetribution(ht *lntest.HarnessTest) {
	breachRetributionTestCase(ht, lnrpc.CommitmentType_SHRINCS)
}

// testShrincsRevokedCloseRetributionZeroValueRemote runs
// `revokedCloseRetributionZeroValueRemoteOutputCase` with a channel with
// SHRINCS funding keys: the revoked commitment has no output for the breached
// party.
func testShrincsRevokedCloseRetributionZeroValueRemote(
	ht *lntest.HarnessTest) {

	revokedCloseRetributionZeroValueRemoteOutputCase(
		ht, lnrpc.CommitmentType_SHRINCS,
	)
}

// testShrincsRevokedCloseRetributionRemoteHodl runs
// `revokedCloseRetributionRemoteHodlCase` with a channel with SHRINCS funding
// keys: the revoked commitment has HTLCs in flight.
func testShrincsRevokedCloseRetributionRemoteHodl(ht *lntest.HarnessTest) {
	revokedCloseRetributionRemoteHodlCase(
		ht, lnrpc.CommitmentType_SHRINCS,
	)
}

// testShrincsKeyReserveClose checks that a channel is closed cooperatively
// before its SHRINCS funding keys run out of stateful signatures. Once a key
// is down to its reserve, its node asks for the close by itself: the channel
// takes no new payments, the HTLC that is in flight is still resolved with
// signatures of the reserve, and the closing transaction is signed with
// stateful signatures of both keys.
func testShrincsKeyReserveClose(ht *lntest.HarnessTest) {
	const (
		chanAmt    = btcutil.Amount(1_000_000)
		pushAmt    = btcutil.Amount(300_000)
		paymentAmt = 20_000

		// A key with a tree of depth 5 makes 32 stateful signatures.
		// The default reserve is half of such a small key, so the
		// close starts once 16 signatures are used.
		treeDepth = 5
		capacity  = 1 << treeDepth
		reserve   = capacity / 2
	)

	cfg := []string{
		"--protocol.shrincs-funding-chans",
		fmt.Sprintf("--protocol.shrincs-tree-depth=%d", treeDepth),
	}
	alice := ht.NewNodeWithCoins("Alice", cfg)
	bob := ht.NewNode("Bob", cfg)
	ht.ConnectNodes(alice, bob)

	chanPoint := ht.OpenChannel(
		alice, bob, shrincsChanParams(chanAmt, pushAmt),
	)
	fundingOp := ht.OutPointFromChannelPoint(chanPoint)

	// One payment stays in flight for all of this: Bob holds its HTLC.
	var holdPreimage lntypes.Preimage
	copy(holdPreimage[:], ht.Random32Bytes())
	holdHash := holdPreimage.Hash()
	holdInvoice := bob.RPC.AddHoldInvoice(
		&invoicesrpc.AddHoldInvoiceRequest{
			Value: paymentAmt,
			Hash:  holdHash[:],
		},
	)
	holdStream := bob.RPC.SubscribeSingleInvoice(holdHash[:])
	ht.AssertInvoiceState(holdStream, lnrpc.Invoice_OPEN)
	ht.SendPaymentAssertInflight(alice, &routerrpc.SendPaymentRequest{
		PaymentRequest: holdInvoice.PaymentRequest,
		FeeLimitMsat:   noFeeLimitMsat,
	})
	ht.AssertInvoiceState(holdStream, lnrpc.Invoice_ACCEPTED)

	// Alice pays Bob, one payment after the other, until one of the
	// nodes starts to close the channel, which takes it out of service.
	var numPaid int
	for closing := false; !closing; {
		require.Less(ht, numPaid, capacity, "the channel is still "+
			"open after more payments than its keys can sign")

		invoice := bob.RPC.AddInvoice(&lnrpc.Invoice{Value: paymentAmt})
		payHash, err := lntypes.MakeHash(invoice.RHash)
		require.NoError(ht, err)

		alice.RPC.SendPayment(&routerrpc.SendPaymentRequest{
			PaymentRequest: invoice.PaymentRequest,
			FeeLimitMsat:   noFeeLimitMsat,
		})

		err = wait.NoError(func() error {
			for _, hn := range []*node.HarnessNode{alice, bob} {
				channel := ht.QueryChannelByChanPoint(
					hn, chanPoint,
				)
				if !channel.Active {
					closing = true

					return nil
				}
			}

			status := shrincsPaymentStatus(alice, payHash)
			if status != lnrpc.Payment_SUCCEEDED {
				return fmt.Errorf("payment %v is %v", payHash,
					status)
			}
			numPaid++

			return nil
		}, wait.PaymentTimeout)
		require.NoError(ht, err)
	}

	// Payments went through until then, and the close started while the
	// keys still had signatures: every payment took two of each key.
	require.GreaterOrEqual(ht, numPaid, 3)
	require.Less(ht, 2*numPaid, capacity-reserve+2)

	// The channel is not closed yet: the HTLC that Bob holds is still on
	// the commitments, and the closing transaction has to wait for it.
	ht.AssertChannelInactive(alice, chanPoint)
	ht.AssertChannelInactive(bob, chanPoint)
	ht.AssertNumActiveHtlcs(alice, 1)
	ht.AssertNumActiveHtlcs(bob, 1)
	require.Empty(ht, ht.GetRawMempool())

	// Alice restarts in the middle of this. She comes back to a key that
	// is still down to its reserve, and to a close that is under way.
	ht.RestartNode(alice)
	ht.EnsureConnected(alice, bob)
	ht.AssertNumActiveHtlcs(alice, 1)
	require.Empty(ht, ht.GetRawMempool())

	// Bob settles. The HTLC is removed with signatures of the reserve,
	// and the closing transaction follows without anyone asking for it.
	bob.RPC.SettleInvoice(holdPreimage[:])
	closeTx := ht.AssertOutpointInMempool(fundingOp)
	ht.AssertPaymentStatus(alice, holdHash, lnrpc.Payment_SUCCEEDED)

	// Both signatures of the closing transaction are stateful ones: no
	// key ran out. And as for any close of such a channel, both parties
	// are paid to P2MR addresses.
	spend := assertShrincsFundingSpend(ht, closeTx, fundingOp, treeDepth)
	for _, sig := range spend.sigs {
		_, index, ok := txscript.ShrincsStatefulLeaf(sig)
		require.True(ht, ok)
		require.Less(ht, index, uint64(capacity))
	}
	assertShrincsOutputs(ht, closeTx)

	// The close confirms, and both nodes know the channel as one that
	// was closed cooperatively.
	block := ht.MineBlocksAndAssertNumTxes(1, 1)[0]
	ht.AssertTxInBlock(block, closeTx.TxHash())

	for _, hn := range []*node.HarnessNode{alice, bob} {
		ht.AssertNodeNumChannels(hn, 0)

		err := wait.NoError(func() error {
			closed := hn.RPC.ClosedChannels(
				&lnrpc.ClosedChannelsRequest{},
			).Channels
			if len(closed) != 1 {
				return fmt.Errorf("%v has %d closed channels",
					hn.Name(), len(closed))
			}

			closeType := closed[0].CloseType
			//nolint:ll
			if closeType != lnrpc.ChannelCloseSummary_COOPERATIVE_CLOSE {
				return fmt.Errorf("%v has close type %v",
					hn.Name(), closeType)
			}

			return nil
		}, wait.DefaultTimeout)
		require.NoError(ht, err)

		pending := hn.RPC.PendingChannels()
		require.Empty(ht, pending.PendingForceClosingChannels)
	}

	// All payments arrived, the held one included.
	bobBalance := int64(pushAmt) + int64(numPaid+1)*paymentAmt
	assertWalletBalanceAtLeast(ht, bob, bobBalance*3/4)
}

// shrincsPaymentStatus returns the status of the payment with the given hash,
// as its sender sees it.
func shrincsPaymentStatus(hn *node.HarnessNode,
	payHash lntypes.Hash) lnrpc.Payment_PaymentStatus {

	payments := hn.RPC.ListPayments(&lnrpc.ListPaymentsRequest{
		IncludeIncomplete: true,
	})
	for _, payment := range payments.Payments {
		if payment.PaymentHash == payHash.String() {
			return payment.Status
		}
	}

	return lnrpc.Payment_UNKNOWN
}

// testShrincsKeyExhaustion uses up the stateful signatures of the SHRINCS
// funding keys of a channel. From then on no commitment can be signed for the
// other party, so the channel stops in the middle of a payment. The funds
// must not be stuck: the channel is force closed with a stateless signature
// of the same key, and whatever is on the commitment is resolved on chain.
func testShrincsKeyExhaustion(ht *lntest.HarnessTest) {
	const (
		chanAmt    = btcutil.Amount(1_000_000)
		pushAmt    = btcutil.Amount(300_000)
		paymentAmt = 50_000

		// A key with a tree of depth 3 makes eight stateful
		// signatures. The first one signs the first commitment of the
		// other party, and every payment takes two more of each
		// party: one to add the HTLC, one to remove it.
		treeDepth   = 3
		maxPayments = 1 << treeDepth
	)

	// The nodes don't close the channel when the keys are down to their
	// reserve, which is what keeps a channel from getting here.
	cfg := []string{
		"--protocol.shrincs-funding-chans",
		fmt.Sprintf("--protocol.shrincs-tree-depth=%d", treeDepth),
		"--protocol.no-shrincs-auto-close",
	}
	alice := ht.NewNodeWithCoins("Alice", cfg)
	bob := ht.NewNode("Bob", cfg)
	ht.ConnectNodes(alice, bob)

	chanPoint := ht.OpenChannel(
		alice, bob, shrincsChanParams(chanAmt, pushAmt),
	)
	fundingOp := ht.OutPointFromChannelPoint(chanPoint)

	// Alice pays Bob, one payment after the other, until the keys run
	// out: a payment then doesn't complete, and the link of the channel
	// goes down.
	var (
		numPaid  int64
		lastHash lntypes.Hash
	)
	for exhausted := false; !exhausted; {
		require.Less(ht, numPaid, int64(maxPayments), "the SHRINCS "+
			"keys signed more often than they can")

		invoice := bob.RPC.AddInvoice(&lnrpc.Invoice{Value: paymentAmt})
		payHash, err := lntypes.MakeHash(invoice.RHash)
		require.NoError(ht, err)
		lastHash = payHash

		alice.RPC.SendPayment(&routerrpc.SendPaymentRequest{
			PaymentRequest: invoice.PaymentRequest,
			FeeLimitMsat:   noFeeLimitMsat,
		})

		err = wait.NoError(func() error {
			channel := ht.QueryChannelByChanPoint(alice, chanPoint)
			if !channel.Active {
				exhausted = true

				return nil
			}

			status := shrincsPaymentStatus(alice, payHash)
			if status != lnrpc.Payment_SUCCEEDED {
				return fmt.Errorf("payment %v is %v", payHash,
					status)
			}
			numPaid++

			return nil
		}, wait.PaymentTimeout)
		require.NoError(ht, err)
	}

	// Some payments went through before that. Each took two signatures
	// of each key.
	require.Positive(ht, numPaid)
	require.LessOrEqual(ht, numPaid, int64(maxPayments/2))

	// The link of the channel is gone on both sides: the node that ran
	// out failed it, and told the other one.
	ht.AssertChannelInactive(alice, chanPoint)
	ht.AssertChannelInactive(bob, chanPoint)

	// Alice still gets out of the channel. She signed whenever Bob did,
	// so her key is used up: her commitment carries a stateless signature
	// of her own key, which is larger but just as valid, next to the last
	// signature that Bob made for her.
	_, closeUpdate := ht.CloseChannelAssertPending(alice, chanPoint, true)
	commitTxid, err := chainhash.NewHash(closeUpdate.GetClosePending().Txid)
	require.NoError(ht, err)
	commitTx := ht.AssertTxInMempool(*commitTxid)

	fundingTx := ht.GetRawTransaction(fundingOp.Hash).MsgTx()
	spend := parseShrincsSpend(
		ht, fundingTx.TxOut[fundingOp.Index].PkScript,
		commitTx.TxIn[0].Witness,
	)
	var numStateless, numStateful int
	for _, sig := range spend.sigs {
		if txscript.IsStatelessShrincsSig(sig) {
			require.Len(ht, sig, shrincs.StatelessSignatureSize)
			numStateless++

			continue
		}

		_, index, ok := txscript.ShrincsStatefulLeaf(sig)
		require.True(ht, ok)
		require.Less(ht, index, uint64(maxPayments))
		require.Len(ht, sig, shrincsSigSize(treeDepth)-1)
		numStateful++
	}
	require.Equal(ht, 1, numStateless)
	require.Equal(ht, 1, numStateful)

	// The payment that was cut short is on the commitment if both parties
	// still signed for its HTLC, and not if the key of Alice ran out
	// first.
	numOutputs := len(commitTx.TxOut)
	require.Contains(ht, []int{4, 5}, numOutputs)
	htlcOnChain := numOutputs == 5

	// Mine until both nodes have resolved the channel: both sweep their
	// balance, and Bob takes the HTLC with its preimage, if there is one.
	aliceBalance := alice.RPC.WalletBalance().ConfirmedBalance
	err = wait.NoError(func() error {
		ht.MineBlockWithMempool()

		for _, hn := range []*node.HarnessNode{alice, bob} {
			pending := hn.RPC.PendingChannels()
			numPending := len(pending.WaitingCloseChannels) +
				len(pending.PendingForceClosingChannels)
			if numPending != 0 {
				return fmt.Errorf("%v has %d pending "+
					"channels", hn.Name(), numPending)
			}
		}

		return nil
	}, wait.DefaultTimeout)
	require.NoError(ht, err)

	// With the HTLC on chain, Alice learned the preimage there, so her
	// payment succeeded after all. Without it, the payment never left.
	if htlcOnChain {
		ht.AssertPaymentStatus(
			alice, lastHash, lnrpc.Payment_SUCCEEDED,
		)
		numPaid++
	} else {
		require.NotEqual(
			ht, lnrpc.Payment_SUCCEEDED,
			shrincsPaymentStatus(alice, lastHash),
		)
	}

	// Both nodes have their funds back.
	aliceChanBalance := int64(chanAmt-pushAmt) - numPaid*paymentAmt
	bobChanBalance := int64(pushAmt) + numPaid*paymentAmt
	assertWalletBalanceAtLeast(
		ht, alice, aliceBalance+aliceChanBalance*3/4,
	)
	assertWalletBalanceAtLeast(ht, bob, bobChanBalance*3/4)
}

// assertStatelessShrincsSpend asserts that the given input spends a P2MR
// output through a leaf with a single SHRINCS key, with a stateless signature
// of that key.
func assertStatelessShrincsSpend(ht *lntest.HarnessTest, pkScript []byte,
	txIn *wire.TxIn, witnessSize int) {

	ht.Helper()

	spend := parseShrincsSpend(ht, pkScript, txIn.Witness)
	require.Len(ht, spend.keys, 1)
	require.True(ht, txscript.IsStatelessShrincsSig(spend.sigs[0]))
	require.Len(ht, spend.sigs[0], input.ShrincsStatelessSigSize-1)
	require.EqualValues(ht, witnessSize, txIn.Witness.SerializeSize())
}

// testShrincsRestore restores a node with a channel with SHRINCS funding
// keys from its seed and its channel backup, and checks that it gets all of
// its funds back without ever using a one-time key again:
//   - it finds the P2MR outputs of its wallet on chain,
//   - the remote party force closes the channel, and the node sweeps its
//     output of the commitment,
//   - both the commitment output and the wallet outputs are spent with
//     stateless signatures, in transactions that pay for their size,
//   - its new addresses are none of the addresses it had before, and
//   - a new channel signs its commitments statefully again.
func testShrincsRestore(ht *lntest.HarnessTest) {
	const (
		fundAmt  = btcutil.Amount(5_000_000)
		chanAmt  = btcutil.Amount(1_000_000)
		pushAmt  = btcutil.Amount(300_000)
		chan2Amt = btcutil.Amount(300_000)
	)

	password := []byte("El Psy Kongroo")
	dave, mnemonic, _ := ht.NewNodeWithSeed(
		"Dave", node.CfgShrincs, password, false,
	)
	carol := ht.NewNode("Carol", node.CfgShrincs)

	newScript := func(hn *node.HarnessNode) string {
		resp := hn.RPC.NewAddress(&lnrpc.NewAddressRequest{
			Type: lnrpc.AddressType_SHRINCS_MERKLE_ROOT,
		})
		addr := ht.DecodeAddress(resp.Address)
		pkScript := ht.PayToAddrScript(addr)
		require.True(ht, txscript.IsPayToMerkleRoot(pkScript))

		return string(pkScript)
	}
	p2mrUtxos := func(hn *node.HarnessNode) map[wire.OutPoint]string {
		resp := hn.RPC.ListUnspent(&walletrpc.ListUnspentRequest{
			MaxConfs: math.MaxInt32,
		})

		utxos := make(map[wire.OutPoint]string)
		for _, utxo := range resp.Utxos {
			require.Equal(
				ht, lnrpc.AddressType_SHRINCS_MERKLE_ROOT,
				utxo.AddressType,
			)
			pkScript, err := hex.DecodeString(utxo.PkScript)
			require.NoError(ht, err)

			op := ht.OutPointFromChannelPoint(&lnrpc.ChannelPoint{
				FundingTxid: &lnrpc.ChannelPoint_FundingTxidStr{
					FundingTxidStr: utxo.Outpoint.TxidStr,
				},
				OutputIndex: utxo.Outpoint.OutputIndex,
			})
			utxos[op] = string(pkScript)
		}

		return utxos
	}

	// Dave's coins come to a P2MR address, the first one of his wallet.
	// The addresses he has before the restore are collected here.
	oldScripts := make(map[string]struct{})
	fundTx := ht.FundCoinsP2MR(fundAmt, dave)
	for _, txOut := range fundTx.TxOut {
		if txOut.Value == int64(fundAmt) {
			oldScripts[string(txOut.PkScript)] = struct{}{}
		}
	}
	require.Len(ht, oldScripts, 1)

	// He opens a channel to Carol, which leaves him with the change of
	// the funding transaction in another P2MR output, and uses it.
	ht.ConnectNodes(dave, carol)
	chanPoint := ht.OpenChannel(
		dave, carol, shrincsChanParams(chanAmt, pushAmt),
	)
	shrincsPayBothWays(ht, dave, carol, 2)

	oldUtxos := p2mrUtxos(dave)
	require.Len(ht, oldUtxos, 1)
	for _, pkScript := range oldUtxos {
		oldScripts[pkScript] = struct{}{}
	}
	oldScripts[newScript(dave)] = struct{}{}
	oldScripts[newScript(dave)] = struct{}{}
	require.Len(ht, oldScripts, 4)

	oldBalance := dave.RPC.WalletBalance().ConfirmedBalance
	require.Positive(ht, oldBalance)
	carolChannel := ht.QueryChannelByChanPoint(carol, chanPoint)

	// That is all that is left of Dave: his seed and his channel backup.
	multi, err := os.ReadFile(dave.Cfg.ChanBackupPath())
	require.NoError(ht, err)
	ht.Shutdown(dave)
	restartCarol := ht.SuspendNode(carol)

	dave = ht.RestoreNodeWithSeed(
		"Dave", node.CfgShrincs, password, mnemonic, "", 20, nil,
	)

	// His wallet has the P2MR output of the change again.
	err = wait.NoError(func() error {
		balance := dave.RPC.WalletBalance().ConfirmedBalance
		if balance != oldBalance {
			return fmt.Errorf("balance of %d, want %d", balance,
				oldBalance)
		}

		return nil
	}, wait.DefaultTimeout)
	require.NoError(ht, err)
	recoveredUtxos := p2mrUtxos(dave)
	require.Equal(ht, oldUtxos, recoveredUtxos)

	// His new addresses are none of the ones he had: the keys of those
	// have signed with one-time keys that he doesn't know of anymore.
	for range 3 {
		require.NotContains(ht, oldScripts, newScript(dave))
	}

	// The channel comes back from the backup, as a channel that waits to
	// be closed by Carol.
	restoreResp := dave.RPC.RestoreChanBackups(
		&lnrpc.RestoreChanBackupRequest{
			Backup: &lnrpc.RestoreChanBackupRequest_MultiChanBackup{
				MultiChanBackup: multi,
			},
		},
	)
	require.EqualValues(ht, 1, restoreResp.NumRestored)
	ht.AssertNumWaitingClose(dave, 1)

	// Carol learns that Dave lost the channel, and goes to chain with
	// her commitment. Its balance outputs are P2MR outputs.
	require.NoError(ht, restartCarol())
	ht.EnsureConnected(carol, dave)

	commitTx := ht.GetNumTxsFromMempool(1)[0]
	oneTimeKeys := newShrincsOneTimeKeys()
	oneTimeKeys.add(ht, assertShrincsFundingSpend(
		ht, commitTx, ht.OutPointFromChannelPoint(chanPoint),
		shrincsItestTreeDepth,
	))
	outputs := assertShrincsCommitTx(
		ht, commitTx, carolChannel.LocalBalance,
		carolChannel.RemoteBalance,
	)
	ht.MineBlocksAndAssertNumTxes(1, 1)

	// Dave sweeps his output. His SHRINCS commitment key is a recovered
	// key, so the sweep has a stateless signature. The sweeper knows
	// that, and pays for it. A sweep starts at the lowest fee rate that
	// nodes relay: with the fee of the usual witness, the transaction
	// would pay a fifth of that, and never make it into a mempool.
	toRemote := outputs.toRemote
	sweepTx := mineUntilSpendInMempool(ht, toRemote, 2)
	assertShrincsPendingSweep(
		ht, dave, toRemote,
		walletrpc.WitnessType_SHRINCS_REMOTE_COMMIT_SPEND_STATELESS,
	)
	assertStatelessShrincsSpend(
		ht, outputs.pkScript(toRemote),
		sweepTx.TxIn[findSpendingInput(ht, sweepTx, toRemote)],
		input.ShrincsToRemoteStatelessWitnessSize,
	)
	assertShrincsOutputs(ht, sweepTx)

	require.GreaterOrEqual(
		ht, ht.CalculateTxFeeRate(sweepTx), chainfee.FeePerKwFloor,
	)

	// The output of the sweep is at an address of his new wallet.
	for _, txOut := range sweepTx.TxOut {
		require.NotContains(ht, oldScripts, string(txOut.PkScript))
	}

	ht.MineBlocksAndAssertNumTxes(1, 1)
	ht.AssertNumPendingForceClose(dave, 0)
	assertWalletBalanceAtLeast(
		ht, dave, oldBalance+carolChannel.RemoteBalance*3/4,
	)

	// Dave opens another channel to Carol. The coin of his old wallet
	// can't fund it, as its witness is larger than a funding transaction
	// pays for, so the channel is funded from what he just swept. The
	// keys of the channel are new ones, which sign statefully.
	chanPoint2 := ht.OpenChannel(
		dave, carol, shrincsChanParams(chan2Amt, 0),
	)
	fundingOp2 := ht.OutPointFromChannelPoint(chanPoint2)
	fundingTx2 := ht.GetRawTransaction(fundingOp2.Hash).MsgTx()
	for _, txIn := range fundingTx2.TxIn {
		require.NotContains(ht, recoveredUtxos, txIn.PreviousOutPoint)
	}
	for _, spend := range assertShrincsWalletSpends(ht, fundingTx2) {
		oneTimeKeys.add(ht, spend)
	}
	shrincsPayBothWays(ht, dave, carol, 2)

	closeTxid := ht.CloseChannel(dave, chanPoint2)
	closeTx := ht.GetRawTransaction(closeTxid).MsgTx()
	oneTimeKeys.add(ht, assertShrincsFundingSpend(
		ht, closeTx, fundingOp2, shrincsItestTreeDepth,
	))

	// At last he sends everything out of his wallet. The coin of his old
	// wallet is spent with a stateless signature, the coins of his new
	// wallet with stateful ones, and the fee pays for all of it.
	walletOutputs := p2mrUtxos(dave)
	for op := range recoveredUtxos {
		require.Contains(ht, walletOutputs, op)
	}
	require.Greater(ht, len(walletOutputs), len(recoveredUtxos))

	dave.RPC.SendCoins(&lnrpc.SendCoinsRequest{
		Addr:       ht.NewMinerAddress().String(),
		SendAll:    true,
		TargetConf: 6,
	})

	// Carol may be sweeping her output of the first channel by now, so
	// the transaction of Dave is the one that spends his coins.
	var sweepAllTx *wire.MsgTx
	err = wait.NoError(func() error {
		for op := range recoveredUtxos {
			sweepAllTx, err = findSpendInMempool(ht, op)
			if err != nil {
				return err
			}
		}

		return nil
	}, wait.DefaultTimeout)
	require.NoError(ht, err)
	require.Len(ht, sweepAllTx.TxIn, len(walletOutputs))
	for _, txIn := range sweepAllTx.TxIn {
		pkScript := []byte(walletOutputs[txIn.PreviousOutPoint])

		if _, ok := recoveredUtxos[txIn.PreviousOutPoint]; ok {
			assertStatelessShrincsSpend(
				ht, pkScript, txIn,
				input.ShrincsWalletStatelessWitnessSize,
			)

			continue
		}

		spend := parseShrincsSpend(ht, pkScript, txIn.Witness)
		require.Len(ht, spend.sigs[0], input.ShrincsWalletSigSize-1)
		oneTimeKeys.add(ht, spend)
	}
	require.GreaterOrEqual(
		ht, ht.CalculateTxFeeRate(sweepAllTx), chainfee.FeePerKwFloor,
	)

	ht.MineBlocksAndAssertNumTxes(1, len(ht.GetRawMempool()))
	require.Zero(ht, dave.RPC.WalletBalance().TotalBalance)
}
