package btcwallet

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestShrincsKeyEpochs checks how a wallet hands out SHRINCS keys and tells
// their states apart: a new wallet starts in the epoch of the day, numbers
// the keys of every key family from zero, and signs statefully with them
// until they are used up. Once the wallet moves to a later epoch, the keys
// it handed out before are recovered keys, which only sign statelessly, and
// its new keys start from zero again.
func TestShrincsKeyEpochs(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	// No P2MR output is on chain, so the wallet has nothing to find, and
	// starts in the epoch of today.
	today := input.ShrincsEpochAt(time.Now())
	epoch := waitShrincsKeys(t, w)
	require.GreaterOrEqual(t, epoch, today)
	require.LessOrEqual(t, epoch, today+1)

	// The keys of a family are numbered from zero, on their own.
	const treeDepth = 2
	nextKey := func(family keychain.KeyFamily) keychain.KeyLocator {
		t.Helper()

		keyLoc, err := w.NextShrincsKey(family)
		require.NoError(t, err)
		require.Equal(t, family, keyLoc.Family)

		return keyLoc
	}
	for number := range uint32(3) {
		keyLoc := nextKey(keychain.KeyFamilyShrincsFunding)
		require.Equal(
			t, input.ShrincsKeyIndex(epoch, number), keyLoc.Index,
		)
	}
	keyLoc := nextKey(keychain.KeyFamilyShrincsCommit)
	require.Equal(t, input.ShrincsKeyIndex(epoch, 0), keyLoc.Index)

	state := func(keyLoc keychain.KeyLocator) input.ShrincsKeyState {
		t.Helper()

		state, err := w.ShrincsKeyState(keyLoc, treeDepth)
		require.NoError(t, err)

		return state
	}
	sign := func(keyLoc keychain.KeyLocator) []byte {
		t.Helper()

		pubKey, err := w.ShrincsPubKey(keyLoc, treeDepth)
		require.NoError(t, err)

		digest := bytes.Repeat([]byte{7}, 32)
		sig, err := w.SignShrincsNext(keyLoc, treeDepth, digest)
		require.NoError(t, err)
		require.True(t, input.VerifyShrincsDigest(digest, sig, pubKey))

		return sig
	}

	// The key goes from fresh to live with its first signature, and is
	// exhausted after its fourth one.
	recovered, err := w.ShrincsKeyRecovered(keyLoc)
	require.NoError(t, err)
	require.False(t, recovered)
	require.Equal(t, input.ShrincsKeyFresh, state(keyLoc))
	require.True(t, state(keyLoc).Stateful())

	for range 3 {
		require.False(t, txscript.IsStatelessShrincsSig(sign(keyLoc)))
		require.Equal(t, input.ShrincsKeyLive, state(keyLoc))
	}
	require.False(t, txscript.IsStatelessShrincsSig(sign(keyLoc)))
	require.Equal(t, input.ShrincsKeyExhausted, state(keyLoc))
	require.False(t, state(keyLoc).Stateful())
	require.True(t, txscript.IsStatelessShrincsSig(sign(keyLoc)))

	// A second key signs once, and has stateful signatures left.
	liveKeyLoc := nextKey(keychain.KeyFamilyShrincsCommit)
	require.False(t, txscript.IsStatelessShrincsSig(sign(liveKeyLoc)))

	// A key of the epoch of the wallet comes in from outside, as with a
	// channel backup. The wallet moves to the epoch after it.
	require.NoError(t, w.RaiseShrincsEpoch(epoch))
	newEpoch, ok, err := w.shrincsEpoch()
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, epoch+1, newEpoch)

	// An epoch that is behind the wallet changes nothing.
	require.NoError(t, w.RaiseShrincsEpoch(epoch-1))
	require.NoError(t, w.RaiseShrincsEpoch(epoch))
	newEpoch, _, err = w.shrincsEpoch()
	require.NoError(t, err)
	require.Equal(t, epoch+1, newEpoch)

	// There is no epoch after the last one.
	require.Error(t, w.RaiseShrincsEpoch(input.MaxShrincsEpoch))

	// The key that had stateful signatures left is a recovered key now.
	// It signs statelessly, whoever keeps its counter, and its counter
	// in the database stays where it was.
	recovered, err = w.ShrincsKeyRecovered(liveKeyLoc)
	require.NoError(t, err)
	require.True(t, recovered)
	require.Equal(t, input.ShrincsKeyRecovered, state(liveKeyLoc))
	require.False(t, state(liveKeyLoc).Stateful())

	require.True(t, txscript.IsStatelessShrincsSig(sign(liveKeyLoc)))
	sig, err := w.SignShrincs(
		liveKeyLoc, treeDepth, 0, bytes.Repeat([]byte{7}, 32),
	)
	require.NoError(t, err)
	require.True(t, txscript.IsStatelessShrincsSig(sig))

	// The keys of the new epoch start from zero, and sign statefully.
	newKeyLoc := nextKey(keychain.KeyFamilyShrincsCommit)
	require.Equal(t, input.ShrincsKeyIndex(newEpoch, 0), newKeyLoc.Index)
	require.Equal(t, input.ShrincsKeyFresh, state(newKeyLoc))
	require.False(t, txscript.IsStatelessShrincsSig(sign(newKeyLoc)))
	newKeyLoc = nextKey(keychain.KeyFamilyShrincsCommit)
	require.Equal(t, input.ShrincsKeyIndex(newEpoch, 1), newKeyLoc.Index)
}

// TestShrincsTreeStore checks that the wallet stores the top of the tree of
// a SHRINCS key in its database, and loads the key from there when the key
// is not in memory anymore, as after a restart.
func TestShrincsTreeStore(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)
	waitShrincsKeys(t, w)

	const treeDepth = 11
	keyLoc, err := w.NextShrincsKey(keychain.KeyFamilyShrincsFunding)
	require.NoError(t, err)

	store := &shrincsTreeStore{db: w.db}
	stored, err := store.FetchShrincsTree(keyLoc, treeDepth)
	require.NoError(t, err)
	require.Nil(t, stored)

	pubKey, err := w.ShrincsPubKey(keyLoc, treeDepth)
	require.NoError(t, err)

	// What is stored is the public key and the roots of the two bottom
	// subtrees of the tree.
	stored, err = store.FetchShrincsTree(keyLoc, treeDepth)
	require.NoError(t, err)
	require.Len(t, stored, len(pubKey)+2*16)
	require.Equal(t, pubKey[:], stored[:len(pubKey)])

	// A wallet that has forgotten the key gets the same key back, and
	// signs with one-time keys of both bottom subtrees.
	w.shrincsSigners = input.NewShrincsSignerCache(
		input.WithShrincsTreeStore(store),
	)
	loaded, err := w.ShrincsPubKey(keyLoc, treeDepth)
	require.NoError(t, err)
	require.Equal(t, pubKey, loaded)

	digest := bytes.Repeat([]byte{9}, 32)
	for _, counter := range []uint64{0, 1024, 2047} {
		sig, err := w.SignShrincs(keyLoc, treeDepth, counter, digest)
		require.NoError(t, err)
		require.False(t, txscript.IsStatelessShrincsSig(sig))
		require.True(t, input.VerifyShrincsDigest(digest, sig, pubKey))
	}
}

// TestShrincsSeedRecovery checks what a wallet does that is created from the
// seed of an earlier wallet: it finds the P2MR addresses of that wallet on
// chain, also the ones after a gap of unused addresses, takes over their
// outputs, and spends them with stateless signatures that the fee is sized
// for. Its own keys are of a later epoch, so none of them is a key of the
// earlier wallet.
func TestShrincsSeedRecovery(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams

	// The birthday of the seed is today, so that only the epochs from
	// today on are looked at.
	birthday := time.Now().Add(-time.Hour)
	chainBackend, miner := getChainBackend(t, netParams)
	first := newTestWalletOnChain(
		t, netParams, seedBytes, chainBackend, birthday,
	)
	firstEpoch := waitShrincsKeys(t, first)

	// The first wallet hands out 24 addresses. Four of them get coins:
	// the first one, one after a gap of two, one that is past the first
	// addresses that a later wallet looks for, and the last one.
	const numAddrs = 24
	funded := map[int]btcutil.Amount{
		0: 1_000_000, 3: 2_000_000, 22: 3_000_000, 23: 4_000_000,
	}
	scripts := make([][]byte, numAddrs)
	var outputs []*wire.TxOut
	for i := range numAddrs {
		addr, err := first.NewAddress(
			lnwallet.ShrincsMerkleRoot, false,
			lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)
		scripts[i], err = txscript.PayToAddrScript(addr)
		require.NoError(t, err)

		if amt, ok := funded[i]; ok {
			outputs = append(outputs, &wire.TxOut{
				Value:    int64(amt),
				PkScript: scripts[i],
			})
		}
	}
	_, err := miner.SendOutputs(outputs, 10)
	require.NoError(t, err)
	_, err = miner.Client.Generate(1)
	require.NoError(t, err)

	listUnspent := func(w *BtcWallet) []*lnwallet.Utxo {
		utxos, err := w.ListUnspentWitness(
			1, math.MaxInt32, lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)

		return utxos
	}
	require.Eventually(t, func() bool {
		return len(listUnspent(first)) == len(funded)
	}, time.Minute, 50*time.Millisecond)
	for _, utxo := range listUnspent(first) {
		require.False(t, utxo.ShrincsStateless)
	}

	// The first wallet spends the output of its first address, which
	// uses one-time keys of the key of that address. What it gets back
	// goes to the address after the gap.
	var spent *lnwallet.Utxo
	for _, utxo := range listUnspent(first) {
		if bytes.Equal(utxo.PkScript, scripts[0]) {
			spent = utxo
		}
	}
	require.NotNil(t, spent)

	spend := func(w *BtcWallet, utxo *lnwallet.Utxo,
		pkScript []byte) *wire.MsgTx {

		t.Helper()

		tx := wire.NewMsgTx(2)
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: utxo.OutPoint})
		tx.AddTxOut(&wire.TxOut{
			Value:    int64(utxo.Value) - 20_000,
			PkScript: pkScript,
		})

		prevOut := &wire.TxOut{
			Value:    int64(utxo.Value),
			PkScript: utxo.PkScript,
		}
		prevOuts := txscript.NewCannedPrevOutputFetcher(
			prevOut.PkScript, prevOut.Value,
		)
		sigHashes := txscript.NewTxSigHashes(tx, prevOuts)
		script, err := w.ComputeInputScript(
			tx, &input.SignDescriptor{
				Output:            prevOut,
				HashType:          txscript.SigHashAll,
				SigHashes:         sigHashes,
				PrevOutputFetcher: prevOuts,
			},
		)
		require.NoError(t, err)
		tx.TxIn[0].Witness = script.Witness

		_, err = miner.Client.SendRawTransaction(tx, true)
		require.NoError(t, err)

		return tx
	}
	firstSpend := spend(first, spent, scripts[3])
	require.EqualValues(
		t, input.ShrincsWalletWitnessSize,
		firstSpend.TxIn[0].Witness.SerializeSize(),
	)
	_, err = miner.Client.Generate(1)
	require.NoError(t, err)

	// A second wallet is created from the same seed, on the same day.
	second := newTestWalletOnChain(
		t, netParams, seedBytes, newChainBackend(t, netParams, miner),
		birthday,
	)
	secondEpoch := waitShrincsKeys(t, second)
	require.Equal(t, firstEpoch+1, secondEpoch)

	// It has the outputs of the first wallet: the one of the address
	// after the gap, with what the first wallet paid there, and the ones
	// of the two addresses at the end, which it only got to by going on
	// from the address before them. The output that was spent is gone.
	wantUtxos := map[string]btcutil.Amount{
		string(scripts[3]):  funded[3],
		string(scripts[22]): funded[22],
		string(scripts[23]): funded[23],
	}
	var recoveredUtxos []*lnwallet.Utxo
	require.Eventually(t, func() bool {
		recoveredUtxos = listUnspent(second)

		return len(recoveredUtxos) == len(wantUtxos)+1
	}, time.Minute, 50*time.Millisecond)

	var total btcutil.Amount
	for _, utxo := range recoveredUtxos {
		require.Contains(t, wantUtxos, string(utxo.PkScript))
		require.Equal(t, lnwallet.ShrincsMerkleRoot, utxo.AddressType)
		total += utxo.Value

		// The key of every one of them is a recovered key.
		require.True(t, utxo.ShrincsStateless)
		walletAddr, err := second.shrincsWalletAddr(utxo.PkScript)
		require.NoError(t, err)
		require.Equal(
			t, firstEpoch,
			input.ShrincsKeyEpoch(walletAddr.KeyLoc.Index),
		)
		state, err := second.ShrincsKeyState(
			walletAddr.KeyLoc, walletAddr.TreeDepth,
		)
		require.NoError(t, err)
		require.Equal(t, input.ShrincsKeyRecovered, state)
	}
	require.Equal(
		t, funded[0]-20_000+funded[3]+funded[22]+funded[23], total,
	)

	// The new addresses of the second wallet are none of the first
	// wallet, and their keys sign statefully.
	newAddr, err := second.NewAddress(
		lnwallet.ShrincsMerkleRoot, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)
	newScript, err := txscript.PayToAddrScript(newAddr)
	require.NoError(t, err)
	for _, script := range scripts {
		require.NotEqual(t, script, newScript)
	}
	newWalletAddr, err := second.shrincsWalletAddr(newScript)
	require.NoError(t, err)
	require.Equal(
		t, input.ShrincsKeyIndex(secondEpoch, 0),
		newWalletAddr.KeyLoc.Index,
	)

	// The second wallet moves a recovered output to its new address. The
	// node accepts the spend, whose signature is a stateless one: the
	// witness has the size of the witness type that such an output is
	// swept with.
	recoveredSpend := spend(second, recoveredUtxos[0], newScript)
	witness := recoveredSpend.TxIn[0].Witness
	require.True(t, txscript.IsStatelessShrincsSig(
		witness[0][:len(witness[0])-1],
	))
	require.Len(t, witness[0], input.ShrincsStatelessSigSize)
	require.EqualValues(
		t, input.ShrincsWalletStatelessWitnessSize,
		witness.SerializeSize(),
	)
	size, _, err := input.ShrincsWalletSpendStateless.SizeUpperBound()
	require.NoError(t, err)
	require.EqualValues(t, witness.SerializeSize(), size)

	_, err = miner.Client.Generate(1)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		for _, utxo := range listUnspent(second) {
			if bytes.Equal(utxo.PkScript, newScript) {
				return !utxo.ShrincsStateless
			}
		}

		return false
	}, time.Minute, 50*time.Millisecond)

	// The output at the new address is spent with a stateful signature.
	for _, utxo := range listUnspent(second) {
		if !bytes.Equal(utxo.PkScript, newScript) {
			continue
		}

		newSpend := spend(second, utxo, scripts[0])
		require.EqualValues(
			t, input.ShrincsWalletWitnessSize,
			newSpend.TxIn[0].Witness.SerializeSize(),
		)
	}

	// A third wallet of the seed finds the epochs of both wallets before
	// it, and starts after them.
	_, err = miner.Client.Generate(1)
	require.NoError(t, err)
	third := newTestWalletOnChain(
		t, netParams, seedBytes, newChainBackend(t, netParams, miner),
		birthday,
	)
	require.Equal(t, secondEpoch+1, waitShrincsKeys(t, third))
}
