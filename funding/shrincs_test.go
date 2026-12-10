package funding

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// shrincsFundingFlow is the funding flow of a channel with SHRINCS funding
// keys between two test nodes, which a test drives message by message.
type shrincsFundingFlow struct {
	t *testing.T

	alice, bob *testNode
	updateChan chan *lnrpc.OpenStatusUpdate

	// pushAmt is what Alice gives to Bob when the channel opens. Without
	// it the first commitments have no output for Bob.
	pushAmt btcutil.Amount
}

// newShrincsFundingFlow sets up two nodes that support channels with SHRINCS
// funding keys.
func newShrincsFundingFlow(t *testing.T) *shrincsFundingFlow {
	t.Helper()

	alice, bob := setupFundingManagers(t)
	t.Cleanup(func() {
		tearDownFundingManagers(t, alice, bob)
	})

	featureBits := []lnwire.FeatureBit{
		lnwire.ExplicitChannelTypeOptional,
		lnwire.StaticRemoteKeyOptional,
		lnwire.AnchorsZeroFeeHtlcTxOptional,
		lnwire.ShrincsFundingChansOptional,
	}
	alice.localFeatures = featureBits
	alice.remoteFeatures = featureBits
	bob.localFeatures = featureBits
	bob.remoteFeatures = featureBits

	// The wallets of the test nodes share one private key. Each party of
	// a channel must have a SHRINCS key of its own, so Bob gets another
	// signer.
	bob.fundingMgr.cfg.Wallet.Cfg.Signer = mock.NewSingleSigner(bobPrivKey)

	// A key with a small tree is made in no time.
	alice.fundingMgr.cfg.Wallet.Cfg.ShrincsTreeDepth = 4
	bob.fundingMgr.cfg.Wallet.Cfg.ShrincsTreeDepth = 4

	return &shrincsFundingFlow{
		t:          t,
		alice:      alice,
		bob:        bob,
		updateChan: make(chan *lnrpc.OpenStatusUpdate),
	}
}

// openChannel makes Alice start the funding flow, and returns her
// open_channel message.
func (f *shrincsFundingFlow) openChannel() *lnwire.OpenChannel {
	f.t.Helper()

	chanType := lnwire.ChannelType(*lnwire.NewRawFeatureVector(
		lnwire.ShrincsFundingChansRequired,
	))

	errChan := make(chan error, 1)
	f.alice.fundingMgr.InitFundingWorkflow(&InitFundingMsg{
		Peer:            f.bob,
		TargetPubkey:    f.bob.privKey.PubKey(),
		ChainHash:       *fundingNetParams.GenesisHash,
		MinConfs:        1,
		LocalFundingAmt: btcutil.Amount(500000),
		PushAmt:         lnwire.NewMSatFromSatoshis(f.pushAmt),
		FundingFeePerKw: 1000,
		Private:         true,
		ChannelType:     &chanType,
		Updates:         f.updateChan,
		Err:             errChan,
	})

	select {
	case msg := <-f.alice.msgChan:
		openChannel, ok := msg.(*lnwire.OpenChannel)
		require.True(f.t, ok, "got %T", msg)

		return openChannel

	case err := <-errChan:
		f.t.Fatalf("error init funding workflow: %v", err)

	case <-time.After(time.Second * 5):
		f.t.Fatalf("alice did not send OpenChannel message")
	}

	return nil
}

// acceptChannel hands the open_channel message to Bob and returns his
// accept_channel message.
func (f *shrincsFundingFlow) acceptChannel(
	openChannel *lnwire.OpenChannel) *lnwire.AcceptChannel {

	f.t.Helper()

	f.bob.fundingMgr.ProcessFundingMsg(openChannel, f.alice)

	acceptChannel, ok := assertFundingMsgSent(
		f.t, f.bob.msgChan, "AcceptChannel",
	).(*lnwire.AcceptChannel)
	require.True(f.t, ok)

	return acceptChannel
}

// fundingCreated hands the accept_channel message to Alice and returns her
// funding_created message.
func (f *shrincsFundingFlow) fundingCreated(
	acceptChannel *lnwire.AcceptChannel) *lnwire.FundingCreated {

	f.t.Helper()

	f.alice.fundingMgr.ProcessFundingMsg(acceptChannel, f.bob)

	fundingCreated, ok := assertFundingMsgSent(
		f.t, f.alice.msgChan, "FundingCreated",
	).(*lnwire.FundingCreated)
	require.True(f.t, ok)

	return fundingCreated
}

// fundingSigned hands the funding_created message to Bob and returns his
// funding_signed message.
func (f *shrincsFundingFlow) fundingSigned(
	fundingCreated *lnwire.FundingCreated) *lnwire.FundingSigned {

	f.t.Helper()

	f.bob.fundingMgr.ProcessFundingMsg(fundingCreated, f.alice)

	fundingSigned, ok := assertFundingMsgSent(
		f.t, f.bob.msgChan, "FundingSigned",
	).(*lnwire.FundingSigned)
	require.True(f.t, ok)

	return fundingSigned
}

// shrincsKey returns the SHRINCS funding key of a message, which must have
// one.
func shrincsKey(t *testing.T,
	key lnwire.OptShrincsPubKeyTLV) input.ShrincsPubKey {

	t.Helper()

	raw := shrincsKeyFromWire(key)
	require.NotNil(t, raw)

	return *raw
}

// TestFundingManagerShrincsChannel runs the funding flow of a channel with
// SHRINCS funding keys: both parties exchange a SHRINCS key, the funding
// output is the P2MR output of those keys, and the first commitments are
// signed with SHRINCS signatures and with nothing else.
func TestFundingManagerShrincsChannel(t *testing.T) {
	t.Parallel()

	f := newShrincsFundingFlow(t)
	f.pushAmt = 100_000

	openChannel := f.openChannel()
	aliceKey := shrincsKey(t, openChannel.ShrincsFundingKey)
	require.True(t, openChannel.LocalNonce.IsNone())

	acceptChannel := f.acceptChannel(openChannel)
	bobKey := shrincsKey(t, acceptChannel.ShrincsFundingKey)
	require.NotEqual(t, aliceKey, bobKey)
	require.True(t, acceptChannel.LocalNonce.IsNone())

	// Each party also sends the SHRINCS key for its commitment outputs,
	// which is another key than its funding key, and the revocation hash
	// of its first commitment.
	aliceCommitKey := shrincsCommitKeyFromWire(openChannel.ShrincsCommitKey)
	bobCommitKey := shrincsCommitKeyFromWire(acceptChannel.ShrincsCommitKey)
	require.NotNil(t, aliceCommitKey)
	require.NotNil(t, bobCommitKey)
	require.NotEqual(t, *aliceCommitKey, *bobCommitKey)
	require.NotEqual(t, aliceKey, *aliceCommitKey)
	require.NotEqual(t, bobKey, *bobCommitKey)

	aliceRevHash := lnwire.ShrincsRevHash(openChannel.ShrincsRevocationHash)
	bobRevHash := lnwire.ShrincsRevHash(acceptChannel.ShrincsRevocationHash)
	require.NotNil(t, aliceRevHash)
	require.NotNil(t, bobRevHash)

	// The commitment signature of each party is a SHRINCS signature:
	// neither an ECDSA signature nor a MuSig2 partial signature comes
	// with it.
	fundingCreated := f.fundingCreated(acceptChannel)
	aliceSig := lnwire.ShrincsSigBytes(fundingCreated.ShrincsSig)
	require.NotEmpty(t, aliceSig)
	require.NoError(t, input.CheckShrincsCommitSigSize(aliceSig))
	require.Equal(t, lnwire.Sig{}, fundingCreated.CommitSig)
	require.True(t, fundingCreated.PartialSig.IsNone())

	fundingSigned := f.fundingSigned(fundingCreated)
	bobSig := lnwire.ShrincsSigBytes(fundingSigned.ShrincsSig)
	require.NotEmpty(t, bobSig)
	require.NoError(t, input.CheckShrincsCommitSigSize(bobSig))
	require.Equal(t, lnwire.Sig{}, fundingSigned.CommitSig)
	require.True(t, fundingSigned.PartialSig.IsNone())
	require.NotEqual(t, aliceSig, bobSig)

	// Alice publishes the funding transaction once she has verified the
	// signature of Bob.
	f.alice.fundingMgr.ProcessFundingMsg(fundingSigned, f.bob)

	select {
	case update := <-f.updateChan:
		_, ok := update.Update.(*lnrpc.OpenStatusUpdate_ChanPending)
		require.True(t, ok)
	case <-time.After(time.Second * 5):
		t.Fatalf("alice did not send OpenStatusUpdate_ChanPending")
	}

	var fundingTx = func() []byte {
		select {
		case tx := <-f.alice.publTxChan:
			return tx.TxOut[fundingCreated.FundingPoint.Index].
				PkScript
		case <-time.After(time.Second * 5):
			t.Fatalf("alice did not publish funding tx")
		}

		return nil
	}()

	// The funding output is the P2MR output of the two SHRINCS keys. It
	// commits to no key of the wallets.
	fundingScript, err := input.ShrincsFundingPkScript(aliceKey, bobKey)
	require.NoError(t, err)
	require.Equal(t, fundingScript, fundingTx)
	require.True(t, txscript.IsPayToMerkleRoot(fundingTx))

	// Both nodes stored the channel with its keys, and with the signature
	// of the other party for their own commitment.
	for _, node := range []*testNode{f.alice, f.bob} {
		channels, err := node.fundingMgr.cfg.ChannelDB.
			FetchPendingChannels()
		require.NoError(t, err)
		require.Len(t, channels, 1)

		channel := channels[0]
		require.True(t, channel.ChanType.HasShrincsFunding())
		require.True(t, channel.ChanType.HasAnchors())
		require.False(t, channel.ChanType.IsTaproot())
		require.NotNil(t, channel.ShrincsFunding)

		pkScript, err := MakeFundingScript(channel)
		require.NoError(t, err)
		require.Equal(t, fundingScript, pkScript)

		wantSig, localKey, remoteKey := bobSig, aliceKey, bobKey
		localCommitKey, remoteCommitKey := aliceCommitKey, bobCommitKey
		localRevHash, remoteRevHash := aliceRevHash, bobRevHash
		if node == f.bob {
			wantSig = aliceSig
			localKey, remoteKey = bobKey, aliceKey
			localCommitKey, remoteCommitKey = bobCommitKey,
				aliceCommitKey
			localRevHash, remoteRevHash = bobRevHash, aliceRevHash
		}

		// The commitment keys and the revocation hash of the other
		// party are stored, and the first commitment has the two
		// P2MR outputs that they give.
		shrincsFunding := channel.ShrincsFunding
		require.Equal(
			t, *localCommitKey,
			shrincsFunding.LocalCommitKey,
		)
		require.Equal(
			t, *remoteCommitKey,
			shrincsFunding.RemoteCommitKey,
		)
		require.Equal(t, *remoteRevHash, shrincsFunding.RemoteRevHash)

		toLocal, err := input.NewShrincsLocalCommitScript(
			uint32(channel.LocalChanCfg.CsvDelay), *localCommitKey,
			*remoteCommitKey, *localRevHash,
		)
		require.NoError(t, err)
		toRemote, err := input.NewShrincsRemoteCommitScript(
			*remoteCommitKey,
		)
		require.NoError(t, err)

		var commitScripts [][]byte
		for _, txOut := range channel.LocalCommitment.CommitTx.TxOut {
			commitScripts = append(commitScripts, txOut.PkScript)
		}
		require.Contains(t, commitScripts, toLocal.PkScript())
		if channel.LocalCommitment.RemoteBalance > 0 {
			require.Contains(t, commitScripts, toRemote.PkScript())
		}
		require.Equal(t, wantSig, channel.LocalCommitment.CommitSig)
		require.Equal(t, localKey, channel.ShrincsFunding.LocalKey)
		require.Equal(t, remoteKey, channel.ShrincsFunding.RemoteKey)

		// The first commitment of the other party took the first
		// state counter of the local key.
		require.EqualValues(t, 1, channel.ShrincsFunding.NextCounter)
	}
}

// TestFundingManagerShrincsChannelRejects checks that the funding flow of a
// channel with SHRINCS funding keys fails when a party leaves out its SHRINCS
// key, or doesn't sign the first commitment of the other with it.
func TestFundingManagerShrincsChannelRejects(t *testing.T) {
	t.Parallel()

	var noKey lnwire.OptShrincsPubKeyTLV
	var noSig lnwire.OptShrincsSigTLV

	corrupt := func(sig lnwire.OptShrincsSigTLV) lnwire.OptShrincsSigTLV {
		raw := bytes.Clone(lnwire.ShrincsSigBytes(sig))
		raw[25] ^= 1

		return lnwire.SomeShrincsSig(raw)
	}

	t.Run("open_channel without key", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		openChannel := f.openChannel()
		openChannel.ShrincsFundingKey = noKey

		f.bob.fundingMgr.ProcessFundingMsg(openChannel, f.alice)
		assertErrorSent(t, f.bob.msgChan)
	})

	// A channel with SHRINCS funding keys must be private, also when it
	// is the peer that asks for a public one.
	t.Run("public open_channel", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		openChannel := f.openChannel()
		openChannel.ChannelFlags |= lnwire.FFAnnounceChannel

		f.bob.fundingMgr.ProcessFundingMsg(openChannel, f.alice)
		assertErrorSent(t, f.bob.msgChan)
		assertNumPendingReservations(
			t, f.bob, f.alice.privKey.PubKey(), 0,
		)
	})

	t.Run("accept_channel without key", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		acceptChannel := f.acceptChannel(f.openChannel())
		acceptChannel.ShrincsFundingKey = noKey

		f.alice.fundingMgr.ProcessFundingMsg(acceptChannel, f.bob)
		assertErrorSent(t, f.alice.msgChan)
	})

	var (
		noCommitKey lnwire.OptShrincsCommitKeyTLV
		noRevHash   = lnwire.SomeShrincsRevHash(nil)
	)

	t.Run("open_channel without commitment key", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		openChannel := f.openChannel()
		openChannel.ShrincsCommitKey = noCommitKey

		f.bob.fundingMgr.ProcessFundingMsg(openChannel, f.alice)
		assertErrorSent(t, f.bob.msgChan)
	})

	t.Run("open_channel without revocation hash", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		openChannel := f.openChannel()
		openChannel.ShrincsRevocationHash = noRevHash

		f.bob.fundingMgr.ProcessFundingMsg(openChannel, f.alice)
		assertErrorSent(t, f.bob.msgChan)
	})

	t.Run("accept_channel without commitment key", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		acceptChannel := f.acceptChannel(f.openChannel())
		acceptChannel.ShrincsCommitKey = noCommitKey

		f.alice.fundingMgr.ProcessFundingMsg(acceptChannel, f.bob)
		assertErrorSent(t, f.alice.msgChan)
	})

	t.Run("accept_channel without revocation hash", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		acceptChannel := f.acceptChannel(f.openChannel())
		acceptChannel.ShrincsRevocationHash = noRevHash

		f.alice.fundingMgr.ProcessFundingMsg(acceptChannel, f.bob)
		assertErrorSent(t, f.alice.msgChan)
	})

	t.Run("accept_channel with wrong revocation hash", func(t *testing.T) {
		t.Parallel()

		// With another revocation hash for the first commitment of
		// Bob, Alice signs a commitment that Bob doesn't have. Bob
		// refuses her signature, so no channel opens with an output
		// that could not be revoked.
		f := newShrincsFundingFlow(t)
		f.pushAmt = 100_000
		acceptChannel := f.acceptChannel(f.openChannel())
		wrongHash := [32]byte{9}
		acceptChannel.ShrincsRevocationHash =
			lnwire.SomeShrincsRevHash(&wrongHash)

		fundingCreated := f.fundingCreated(acceptChannel)
		f.bob.fundingMgr.ProcessFundingMsg(fundingCreated, f.alice)
		assertErrorSent(t, f.bob.msgChan)
	})

	t.Run("accept_channel with the key of the funder", func(t *testing.T) {
		t.Parallel()

		// One key in both places would let its holder spend the
		// funding output alone.
		f := newShrincsFundingFlow(t)
		openChannel := f.openChannel()
		acceptChannel := f.acceptChannel(openChannel)
		acceptChannel.ShrincsFundingKey = openChannel.ShrincsFundingKey

		f.alice.fundingMgr.ProcessFundingMsg(acceptChannel, f.bob)
		assertErrorSent(t, f.alice.msgChan)
	})

	t.Run("funding_created without signature", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		fundingCreated := f.fundingCreated(
			f.acceptChannel(f.openChannel()),
		)
		fundingCreated.ShrincsSig = noSig

		f.bob.fundingMgr.ProcessFundingMsg(fundingCreated, f.alice)
		assertErrorSent(t, f.bob.msgChan)
	})

	t.Run("funding_created with invalid signature", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		fundingCreated := f.fundingCreated(
			f.acceptChannel(f.openChannel()),
		)
		fundingCreated.ShrincsSig = corrupt(fundingCreated.ShrincsSig)

		f.bob.fundingMgr.ProcessFundingMsg(fundingCreated, f.alice)
		assertErrorSent(t, f.bob.msgChan)
	})

	t.Run("funding_signed without signature", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		fundingSigned := f.fundingSigned(f.fundingCreated(
			f.acceptChannel(f.openChannel()),
		))
		fundingSigned.ShrincsSig = noSig

		f.alice.fundingMgr.ProcessFundingMsg(fundingSigned, f.bob)
		assertErrorSent(t, f.alice.msgChan)
	})

	t.Run("funding_signed with invalid signature", func(t *testing.T) {
		t.Parallel()

		f := newShrincsFundingFlow(t)
		fundingSigned := f.fundingSigned(f.fundingCreated(
			f.acceptChannel(f.openChannel()),
		))
		fundingSigned.ShrincsSig = corrupt(fundingSigned.ShrincsSig)

		f.alice.fundingMgr.ProcessFundingMsg(fundingSigned, f.bob)
		assertErrorSent(t, f.alice.msgChan)

		// Alice doesn't publish a funding transaction she can't get
		// her coins back from.
		select {
		case <-f.alice.publTxChan:
			t.Fatalf("alice published the funding tx")
		case <-time.After(100 * time.Millisecond):
		}
	})
}

// nextShrincsKeyNumber returns the number of the next SHRINCS funding key
// that the signer of a node hands out, which is the number of funding keys
// that the node has had built so far. It takes that key.
func nextShrincsKeyNumber(t *testing.T, node *testNode) uint32 {
	t.Helper()

	wallet := node.fundingMgr.cfg.Wallet
	signer, ok := wallet.Cfg.Signer.(input.ShrincsSigner)
	require.True(t, ok)

	keyLoc, err := signer.NextShrincsKey(keychain.KeyFamilyShrincsFunding)
	require.NoError(t, err)

	return input.ShrincsKeyNumber(keyLoc.Index)
}

// TestFundingManagerShrincsSpareKeys checks that a peer can't make a node
// build the trees of new SHRINCS keys over and over by starting funding
// flows that go nowhere: the keys of a flow that is cancelled before they
// signed are the keys of the next flow, and a key that has signed is never
// handed out again. An open_channel message without the SHRINCS fields is
// turned down before any key is built for it.
func TestFundingManagerShrincsSpareKeys(t *testing.T) {
	t.Parallel()

	f := newShrincsFundingFlow(t)
	f.pushAmt = 100_000

	alicePub := newSerializedKey(f.alice.privKey.PubKey())
	bobPub := newSerializedKey(f.bob.privKey.PubKey())

	type keys struct {
		funding, commit input.ShrincsPubKey
	}
	openKeys := func(msg *lnwire.OpenChannel) keys {
		return keys{
			funding: shrincsKey(t, msg.ShrincsFundingKey),
			commit: *shrincsCommitKeyFromWire(
				msg.ShrincsCommitKey,
			),
		}
	}
	acceptKeys := func(msg *lnwire.AcceptChannel) keys {
		return keys{
			funding: shrincsKey(t, msg.ShrincsFundingKey),
			commit: *shrincsCommitKeyFromWire(
				msg.ShrincsCommitKey,
			),
		}
	}

	// An open_channel message without a SHRINCS key costs Bob nothing.
	openChannel := f.openChannel()
	aliceKeys := openKeys(openChannel)

	var noKey lnwire.OptShrincsPubKeyTLV
	badOpenChannel := *openChannel
	badOpenChannel.ShrincsFundingKey = noKey
	f.bob.fundingMgr.ProcessFundingMsg(&badOpenChannel, f.alice)
	assertErrorSent(t, f.bob.msgChan)
	require.Zero(t, nextShrincsKeyNumber(t, f.bob))

	// The first flow goes as far as Bob's accept_channel message. Then
	// the peers lose each other, before either of them has signed.
	bobKeys := acceptKeys(f.acceptChannel(openChannel))
	f.alice.fundingMgr.CancelPeerReservations(bobPub)
	f.bob.fundingMgr.CancelPeerReservations(alicePub)

	// The second flow has the keys of the first one on both sides. It
	// goes on until Alice has signed the first commitment of Bob.
	openChannel = f.openChannel()
	require.Equal(t, aliceKeys, openKeys(openChannel))
	acceptChannel := f.acceptChannel(openChannel)
	require.Equal(t, bobKeys, acceptKeys(acceptChannel))
	f.fundingCreated(acceptChannel)

	f.alice.fundingMgr.CancelPeerReservations(bobPub)
	f.bob.fundingMgr.CancelPeerReservations(alicePub)

	// Alice's funding key has signed, so her keys are new ones in the
	// third flow. Bob never got to sign, and still has his keys.
	openChannel = f.openChannel()
	newAliceKeys := openKeys(openChannel)
	require.NotEqual(t, aliceKeys.funding, newAliceKeys.funding)
	require.NotEqual(t, aliceKeys.commit, newAliceKeys.commit)
	acceptChannel = f.acceptChannel(openChannel)
	require.Equal(t, bobKeys, acceptKeys(acceptChannel))

	// In all of this, Bob built the tree of one funding key, besides the
	// one that the check above took. Alice built two.
	require.EqualValues(t, 2, nextShrincsKeyNumber(t, f.bob))
	require.EqualValues(t, 2, nextShrincsKeyNumber(t, f.alice))
}
