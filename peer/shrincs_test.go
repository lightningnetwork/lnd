package peer

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestCloseForShrincsKeyNotStarted tests the two cases in which no close is
// requested for a channel whose SHRINCS funding key is down to its reserve.
// Without a fee rate the caller is told, so that it asks again. With a close
// of the channel under way there is nothing to ask for, and nothing to tell.
func TestCloseForShrincsKeyNotStarted(t *testing.T) {
	t.Parallel()

	errNoFee := errors.New("no fee estimate")
	estimator := &chainfee.MockEstimator{}
	estimator.On("EstimateFeePerKW", uint32(6)).Return(
		chainfee.SatPerKWeight(0), errNoFee,
	).Once()

	p := &Brontide{
		log: peerLog,
		activeChanCloses: &lnutils.SyncMap[
			lnwire.ChannelID, chanCloserFsm,
		]{},
	}
	p.cfg.FeeEstimator = estimator
	p.cfg.CoopCloseTargetConfs = 6

	chanPoint := wire.OutPoint{Index: 1}
	err := p.closeForShrincsKey(chanPoint, 10, 20)
	require.ErrorIs(t, err, errNoFee)
	estimator.AssertExpectations(t)

	// With a closer for the channel, the fee rate isn't even looked up:
	// the mock has no call left to answer.
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	p.activeChanCloses.Store(chanID, makeNegotiateCloser(nil))
	require.NoError(t, p.closeForShrincsKey(chanPoint, 10, 20))
	estimator.AssertExpectations(t)
}
