package funding

import (
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet/chanfunding"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// shimTestKeyLoc is the key locator both test nodes resolve to their multi-sig
// key at, so the keys a canned shim is built around match the ones the normal
// funding flow would negotiate.
var shimTestKeyLoc = keychain.KeyLocator{
	Family: keychain.KeyFamilyMultiSig,
	Index:  0,
}

// TestFundingManagerShimRemoteKeyMismatch tests that a peer answering
// accept_channel with a multi-sig key other than the one the funding shim
// commits to cannot make us sign a commitment spending the shim's funding
// output. The shim describes an output created outside the wallet, so the key
// we sign against and the key we verify against have to be the same one; when
// they differ we would hold a signature for an output our own commitment can
// never spend.
func TestFundingManagerShimRemoteKeyMismatch(t *testing.T) {
	t.Parallel()

	alice, bob := setupFundingManagers(t)
	t.Cleanup(func() {
		tearDownFundingManagers(t, alice, bob)
	})

	const chanSize = btcutil.Amount(1_000_000)

	keyRing := alice.fundingMgr.cfg.Wallet.SecretKeyRing
	aliceKeyDesc, err := keyRing.DeriveKey(
		shimTestKeyLoc,
	)
	require.NoError(t, err)

	bobKeyDesc, err := bob.fundingMgr.cfg.Wallet.SecretKeyRing.DeriveKey(
		shimTestKeyLoc,
	)
	require.NoError(t, err)

	// Build the externally funded output the shim describes: a 2-of-2
	// between Alice's shim key and the key Alice expects Bob to fund with.
	fundingTx := wire.NewMsgTx(2)
	fundingTx.TxIn = append(fundingTx.TxIn, &wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: math.MaxUint32},
	})
	_, txOut, err := input.GenFundingPkScript(
		aliceKeyDesc.PubKey.SerializeCompressed(),
		bobKeyDesc.PubKey.SerializeCompressed(), int64(chanSize),
	)
	require.NoError(t, err)
	fundingTx.TxOut = append(fundingTx.TxOut, txOut)

	shimOutpoint := &wire.OutPoint{
		Hash:  fundingTx.TxHash(),
		Index: 0,
	}
	chanFunder := &mockChanFunder{
		fundingAmt: chanSize,
		localKey:   &aliceKeyDesc,
		remoteKey:  bobKeyDesc.PubKey,
		chanPoint:  shimOutpoint,
	}

	updateChan := make(chan *lnrpc.OpenStatusUpdate)
	errChan := make(chan error, 1)

	initReq := &InitFundingMsg{
		Peer:            bob,
		TargetPubkey:    bob.privKey.PubKey(),
		ChainHash:       *fundingNetParams.GenesisHash,
		MinConfs:        1,
		LocalFundingAmt: chanSize,
		FundingFeePerKw: 1000,
		Private:         true,
		ChanFunder:      chanFunder,
		Updates:         updateChan,
		Err:             errChan,
	}
	alice.fundingMgr.InitFundingWorkflow(initReq)

	openChannelReq, ok := assertFundingMsgSent(
		t, alice.msgChan, "OpenChannel",
	).(*lnwire.OpenChannel)
	require.True(t, ok)

	bob.fundingMgr.ProcessFundingMsg(openChannelReq, alice)

	acceptChannelResponse, ok := assertFundingMsgSent(
		t, bob.msgChan, "AcceptChannel",
	).(*lnwire.AcceptChannel)
	require.True(t, ok)

	// Have Bob answer with a funding key the shim never committed to, which
	// is what a peer steering the flow away from the real funding output
	// would do.
	rogueKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	require.False(t, rogueKey.PubKey().IsEqual(bobKeyDesc.PubKey))
	acceptChannelResponse.FundingKey = rogueKey.PubKey()

	alice.fundingMgr.ProcessFundingMsg(acceptChannelResponse, bob)

	// Alice must fail the funding flow with the typed mismatch error rather
	// than carrying on to the signing step.
	select {
	case err := <-errChan:
		require.ErrorContains(
			t,
			err,
			"remote funding key does not match funding shim",
		)
	case <-time.After(time.Second * 5):
		require.FailNowf(t, "unexpected test result",
			"alice did not fail the funding flow for a "+
				"mismatched funding key")
	}

	errMsg, ok := assertFundingMsgSent(
		t, alice.msgChan, "Error",
	).(*lnwire.Error)
	require.True(t, ok)
	require.Equal(
		t, "remote funding key does not match funding shim",
		string(errMsg.Data),
	)

	// No signature may be produced against the shim's funding output:
	// FundingCreated is what carries our signature on the peer's
	// commitment.
	select {
	case msg := <-alice.msgChan:
		require.FailNowf(t, "unexpected test result",
			"expected no message after failing the funding "+
				"flow, instead got %T", msg)
	case <-time.After(100 * time.Millisecond):
	}

	assertNumPendingReservations(t, alice, bobPubKey, 0)
}

// TestFundingManagerShimRemoteKeyMismatchResponder is the responder-side
// counterpart of the test above: a reservation backed by a canned shim must
// refuse an open_channel whose funding key differs from the shim's remote key,
// before answering with accept_channel and before recording the contribution
// the later signing steps would use.
func TestFundingManagerShimRemoteKeyMismatchResponder(t *testing.T) {
	t.Parallel()

	alice, bob := setupFundingManagers(t)
	t.Cleanup(func() {
		tearDownFundingManagers(t, alice, bob)
	})

	const chanSize = btcutil.Amount(1_000_000)

	bobKeyDesc, err := bob.fundingMgr.cfg.Wallet.SecretKeyRing.DeriveKey(
		shimTestKeyLoc,
	)
	require.NoError(t, err)

	// Bob has registered a canned shim for this pending channel ID, and the
	// output it describes commits to a remote key that Alice will not use.
	shimRemoteKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	pendingChanID := [32]byte{7}
	shimOutpoint := &wire.OutPoint{
		Hash:  chainhash.Hash{1, 2, 3},
		Index: 0,
	}
	shimIntent := chanfunding.NewShimIntent(
		0, chanSize, &bobKeyDesc, shimRemoteKey.PubKey(),
		shimOutpoint, 0, false,
	)
	require.NoError(t, bob.fundingMgr.cfg.Wallet.RegisterFundingIntent(
		pendingChanID, shimIntent,
	))

	updateChan := make(chan *lnrpc.OpenStatusUpdate)
	errChan := make(chan error, 1)

	alice.fundingMgr.InitFundingWorkflow(&InitFundingMsg{
		Peer:            bob,
		TargetPubkey:    bob.privKey.PubKey(),
		ChainHash:       *fundingNetParams.GenesisHash,
		MinConfs:        1,
		LocalFundingAmt: chanSize,
		FundingFeePerKw: 1000,
		Private:         true,
		PendingChanID:   pendingChanID,
		Updates:         updateChan,
		Err:             errChan,
	})

	openChannelReq, ok := assertFundingMsgSent(
		t, alice.msgChan, "OpenChannel",
	).(*lnwire.OpenChannel)
	require.True(t, ok)

	// Bob must refuse the open rather than answering it with
	// accept_channel.
	bob.fundingMgr.ProcessFundingMsg(openChannelReq, alice)

	errMsg, ok := assertFundingMsgSent(
		t, bob.msgChan, "Error",
	).(*lnwire.Error)
	require.True(t, ok)
	require.Equal(
		t, "remote funding key does not match funding shim",
		string(errMsg.Data),
	)

	select {
	case msg := <-bob.msgChan:
		t.Fatalf("expected no message after failing the funding "+
			"flow, instead got %T", msg)
	case <-time.After(100 * time.Millisecond):
	}

	assertNumPendingReservations(t, bob, alicePubKey, 0)
}
