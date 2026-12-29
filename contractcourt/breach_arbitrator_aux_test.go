package contractcourt

import (
	crand "crypto/rand"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// auxBreachTestKeys holds the keys the breached aux HTLC outputs of a test
// are derived from.
type auxBreachTestKeys struct {
	revokeBasePub *btcec.PublicKey
	commitSecret  *btcec.PrivateKey
	revokeKey     *btcec.PublicKey
}

// newAuxBreachTestKeys generates a random set of breach test keys.
func newAuxBreachTestKeys(t *testing.T) *auxBreachTestKeys {
	t.Helper()

	revokeBasePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	commitSecret, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return &auxBreachTestKeys{
		revokeBasePub: revokeBasePriv.PubKey(),
		commitSecret:  commitSecret,
		revokeKey: input.DeriveRevocationPubkey(
			revokeBasePriv.PubKey(), commitSecret.PubKey(),
		),
	}
}

// secondLevelPkScript returns the pkScript of the second-level output that
// is expected for the given second-level tap tweak.
func (k *auxBreachTestKeys) secondLevelPkScript(t *testing.T,
	tapTweak [32]byte) []byte {

	t.Helper()

	outputKey := txscript.ComputeTaprootOutputKey(
		k.revokeKey, tapTweak[:],
	)
	pkScript, err := input.PayToTaprootScript(outputKey)
	require.NoError(t, err)

	return pkScript
}

// randomTapTweak returns a random second-level tap tweak.
func randomTapTweak(t *testing.T) [32]byte {
	t.Helper()

	var tweak [32]byte
	_, err := crand.Read(tweak[:])
	require.NoError(t, err)

	return tweak
}

// randomPkScript returns the pkScript of a random taproot key.
func randomPkScript(t *testing.T) []byte {
	t.Helper()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pkScript, err := input.PayToTaprootScript(key.PubKey())
	require.NoError(t, err)

	return pkScript
}

// htlcOutput returns a breached first-level HTLC output of the given type
// at the given commitment output index. With aux set the output carries a
// resolution request template and a first-level blob, like the HTLC of an
// aux channel does.
func (k *auxBreachTestKeys) htlcOutput(t *testing.T, index uint32,
	witnessType input.StandardWitnessType, tapTweak [32]byte,
	aux bool) breachedOutput {

	t.Helper()

	bo := breachedOutput{
		amt:         1000,
		outpoint:    wire.OutPoint{Index: index},
		witnessType: witnessType,
		signDesc: input.SignDescriptor{
			KeyDesc: keychain.KeyDescriptor{
				PubKey: k.revokeBasePub,
			},
			DoubleTweak: k.commitSecret,
			Output: &wire.TxOut{
				Value:    1000,
				PkScript: randomPkScript(t),
			},
		},
		secondLevelTapTweak: tapTweak,
	}

	if aux {
		incoming := witnessType == input.TaprootHtlcAcceptedRevoke
		bo.resolveReq = &lnwallet.ResolutionReq{
			Type:         witnessType,
			HtlcID:       fn.Some(uint64(index)),
			HtlcIncoming: fn.Some(incoming),
			KeyRing:      &lnwallet.CommitmentKeyRing{},
		}
		bo.resolutionBlob = fn.Some(tlv.Blob{0xf1, byte(index)})
	}

	return bo
}

// secondLevelSpend returns the spend of the breached output at the given
// index by a transaction with the given outputs, whose input at
// spenderInputIndex is the one that took the HTLC to the second level. A
// script path spend carries more than one witness element, so the spend is
// not taken for our own revocation spend.
func secondLevelSpend(index int, spenderInputIndex uint32,
	spendingTx *wire.MsgTx) spend {

	for len(spendingTx.TxIn) <= int(spenderInputIndex) {
		spendingTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{
				Index: uint32(len(spendingTx.TxIn)),
			},
		})
	}
	spendingTx.TxIn[spenderInputIndex].Witness = wire.TxWitness{
		{1}, {2}, {3},
	}

	txHash := spendingTx.TxHash()

	return spend{
		index: index,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        spendingTx,
			SpenderTxHash:     &txHash,
			SpenderInputIndex: spenderInputIndex,
			SpendingHeight:    500,
		},
	}
}

// auxTestResolver is an AuxContractResolver that records the requests it
// receives and answers them with a canned blob or error.
type auxTestResolver struct {
	reqs []lnwallet.ResolutionReq
	blob tlv.Blob
	err  error
}

// ResolveContract records the request and returns the canned answer.
func (r *auxTestResolver) ResolveContract(
	req lnwallet.ResolutionReq) fn.Result[tlv.Blob] {

	r.reqs = append(r.reqs, req)
	if r.err != nil {
		return fn.Err[tlv.Blob](r.err)
	}

	return fn.Ok(r.blob)
}

// TestFindSecondLevelOutputIndex verifies that findSecondLevelOutputIndex
// correctly identifies the HTLC output in second-level transactions, including
// batched txs with multiple inputs and a wallet change output where input
// indices diverge from output indices, and transactions in which several
// outputs carry the same second-level script.
func TestFindSecondLevelOutputIndex(t *testing.T) {
	t.Parallel()

	keys := newAuxBreachTestKeys(t)
	tapTweak := randomTapTweak(t)
	expectedPkScript := keys.secondLevelPkScript(t, tapTweak)
	unrelatedPkScript := randomPkScript(t)

	bo := keys.htlcOutput(
		t, 0, input.TaprootHtlcAcceptedRevoke, tapTweak, true,
	)

	txOut := func(pkScript []byte, value int64) *wire.TxOut {
		return &wire.TxOut{PkScript: pkScript, Value: value}
	}

	tests := []struct {
		name              string
		outputs           []*wire.TxOut
		spenderInputIndex uint32
		claimed           []uint32
		expectedIndex     uint32
		expectErr         bool
	}{{
		// Simple 1-input-1-output second-level tx.
		name:    "single output matches",
		outputs: []*wire.TxOut{txOut(expectedPkScript, 50_000)},
	}, {
		// Batched tx: wallet UTXO input adds a change output before
		// the HTLC output.
		name: "batched tx - HTLC at index 1",
		outputs: []*wire.TxOut{
			txOut(unrelatedPkScript, 100_000),
			txOut(expectedPkScript, 50_000),
		},
		expectedIndex: 1,
	}, {
		// Batched tx: HTLC output first, change output second, with
		// the HTLC spent by the second input.
		name: "batched tx - HTLC at index 0",
		outputs: []*wire.TxOut{
			txOut(expectedPkScript, 50_000),
			txOut(unrelatedPkScript, 100_000),
		},
		spenderInputIndex: 1,
	}, {
		// Batched tx with 3 outputs: HTLC in the middle.
		name: "batched tx - HTLC at index 1 of 3",
		outputs: []*wire.TxOut{
			txOut(unrelatedPkScript, 100_000),
			txOut(expectedPkScript, 50_000),
			txOut(unrelatedPkScript, 200_000),
		},
		spenderInputIndex: 2,
		expectedIndex:     1,
	}, {
		// Two HTLCs with the same second-level script in one tx that
		// pairs inputs with outputs: the output at the index of the
		// spending input is the one that belongs to the HTLC.
		name: "same script twice - spender index wins",
		outputs: []*wire.TxOut{
			txOut(expectedPkScript, 50_000),
			txOut(expectedPkScript, 60_000),
		},
		spenderInputIndex: 1,
		expectedIndex:     1,
	}, {
		// The output at the spender index was already assigned to
		// another breached output, so the next match is taken.
		name: "same script twice - claimed output skipped",
		outputs: []*wire.TxOut{
			txOut(expectedPkScript, 50_000),
			txOut(expectedPkScript, 60_000),
		},
		claimed:       []uint32{0},
		expectedIndex: 1,
	}, {
		// Every matching output is taken: nothing is left for this
		// HTLC, and it must not be mapped onto one of them a second
		// time.
		name: "same script twice - all claimed",
		outputs: []*wire.TxOut{
			txOut(expectedPkScript, 50_000),
			txOut(expectedPkScript, 60_000),
		},
		claimed:   []uint32{0, 1},
		expectErr: true,
	}, {
		// No matching output: should error.
		name:      "no match",
		outputs:   []*wire.TxOut{txOut(unrelatedPkScript, 50_000)},
		expectErr: true,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tx := &wire.MsgTx{TxOut: tc.outputs}
			txHash := tx.TxHash()
			claimed := func(op wire.OutPoint) bool {
				require.Equal(t, txHash, op.Hash)

				for _, idx := range tc.claimed {
					if op.Index == idx {
						return true
					}
				}

				return false
			}

			idx, err := findSecondLevelOutputIndex(
				&bo, tx, tc.spenderInputIndex, claimed,
			)
			if tc.expectErr {
				require.ErrorIs(
					t, err, errSecondLevelOutputNotFound,
				)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.expectedIndex, idx)
		})
	}
}

// TestConvertToSecondLevelRevokeAuxGate asserts which output of the
// second-level transaction a breached HTLC is morphed onto. For an aux
// channel HTLC the output is located by its script, as the transaction may
// carry inputs and outputs that shift the indexes. For any other channel the
// output at the index of the spending input is used, exactly as before, even
// if a script match would point elsewhere.
func TestConvertToSecondLevelRevokeAuxGate(t *testing.T) {
	t.Parallel()

	keys := newAuxBreachTestKeys(t)
	tapTweak := randomTapTweak(t)
	secondLevelScript := keys.secondLevelPkScript(t, tapTweak)
	otherScript := randomPkScript(t)

	// The HTLC is spent by input 0, but its second-level output sits at
	// index 1.
	newSpend := func() spend {
		return secondLevelSpend(0, 0, &wire.MsgTx{
			TxOut: []*wire.TxOut{
				{PkScript: otherScript, Value: 700},
				{PkScript: secondLevelScript, Value: 900},
			},
		})
	}

	for _, aux := range []bool{true, false} {
		bo := keys.htlcOutput(
			t, 0, input.TaprootHtlcAcceptedRevoke, tapTweak, aux,
		)
		breachInfo := &retributionInfo{
			breachedOutputs: []breachedOutput{bo},
		}
		resolver := &auxTestResolver{blob: tlv.Blob{0x02}}

		s := newSpend()
		err := convertToSecondLevelRevoke(
			&breachInfo.breachedOutputs[0], breachInfo, s.detail,
			fn.Some[lnwallet.AuxContractResolver](resolver),
		)
		require.NoError(t, err)

		converted := breachInfo.breachedOutputs[0]
		require.Equal(
			t, input.TaprootHtlcSecondLevelRevoke,
			converted.witnessType,
		)

		wantIndex, wantAmt, wantScript := uint32(0), int64(700),
			otherScript
		if aux {
			wantIndex, wantAmt, wantScript = 1, 900,
				secondLevelScript
		}
		require.Equal(t, wire.OutPoint{
			Hash:  s.detail.SpendingTx.TxHash(),
			Index: wantIndex,
		}, converted.outpoint)
		require.EqualValues(t, wantAmt, converted.amt)
		require.Equal(t, wantAmt, converted.signDesc.Output.Value)
		require.Equal(
			t, wantScript, converted.signDesc.Output.PkScript,
		)

		// Only an aux channel HTLC is resolved again.
		if !aux {
			require.Empty(t, resolver.reqs)
			require.True(t, converted.resolutionBlob.IsNone())

			continue
		}

		// The request targets the second-level revocation of the
		// same HTLC, direction included, and carries the confirmed
		// second-level transaction.
		require.Len(t, resolver.reqs, 1)
		req := resolver.reqs[0]
		require.Equal(
			t, input.WitnessType(
				input.TaprootHtlcSecondLevelRevoke,
			), req.Type,
		)
		require.Equal(t, fn.Some(true), req.HtlcIncoming)
		require.Equal(t, fn.Some(uint64(0)), req.HtlcID)

		secondLevel, err := req.SecondLevel.UnwrapOrErr(
			errors.New("no second-level info"),
		)
		require.NoError(t, err)
		require.Equal(t, s.detail.SpendingTx, secondLevel.Tx)
		require.EqualValues(t, 500, secondLevel.BlockHeight)

		// The blob resolved for the commitment output is replaced by
		// the one resolved for the second-level output.
		require.Equal(
			t, fn.Some(tlv.Blob{0x02}), converted.resolutionBlob,
		)

		// The template itself is left untouched for later use.
		require.Equal(
			t, input.WitnessType(input.TaprootHtlcAcceptedRevoke),
			bo.resolveReq.Type,
		)
		require.True(t, bo.resolveReq.SecondLevel.IsNone())
	}
}

// TestConvertToSecondLevelRevokeResolveFailure asserts that a failing aux
// resolver does not hold up the conversion of an HTLC that was taken to the
// second level. The output is still morphed, so its BTC value is swept, but
// the blob that was resolved for the commitment output is dropped: carried
// along, it would make every justice transaction that includes the output
// invalid for the aux sweeper and stall the whole breach.
func TestConvertToSecondLevelRevokeResolveFailure(t *testing.T) {
	t.Parallel()

	keys := newAuxBreachTestKeys(t)
	tapTweak := randomTapTweak(t)
	bo := keys.htlcOutput(
		t, 0, input.TaprootHtlcOfferedRevoke, tapTweak, true,
	)
	breachInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{bo},
	}
	require.True(t, bo.resolutionBlob.IsSome())

	s := secondLevelSpend(0, 0, &wire.MsgTx{
		TxOut: []*wire.TxOut{{
			PkScript: keys.secondLevelPkScript(t, tapTweak),
			Value:    900,
		}},
	})
	resolver := &auxTestResolver{err: errors.New("cannot resolve")}

	err := convertToSecondLevelRevoke(
		&breachInfo.breachedOutputs[0], breachInfo, s.detail,
		fn.Some[lnwallet.AuxContractResolver](resolver),
	)
	require.NoError(t, err)
	require.Len(t, resolver.reqs, 1)

	converted := breachInfo.breachedOutputs[0]
	require.Equal(
		t, input.TaprootHtlcSecondLevelRevoke, converted.witnessType,
	)
	require.EqualValues(t, 900, converted.amt)
	require.True(t, converted.resolutionBlob.IsNone())
}

// TestUpdateBreachInfoSecondLevelOutputNotFound asserts what happens when
// the second-level output of an aux channel HTLC cannot be located in the
// transaction that spent it. The breached output must be left exactly as it
// was, not half converted, and it is then dropped from the breach without
// its value being reported as claimed: its outpoint is spent, so keeping it
// would have the next spend notification replay the very same spend, and
// counting it would report funds as recovered that were not.
func TestUpdateBreachInfoSecondLevelOutputNotFound(t *testing.T) {
	t.Parallel()

	keys := newAuxBreachTestKeys(t)
	lost := keys.htlcOutput(
		t, 1, input.TaprootHtlcAcceptedRevoke, randomTapTweak(t), true,
	)
	keptTweak := randomTapTweak(t)
	kept := keys.htlcOutput(
		t, 2, input.TaprootHtlcOfferedRevoke, keptTweak, true,
	)

	// The transaction that spends the first HTLC has no output with the
	// expected second-level script.
	lostSpend := secondLevelSpend(0, 0, &wire.MsgTx{
		TxOut: []*wire.TxOut{{
			PkScript: randomPkScript(t), Value: 900,
		}},
	})

	// Converting it directly fails without touching the output.
	breachInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{lost, kept},
	}
	resolver := &auxTestResolver{blob: tlv.Blob{0x02}}
	auxResolver := fn.Some[lnwallet.AuxContractResolver](resolver)

	err := convertToSecondLevelRevoke(
		&breachInfo.breachedOutputs[0], breachInfo, lostSpend.detail,
		auxResolver,
	)
	require.ErrorIs(t, err, errSecondLevelOutputNotFound)
	require.Equal(t, lost, breachInfo.breachedOutputs[0])
	require.Empty(t, resolver.reqs)

	// Applied as a spend, the output is dropped and nothing is counted.
	// The other HTLC, spent to the second level properly in the same
	// batch, is converted as usual.
	keptSpend := secondLevelSpend(1, 0, &wire.MsgTx{
		TxOut: []*wire.TxOut{{
			PkScript: keys.secondLevelPkScript(t, keptTweak),
			Value:    800,
		}},
	})
	total, revoked := updateBreachInfo(
		breachInfo, []spend{lostSpend, keptSpend}, auxResolver,
	)
	require.Zero(t, total)
	require.Zero(t, revoked)

	require.Len(t, breachInfo.breachedOutputs, 1)
	remaining := breachInfo.breachedOutputs[0]
	require.Equal(
		t, input.TaprootHtlcSecondLevelRevoke, remaining.witnessType,
	)
	require.EqualValues(t, 800, remaining.amt)
	require.Equal(
		t, keptSpend.detail.SpendingTx.TxHash(),
		remaining.outpoint.Hash,
	)
}

// TestUpdateBreachInfoSharedSecondLevelScript asserts that two aux channel
// HTLCs whose second-level outputs share a script, bundled into one
// second-level transaction, are morphed onto two different outputs. Mapping
// both onto the first match would put the same outpoint into the justice
// transaction twice, which makes it invalid and stalls the whole breach.
func TestUpdateBreachInfoSharedSecondLevelScript(t *testing.T) {
	t.Parallel()

	keys := newAuxBreachTestKeys(t)

	// The second-level script depends on keys, the CSV delay and the aux
	// leaf only, so two HTLCs with the same aux leaf share it.
	tapTweak := randomTapTweak(t)
	sharedScript := keys.secondLevelPkScript(t, tapTweak)

	breachInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{
			keys.htlcOutput(
				t, 1, input.TaprootHtlcAcceptedRevoke,
				tapTweak, true,
			),
			keys.htlcOutput(
				t, 2, input.TaprootHtlcAcceptedRevoke,
				tapTweak, true,
			),
		},
	}

	// One transaction takes both HTLCs to the second level, the first
	// HTLC through its second input and vice versa.
	bundle := &wire.MsgTx{
		TxOut: []*wire.TxOut{
			{PkScript: sharedScript, Value: 900},
			{PkScript: sharedScript, Value: 800},
		},
	}
	spends := []spend{
		secondLevelSpend(0, 1, bundle),
		secondLevelSpend(1, 0, bundle),
	}
	require.Equal(
		t, spends[0].detail.SpendingTx, spends[1].detail.SpendingTx,
	)

	resolver := &auxTestResolver{blob: tlv.Blob{0x02}}
	updateBreachInfo(
		breachInfo, spends,
		fn.Some[lnwallet.AuxContractResolver](resolver),
	)

	require.Len(t, breachInfo.breachedOutputs, 2)
	first, second := breachInfo.breachedOutputs[0],
		breachInfo.breachedOutputs[1]

	// Each HTLC follows the input that spent it.
	bundleHash := bundle.TxHash()
	require.Equal(
		t, wire.OutPoint{Hash: bundleHash, Index: 1}, first.outpoint,
	)
	require.EqualValues(t, 800, first.amt)
	require.Equal(
		t, wire.OutPoint{Hash: bundleHash, Index: 0}, second.outpoint,
	)
	require.EqualValues(t, 900, second.amt)
}

// TestBreachSweepSessionAuxSecondLevel verifies that a revoked HTLC of an aux
// channel that is taken to the second level is offered to the sweeper at the
// output located by its script, with the blob resolved against the
// second-level transaction, and that the offered copy shares no aux state with
// the breach info.
func TestBreachSweepSessionAuxSecondLevel(t *testing.T) {
	t.Parallel()

	const (
		confHeight  = uint32(100)
		remoteDelay = uint32(12)
	)

	keys := newAuxBreachTestKeys(t)
	tapTweak := randomTapTweak(t)
	secondLevelScript := keys.secondLevelPkScript(t, tapTweak)

	resolver := &auxTestResolver{blob: tlv.Blob{0x02}}
	sweeper := newMockBreachSweeper(t)
	brar := NewBreachArbitrator(&BreachConfig{
		Sweeper:     sweeper,
		Budget:      *DefaultBudgetConfig(),
		AuxResolver: fn.Some[lnwallet.AuxContractResolver](resolver),
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	htlc := keys.htlcOutput(
		t, 0, input.TaprootHtlcOfferedRevoke, tapTweak, true,
	)
	htlc.confHeight = confHeight
	parentOp := htlc.outpoint
	firstLevelBlob := htlc.resolutionBlob

	breachInfo := &retributionInfo{
		chanPoint:       breachOutPoints[0],
		breachHeight:    confHeight,
		remoteDelay:     remoteDelay,
		breachedOutputs: []breachedOutput{htlc},
	}

	// The HTLC is spent by input 1 of the second-level transaction, while
	// its second-level output sits at index 0.
	secondLevel := secondLevelSpend(0, 1, &wire.MsgTx{
		TxOut: []*wire.TxOut{
			{PkScript: secondLevelScript, Value: 900},
			{PkScript: randomPkScript(t), Value: 700},
		},
	})
	childOp := wire.OutPoint{
		Hash:  secondLevel.detail.SpendingTx.TxHash(),
		Index: 0,
	}

	offers := make(chan breachSweepOffer, 2)
	expectBreachOffer(sweeper, parentOp, offers)
	expectBreachOffer(sweeper, childOp, offers)

	session := newBreachSweepSession(brar, breachInfo, confHeight)
	sessionDone := make(chan struct{})
	t.Cleanup(func() {
		close(sessionDone)
		session.resultWG.Wait()
	})

	// The first-level output is offered with the blob resolved at breach
	// detection.
	session.offerPending(sessionDone)
	parentOffer := waitBreachOffer(t, offers)
	require.Equal(t, firstLevelBlob, parentOffer.inp.ResolutionBlob())

	// Once the HTLC is taken to the second level, the contract is resolved
	// again, this time against the second-level transaction.
	require.False(
		t, session.handleSpends([]spend{secondLevel}, sessionDone),
	)

	require.Len(t, resolver.reqs, 1)
	req := resolver.reqs[0]
	require.Equal(
		t, input.WitnessType(input.TaprootHtlcSecondLevelRevoke),
		req.Type,
	)
	secondLevelInfo := req.SecondLevel.UnwrapOrFail(t)
	require.Equal(t, secondLevel.detail.SpendingTx, secondLevelInfo.Tx)
	require.EqualValues(
		t, secondLevel.detail.SpendingHeight,
		secondLevelInfo.BlockHeight,
	)

	// The second-level output is offered with the new blob.
	childOffer := waitBreachOffer(t, offers)
	require.Equal(
		t, input.TaprootHtlcSecondLevelRevoke,
		childOffer.inp.WitnessType(),
	)
	require.Equal(
		t, fn.Some(resolver.blob), childOffer.inp.ResolutionBlob(),
	)
	require.EqualValues(t, 900, childOffer.inp.SignDesc().Output.Value)
	require.True(t, childOffer.params.Immediate)
	require.Equal(
		t, fn.Some(breachSweepDeadline(
			uint32(secondLevel.detail.SpendingHeight), remoteDelay,
		)),
		childOffer.params.DeadlineHeight,
	)

	// The sweeper received a copy that shares neither the blob nor the
	// request template with the breach info.
	offered, ok := childOffer.inp.(*breachedOutput)
	require.True(t, ok)
	require.Nil(t, offered.resolveReq)

	offered.resolutionBlob.WhenSome(func(blob tlv.Blob) {
		blob[0] ^= 0xff
	})
	require.Equal(
		t, fn.Some(resolver.blob),
		breachInfo.breachedOutputs[0].resolutionBlob,
	)
	require.NotNil(t, breachInfo.breachedOutputs[0].resolveReq)
}
