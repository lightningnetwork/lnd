package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightningnetwork/lnd/chanbackup"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/stretchr/testify/require"
)

// shrincsRestoreWallet is a wallet that records the epochs it is moved past.
type shrincsRestoreWallet struct {
	mock.WalletController

	usedEpochs []uint32
	err        error
}

// RaiseShrincsEpoch records the epoch.
func (w *shrincsRestoreWallet) RaiseShrincsEpoch(usedEpoch uint32) error {
	w.usedEpochs = append(w.usedEpochs, usedEpoch)

	return w.err
}

// TestRestoreShrincsFunding tests what the restore of a channel with SHRINCS
// funding keys from a backup does with the keys of the backup: the wallet is
// moved past their epoch, which makes them recovered keys, the commitment
// key must be a key of this wallet, and the funding key of the restored
// channel has no stateful signature to give.
func TestRestoreShrincsFunding(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	signer := input.NewMockSigner(
		[]*btcec.PrivateKey{priv}, &chaincfg.RegressionNetParams,
	)

	const treeDepth = 6
	fundingKeyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsFunding,
		Index:  input.ShrincsKeyIndex(7, 3),
	}
	commitKeyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsCommit,
		Index:  input.ShrincsKeyIndex(9, 1),
	}
	fundingKey, err := signer.ShrincsPubKey(fundingKeyLoc, treeDepth)
	require.NoError(t, err)
	commitKey, err := signer.ShrincsPubKey(
		commitKeyLoc, input.ShrincsCommitTreeDepth,
	)
	require.NoError(t, err)

	backup := chanbackup.Single{
		Version: chanbackup.ShrincsVersion,
		ShrincsKeys: &chanbackup.ShrincsKeys{
			LocalKeyLoc:       fundingKeyLoc,
			LocalKey:          fundingKey,
			TreeDepth:         treeDepth,
			LocalCommitKeyLoc: commitKeyLoc,
			LocalCommitKey:    commitKey,
			RemoteKey:         input.ShrincsPubKey{1},
			RemoteCommitKey:   input.ShrincsPubKey{2},
		},
	}

	wallet := &shrincsRestoreWallet{}
	restorer := &chanDBRestorer{wallet: wallet, signer: signer}

	shrincsFunding, err := restorer.restoreShrincsFunding(backup)
	require.NoError(t, err)

	// The wallet is moved past the later one of the epochs of the keys.
	require.Equal(t, []uint32{9}, wallet.usedEpochs)

	keys := backup.ShrincsKeys
	require.Equal(t, keys.LocalKeyLoc, shrincsFunding.LocalKeyLoc)
	require.Equal(t, keys.LocalKey, shrincsFunding.LocalKey)
	require.Equal(t, keys.TreeDepth, shrincsFunding.TreeDepth)
	require.Equal(
		t, keys.LocalCommitKeyLoc, shrincsFunding.LocalCommitKeyLoc,
	)
	require.Equal(t, keys.LocalCommitKey, shrincsFunding.LocalCommitKey)
	require.Equal(t, keys.RemoteKey, shrincsFunding.RemoteKey)
	require.Equal(t, keys.RemoteCommitKey, shrincsFunding.RemoteCommitKey)

	// The counter of the funding key is past its 64 one-time keys.
	require.EqualValues(t, 1<<treeDepth, shrincsFunding.NextCounter)
	require.EqualValues(t, 1<<treeDepth, shrincsFunding.Capacity())

	// A backup without the keys is not restored.
	noKeys := backup
	noKeys.ShrincsKeys = nil
	_, err = restorer.restoreShrincsFunding(noKeys)
	require.ErrorContains(t, err, "holds no shrincs keys")

	// Neither is a backup whose commitment key is not a key of this
	// wallet, as with the backup of another seed. Our funds on a
	// commitment of the channel would pay to a key we can't sign with.
	otherSeed := backup
	otherKeys := *backup.ShrincsKeys
	otherKeys.LocalCommitKey[0] ^= 1
	otherSeed.ShrincsKeys = &otherKeys
	_, err = restorer.restoreShrincsFunding(otherSeed)
	require.ErrorContains(t, err, "not a key of this wallet")

	// A wallet that can't be moved past the epoch of the keys fails the
	// restore, before anything else is done with the keys.
	wallet.err = input.ErrShrincsKeysNotReady
	_, err = restorer.restoreShrincsFunding(backup)
	require.ErrorIs(t, err, input.ErrShrincsKeysNotReady)

	// So does a wallet that doesn't keep its SHRINCS keys apart from the
	// ones of earlier wallets, and a signer without SHRINCS keys.
	restorer = &chanDBRestorer{
		wallet: &mock.WalletController{}, signer: signer,
	}
	_, err = restorer.restoreShrincsFunding(backup)
	require.ErrorContains(t, err, "can't restore channel")

	restorer = &chanDBRestorer{
		wallet: &shrincsRestoreWallet{},
		signer: &mock.DummySigner{},
	}
	_, err = restorer.restoreShrincsFunding(backup)
	require.ErrorIs(t, err, input.ErrNoShrincsSigner)
}
