package contractcourt

import (
	"bytes"
	"net"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestChainArbitratorRepulishCloses tests that the chain arbitrator will
// republish closing transactions for channels marked CommitementBroadcast or
// CoopBroadcast in the database at startup.
func TestChainArbitratorRepublishCloses(t *testing.T) {
	t.Parallel()

	db := channeldb.OpenForTesting(t, t.TempDir())

	// Create 10 test channels and sync them to the database.
	const numChans = 10
	var channels []*chanstate.OpenChannel
	for i := 0; i < numChans; i++ {
		lChannel, _, err := lnwallet.CreateTestChannels(
			t, channeldb.SingleFunderTweaklessBit,
		)
		if err != nil {
			t.Fatal(err)
		}

		channel := lChannel.State()

		// We manually set the db here to make sure all channels are
		// synced to the same db.
		channel.Db = db.ChannelStateDB()

		addr := &net.TCPAddr{
			IP:   net.ParseIP("127.0.0.1"),
			Port: 18556,
		}
		if err := channel.SyncPending(addr, 101); err != nil {
			t.Fatal(err)
		}

		channels = append(channels, channel)
	}

	// Mark half of the channels as commitment broadcasted.
	for i := 0; i < numChans/2; i++ {
		closeTx := channels[i].FundingTxn.Copy()
		closeTx.TxIn[0].PreviousOutPoint = channels[i].FundingOutpoint
		err := channels[i].MarkCommitmentBroadcasted(
			closeTx, lntypes.Local,
		)
		if err != nil {
			t.Fatal(err)
		}

		err = channels[i].MarkCoopBroadcasted(closeTx, lntypes.Local)
		if err != nil {
			t.Fatal(err)
		}
	}

	// We keep track of the transactions published by the ChainArbitrator
	// at startup.
	published := make(map[chainhash.Hash]int)

	chainArbCfg := ChainArbitratorConfig{
		ChainIO: &mock.ChainIO{},
		Notifier: &mock.ChainNotifier{
			SpendChan: make(chan *chainntnfs.SpendDetail),
			ConfChan:  make(chan *chainntnfs.TxConfirmation),
		},
		PublishTx: func(tx *wire.MsgTx, _ string) error {
			published[tx.TxHash()]++
			return nil
		},
		Clock:  clock.NewDefaultClock(),
		Budget: *DefaultBudgetConfig(),
	}
	chainArb := NewChainArbitrator(
		chainArbCfg, db,
	)

	beat := newBeatFromHeight(0)
	if err := chainArb.Start(beat); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		require.NoError(t, chainArb.Stop())
	})

	// Half of the channels should have had their closing tx re-published.
	if len(published) != numChans/2 {
		t.Fatalf("expected %d re-published transactions, got %d",
			numChans/2, len(published))
	}

	// And make sure the published transactions are correct, and unique.
	for i := 0; i < numChans/2; i++ {
		closeTx := channels[i].FundingTxn.Copy()
		closeTx.TxIn[0].PreviousOutPoint = channels[i].FundingOutpoint

		count, ok := published[closeTx.TxHash()]
		if !ok {
			t.Fatalf("closing tx not re-published")
		}

		// We expect one coop close and one force close.
		if count != 2 {
			t.Fatalf("expected 2 closing txns, only got %d", count)
		}

		delete(published, closeTx.TxHash())
	}

	if len(published) != 0 {
		t.Fatalf("unexpected tx published")
	}
}

// TestResolveContract tests that if we have an active channel being watched by
// the chain arb, then a call to ResolveContract will mark the channel as fully
// closed in the database, and also clean up all arbitrator state.
func TestResolveContract(t *testing.T) {
	t.Parallel()

	db := channeldb.OpenForTesting(t, t.TempDir())

	// With the DB created, we'll make a new channel, and mark it as
	// pending open within the database.
	newChannel, _, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err, "unable to make new test channel")
	channel := newChannel.State()
	channel.Db = db.ChannelStateDB()
	addr := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 18556,
	}
	if err := channel.SyncPending(addr, 101); err != nil {
		t.Fatalf("unable to write channel to db: %v", err)
	}

	// With the channel inserted into the database, we'll now create a new
	// chain arbitrator that should pick up these new channels and launch
	// resolver for them.
	chainArbCfg := ChainArbitratorConfig{
		ChainIO: &mock.ChainIO{},
		Notifier: &mock.ChainNotifier{
			SpendChan: make(chan *chainntnfs.SpendDetail),
			ConfChan:  make(chan *chainntnfs.TxConfirmation),
		},
		PublishTx: func(tx *wire.MsgTx, _ string) error {
			return nil
		},
		Clock:  clock.NewDefaultClock(),
		Budget: *DefaultBudgetConfig(),
		QueryIncomingCircuit: func(
			circuit models.CircuitKey) *models.CircuitKey {

			return nil
		},
	}
	chainArb := NewChainArbitrator(
		chainArbCfg, db,
	)
	beat := newBeatFromHeight(0)
	if err := chainArb.Start(beat); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		require.NoError(t, chainArb.Stop())
	})

	channelArb := chainArb.activeChannels[channel.FundingOutpoint]

	// While the resolver are active, we'll now remove the channel from the
	// database (mark is as closed).
	err = db.ChannelStateDB().AbandonChannel(&channel.FundingOutpoint, 4)
	require.NoError(t, err, "unable to remove channel")

	// With the channel removed, we'll now manually call ResolveContract.
	// This stimulates needing to remove a channel from the chain arb due
	// to any possible external consistency issues.
	err = chainArb.ResolveContract(channel.FundingOutpoint)
	require.NoError(t, err, "unable to resolve contract")

	// The shouldn't be an active chain watcher or channel arb for this
	// channel.
	if len(chainArb.activeChannels) != 0 {
		t.Fatalf("expected zero active channels, instead have %v",
			len(chainArb.activeChannels))
	}
	if len(chainArb.activeWatchers) != 0 {
		t.Fatalf("expected zero active watchers, instead have %v",
			len(chainArb.activeWatchers))
	}

	// At this point, the channel's arbitrator log should also be empty as
	// well.
	_, err = channelArb.log.FetchContractResolutions()
	if err != errScopeBucketNoExist {
		t.Fatalf("channel arb log state should have been "+
			"removed: %v", err)
	}

	// If we attempt to call this method again, then we should get a nil
	// error, as there is no more state to be cleaned up.
	err = chainArb.ResolveContract(channel.FundingOutpoint)
	require.NoError(t, err, "second resolve call shouldn't fail")
}

// TestShouldSuppressClosedChannelNotify pins down the gate that prevents
// MarkChannelClosed from firing a duplicate NotifyClosedChannel after the
// chain watcher has already emitted a preliminary CLOSED_CHANNEL via the
// early-dispatch path. Only the cooperative-close path can be suppressed;
// every other CloseType (force, breach, abandon) must always notify here
// regardless of the early-dispatched flag. The fast path (numConfs==1)
// never sets the early-dispatched flag, so cooperative closes on that path
// also fall through to NotifyClosedChannel.
func TestShouldSuppressClosedChannelNotify(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		closeType       channeldb.ClosureType
		earlyDispatched bool
		wantSuppress    bool
	}{
		{
			name:            "coop close with early dispatch",
			closeType:       channeldb.CooperativeClose,
			earlyDispatched: true,
			wantSuppress:    true,
		},
		{
			name: "coop close without early dispatch " +
				"(fast path or no watcher)",
			closeType:       channeldb.CooperativeClose,
			earlyDispatched: false,
			wantSuppress:    false,
		},
		{
			name:            "local force close",
			closeType:       channeldb.LocalForceClose,
			earlyDispatched: true,
			wantSuppress:    false,
		},
		{
			name:            "remote force close",
			closeType:       channeldb.RemoteForceClose,
			earlyDispatched: true,
			wantSuppress:    false,
		},
		{
			name:            "breach close",
			closeType:       channeldb.BreachClose,
			earlyDispatched: true,
			wantSuppress:    false,
		},
		{
			name:            "abandoned close",
			closeType:       channeldb.Abandoned,
			earlyDispatched: true,
			wantSuppress:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldSuppressClosedChannelNotify(
				tc.closeType, tc.earlyDispatched,
			)
			require.Equal(t, tc.wantSuppress, got)
		})
	}
}

// TestActiveArbitratorShortChanID checks the routing SCID used for deadline
// lookups, close summaries and resolvers after a pending channel confirms.
func TestActiveArbitratorShortChanID(t *testing.T) {
	t.Parallel()

	var (
		live    = lnwire.NewShortChanIDFromInt(101)
		watcher = lnwire.NewShortChanIDFromInt(102)
		alias   = lnwire.ShortChannelID{BlockHeight: 16_000_000}
	)

	for _, tc := range []struct {
		name                  string
		signal, summary, want lnwire.ShortChannelID
		tombstone             bool
	}{
		{name: "live", signal: live, summary: watcher, want: live},
		{name: "watcher", summary: watcher, want: watcher},
		{name: "persisted alias", want: alias},
		{name: "tombstone persisted alias",
			want: alias, tombstone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alice, _, err := lnwallet.CreateTestChannels(
				t, channeldb.SingleFunderTweaklessBit|
					channeldb.ZeroConfBit,
				channeldb.OptionTombstoneClosedChannels(
					tc.tombstone),
			)
			require.NoError(t, err)
			state := alice.State()
			cdb := testChannelStateDB(t, state)
			point := state.FundingOutpoint

			// The watcher began tracking this channel before the
			// funding manager had assigned a SCID.
			startup, err := cdb.FetchChannel(point)
			require.NoError(t, err)
			startup.ShortChannelID = lnwire.ShortChannelID{}
			var queried models.CircuitKey
			cfg := ChainArbitratorConfig{
				Clock:               clock.NewDefaultClock(),
				NotifyClosedChannel: func(wire.OutPoint) {},
				QueryIncomingCircuit: func(
					out models.CircuitKey,
				) *models.CircuitKey {

					queried = out
					if out.ChanID != live {
						return nil
					}

					return &models.CircuitKey{
						ChanID: live, HtlcID: 4,
					}
				},
			}
			chainArb := NewChainArbitrator(cfg, cdb.GetParentDB())
			arb, err := newActiveChannelArbitrator(
				startup, chainArb, &ChainEventSubscription{},
			)
			require.NoError(t, err)
			chainArb.activeChannels[point] = arb
			require.NoError(t, arb.Start(nil, newBeatFromHeight(0)))
			t.Cleanup(func() { require.NoError(t, arb.Stop()) })

			// If the funding manager shares the channel object,
			// MarkAsOpen can precede the first signal update.
			if !tc.signal.IsDefault() {
				require.NoError(t, startup.MarkAsOpen(alias))
				htlc := channeldb.HTLC{HtlcIndex: 7}
				arb.cfg.FindOutgoingHTLCDeadline(htlc)
				require.Equal(t, models.CircuitKey{
					ChanID: alias, HtlcID: htlc.HtlcIndex,
				}, queried)

				arb.UpdateContractSignals(&ContractSignals{
					ShortChanID: tc.signal,
				})
				arb.notifyContractUpdate(&ContractUpdate{
					HtlcKey: LocalHtlcSet,
					Htlcs: []channeldb.HTLC{{
						Incoming:      true,
						HtlcIndex:     4,
						RefundTimeout: 144,
					}},
				})
				deadline := arb.cfg.FindOutgoingHTLCDeadline(
					htlc,
				)
				require.Equal(t, tc.signal, queried.ChanID)
				require.Equal(t, fn.Some(int32(144)), deadline)
			}

			// The persisted routing ID remains the alias even
			// after the zero-conf channel gets its confirmed SCID.
			require.NoError(t, state.MarkAsOpen(alias))
			require.NoError(t, state.MarkRealScid(watcher))
			summary := &channeldb.ChannelCloseSummary{
				ChanPoint:   point,
				ShortChanID: tc.summary,
				RemotePub:   state.IdentityPub,
				IsPending:   true,
			}
			require.NoError(t, arb.cfg.MarkChannelClosed(summary))
			closed, err := cdb.FetchClosedChannel(&point)
			require.NoError(t, err)
			require.Equal(t, tc.want, closed.ShortChanID)
			require.Equal(t, tc.want, arb.cfg.ShortChanID)
			require.IsType(t, (*boltArbitratorLog)(nil), arb.log)
			log, _ := arb.log.(*boltArbitratorLog)
			require.Equal(t, tc.want, log.cfg.ShortChanID)
			require.Equal(t, tc.summary, summary.ShortChanID)
			require.Nil(t, summary.RemoteCurrentRevocation)
		})
	}
}

// TestPendingArbitratorShortChanID loads a pre-upgrade close summary and checks
// which channel's on-chain HTLC outcome the restarted arbitrator can recognize.
func TestPendingArbitratorShortChanID(t *testing.T) {
	t.Parallel()

	alice, _, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)
	state := alice.State()
	cdb := testChannelStateDB(t, state)
	db := cdb.GetParentDB()
	point := state.FundingOutpoint
	scid := state.ShortChanID()

	summary := channeldb.ChannelCloseSummary{
		ChanPoint: point,
		RemotePub: state.IdentityPub,
		IsPending: true,
		CloseType: channeldb.RemoteForceClose,
	}
	require.NoError(t, state.CloseChannel(&summary))
	const knownID, unknownID = 7, 8
	require.NoError(t, cdb.PutOnchainFinalHtlcOutcome(scid, knownID, true))

	// A final outcome stored under the default SCID cannot identify the
	// channel whose resolver recorded it.
	require.NoError(t, cdb.PutOnchainFinalHtlcOutcome(
		lnwire.ShortChannelID{}, unknownID, true,
	))

	// Write the legacy summary directly so the current close transaction
	// cannot repair the fixture. The second outpoint has no history.
	noHistory := point
	noHistory.Index++
	summary.ShortChanID = lnwire.ShortChannelID{}
	for _, op := range []wire.OutPoint{point, noHistory} {
		summary.ChanPoint = op
		var key, value bytes.Buffer
		require.NoError(t, graphdb.WriteOutpoint(&key, &op))
		require.NoError(t, chanstate.SerializeChannelCloseSummary(
			&value, &summary,
		))
		err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			b := tx.ReadWriteBucket(
				chanstate.ClosedChannelBucketKey(),
			)

			return b.Put(key.Bytes(), value.Bytes())
		}, func() {})
		require.NoError(t, err)
	}

	var queried models.CircuitKey
	chainArb := NewChainArbitrator(ChainArbitratorConfig{
		QueryIncomingCircuit: func(
			out models.CircuitKey,
		) *models.CircuitKey {

			queried = out
			return nil
		},
	}, db)
	require.NoError(t, chainArb.loadPendingCloseChannels())
	for _, op := range []wire.OutPoint{point, noHistory} {
		want := lnwire.ShortChannelID{}
		htlc := channeldb.HTLC{HtlcIndex: unknownID}
		hasHistory := op == point
		if hasHistory {
			want = scid
			htlc.HtlcIndex = knownID
		}
		arb := chainArb.activeChannels[op]
		require.NotNil(t, arb)
		require.Equal(t, want, arb.cfg.ShortChanID)
		arb.cfg.FindOutgoingHTLCDeadline(htlc)
		require.Equal(t, want, queried.ChanID)

		// The log supplies the SCID when it decodes a resolver. The
		// index is supplied separately from the commitment HTLC set.
		success := &htlcSuccessResolver{
			htlcResolution: lnwallet.IncomingHtlcResolution{
				ClaimOutpoint: testChanPoint1,
				SweepSignDesc: testSignDesc,
			},
		}
		err := arb.log.InsertUnresolvedContracts(nil, success)
		require.NoError(t, err)
		resolvers, err := arb.log.FetchUnresolvedContracts()
		require.NoError(t, err)
		require.Len(t, resolvers, 1)
		require.IsType(t, (*htlcSuccessResolver)(nil), resolvers[0])
		resolver, _ := resolvers[0].(*htlcSuccessResolver)
		require.Equal(t, want, resolver.ShortChanID)
		resolver.Supplement(htlc)
		done, err := arb.hasDurableResolverOutcome(resolver, nil)
		require.NoError(t, err)
		require.Equal(t, hasHistory, done)

		// An outpoint still identifies the resolver when the SCID is
		// unknown.
		report := &channeldb.ResolverReport{
			ResolverType: channeldb.ResolverTypeIncomingHtlc,
			OutPoint:     testChanPoint1,
		}
		require.NoError(t, arb.cfg.PutResolverReport(nil, report))
		reports, err := arb.cfg.fetchResolverReports()
		require.NoError(t, err)
		done, err = arb.hasDurableResolverOutcome(resolver, reports)
		require.NoError(t, err)
		require.True(t, done)
	}
}
