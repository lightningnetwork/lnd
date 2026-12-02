package funding

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// mockPendingStore overrides the global pending-channel lookup while
// delegating the other store operations to the funding test database.
type mockPendingStore struct {
	chanstate.Store
	mock.Mock
}

func (s *mockPendingStore) FetchPendingChannels() ([]*chanstate.OpenChannel,
	error) {

	args := s.Called()
	pending, _ := args.Get(0).([]*chanstate.OpenChannel)
	return pending, args.Error(1)
}

func mockPendingChannels(t *testing.T, count, lookups int) cfgOption {
	t.Helper()

	pending := make([]*chanstate.OpenChannel, count)
	for i := range pending {
		pending[i] = &chanstate.OpenChannel{IsPending: true}
	}

	return func(cfg *Config) {
		if !cfg.IDKey.IsEqual(bobPrivKey.PubKey()) {
			return
		}

		store := &mockPendingStore{Store: cfg.ChannelDB}
		store.On("FetchPendingChannels").Return(pending, nil).
			Times(lookups)
		t.Cleanup(func() {
			require.True(t, store.AssertExpectations(t))
		})
		cfg.ChannelDB = store
	}
}

// TestFundingManagerGlobalPendingLimit checks that bob rejects an
// open_channel that would take him past pendingChansLimit pending channels.
func TestFundingManagerGlobalPendingLimit(t *testing.T) {
	t.Parallel()

	// Bob already has pendingChansLimit pending channels.
	t.Run("limit reached", func(t *testing.T) {
		t.Parallel()

		alice, bob := setupFundingManagers(
			t, mockPendingChannels(t, pendingChansLimit, 1),
		)
		t.Cleanup(func() {
			tearDownFundingManagers(t, alice, bob)
		})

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

		alice, bob := setupFundingManagers(
			t, mockPendingChannels(t, pendingChansLimit-1, 2),
		)
		t.Cleanup(func() {
			tearDownFundingManagers(t, alice, bob)
		})

		openChannel := aliceOpenChannel(t, alice, bob)
		bob.fundingMgr.ProcessFundingMsg(openChannel, alice)
		assertFundingMsgSent(t, bob.msgChan, "AcceptChannel")

		carolKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		carol := &lnpeer.MockPeer{}
		carol.On("IdentityKey").Return(carolKey.PubKey())

		carolOpen := *openChannel
		carolOpen.PendingChannelID[0] ^= 1
		rejected := make(chan struct{})
		wantError := lnwire.ErrMaxPendingChannels.Error()
		carol.On("SendMessage", false, []lnwire.Message{&lnwire.Error{
			ChanID: carolOpen.PendingChannelID,
			Data:   lnwire.ErrorData(wantError),
		}}).Run(func(mock.Arguments) {
			close(rejected)
		}).Return(nil).Once()

		bob.fundingMgr.ProcessFundingMsg(&carolOpen, carol)
		select {
		case <-rejected:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "missing funding error for Carol")
		}

		require.True(t, carol.AssertExpectations(t))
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

	return expectOpenChannelMsg(t, alice.msgChan)
}
