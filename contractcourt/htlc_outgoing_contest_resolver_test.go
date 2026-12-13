package contractcourt

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

const (
	outgoingContestHtlcExpiry = 110

	// outgoingContestIncomingHtlcExpiry is kept distinct from the outgoing
	// HTLC expiry to verify that the supplied value is retained.
	outgoingContestIncomingHtlcExpiry = 144
)

// TestHtlcOutgoingResolverTimeout tests resolution of an offered htlc that
// timed out.
func TestHtlcOutgoingResolverTimeout(t *testing.T) {
	t.Parallel()
	defer timeout()()

	// Setup the resolver with our test resolution.
	ctx := newOutgoingResolverTestContext(t)

	// Start the resolution process in a goroutine.
	ctx.resolve()

	// Notify arrival of the block after which the timeout path of the htlc
	// unlocks.
	ctx.notifyEpoch(outgoingContestHtlcExpiry)

	// Assert that the resolver finishes without error and transforms in a
	// timeout resolver.
	ctx.waitForResult(true)
}

// TestHtlcOutgoingResolverRemoteClaim tests resolution of an offered htlc that
// is claimed by the remote party.
func TestHtlcOutgoingResolverRemoteClaim(t *testing.T) {
	t.Parallel()
	defer timeout()()

	// Setup the resolver with our test resolution and start the resolution
	// process.
	ctx := newOutgoingResolverTestContext(t)

	// Replace our mocked checkpoint function with one which will push
	// reports into a channel for us to consume. We do so on the resolver
	// level because our test context has already created the resolver.
	reportChan := make(chan *channeldb.ResolverReport)
	ctx.resolver.Checkpoint = func(_ ContractResolver,
		reports ...*channeldb.ResolverReport) error {

		// Send all of our reports into the channel.
		for _, report := range reports {
			reportChan <- report
		}

		return nil
	}

	ctx.resolve()

	// The remote party sweeps the htlc. Notify our resolver of this event.
	// The revealed preimage has to open this HTLC's payment hash, as that's
	// the only thing that makes the spend a claim rather than some other
	// spend of the output.
	preimage := testResPreimage
	spendTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{
				Witness: [][]byte{
					{0}, {1}, {2}, preimage[:], {4},
				},
			},
		},
	}

	spendHash := spendTx.TxHash()

	ctx.notifier.SpendChan <- &chainntnfs.SpendDetail{
		SpendingTx:    spendTx,
		SpenderTxHash: &spendHash,
	}

	// We expect the extracted preimage to be added to the witness beacon.
	<-ctx.preimageDB.newPreimages

	// We also expect a resolution message to the incoming side of the
	// circuit.
	<-ctx.resolutionChan

	// Finally, check that we have a report as expected.
	expectedReport := &channeldb.ResolverReport{
		OutPoint:        wire.OutPoint{},
		Amount:          0,
		ResolverType:    channeldb.ResolverTypeOutgoingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeClaimed,
		SpendTxID:       &spendHash,
	}

	assertResolverReport(t, reportChan, expectedReport)

	// Assert that the resolver finishes without error.
	ctx.waitForResult(false)
}

type resolveResult struct {
	err          error
	nextResolver ContractResolver
}

// TestHtlcOutgoingResolverSupplementDeadline checks that the outgoing contest
// resolver forwards the incoming HTLC deadline to the timeout resolver it
// transitions into once the outgoing HTLC expires on-chain.
func TestHtlcOutgoingResolverSupplementDeadline(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newOutgoingResolverTestContext(t)

	// Initially the embedded timeout resolver carries no deadline.
	require.True(t, ctx.resolver.incomingHTLCExpiryHeight.IsNone())

	// Supply the deadline through the contest resolver, as the channel
	// arbitrator does when constructing the resolver.
	deadline := fn.Some(int32(outgoingContestIncomingHtlcExpiry))
	ctx.resolver.SupplementDeadline(deadline)

	// Drive the contest resolver to the point where it returns the embedded
	// timeout resolver.
	ctx.resolve()
	ctx.notifyEpoch(outgoingContestHtlcExpiry)

	result := <-ctx.resolverResultChan
	require.NoError(t, result.err)

	timeoutRes, ok := result.nextResolver.(*htlcTimeoutResolver)
	require.True(t, ok, "expected htlcTimeoutResolver")
	require.Equal(t, deadline, timeoutRes.incomingHTLCExpiryHeight)
}

// TestHtlcOutgoingResolverNonPreimageSpend verifies that when the outgoing
// contest resolver observes a spend that does not reveal the preimage (such as
// our own timeout transaction confirming before the resolver swaps), it hands
// off to the inner timeout resolver instead of panicking or erroring in
// claimCleanUp.
func TestHtlcOutgoingResolverNonPreimageSpend(t *testing.T) {
	t.Parallel()
	defer timeout()()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ctrlBlock := txscript.ControlBlock{
		InternalKey: privKey.PubKey(),
		LeafVersion: txscript.BaseLeafVersion,
	}
	ctrlBlockBytes, err := ctrlBlock.ToBytes()
	require.NoError(t, err)

	taprootPkScript := append(
		[]byte{txscript.OP_1, 0x20},
		bytes.Repeat([]byte{1}, lntypes.HashSize)...,
	)

	sig71 := bytes.Repeat([]byte{0x30}, 71)
	sig64 := bytes.Repeat([]byte{0x40}, 64)
	script := []byte{txscript.OP_TRUE}

	testCases := []struct {
		name        string
		isTaproot   bool
		localCommit bool
		witness     wire.TxWitness
	}{
		{
			name:        "remote non-taproot timeout spend",
			isTaproot:   false,
			localCommit: false,
			witness:     wire.TxWitness{sig71, nil, script},
		},
		{
			name:        "remote taproot timeout spend",
			isTaproot:   true,
			localCommit: false,
			witness: wire.TxWitness{
				sig64, script, ctrlBlockBytes,
			},
		},
		{
			name:        "local non-taproot timeout spend",
			isTaproot:   false,
			localCommit: true,
			witness: wire.TxWitness{
				nil, sig71, sig71, nil, script,
			},
		},
		{
			name:        "local taproot timeout spend",
			isTaproot:   true,
			localCommit: true,
			witness: wire.TxWitness{
				sig64, sig64, script, ctrlBlockBytes,
			},
		},
	}

	for _, tc := range testCases {
		for _, preSpent := range []bool{true, false} {
			mode := "select loop"
			if preSpent {
				mode = "already spent"
			}

			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()

				ctx := newOutgoingResolverTestContext(t)
				if tc.isTaproot {
					out := ctx.resolver.htlcResolution.
						SweepSignDesc.Output
					out.PkScript = taprootPkScript
				}
				if tc.localCommit {
					var txWitness wire.TxWitness
					if tc.isTaproot {
						txWitness = wire.TxWitness{
							sig64, sig64, script,
							ctrlBlockBytes,
						}
					} else {
						txWitness = wire.TxWitness{
							nil, sig71, sig71,
							nil, script,
						}
					}
					ctx.resolver.htlcResolution.
						SignedTimeoutTx = &wire.MsgTx{
						TxIn: []*wire.TxIn{{
							Witness: txWitness,
						}},
					}
				}

				spendTx := &wire.MsgTx{
					TxIn: []*wire.TxIn{{
						Witness: tc.witness,
					}},
				}
				spendHash := spendTx.TxHash()
				spendDetail := &chainntnfs.SpendDetail{
					SpendingTx:    spendTx,
					SpenderTxHash: &spendHash,
				}

				if preSpent {
					ctx.notifier.SpendChan = make(
						chan *chainntnfs.SpendDetail, 1,
					)
					ctx.notifier.SpendChan <- spendDetail

					next, err := ctx.resolver.Resolve()
					require.NoError(t, err)
					expected := ctx.resolver.
						htlcTimeoutResolver
					require.Equal(t, expected, next)
				} else {
					ctx.resolve()
					ctx.notifier.SpendChan <- spendDetail
					ctx.waitForResult(true)
				}

				require.Empty(t, ctx.preimageDB.newPreimages)
				require.Empty(t, ctx.resolutionChan)
			})
		}
	}
}

type outgoingResolverTestContext struct {
	resolver           *htlcOutgoingContestResolver
	notifier           *mock.ChainNotifier
	preimageDB         *mockWitnessBeacon
	resolverResultChan chan resolveResult
	resolutionChan     chan ResolutionMsg
	t                  *testing.T
}

func newOutgoingResolverTestContext(t *testing.T) *outgoingResolverTestContext {
	notifier := &mock.ChainNotifier{
		EpochChan: make(chan *chainntnfs.BlockEpoch),
		SpendChan: make(chan *chainntnfs.SpendDetail),
		ConfChan:  make(chan *chainntnfs.TxConfirmation),
	}

	checkPointChan := make(chan struct{}, 1)
	resolutionChan := make(chan ResolutionMsg, 1)

	preimageDB := newMockWitnessBeacon()

	onionProcessor := &mockOnionProcessor{}

	chainCfg := ChannelArbitratorConfig{
		ChainArbitratorConfig: ChainArbitratorConfig{
			Notifier:   notifier,
			PreimageDB: preimageDB,
			DeliverResolutionMsg: func(msgs ...ResolutionMsg) error {
				if len(msgs) != 1 {
					return fmt.Errorf("expected 1 "+
						"resolution msg, instead got %v",
						len(msgs))
				}

				resolutionChan <- msgs[0]
				return nil
			},
			OnionProcessor: onionProcessor,
			Budget:         *DefaultBudgetConfig(),
			QueryIncomingCircuit: func(
				circuit models.CircuitKey) *models.CircuitKey {

				return nil
			},
			ChainIO: &mock.ChainIO{},
		},
		PutResolverReport: func(_ kvdb.RwTx,
			_ *channeldb.ResolverReport) error {

			return nil
		},
	}

	outgoingRes := lnwallet.OutgoingHtlcResolution{
		Expiry: outgoingContestHtlcExpiry,
		SweepSignDesc: input.SignDescriptor{
			Output: &wire.TxOut{},
		},
	}

	cfg := ResolverConfig{
		ChannelArbitratorConfig: chainCfg,
		Checkpoint: func(_ ContractResolver,
			_ ...*channeldb.ResolverReport) error {

			checkPointChan <- struct{}{}
			return nil
		},
	}

	resolver := &htlcOutgoingContestResolver{
		htlcTimeoutResolver: &htlcTimeoutResolver{
			contractResolverKit: *newContractResolverKit(cfg),
			htlcResolution:      outgoingRes,
			htlc: channeldb.HTLC{
				Amt:       lnwire.MilliSatoshi(testHtlcAmount),
				RHash:     testResHash,
				OnionBlob: lnmock.MockOnion(),
			},
		},
	}
	resolver.initLogger("htlcOutgoingContestResolver")

	return &outgoingResolverTestContext{
		resolver:       resolver,
		notifier:       notifier,
		preimageDB:     preimageDB,
		resolutionChan: resolutionChan,
		t:              t,
	}
}

func (i *outgoingResolverTestContext) resolve() {
	// Start resolver.
	i.resolverResultChan = make(chan resolveResult, 1)
	go func() {
		err := i.resolver.Launch()
		require.NoError(i.t, err)

		nextResolver, err := i.resolver.Resolve()
		i.resolverResultChan <- resolveResult{
			nextResolver: nextResolver,
			err:          err,
		}
	}()

	// Notify initial block height.
	i.notifyEpoch(testInitialBlockHeight)
}

func (i *outgoingResolverTestContext) notifyEpoch(height int32) {
	i.notifier.EpochChan <- &chainntnfs.BlockEpoch{
		Height: height,
	}
}

func (i *outgoingResolverTestContext) waitForResult(expectTimeoutRes bool) {
	i.t.Helper()

	result := <-i.resolverResultChan
	if result.err != nil {
		i.t.Fatal(result.err)
	}

	if !expectTimeoutRes {
		if result.nextResolver != nil {
			i.t.Fatal("expected no next resolver")
		}
		return
	}

	_, ok := result.nextResolver.(*htlcTimeoutResolver)
	if !ok {
		i.t.Fatal("expected htlcTimeoutResolver")
	}
}
