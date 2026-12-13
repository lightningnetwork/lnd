package peer

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chancloser"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

type finalBalancesChannel struct {
	clean         bool
	snapshot      channeldb.ChannelSnapshot
	snapshotCalls int
	shutdownInfo  *channeldb.ShutdownInfo
}

func (c *finalBalancesChannel) OweCommitment() bool  { return false }
func (c *finalBalancesChannel) IsChannelClean() bool { return c.clean }
func (c *finalBalancesChannel) MarkCoopBroadcasted(*wire.MsgTx,
	lntypes.ChannelParty) error {

	return nil
}
func (c *finalBalancesChannel) StateSnapshot() *channeldb.ChannelSnapshot {
	c.snapshotCalls++
	return &c.snapshot
}
func (c *finalBalancesChannel) MarkShutdownSent(
	info *channeldb.ShutdownInfo) error {

	c.shutdownInfo = info
	return nil
}

type finalBalancesLink struct {
	incoming, outgoing bool
}

// TestMarkShutdownSentPreservesInitiator verifies that a synthetic local
// restart event cannot change which party initiated the close, while the
// latest script selected for simple close is still persisted.
func TestMarkShutdownSentPreservesInitiator(t *testing.T) {
	t.Parallel()

	channel := &finalBalancesChannel{}
	original := *channeldb.NewShutdownInfo([]byte{1}, false)
	fetchShutdownInfo := func() (
		fn.Option[channeldb.ShutdownInfo], error) {

		return fn.Some(original), nil
	}

	observer := newChanObserver(
		channel, nil, nil, fetchShutdownInfo,
	)
	require.NoError(t, observer.MarkShutdownSent([]byte{2}, true))
	require.Equal(
		t, lnwire.DeliveryAddress{2},
		channel.shutdownInfo.DeliveryScript.Val,
	)
	require.False(t, channel.shutdownInfo.LocalInitiator.Val)
}

// TestMarkShutdownSentFetchFailure verifies that an unreadable prior record
// prevents a replacement from being written with an invented initiator.
func TestMarkShutdownSentFetchFailure(t *testing.T) {
	t.Parallel()

	channel := &finalBalancesChannel{}
	fetchErr := errors.New("fetch failed")
	fetchShutdownInfo := func() (
		fn.Option[channeldb.ShutdownInfo], error) {

		return fn.None[channeldb.ShutdownInfo](), fetchErr
	}

	observer := newChanObserver(
		channel, nil, nil, fetchShutdownInfo,
	)
	require.ErrorIs(t, observer.MarkShutdownSent([]byte{2}, true), fetchErr)
	require.Nil(t, channel.shutdownInfo)
}

func (l *finalBalancesLink) DisableAdds(bool) bool { return false }
func (l *finalBalancesLink) IsFlushing(direction bool) bool {
	if direction == htlcswitch.Incoming {
		return l.incoming
	}

	return l.outgoing
}

// TestFinalBalances verifies that a missing link does not bypass cleanliness,
// while clean restart and both live-link flush directions remain supported.
func TestFinalBalances(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		clean bool
		link  *finalBalancesLink
		final bool
	}{
		{name: "missing dirty", clean: false},
		{name: "missing clean", clean: true, final: true},
		{
			name: "link dirty flushed",
			link: &finalBalancesLink{
				incoming: true,
				outgoing: true,
			},
		},
		{
			name: "link clean not flushing", clean: true,
			link: &finalBalancesLink{},
		},
		{
			name: "link incoming only", clean: true,
			link: &finalBalancesLink{incoming: true},
		},
		{
			name: "link outgoing only", clean: true,
			link: &finalBalancesLink{outgoing: true},
		},
		{
			name: "link clean flushed", clean: true, final: true,
			link: &finalBalancesLink{
				incoming: true,
				outgoing: true,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			channel := &finalBalancesChannel{
				clean: test.clean,
				snapshot: channeldb.ChannelSnapshot{
					LocalBalance:  lnwire.MilliSatoshi(123),
					RemoteBalance: lnwire.MilliSatoshi(456),
				},
			}
			var link linkController
			if test.link != nil {
				link = test.link
			}
			observer := newChanObserver(channel, link, nil, nil)
			balances := observer.FinalBalances()
			require.Equal(t, test.final, balances.IsSome())
			if !test.final {
				require.Zero(t, channel.snapshotCalls)
				return
			}

			require.Equal(t, chancloser.ShutdownBalances{
				LocalBalance:  123,
				RemoteBalance: 456,
			}, balances.UnwrapOr(chancloser.ShutdownBalances{}))
			require.Equal(t, 1, channel.snapshotCalls)
		})
	}
}
