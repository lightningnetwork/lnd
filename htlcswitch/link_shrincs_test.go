package htlcswitch

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestLinkShrincsKeyReserveRetry tests that a link reports a SHRINCS funding
// key that is down to its reserve of stateful signatures until a cooperative
// close was started for it, and not once more after that: a request that
// failed must not be the last one.
func TestLinkShrincsKeyReserveRetry(t *testing.T) {
	t.Parallel()

	const chanType = channeldb.SingleFunderTweaklessBit |
		channeldb.AnchorOutputsBit | channeldb.ZeroHtlcTxFeeBit |
		channeldb.ShrincsFundingBit

	channel, _, err := lnwallet.CreateTestChannels(t, chanType)
	require.NoError(t, err)

	var (
		calls   int
		lastErr error
	)
	link := &channelLink{
		channel: channel,
		log:     log,
	}
	link.cfg.OnShrincsKeyLow = func(chanPoint wire.OutPoint, left,
		reserve uint64) error {

		require.Equal(t, channel.ChannelPoint(), chanPoint)
		require.LessOrEqual(t, left, reserve)
		calls++

		return lastErr
	}

	// The key of a new channel has nearly all of its signatures left.
	left, reserve, ok := channel.ShrincsKeyReserve(0)
	require.True(t, ok)
	require.Greater(t, left, reserve)

	link.checkShrincsKeyReserve()
	require.Zero(t, calls)
	require.False(t, link.shrincsKeyLowReported)

	// Use the key up to its reserve.
	shrincsFunding := channel.State().ShrincsFunding
	shrincsFunding.NextCounter = shrincsFunding.Capacity() - reserve

	// The close can't be started, as when no fee rate is to be had. The
	// link doesn't take that for an answer.
	lastErr = errors.New("no fee estimate")
	link.checkShrincsKeyReserve()
	require.Equal(t, 1, calls)
	require.False(t, link.shrincsKeyLowReported)

	link.checkShrincsKeyReserve()
	require.Equal(t, 2, calls)
	require.False(t, link.shrincsKeyLowReported)

	// Once a close is under way, the link is done with it.
	lastErr = nil
	link.checkShrincsKeyReserve()
	require.Equal(t, 3, calls)
	require.True(t, link.shrincsKeyLowReported)

	link.checkShrincsKeyReserve()
	require.Equal(t, 3, calls)

	// A link without the callback, or of a channel without SHRINCS
	// funding keys, has nothing to report.
	link.shrincsKeyLowReported = false
	link.cfg.OnShrincsKeyLow = nil
	link.checkShrincsKeyReserve()
	require.Equal(t, 3, calls)
}
