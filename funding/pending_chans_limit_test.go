package funding

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// pendingStore reports numPending pending channels.
type pendingStore struct {
	chanstate.Store

	numPending int
}

func (s *pendingStore) FetchPendingChannels() ([]*chanstate.OpenChannel,
	error) {

	pending := make([]*chanstate.OpenChannel, s.numPending)
	for i := range pending {
		pending[i] = &chanstate.OpenChannel{IsPending: true}
	}

	return pending, nil
}

// otherPeer is a second peer with its own identity. Bob's replies to it go to
// bob.msgChan, like his replies to alice.
type otherPeer struct {
	*testNode

	key *btcec.PublicKey
}

func (p *otherPeer) IdentityKey() *btcec.PublicKey {
	return p.key
}

func (p *otherPeer) PubKey() [33]byte {
	return newSerializedKey(p.key)
}

// TestFundingManagerGlobalPendingLimit checks that bob rejects an
// open_channel that would take him past pendingChansLimit pending channels.
func TestFundingManagerGlobalPendingLimit(t *testing.T) {
	t.Parallel()

	// Bob already has pendingChansLimit pending channels.
	t.Run("limit reached", func(t *testing.T) {
		t.Parallel()

		alice, bob := setupFundingManagers(t)
		t.Cleanup(func() {
			tearDownFundingManagers(t, alice, bob)
		})
		bob.fundingMgr.cfg.ChannelDB = &pendingStore{
			Store:      bob.fundingMgr.cfg.ChannelDB,
			numPending: pendingChansLimit,
		}

		openChannel := aliceOpenChannel(t, alice, bob)
		bob.fundingMgr.ProcessFundingMsg(openChannel, alice)
		assertFundingMsgSent(t, bob.msgChan, "Error")
	})

	// Bob has pendingChansLimit-1 pending channels and has accepted
	// alice's open_channel, which becomes the last one allowed once she
	// sends funding_created. Another peer's open_channel would be one too
	// many.
	t.Run("reservation in flight", func(t *testing.T) {
		t.Parallel()

		alice, bob := setupFundingManagers(t)
		t.Cleanup(func() {
			tearDownFundingManagers(t, alice, bob)
		})
		bob.fundingMgr.cfg.ChannelDB = &pendingStore{
			Store:      bob.fundingMgr.cfg.ChannelDB,
			numPending: pendingChansLimit - 1,
		}

		openChannel := aliceOpenChannel(t, alice, bob)
		bob.fundingMgr.ProcessFundingMsg(openChannel, alice)
		assertFundingMsgSent(t, bob.msgChan, "AcceptChannel")

		carolKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		carol := &otherPeer{testNode: alice, key: carolKey.PubKey()}

		carolOpen := *openChannel
		carolOpen.PendingChannelID[0] ^= 1
		bob.fundingMgr.ProcessFundingMsg(&carolOpen, carol)
		assertFundingMsgSent(t, bob.msgChan, "Error")
	})
}

// aliceOpenChannel starts a funding flow from alice to bob and returns
// alice's open_channel.
func aliceOpenChannel(t *testing.T, alice,
	bob *testNode) *lnwire.OpenChannel {

	t.Helper()

	alice.fundingMgr.InitFundingWorkflow(&InitFundingMsg{
		Peer:            bob,
		TargetPubkey:    bob.privKey.PubKey(),
		ChainHash:       *fundingNetParams.GenesisHash,
		LocalFundingAmt: 500000,
		FundingFeePerKw: 1000,
		Updates:         make(chan *lnrpc.OpenStatusUpdate, 10),
		Err:             make(chan error, 1),
	})

	return assertFundingMsgSent(
		t, alice.msgChan, "OpenChannel",
	).(*lnwire.OpenChannel)
}
