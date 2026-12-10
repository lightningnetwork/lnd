package btcwallet

import (
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestShrincsWalletAddress takes P2MR addresses of the wallet through their
// life against a btcd node: they are created, receive coins, show up as
// outputs of the default account, and are spent with the SHRINCS keys of the
// addresses in a transaction that the node accepts and mines.
func TestShrincsWalletAddress(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams
	w, miner := newTestWallet(t, netParams, seedBytes)
	epoch := waitShrincsKeys(t, w)

	newAddr := func(change bool) (address.Address, []byte) {
		t.Helper()

		addr, err := w.NewAddress(
			lnwallet.ShrincsMerkleRoot, change,
			lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)
		require.IsType(t, &address.AddressP2MR{}, addr)
		require.True(t, w.IsOurAddress(addr))

		pkScript, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		require.True(t, txscript.IsPayToMerkleRoot(pkScript))

		return addr, pkScript
	}

	// Every address has a key of its own, also a change address.
	addr1, pkScript1 := newAddr(false)
	addr2, pkScript2 := newAddr(true)
	require.NotEqual(t, addr1.String(), addr2.String())

	// The addresses are those of the first wallet keys of the epoch of
	// the wallet in their key family, so they can be found again from
	// the seed.
	for number, pkScript := range [][]byte{pkScript1, pkScript2} {
		keyLoc := keychain.KeyLocator{
			Family: keychain.KeyFamilyShrincsWallet,
			Index: input.ShrincsKeyIndex(
				epoch, uint32(number),
			),
		}
		pubKey, err := w.ShrincsPubKey(
			keyLoc, input.ShrincsWalletTreeDepth,
		)
		require.NoError(t, err)

		walletAddr, err := input.NewShrincsWalletAddr(
			keyLoc, input.ShrincsWalletTreeDepth, pubKey,
		)
		require.NoError(t, err)
		wantScript, err := walletAddr.PkScript()
		require.NoError(t, err)
		require.Equal(t, wantScript, pkScript)
	}

	// Only the default account has such addresses.
	_, err := w.NewAddress(
		lnwallet.ShrincsMerkleRoot, false,
		waddrmgr.ImportedAddrAccountName,
	)
	require.ErrorIs(t, err, errNoImportedAddrGen)
	_, err = w.NewAddress(lnwallet.ShrincsMerkleRoot, false, "other")
	require.ErrorContains(t, err, "only available for the default account")

	// Two outputs go to the first address, and one to the second.
	const outputAmt = btcutil.SatoshiPerBitcoin
	_, err = miner.SendOutputs([]*wire.TxOut{
		{Value: outputAmt, PkScript: pkScript1},
		{Value: outputAmt, PkScript: pkScript1},
		{Value: outputAmt, PkScript: pkScript2},
	}, 10)
	require.NoError(t, err)

	listUnspent := func(minConfs int32, account string) []*lnwallet.Utxo {
		utxos, err := w.ListUnspentWitness(
			minConfs, math.MaxInt32, account,
		)
		require.NoError(t, err)

		return utxos
	}

	// The wallet sees them, as outputs of the default account and of no
	// other.
	var utxos []*lnwallet.Utxo
	require.Eventually(t, func() bool {
		utxos = listUnspent(0, lnwallet.DefaultAccountName)

		return len(utxos) == 3
	}, time.Minute, 50*time.Millisecond)
	for _, utxo := range utxos {
		require.Equal(t, lnwallet.ShrincsMerkleRoot, utxo.AddressType)
		require.EqualValues(t, outputAmt, utxo.Value)

		info, err := w.FetchOutpointInfo(&utxo.OutPoint)
		require.NoError(t, err)
		require.Equal(t, lnwallet.ShrincsMerkleRoot, info.AddressType)
		require.Equal(t, utxo.PkScript, info.PkScript)
	}
	require.Len(t, listUnspent(0, ""), 3)
	require.Empty(t, listUnspent(0, waddrmgr.ImportedAddrAccountName))

	_, err = miner.Client.Generate(1)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		balance, err := w.ConfirmedBalance(
			1, lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)

		return balance == 3*outputAmt
	}, time.Minute, 50*time.Millisecond)

	// Spend all three outputs in one transaction.
	minerAddr, err := miner.NewAddress()
	require.NoError(t, err)
	minerScript, err := txscript.PayToAddrScript(minerAddr)
	require.NoError(t, err)

	spendTx := wire.NewMsgTx(2)
	prevOuts := txscript.NewMultiPrevOutFetcher(nil)
	for _, utxo := range utxos {
		spendTx.AddTxIn(&wire.TxIn{PreviousOutPoint: utxo.OutPoint})
		prevOuts.AddPrevOut(utxo.OutPoint, &wire.TxOut{
			Value:    int64(utxo.Value),
			PkScript: utxo.PkScript,
		})
	}
	spendTx.AddTxOut(&wire.TxOut{
		Value:    3*outputAmt - 50_000,
		PkScript: minerScript,
	})

	sign := func(tx *wire.MsgTx) {
		t.Helper()

		sigHashes := txscript.NewTxSigHashes(tx, prevOuts)
		for i, utxo := range utxos {
			script, err := w.ComputeInputScript(
				tx, &input.SignDescriptor{
					Output: &wire.TxOut{
						Value:    int64(utxo.Value),
						PkScript: utxo.PkScript,
					},
					HashType:          txscript.SigHashAll,
					InputIndex:        i,
					SigHashes:         sigHashes,
					PrevOutputFetcher: prevOuts,
				},
			)
			require.NoError(t, err)
			require.Empty(t, script.SigScript)
			tx.TxIn[i].Witness = script.Witness
		}
	}
	sign(spendTx)

	// oneTimeKey returns the SHRINCS key of an input and the one-time key
	// that its signature was made with.
	type oneTimeKey struct {
		pubKey string
		leaf   uint64
	}
	oneTimeKeys := func(tx *wire.MsgTx) []oneTimeKey {
		t.Helper()

		keys := make([]oneTimeKey, 0, len(tx.TxIn))
		for _, txIn := range tx.TxIn {
			// The witness is a stateful signature with its
			// sighash byte, the leaf script and its control
			// block, and has the size that fees are estimated
			// with.
			witness := txIn.Witness
			require.Len(t, witness, 3)
			require.Len(t, witness[0], input.ShrincsWalletSigSize)
			require.Len(
				t, witness[1], input.ShrincsWalletScriptSize,
			)
			require.Len(t, witness[2], 33)
			require.EqualValues(
				t, input.ShrincsWalletWitnessSize,
				witness.SerializeSize(),
			)
			require.EqualValues(
				t, txscript.SigHashAll,
				witness[0][len(witness[0])-1],
			)

			_, leaf, ok := txscript.ShrincsStatefulLeaf(witness[0])
			require.True(t, ok)
			keys = append(keys, oneTimeKey{
				pubKey: string(witness[1][2:50]),
				leaf:   leaf,
			})
		}

		return keys
	}

	// Two of the inputs are outputs of one address, so two signatures of
	// one SHRINCS key: they come from two one-time keys.
	seen := make(map[oneTimeKey]struct{})
	record := func(tx *wire.MsgTx) {
		t.Helper()

		for _, key := range oneTimeKeys(tx) {
			require.NotContains(t, seen, key)
			seen[key] = struct{}{}
		}
	}
	record(spendTx)
	require.Len(t, seen, 3)

	// A replacement of the transaction is another message, which takes
	// other one-time keys again.
	replacement := spendTx.Copy()
	replacement.TxOut[0].Value -= 50_000
	sign(replacement)
	record(replacement)
	require.Len(t, seen, 6)

	// The node relays and mines the replacement: its mempool and its
	// block validation verify the SHRINCS signatures.
	_, err = miner.Client.SendRawTransaction(spendTx, true)
	require.NoError(t, err)
	replacementTxid, err := miner.Client.SendRawTransaction(
		replacement, true,
	)
	require.NoError(t, err)

	blockHashes, err := miner.Client.Generate(1)
	require.NoError(t, err)
	block, err := miner.Client.GetBlock(blockHashes[0])
	require.NoError(t, err)
	require.Len(t, block.Transactions, 2)
	require.Equal(t, *replacementTxid, block.Transactions[1].TxHash())

	require.Eventually(t, func() bool {
		return len(listUnspent(0, lnwallet.DefaultAccountName)) == 0
	}, time.Minute, 50*time.Millisecond)

	// The wallet doesn't sign for a P2MR output of somebody else.
	foreignScript, err := txscript.PayToMerkleRootScript(make([]byte, 32))
	require.NoError(t, err)
	_, err = w.ComputeInputScript(spendTx, &input.SignDescriptor{
		Output: &wire.TxOut{
			Value:    outputAmt,
			PkScript: foreignScript,
		},
		HashType:          txscript.SigHashAll,
		PrevOutputFetcher: prevOuts,
	})
	require.Error(t, err)
}
