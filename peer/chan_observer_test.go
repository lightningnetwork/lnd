package peer

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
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
	*channeldb.ShutdownInfo) error {

	return nil
}

type finalBalancesLink struct {
	incoming, outgoing bool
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
			link: &finalBalancesLink{incoming: true, outgoing: true},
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
			link: &finalBalancesLink{incoming: true, outgoing: true},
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
			observer := newChanObserver(channel, link, nil)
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
