package lnwallet

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// shrincsChanType is the type of a channel with SHRINCS funding keys.
const shrincsChanType = channeldb.SingleFunderTweaklessBit |
	channeldb.AnchorOutputsBit | channeldb.ZeroHtlcTxFeeBit |
	channeldb.ShrincsFundingBit

// p2mrFlags are the policy flags of a node with P2MR active. With the quantum
// tripwire active on top, no elliptic curve signature spends a P2MR output.
const (
	p2mrFlags = input.ShrincsVerifyFlags

	p2mrTripwireFlags = p2mrFlags | txscript.ScriptVerifyQuantumTripwire
)

// executeFundingSpend runs the script engine on a transaction that spends
// the funding output of a channel.
func executeFundingSpend(t *testing.T, channel *LightningChannel,
	tx *wire.MsgTx, flags txscript.ScriptFlags) error {

	t.Helper()

	fundingOutput := channel.signDesc.Output
	require.True(t, txscript.IsPayToMerkleRoot(fundingOutput.PkScript))

	prevFetcher := txscript.NewCannedPrevOutputFetcher(
		fundingOutput.PkScript, fundingOutput.Value,
	)
	vm, err := txscript.NewEngine(
		fundingOutput.PkScript, tx, 0, flags, nil,
		txscript.NewTxSigHashes(tx, prevFetcher), fundingOutput.Value,
		prevFetcher,
	)
	require.NoError(t, err)

	return vm.Execute()
}

// requireShrincsWitness asserts that a witness spends the funding output of a
// channel with SHRINCS funding keys the only way there is: two SHRINCS
// signatures, the funding leaf and its control block.
func requireShrincsWitness(t *testing.T, channel *LightningChannel,
	witness wire.TxWitness) {

	t.Helper()

	shrincsFunding := channel.channelState.ShrincsFunding
	tree, err := input.NewShrincsFundingTree(
		shrincsFunding.LocalKey, shrincsFunding.RemoteKey,
	)
	require.NoError(t, err)

	require.Len(t, witness, 4)
	require.Equal(t, tree.Leaf.Script, witness[2])
	require.Equal(t, tree.ControlBlock, witness[3])
	for _, sig := range witness[:2] {
		require.EqualValues(t, txscript.SigHashAll, sig[len(sig)-1])
		require.Len(t, sig, input.ShrincsStatefulSigSize(
			shrincs.FXMSSHeight-sig[0],
		)+1)
	}

	// Neither funding key of the parties, the elliptic curve keys of
	// other channel types, shows up in the witness.
	for _, key := range [][]byte{
		channel.channelState.LocalChanCfg.MultiSigKey.PubKey.
			SerializeCompressed()[1:],
		channel.channelState.RemoteChanCfg.MultiSigKey.PubKey.
			SerializeCompressed()[1:],
	} {
		for _, item := range witness {
			require.False(t, bytes.Contains(item, key))
		}
	}
}

// addTestHTLC adds an HTLC from the first channel to the second, without
// committing to it.
func addTestHTLC(t *testing.T, chanA, chanB *LightningChannel, id int) {
	t.Helper()

	htlc, _ := createHTLC(id, lnwire.NewMSatFromSatoshis(20_000))
	addAndReceiveHTLC(t, chanA, chanB, htlc, nil)
}

// TestShrincsChannelUpdates checks that the parties of a channel with SHRINCS
// funding keys sign every commitment with their SHRINCS key and with nothing
// else, that the signatures are stored, and that each one uses another state
// counter, also after the channel is loaded from the database again.
func TestShrincsChannelUpdates(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	// The funding output commits to the SHRINCS keys alone.
	fundingScript, err := input.ShrincsFundingPkScript(
		alice.channelState.ShrincsFunding.LocalKey,
		bob.channelState.ShrincsFunding.LocalKey,
	)
	require.NoError(t, err)
	require.Equal(t, fundingScript, alice.signDesc.Output.PkScript)
	require.Equal(t, fundingScript, bob.signDesc.Output.PkScript)
	require.True(t, txscript.IsPayToMerkleRoot(fundingScript))

	// The setup signed the first commitment of each side with counter 0.
	require.EqualValues(t, 1, alice.channelState.ShrincsFunding.NextCounter)
	firstSig := alice.channelState.LocalCommitment.CommitSig
	require.NoError(t, alice.verifyShrincsFunding(
		alice.channelState.LocalCommitment.CommitTx, firstSig, true,
	))

	seenSigs := map[string]struct{}{string(firstSig): {}}
	for i := range 3 {
		addTestHTLC(t, alice, bob, i)

		// A new commitment comes with a SHRINCS signature, and with
		// neither an ECDSA signature nor a MuSig2 one.
		newCommit, err := alice.SignNextCommitment(ctxb)
		require.NoError(t, err)
		require.NotEmpty(t, newCommit.ShrincsSig)
		require.Equal(t, lnwire.Sig{}, newCommit.CommitSig)
		require.True(t, newCommit.PartialSig.IsNone())

		err = bob.ReceiveNewCommitment(newCommit.CommitSigs)
		require.NoError(t, err)
		require.Equal(
			t, newCommit.ShrincsSig,
			bob.commitChains.Local.tip().sig,
		)

		// Finish the state transition.
		bobRevocation, _, _, err := bob.RevokeCurrentCommitment()
		require.NoError(t, err)
		_, _, err = alice.ReceiveRevocation(bobRevocation)
		require.NoError(t, err)
		require.NoError(t, ForceStateTransition(bob, alice))

		// Each side holds the signature of the other for its
		// current commitment.
		for _, c := range []*LightningChannel{alice, bob} {
			commit := c.channelState.LocalCommitment
			require.NotEmpty(t, commit.CommitSig)
			require.NoError(t, c.verifyShrincsFunding(
				commit.CommitTx, commit.CommitSig, true,
			))
			require.False(t, txscript.IsStatelessShrincsSig(
				commit.CommitSig,
			))

			// No signature shows up twice.
			_, seen := seenSigs[string(commit.CommitSig)]
			require.False(t, seen)
			seenSigs[string(commit.CommitSig)] = struct{}{}
		}
	}

	// In each round Alice signed two commitments of Bob, and Bob one of
	// hers. Every signature took a counter of its own.
	require.EqualValues(t, 7, alice.channelState.ShrincsFunding.NextCounter)
	require.EqualValues(t, 4, bob.channelState.ShrincsFunding.NextCounter)

	// The database has the same state: the keys, the counter and the
	// signature for the local commitment.
	dbChans, err := alice.channelState.Db.FetchOpenChannels(
		alice.channelState.IdentityPub,
	)
	require.NoError(t, err)
	require.Len(t, dbChans, 1)
	dbChan := dbChans[0]

	require.True(t, dbChan.ChanType.HasShrincsFunding())
	require.False(t, dbChan.ChanType.IsTaproot())
	require.Equal(
		t, alice.channelState.ShrincsFunding, dbChan.ShrincsFunding,
	)
	require.Equal(
		t, alice.channelState.LocalCommitment.CommitSig,
		dbChan.LocalCommitment.CommitSig,
	)

	// A copy of the channel that is behind the database never gets a
	// counter that was used before.
	stale := dbChan
	stale.ShrincsFunding.NextCounter = 1
	counter, err := stale.ReserveShrincsCounter()
	require.NoError(t, err)
	require.EqualValues(t, 7, counter)

	// The channel in memory then also skips that counter.
	counter, err = alice.channelState.ReserveShrincsCounter()
	require.NoError(t, err)
	require.EqualValues(t, 8, counter)
}

// TestShrincsCommitSigValidation checks that a commitment is refused unless it
// comes with a valid stateful SHRINCS signature of the remote party.
func TestShrincsCommitSigValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(t *testing.T, alice *LightningChannel,
			sigs *CommitSigs)
		errStr string
	}{{
		name: "valid signature",
		mutate: func(*testing.T, *LightningChannel, *CommitSigs) {
		},
	}, {
		name: "missing signature",
		mutate: func(_ *testing.T, _ *LightningChannel,
			sigs *CommitSigs) {

			sigs.ShrincsSig = nil
		},
		errStr: "missing shrincs signature",
	}, {
		// The ECDSA signature of an anchor channel, for the funding
		// key of the remote party, is no substitute.
		name: "ecdsa signature instead",
		mutate: func(t *testing.T, alice *LightningChannel,
			sigs *CommitSigs) {

			remoteCommit, err :=
				alice.channelState.RemoteCommitChainTip()
			require.NoError(t, err)
			commitTx := remoteCommit.Commitment.CommitTx

			signDesc := *alice.signDesc
			signDesc.SigHashes = input.NewTxSigHashesV0Only(
				commitTx,
			)
			rawSig, err := alice.Signer.SignOutputRaw(
				commitTx, &signDesc,
			)
			require.NoError(t, err)

			sigs.CommitSig, err = lnwire.NewSigFromSignature(rawSig)
			require.NoError(t, err)
			sigs.ShrincsSig = nil
		},
		errStr: "missing shrincs signature",
	}, {
		name: "corrupted signature",
		mutate: func(_ *testing.T, _ *LightningChannel,
			sigs *CommitSigs) {

			sigs.ShrincsSig = bytes.Clone(sigs.ShrincsSig)
			sigs.ShrincsSig[20] ^= 1
		},
		errStr: "invalid shrincs signature",
	}, {
		name: "signature without sighash byte",
		mutate: func(_ *testing.T, _ *LightningChannel,
			sigs *CommitSigs) {

			sig := sigs.ShrincsSig
			sigs.ShrincsSig = sig[:len(sig)-1]
		},
		errStr: "shrincs signature",
	}, {
		name: "signature for another commitment",
		mutate: func(t *testing.T, alice *LightningChannel,
			sigs *CommitSigs) {

			// Alice signs her own commitment, which is another
			// transaction than the one Bob expects a signature
			// for.
			sig, err := alice.signShrincsFunding(
				alice.channelState.LocalCommitment.CommitTx,
				false,
			)
			require.NoError(t, err)
			sigs.ShrincsSig = sig
		},
		errStr: "invalid shrincs signature",
	}, {
		name: "stateless signature",
		mutate: func(t *testing.T, alice *LightningChannel,
			sigs *CommitSigs) {

			// A stateless signature of the right key for the
			// right transaction is valid, but too large for the
			// fee of the commitment.
			signer, err := shrincsSigner(alice.Signer)
			require.NoError(t, err)

			remoteCommit, err :=
				alice.channelState.RemoteCommitChainTip()
			require.NoError(t, err)

			shrincsFunding := alice.channelState.ShrincsFunding
			sig, err := signShrincsFunding(
				signer, shrincsFunding,
				uint64(1)<<shrincsFunding.TreeDepth,
				remoteCommit.Commitment.CommitTx,
				alice.signDesc.Output,
			)
			require.NoError(t, err)
			require.True(t, txscript.IsStatelessShrincsSig(sig))

			// Without the size limit of a commitment, the
			// signature verifies.
			bobFunding := *shrincsFunding
			bobFunding.LocalKey = shrincsFunding.RemoteKey
			bobFunding.RemoteKey = shrincsFunding.LocalKey
			require.NoError(t, verifyShrincsFunding(
				&bobFunding, remoteCommit.Commitment.CommitTx,
				alice.signDesc.Output, sig, false,
			))
			sigs.ShrincsSig = sig
		},
		errStr: input.ErrShrincsSigTooLarge.Error(),
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			alice, bob, err := CreateTestChannels(
				t, shrincsChanType,
			)
			require.NoError(t, err)

			addTestHTLC(t, alice, bob, 0)
			newCommit, err := alice.SignNextCommitment(ctxb)
			require.NoError(t, err)
			require.NotEmpty(t, newCommit.ShrincsSig)

			// The message Alice stores for a retransmission
			// carries the same signature.
			aliceState := alice.channelState
			commitDiff, err := aliceState.RemoteCommitChainTip()
			require.NoError(t, err)
			require.Equal(
				t, newCommit.ShrincsSig,
				lnwire.ShrincsSigBytes(
					commitDiff.CommitSig.ShrincsSig,
				),
			)

			test.mutate(t, alice, newCommit.CommitSigs)

			err = bob.ReceiveNewCommitment(newCommit.CommitSigs)
			if test.errStr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.errStr)

			// Bob's commitment is still the one he had.
			bobCommit := bob.channelState.LocalCommitment
			require.EqualValues(t, 0, bobCommit.CommitHeight)
		})
	}
}

// TestShrincsForceClose checks that the commitment that force closes a
// channel with SHRINCS funding keys spends the funding output with a SHRINCS
// signature of each party, and that its fee pays for them.
func TestShrincsForceClose(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	// Move the channel past its first commitment, so that the signatures
	// of a commitment update are the ones that close the channel.
	addTestHTLC(t, alice, bob, 0)
	require.NoError(t, ForceStateTransition(alice, bob))

	for _, closer := range []*LightningChannel{alice, bob} {
		summary, err := closer.ForceClose()
		require.NoError(t, err)

		// The commitment is the one the channel state holds.
		closeTx := summary.CloseTx
		localCommit := closer.channelState.LocalCommitment
		require.Equal(
			t, localCommit.CommitTx.TxHash(), closeTx.TxHash(),
		)

		// It is valid, also when no elliptic curve signature spends
		// a P2MR output anymore.
		witness := closeTx.TxIn[0].Witness
		requireShrincsWitness(t, closer, witness)
		require.NoError(t, executeFundingSpend(
			t, closer, closeTx, p2mrFlags,
		))
		require.NoError(t, executeFundingSpend(
			t, closer, closeTx, p2mrTripwireFlags,
		))

		// The witness is within the size that the fee of the
		// commitment pays for, and so is the transaction that goes
		// to chain, with its one HTLC.
		require.LessOrEqual(
			t, witness.SerializeSize(),
			input.ShrincsFundingWitnessSize,
		)
		estimate := CommitWeight(shrincsChanType) + input.HTLCWeight
		weight := blockchain.GetTransactionWeight(
			btcutil.NewTx(closeTx),
		)
		require.LessOrEqual(t, weight, int64(estimate))

		// The signature of the remote party alone doesn't spend the
		// funding output, and neither does ours.
		for _, idx := range []int{0, 1} {
			partial := closeTx.Copy()
			partial.TxIn[0].Witness[idx] = nil
			require.Error(t, executeFundingSpend(
				t, closer, partial, p2mrFlags,
			))
		}
	}
}

// TestShrincsCoopClose checks the cooperative close of a channel with SHRINCS
// funding keys: both parties sign the closing transaction with their SHRINCS
// key, and nothing but the signature of the remote party for that
// transaction completes it.
func TestShrincsCoopClose(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	aliceScript := bobsPrivKey
	bobScript := testHdSeed[:]
	const fee = btcutil.Amount(5_000)

	aliceSig, aliceTx, _, err := alice.CreateCloseProposal(
		fee, aliceScript, bobScript,
	)
	require.NoError(t, err)
	require.IsType(t, input.ShrincsSignature{}, aliceSig)

	bobSig, bobTx, _, err := bob.CreateCloseProposal(
		fee, bobScript, aliceScript,
	)
	require.NoError(t, err)
	require.Equal(t, aliceTx.TxHash(), bobTx.TxHash())

	// A signature for another closing transaction, a signature of the
	// wrong party, a corrupted one and a missing one are all refused, and
	// the channel stays open for another attempt.
	otherSig, _, _, err := bob.CreateCloseProposal(
		fee+1, bobScript, aliceScript,
	)
	require.NoError(t, err)

	corrupted := bytes.Clone(bobSig.Serialize())
	corrupted[30] ^= 1

	for _, badSig := range []input.Signature{
		otherSig, aliceSig, input.ShrincsSignature(corrupted),
		input.ShrincsSignature(nil), nil,
	} {
		_, _, err = alice.CompleteCooperativeClose(
			aliceSig, badSig, aliceScript, bobScript, fee,
		)
		require.Error(t, err)
	}

	closeTx, _, err := alice.CompleteCooperativeClose(
		aliceSig, bobSig, aliceScript, bobScript, fee,
	)
	require.NoError(t, err)
	require.Equal(t, aliceTx.TxHash(), closeTx.TxHash())

	requireShrincsWitness(t, alice, closeTx.TxIn[0].Witness)
	require.NoError(t, executeFundingSpend(
		t, alice, closeTx, p2mrTripwireFlags,
	))

	// Bob completes the same transaction with the same witness.
	bobCloseTx, _, err := bob.CompleteCooperativeClose(
		bobSig, aliceSig, bobScript, aliceScript, fee,
	)
	require.NoError(t, err)
	require.Equal(t, closeTx.TxIn[0].Witness, bobCloseTx.TxIn[0].Witness)

	// Every proposal used a state counter of its own.
	require.EqualValues(t, 2, alice.channelState.ShrincsFunding.NextCounter)
	require.EqualValues(t, 3, bob.channelState.ShrincsFunding.NextCounter)
}

// TestShrincsCommitWeight checks that the fee of a commitment of a channel
// with SHRINCS funding keys pays for the witness of its funding input.
func TestShrincsCommitWeight(t *testing.T) {
	t.Parallel()

	// The largest signature of a commitment is the stateful one of a key
	// with the deepest tree, with its sighash byte.
	require.EqualValues(t, 887, input.ShrincsFundingMaxSigSize)
	require.Equal(
		t, input.ShrincsFundingMaxSigSize,
		input.ShrincsStatefulSigSize(
			input.ShrincsFundingMaxTreeDepth,
		)+1,
	)

	shrincsWeight := CommitWeight(shrincsChanType)
	anchorWeight := CommitWeight(
		shrincsChanType &^ channeldb.ShrincsFundingBit,
	)
	require.EqualValues(t, input.ShrincsCommitWeight, shrincsWeight)
	require.EqualValues(t, input.AnchorCommitWeight, anchorWeight)
	require.EqualValues(
		t, input.ShrincsFundingWitnessSize-input.MultiSigWitnessSize,
		shrincsWeight-anchorWeight,
	)
}

// TestShrincsKeyExhaustion checks that a party stops signing commitments
// once the stateful signatures of its SHRINCS funding key are used up, and
// that the channel can still be closed then, with stateless signatures of
// the same key.
func TestShrincsKeyExhaustion(t *testing.T) {
	// This test changes the tree depth of test channels, so it can't run
	// in parallel with the other tests.
	oldDepth := testShrincsTreeDepth
	testShrincsTreeDepth = 2
	defer func() {
		testShrincsTreeDepth = oldDepth
	}()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	// A key of depth 2 signs four times. The setup used the first
	// signature of each key, and every state transition takes another
	// one of each side.
	for i := range 3 {
		addTestHTLC(t, alice, bob, i)
		require.NoError(t, ForceStateTransition(alice, bob))
	}

	// No stateful signature is left for the next commitment.
	addTestHTLC(t, alice, bob, 3)
	_, err = alice.SignNextCommitment(ctxb)
	require.ErrorIs(t, err, ErrShrincsKeyExhausted)

	// Alice can still close cooperatively: the fee of a closing
	// transaction is agreed on with the signature, so it can be a
	// stateless one.
	aliceScript := bobsPrivKey
	bobScript := testHdSeed[:]
	const fee = btcutil.Amount(20_000)

	aliceSig, _, _, err := alice.CreateCloseProposal(
		fee, aliceScript, bobScript,
	)
	require.NoError(t, err)
	require.True(t, txscript.IsStatelessShrincsSig(aliceSig.Serialize()))

	bobSig, _, _, err := bob.CreateCloseProposal(
		fee, bobScript, aliceScript,
	)
	require.NoError(t, err)

	closeTx, _, err := bob.CompleteCooperativeClose(
		bobSig, aliceSig, bobScript, aliceScript, fee,
	)
	require.NoError(t, err)
	require.NoError(t, executeFundingSpend(t, bob, closeTx, p2mrFlags))

	// She can also still go to chain on her own, with a stateless
	// signature for her own commitment.
	alice.ResetState()
	summary, err := alice.ForceClose()
	require.NoError(t, err)

	witness := summary.CloseTx.TxIn[0].Witness
	require.Len(t, witness, 4)
	require.True(
		t, txscript.IsStatelessShrincsSig(witness[0]) ||
			txscript.IsStatelessShrincsSig(witness[1]),
	)
	require.NoError(t, executeFundingSpend(
		t, alice, summary.CloseTx, p2mrTripwireFlags,
	))
}

// TestShrincsSignerRequired checks that a channel with SHRINCS funding keys
// refuses to sign with a signer that has no SHRINCS keys.
func TestShrincsSignerRequired(t *testing.T) {
	t.Parallel()

	_, err := shrincsSigner(&noShrincsSigner{})
	require.ErrorIs(t, err, input.ErrNoShrincsSigner)

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	_, err = shrincsSigner(alice.Signer)
	require.NoError(t, err)

	// Without SHRINCS keys there is no other way to sign a commitment.
	alice.Signer = &noShrincsSigner{Signer: alice.Signer}
	addTestHTLC(t, alice, bob, 0)
	_, err = alice.SignNextCommitment(ctxb)
	require.ErrorIs(t, err, input.ErrNoShrincsSigner)
}

// noShrincsSigner is a signer without SHRINCS keys.
type noShrincsSigner struct {
	input.Signer
}

// shrincsCommitOutputs returns the scripts that the to_local and to_remote
// outputs of the commitment of a channel party at a height must have: P2MR
// outputs of the SHRINCS commitment keys of both parties, and of the hash of
// the per commitment secret of that height.
func shrincsCommitOutputs(t *testing.T, owner *LightningChannel,
	height uint64) (*input.ShrincsCommitScript,
	*input.ShrincsCommitScript) {

	t.Helper()

	state := owner.channelState
	secret, err := state.RevocationProducer.AtIndex(height)
	require.NoError(t, err)

	toLocal, err := input.NewShrincsLocalCommitScript(
		uint32(state.LocalChanCfg.CsvDelay),
		state.ShrincsFunding.LocalCommitKey,
		state.ShrincsFunding.RemoteCommitKey,
		input.ShrincsRevocationHash(secret[:]),
	)
	require.NoError(t, err)

	toRemote, err := input.NewShrincsRemoteCommitScript(
		state.ShrincsFunding.RemoteCommitKey,
	)
	require.NoError(t, err)

	return toLocal, toRemote
}

// outputIndex returns the index of the output of a transaction with the
// given script, which must be there.
func outputIndex(t *testing.T, tx *wire.MsgTx, pkScript []byte) uint32 {
	t.Helper()

	for i, txOut := range tx.TxOut {
		if bytes.Equal(txOut.PkScript, pkScript) {
			return uint32(i)
		}
	}
	require.Fail(t, "output not found")

	return 0
}

// executeCommitOutputSpend sweeps an output of a commitment transaction with
// the witness that the witness type generates for the sign descriptor, and
// runs the script engine on the sweep.
func executeCommitOutputSpend(t *testing.T, signer input.Signer,
	commitTx *wire.MsgTx, outPoint wire.OutPoint,
	signDesc input.SignDescriptor, witnessType input.StandardWitnessType,
	sequence uint32) error {

	t.Helper()

	commitOut := commitTx.TxOut[outPoint.Index]
	require.Equal(t, commitOut.PkScript, signDesc.Output.PkScript)
	require.Equal(t, commitOut.Value, signDesc.Output.Value)
	require.True(t, txscript.IsPayToMerkleRoot(commitOut.PkScript))

	sweepTx := wire.NewMsgTx(2)
	sweepTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: outPoint,
		Sequence:         sequence,
	})
	sweepTx.AddTxOut(&wire.TxOut{
		Value:    commitOut.Value - 5_000,
		PkScript: []byte{txscript.OP_TRUE},
	})

	prevOuts := txscript.NewCannedPrevOutputFetcher(
		commitOut.PkScript, commitOut.Value,
	)
	hashes := txscript.NewTxSigHashes(sweepTx, prevOuts)
	signDesc.PrevOutputFetcher = prevOuts

	script, err := witnessType.WitnessGenerator(signer, &signDesc)(
		sweepTx, hashes, 0,
	)
	require.NoError(t, err)
	sweepTx.TxIn[0].Witness = script.Witness

	// The witness is no larger than what a sweep pays for, and no more
	// than the few bytes smaller that a short delay saves in the script.
	sizeBound, _, err := witnessType.SizeUpperBound()
	require.NoError(t, err)
	witnessSize := script.Witness.SerializeSize()
	require.LessOrEqual(t, witnessSize, int(sizeBound))
	require.GreaterOrEqual(t, witnessSize, int(sizeBound)-3)
	if input.StatefulShrincsWitnessType(witnessType) != witnessType {
		require.Len(t, script.Witness[0], input.ShrincsStatelessSigSize)
	}

	vm, err := txscript.NewEngine(
		commitOut.PkScript, sweepTx, 0, p2mrTripwireFlags, nil, hashes,
		commitOut.Value, prevOuts,
	)
	require.NoError(t, err)

	return vm.Execute()
}

// TestShrincsCommitmentOutputs checks that the to_local and to_remote outputs
// of every commitment of a channel with SHRINCS funding keys are P2MR outputs
// of SHRINCS keys, and that each party tracks the revocation hashes of the
// other, also across a restart.
func TestShrincsCommitmentOutputs(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	assertState := func(height uint64) {
		t.Helper()

		for _, c := range [][2]*LightningChannel{
			{alice, bob}, {bob, alice},
		} {
			owner, other := c[0], c[1]
			commit := owner.channelState.LocalCommitment
			require.Equal(t, height, commit.CommitHeight)

			// The commitment has both outputs, and they are what
			// the keys and the secret of this height give.
			toLocal, toRemote := shrincsCommitOutputs(
				t, owner, height,
			)
			outputIndex(t, commit.CommitTx, toLocal.PkScript())
			outputIndex(t, commit.CommitTx, toRemote.PkScript())

			// The other party built the same transaction, which
			// it could only do with the right revocation hash.
			require.Equal(
				t, commit.CommitTx.TxHash(),
				other.channelState.RemoteCommitment.CommitTx.
					TxHash(),
			)

			// It holds the hash of this commitment and of the
			// next one.
			secret, err := owner.channelState.RevocationProducer.
				AtIndex(height)
			require.NoError(t, err)
			nextSecret, err := owner.channelState.
				RevocationProducer.AtIndex(height + 1)
			require.NoError(t, err)

			otherShrincs := other.channelState.ShrincsFunding
			require.Equal(
				t, input.ShrincsRevocationHash(secret[:]),
				otherShrincs.RemoteRevHash,
			)
			require.Equal(
				t, input.ShrincsRevocationHash(nextSecret[:]),
				otherShrincs.RemoteNextRevHash.UnwrapOrFail(t),
			)
		}
	}

	assertState(0)
	for i := range 3 {
		addTestHTLC(t, alice, bob, i)
		require.NoError(t, ForceStateTransition(alice, bob))
		assertState(uint64(i + 1))
	}

	// No elliptic curve key of the commitment key ring pays out the
	// balances: neither output is a P2WSH output anymore.
	aliceCommitTx := alice.channelState.LocalCommitment.CommitTx
	for _, txOut := range aliceCommitTx.TxOut {
		if txscript.IsPayToMerkleRoot(txOut.PkScript) {
			continue
		}

		// What is left are the anchors and the HTLCs.
		require.Less(t, txOut.Value, int64(100_000))
	}

	// The database has the keys and both hashes.
	dbChans, err := alice.channelState.Db.FetchOpenChannels(
		alice.channelState.IdentityPub,
	)
	require.NoError(t, err)
	require.Len(t, dbChans, 1)
	require.Equal(
		t, alice.channelState.ShrincsFunding, dbChans[0].ShrincsFunding,
	)
	require.NotEqual(
		t, [32]byte{}, dbChans[0].ShrincsFunding.RemoteRevHash,
	)
	require.NotEqual(
		t, dbChans[0].ShrincsFunding.LocalKey,
		dbChans[0].ShrincsFunding.LocalCommitKey,
	)
}

// TestShrincsForceCloseSweeps checks that after a force close of a channel
// with SHRINCS funding keys, each party can sweep its commitment output with
// its SHRINCS commitment key, and not before the delay of the output.
func TestShrincsForceCloseSweeps(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	addTestHTLC(t, alice, bob, 0)
	require.NoError(t, ForceStateTransition(alice, bob))

	// Alice force closes. Her output is the to_local output of her
	// commitment, which she sweeps after her delay.
	summary, err := alice.ForceClose()
	require.NoError(t, err)
	commitTx := summary.CloseTx

	aliceRes := summary.ContractResolutions.UnwrapOrFail(t).CommitResolution
	require.NotNil(t, aliceRes)
	csvDelay := uint32(alice.channelState.LocalChanCfg.CsvDelay)
	require.Equal(t, csvDelay, aliceRes.MaturityDelay)

	toLocal, toRemote := shrincsCommitOutputs(
		t, alice, alice.channelState.LocalCommitment.CommitHeight,
	)
	require.Equal(
		t, outputIndex(t, commitTx, toLocal.PkScript()),
		aliceRes.SelfOutPoint.Index,
	)
	require.Equal(
		t, alice.channelState.ShrincsFunding.LocalCommitKeyLoc,
		aliceRes.SelfOutputSignDesc.KeyDesc.KeyLocator,
	)
	require.False(t, input.IsShrincsCommitRemoteLeaf(
		aliceRes.SelfOutputSignDesc.WitnessScript,
	))

	require.NoError(t, executeCommitOutputSpend(
		t, alice.Signer, commitTx, aliceRes.SelfOutPoint,
		aliceRes.SelfOutputSignDesc, input.ShrincsLocalCommitSpend,
		csvDelay,
	))
	err = executeCommitOutputSpend(
		t, alice.Signer, commitTx, aliceRes.SelfOutPoint,
		aliceRes.SelfOutputSignDesc, input.ShrincsLocalCommitSpend,
		csvDelay-1,
	)
	require.Error(t, err)
	require.True(
		t, txscript.IsErrorCode(err, txscript.ErrUnsatisfiedLockTime),
	)

	// Bob can't sweep the output of Alice, with any of his keys.
	require.Error(t, executeCommitOutputSpend(
		t, bob.Signer, commitTx, aliceRes.SelfOutPoint,
		aliceRes.SelfOutputSignDesc, input.ShrincsLocalCommitSpend,
		csvDelay,
	))

	// Bob sees the commitment of Alice on chain. His output is its
	// to_remote output, which he sweeps after one confirmation.
	commitTxHash := commitTx.TxHash()
	bobSummary, err := NewUnilateralCloseSummary(
		bob.channelState, bob.Signer, &chainntnfs.SpendDetail{
			SpendingTx:    commitTx,
			SpenderTxHash: &commitTxHash,
		}, bob.channelState.RemoteCommitment,
		bob.channelState.RemoteCurrentRevocation,
		fn.None[AuxLeafStore](), fn.None[AuxContractResolver](),
		fn.None[AuxSigner](),
	)
	require.NoError(t, err)

	bobRes := bobSummary.CommitResolution
	require.NotNil(t, bobRes)
	require.EqualValues(t, 1, bobRes.MaturityDelay)
	require.Equal(
		t, outputIndex(t, commitTx, toRemote.PkScript()),
		bobRes.SelfOutPoint.Index,
	)
	require.True(t, input.IsShrincsCommitRemoteLeaf(
		bobRes.SelfOutputSignDesc.WitnessScript,
	))

	require.NoError(t, executeCommitOutputSpend(
		t, bob.Signer, commitTx, bobRes.SelfOutPoint,
		bobRes.SelfOutputSignDesc, input.ShrincsRemoteCommitSpend, 1,
	))
	require.Error(t, executeCommitOutputSpend(
		t, bob.Signer, commitTx, bobRes.SelfOutPoint,
		bobRes.SelfOutputSignDesc, input.ShrincsRemoteCommitSpend, 0,
	))
	require.Error(t, executeCommitOutputSpend(
		t, alice.Signer, commitTx, bobRes.SelfOutPoint,
		bobRes.SelfOutputSignDesc, input.ShrincsRemoteCommitSpend, 1,
	))
}

// TestShrincsBreachRetribution checks that when a party of a channel with
// SHRINCS funding keys broadcasts a revoked commitment, the other party can
// sweep both outputs of that commitment: the to_local output through its
// revocation path, with the secret of the commitment, and its own to_remote
// output.
func TestShrincsBreachRetribution(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	// Bob keeps his first commitment, with the signature of Alice for it,
	// which the channel then moves past.
	revokedTx, err := bob.getSignedCommitTx()
	require.NoError(t, err)
	require.NoError(t, executeFundingSpend(t, bob, revokedTx, p2mrFlags))

	addTestHTLC(t, alice, bob, 0)
	require.NoError(t, ForceStateTransition(alice, bob))

	// Bob broadcasts the revoked commitment. Alice knows its secret.
	retribution, err := NewBreachRetribution(
		alice.channelState, 0, 101, revokedTx, fn.None[AuxLeafStore](),
		fn.None[AuxContractResolver](), fn.None[AuxSigner](),
	)
	require.NoError(t, err)
	require.NotNil(t, retribution.RemoteOutputSignDesc)
	require.NotNil(t, retribution.LocalOutputSignDesc)

	toLocal, toRemote := shrincsCommitOutputs(t, bob, 0)
	require.Equal(
		t, outputIndex(t, revokedTx, toLocal.PkScript()),
		retribution.RemoteOutpoint.Index,
	)
	require.Equal(
		t, outputIndex(t, revokedTx, toRemote.PkScript()),
		retribution.LocalOutpoint.Index,
	)

	// The balance of Bob goes to Alice right away.
	secret, err := bob.channelState.RevocationProducer.AtIndex(0)
	require.NoError(t, err)
	require.Equal(
		t, secret[:],
		retribution.RemoteOutputSignDesc.DoubleTweak.Serialize(),
	)
	require.NoError(t, executeCommitOutputSpend(
		t, alice.Signer, revokedTx, retribution.RemoteOutpoint,
		*retribution.RemoteOutputSignDesc,
		input.ShrincsCommitmentRevoke, 0,
	))

	// Her own balance on that commitment as well, after one block.
	require.NoError(t, executeCommitOutputSpend(
		t, alice.Signer, revokedTx, retribution.LocalOutpoint,
		*retribution.LocalOutputSignDesc,
		input.ShrincsRemoteCommitSpend, 1,
	))

	// With the secret of another commitment, the revocation path stays
	// closed: Alice can't take the balance of a commitment that Bob has
	// not revoked.
	wrongSecret := *retribution.RemoteOutputSignDesc
	otherSecret, err := bob.channelState.RevocationProducer.AtIndex(1)
	require.NoError(t, err)
	wrongSecret.DoubleTweak, _ = btcec.PrivKeyFromBytes(otherSecret[:])
	err = executeCommitOutputSpend(
		t, alice.Signer, revokedTx, retribution.RemoteOutpoint,
		wrongSecret, input.ShrincsCommitmentRevoke, 0,
	)
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(err, txscript.ErrEqualVerify))

	// Bob knows the secret too, but the revocation path needs the key of
	// Alice.
	require.Error(t, executeCommitOutputSpend(
		t, bob.Signer, revokedTx, retribution.RemoteOutpoint,
		*retribution.RemoteOutputSignDesc,
		input.ShrincsCommitmentRevoke, 0,
	))

	// The sign descriptors are stored by the breach arbiter, and must
	// still work when they are read back.
	for _, desc := range []*input.SignDescriptor{
		retribution.RemoteOutputSignDesc,
		retribution.LocalOutputSignDesc,
	} {
		var b bytes.Buffer
		require.NoError(t, input.WriteSignDescriptor(&b, desc))

		var restored input.SignDescriptor
		require.NoError(t, input.ReadSignDescriptor(&b, &restored))
		require.Equal(t, desc.WitnessScript, restored.WitnessScript)
	}
}

// TestShrincsRevocationHashValidation checks that a party of a channel with
// SHRINCS funding keys only accepts a revocation whose secret is the one
// behind the revocation hash of the revoked commitment, and that it needs
// the hash of every new commitment of the other party.
func TestShrincsRevocationHashValidation(t *testing.T) {
	t.Parallel()

	// revocation takes a channel to the point where Bob has a revocation
	// for Alice in hand.
	revocation := func(t *testing.T) (*LightningChannel,
		*LightningChannel, *lnwire.RevokeAndAck) {

		alice, bob, err := CreateTestChannels(t, shrincsChanType)
		require.NoError(t, err)

		addTestHTLC(t, alice, bob, 0)
		newCommit, err := alice.SignNextCommitment(ctxb)
		require.NoError(t, err)
		err = bob.ReceiveNewCommitment(newCommit.CommitSigs)
		require.NoError(t, err)

		revMsg, _, _, err := bob.RevokeCurrentCommitment()
		require.NoError(t, err)

		// The revocation carries the hash of the commitment that its
		// next commitment point is for.
		producer := bob.channelState.RevocationProducer
		nextSecret, err := producer.AtIndex(2)
		require.NoError(t, err)
		require.Equal(
			t, input.ShrincsRevocationHash(nextSecret[:]),
			*lnwire.ShrincsRevHash(revMsg.ShrincsRevocationHash),
		)

		return alice, bob, revMsg
	}

	t.Run("valid revocation", func(t *testing.T) {
		t.Parallel()

		alice, _, revMsg := revocation(t)
		before := *alice.channelState.ShrincsFunding

		_, _, err := alice.ReceiveRevocation(revMsg)
		require.NoError(t, err)

		// The hashes moved along with the revocation points.
		after := alice.channelState.ShrincsFunding
		require.Equal(
			t, before.RemoteNextRevHash.UnwrapOrFail(t),
			after.RemoteRevHash,
		)
		require.Equal(
			t, *lnwire.ShrincsRevHash(revMsg.ShrincsRevocationHash),
			after.RemoteNextRevHash.UnwrapOrFail(t),
		)
	})

	t.Run("revocation without next hash", func(t *testing.T) {
		t.Parallel()

		alice, _, revMsg := revocation(t)
		revMsg.ShrincsRevocationHash = lnwire.SomeShrincsRevHash(nil)

		_, _, err := alice.ReceiveRevocation(revMsg)
		require.ErrorIs(t, err, ErrNoShrincsRevHash)
	})

	t.Run("secret not behind the hash", func(t *testing.T) {
		t.Parallel()

		// Bob gave Alice a revocation hash for his first commitment
		// that isn't the hash of its secret. His revocation of that
		// commitment then has the right secret for the commitment
		// point, with which Alice still couldn't claim the to_local
		// output of that commitment. She must refuse it, and keep
		// her state as it was.
		alice, _, revMsg := revocation(t)
		alice.channelState.ShrincsFunding.RemoteRevHash[0] ^= 1
		before := *alice.channelState.ShrincsFunding
		storeBefore := alice.channelState.RevocationStore

		_, _, err := alice.ReceiveRevocation(revMsg)
		require.ErrorIs(t, err, ErrShrincsRevHashMismatch)
		require.Equal(t, before, *alice.channelState.ShrincsFunding)
		require.Equal(
			t, storeBefore, alice.channelState.RevocationStore,
		)
		_, err = alice.channelState.RevocationStore.LookUp(0)
		require.Error(t, err)
	})

	t.Run("no hash for the next commitment", func(t *testing.T) {
		t.Parallel()

		// Without the revocation hash of the next commitment of Bob,
		// Alice can't build that commitment.
		alice, bob, err := CreateTestChannels(t, shrincsChanType)
		require.NoError(t, err)
		alice.channelState.ShrincsFunding.RemoteNextRevHash =
			fn.None[[32]byte]()

		addTestHTLC(t, alice, bob, 0)
		_, err = alice.SignNextCommitment(ctxb)
		require.ErrorIs(t, err, ErrNoShrincsRevHash)
	})

	t.Run("commitment for another hash", func(t *testing.T) {
		t.Parallel()

		// If Alice builds the commitment of Bob for another hash than
		// the one of his secret, her signature is for a transaction
		// that Bob doesn't have, and he refuses it.
		alice, bob, err := CreateTestChannels(t, shrincsChanType)
		require.NoError(t, err)
		alice.channelState.ShrincsFunding.RemoteNextRevHash =
			fn.Some([32]byte{7})

		addTestHTLC(t, alice, bob, 0)
		newCommit, err := alice.SignNextCommitment(ctxb)
		require.NoError(t, err)

		err = bob.ReceiveNewCommitment(newCommit.CommitSigs)
		require.ErrorContains(t, err, "invalid shrincs signature")
	})
}

// TestShrincsCloseReserve checks the number of stateful signatures of a
// SHRINCS funding key that are held back for closing its channel.
func TestShrincsCloseReserve(t *testing.T) {
	t.Parallel()

	// A commitment holds 483 HTLCs in each direction at most.
	const maxHtlcs = 2 * 483

	tests := []struct {
		name       string
		capacity   uint64
		maxHtlcs   uint64
		configured uint64
		reserve    uint64
	}{{
		name:     "default of the default tree",
		capacity: 1 << 16,
		maxHtlcs: maxHtlcs,
		reserve:  maxHtlcs + ShrincsCloseMargin,
	}, {
		name:     "default of the deepest tree",
		capacity: 1 << 22,
		maxHtlcs: maxHtlcs,
		reserve:  maxHtlcs + ShrincsCloseMargin,
	}, {
		name:     "default follows the htlc limits",
		capacity: 1 << 16,
		maxHtlcs: 20,
		reserve:  20 + ShrincsCloseMargin,
	}, {
		name:     "default capped at half of a small tree",
		capacity: 1 << 10,
		maxHtlcs: maxHtlcs,
		reserve:  1 << 9,
	}, {
		name:     "default capped at half of a tiny tree",
		capacity: 1 << 3,
		maxHtlcs: maxHtlcs,
		reserve:  4,
	}, {
		name:       "configured",
		capacity:   1 << 16,
		maxHtlcs:   maxHtlcs,
		configured: 5000,
		reserve:    5000,
	}, {
		name:       "configured below the default",
		capacity:   1 << 16,
		maxHtlcs:   maxHtlcs,
		configured: 1,
		reserve:    1,
	}, {
		name:       "configured capped at half of the tree",
		capacity:   1 << 16,
		maxHtlcs:   maxHtlcs,
		configured: 1 << 20,
		reserve:    1 << 15,
	}, {
		name:     "key without stateful signatures",
		capacity: 1,
		maxHtlcs: maxHtlcs,
		reserve:  0,
	}}
	for _, test := range tests {
		require.Equal(
			t, test.reserve, ShrincsCloseReserve(
				test.capacity, test.maxHtlcs, test.configured,
			), test.name,
		)
	}
}

// TestShrincsKeyReserve checks that a channel knows how many stateful
// signatures its SHRINCS funding key has left, and with it when the key is
// down to its reserve: every commitment that is signed for the remote party
// takes one, up to the point where none are left.
func TestShrincsKeyReserve(t *testing.T) {
	// This test changes the tree depth of test channels, so it can't run
	// in parallel with the other tests.
	oldDepth := testShrincsTreeDepth
	testShrincsTreeDepth = 3
	defer func() {
		testShrincsTreeDepth = oldDepth
	}()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	// A key of depth 3 signs eight times, and the setup of the channel
	// used the first signature of each key. The default reserve is half
	// of such a small key.
	const capacity, defaultReserve = 8, 4

	keyReserve := func(channel *LightningChannel,
		configured uint64) (uint64, uint64) {

		t.Helper()

		left, reserve, ok := channel.ShrincsKeyReserve(configured)
		require.True(t, ok)

		return left, reserve
	}

	for used := uint64(1); used < capacity; used++ {
		for _, channel := range []*LightningChannel{alice, bob} {
			left, reserve := keyReserve(channel, 0)
			require.Equal(t, capacity-used, left)
			require.EqualValues(t, defaultReserve, reserve)

			// A configured reserve replaces the default, and
			// doesn't change what is left.
			left, reserve = keyReserve(channel, 2)
			require.Equal(t, capacity-used, left)
			require.EqualValues(t, 2, reserve)

			// What is left is what the database has.
			dbLeft, ok := channel.channelState.
				ShrincsSignaturesLeft()
			require.True(t, ok)
			require.Equal(t, left, dbLeft)
		}

		// The key is down to its reserve after four signatures: that
		// is where a link would ask for a cooperative close, with
		// four signatures to spare.
		left, reserve := keyReserve(alice, 0)
		require.Equal(
			t, used >= capacity-defaultReserve, left <= reserve,
		)

		// Each party signs one commitment for the other.
		addTestHTLC(t, alice, bob, int(used-1))
		require.NoError(t, ForceStateTransition(alice, bob))
	}

	// Nothing is left, and it stays that way: a refused signature still
	// takes a counter, but can't take what isn't there.
	left, _ := keyReserve(alice, 0)
	require.Zero(t, left)

	addTestHTLC(t, alice, bob, capacity-1)
	_, err = alice.SignNextCommitment(ctxb)
	require.ErrorIs(t, err, ErrShrincsKeyExhausted)
	left, _ = keyReserve(alice, 0)
	require.Zero(t, left)

	// A channel of another type has no such key.
	plainAlice, _, err := CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit|
			channeldb.AnchorOutputsBit,
	)
	require.NoError(t, err)
	_, _, ok := plainAlice.ShrincsKeyReserve(0)
	require.False(t, ok)
	_, ok = plainAlice.channelState.ShrincsSignaturesLeft()
	require.False(t, ok)
}

// TestShrincsRecoveredKeys checks what a channel with SHRINCS funding keys
// does once its keys are recovered keys, whose state counters can't be
// trusted: it signs no commitment for the remote party anymore, counts as
// out of stateful signatures, and still gets its funds back, with stateless
// signatures that the witness types of its sweeps are sized for.
func TestShrincsRecoveredKeys(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, shrincsChanType)
	require.NoError(t, err)

	addTestHTLC(t, alice, bob, 0)
	require.NoError(t, ForceStateTransition(alice, bob))

	shrincsFunding := alice.channelState.ShrincsFunding
	signer, ok := alice.Signer.(*input.MockSigner)
	require.True(t, ok)

	// With keys of its own, the channel has stateful signatures left,
	// and sweeps its outputs with the usual witness types.
	state, ok := alice.ShrincsFundingKeyState()
	require.True(t, ok)
	require.Equal(t, input.ShrincsKeyLive, state)
	left, _, ok := alice.ShrincsKeyReserve(0)
	require.True(t, ok)
	require.Positive(t, left)

	witnessType := func(
		stateful input.StandardWitnessType) input.StandardWitnessType {

		return input.ShrincsWitnessType(
			alice.Signer, shrincsFunding.LocalCommitKeyLoc,
			input.ShrincsCommitTreeDepth, stateful,
		)
	}
	require.Equal(
		t, input.ShrincsLocalCommitSpend,
		witnessType(input.ShrincsLocalCommitSpend),
	)

	// A signer without SHRINCS keys knows no key state, and a witness
	// type that is not signed with a SHRINCS key has no other form.
	require.Equal(
		t, input.ShrincsLocalCommitSpend, input.ShrincsWitnessType(
			&input.MockSigner{}, shrincsFunding.LocalCommitKeyLoc,
			input.ShrincsCommitTreeDepth,
			input.ShrincsLocalCommitSpend,
		),
	)
	signer.SetShrincsKeyRecovered(shrincsFunding.LocalKeyLoc)
	signer.SetShrincsKeyRecovered(shrincsFunding.LocalCommitKeyLoc)
	require.Equal(
		t, input.CommitmentTimeLock,
		witnessType(input.CommitmentTimeLock),
	)

	// The keys are recovered keys now.
	state, ok = alice.ShrincsFundingKeyState()
	require.True(t, ok)
	require.Equal(t, input.ShrincsKeyRecovered, state)
	left, reserve, ok := alice.ShrincsKeyReserve(0)
	require.True(t, ok)
	require.Zero(t, left)
	require.Positive(t, reserve)

	for _, stateful := range []input.StandardWitnessType{
		input.ShrincsLocalCommitSpend, input.ShrincsRemoteCommitSpend,
		input.ShrincsCommitmentRevoke,
	} {
		stateless := witnessType(stateful)
		require.NotEqual(t, stateful, stateless)
		require.Equal(
			t, input.StatelessShrincsWitnessType(stateful),
			input.WitnessType(stateless),
		)
		require.Equal(
			t, input.WitnessType(stateful),
			input.StatefulShrincsWitnessType(stateless),
		)
		require.False(t, input.HasStatefulSignature(stateless))
	}

	// Alice doesn't sign another commitment for Bob: her signature would
	// be a stateless one, which the fee of a commitment doesn't pay for.
	addTestHTLC(t, alice, bob, 1)
	_, err = alice.SignNextCommitment(ctxb)
	require.ErrorIs(t, err, ErrShrincsKeyExhausted)

	// She goes to chain with a stateless signature of her own.
	alice.ResetState()
	summary, err := alice.ForceClose()
	require.NoError(t, err)
	commitTx := summary.CloseTx

	witness := commitTx.TxIn[0].Witness
	require.Len(t, witness, 4)
	require.True(
		t, txscript.IsStatelessShrincsSig(witness[0]) !=
			txscript.IsStatelessShrincsSig(witness[1]),
	)
	require.NoError(t, executeFundingSpend(
		t, alice, commitTx, p2mrTripwireFlags,
	))

	// Her output is swept with a stateless signature too, which the
	// witness type for the state of her key is sized for.
	aliceRes := summary.ContractResolutions.UnwrapOrFail(t).CommitResolution
	require.NotNil(t, aliceRes)
	csvDelay := uint32(alice.channelState.LocalChanCfg.CsvDelay)
	require.NoError(t, executeCommitOutputSpend(
		t, alice.Signer, commitTx, aliceRes.SelfOutPoint,
		aliceRes.SelfOutputSignDesc,
		witnessType(input.ShrincsLocalCommitSpend), csvDelay,
	))

	// Bob's keys are his own. He sweeps his output from the commitment
	// of Alice with a stateful signature.
	commitTxHash := commitTx.TxHash()
	bobSummary, err := NewUnilateralCloseSummary(
		bob.channelState, bob.Signer, &chainntnfs.SpendDetail{
			SpendingTx:    commitTx,
			SpenderTxHash: &commitTxHash,
		}, bob.channelState.RemoteCommitment,
		bob.channelState.RemoteCurrentRevocation,
		fn.None[AuxLeafStore](), fn.None[AuxContractResolver](),
		fn.None[AuxSigner](),
	)
	require.NoError(t, err)
	bobRes := bobSummary.CommitResolution
	require.NotNil(t, bobRes)

	bobType := input.ShrincsWitnessType(
		bob.Signer, bobRes.SelfOutputSignDesc.KeyDesc.KeyLocator,
		input.ShrincsCommitTreeDepth, input.ShrincsRemoteCommitSpend,
	)
	require.Equal(t, input.ShrincsRemoteCommitSpend, bobType)
	require.NoError(t, executeCommitOutputSpend(
		t, bob.Signer, commitTx, bobRes.SelfOutPoint,
		bobRes.SelfOutputSignDesc, bobType, 1,
	))
}
