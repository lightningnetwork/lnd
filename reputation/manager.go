package reputation

import (
	"crypto/rand"
	"fmt"
	"sync"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lnwire"
)

const (
	// staleCheckInterval is how often the manager checks for pending HTLCs
	// that have outlived the worst case time they could be held for.
	staleCheckInterval = 5 * time.Minute

	// flushInterval is how often channels whose state changed are written
	// to the store.
	flushInterval = time.Minute

	// storeTimeout bounds each store operation.
	storeTimeout = 30 * time.Second
)

// Manager is the local reputation subsystem. It observes forwarded HTLCs via
// its OnForward/OnSettle/OnFail hooks, maintains per-channel reputation state
// and resource buckets, and decides for each forward whether it goes ahead and
// whether it is offered as accountable. With enforcement off the decisions
// are only logged and forwarding is unaffected.
//
// The hooks run synchronously on the caller's goroutine: they take the
// manager's lock, update the per-channel state, and return. The work per hook
// is a handful of map lookups and floating-point operations, so it is cheap
// enough to sit on the switch's forwarding path.
//
// Channel state is loaded from the store on Start and channels whose state
// changed are written back periodically and on Stop. Pending HTLCs are not
// persisted: they are replayed from the switch's in-flight circuits.
type Manager struct {
	cfg   Config
	clock clock.Clock
	store Store

	// mu guards channels, htlcIndex and dirty. It is held for the duration
	// of each hook.
	mu sync.Mutex

	// storeMu serialises the operations that move state between memory
	// and the store (load, flush and channel removal) so that none of
	// them can interleave with another and, for example, a flush write a
	// snapshot taken before a removal back after it. The hooks never take
	// it. When both are held, storeMu is taken before mu.
	storeMu sync.Mutex

	// dirty holds the channel_ids of channels whose averages changed since
	// they were last written to the store.
	dirty map[lnwire.ChannelID]struct{}

	// channels holds per-channel reputation state, keyed by the channel's
	// channel_id and created lazily on the first HTLC event for a channel.
	// The channel_id is used rather than the short channel id because it
	// is stable for the channel's lifetime, whereas the short channel id
	// changes when a zero-conf channel confirms or a channel is spliced
	// and would split the channel's history.
	channels map[lnwire.ChannelID]*channelReputation

	// htlcIndex maps each pending HTLC's incoming circuit key to the
	// channel_id of the outgoing channel it is pending on. Resolutions
	// are looked up through this index because the switch's resolution
	// paths do not reliably know the outgoing channel (a mailbox-failed
	// add, for example, never had a keystone set).
	htlcIndex map[models.CircuitKey]lnwire.ChannelID

	wg        sync.WaitGroup
	quit      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewManager constructs a reputation Manager with the given config, clock and
// store. The clock is mandatory (production passes clock.NewDefaultClock; tests
// pass a test clock). A nil store means nothing is persisted and reputation is
// re-accrued from live traffic after a restart.
func NewManager(cfg Config, clk clock.Clock, store Store) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid reputation config: %w", err)
	}

	if clk == nil {
		return nil, fmt.Errorf("reputation manager requires a clock")
	}

	if store == nil {
		store = NewNoopStore()
	}

	if cfg.Salt == [32]byte{} {
		if _, err := rand.Read(cfg.Salt[:]); err != nil {
			return nil, fmt.Errorf("unable to draw reputation "+
				"salt: %w", err)
		}
	}

	return &Manager{
		cfg:       cfg,
		clock:     clk,
		store:     store,
		channels:  make(map[lnwire.ChannelID]*channelReputation),
		htlcIndex: make(map[models.CircuitKey]lnwire.ChannelID),
		dirty:     make(map[lnwire.ChannelID]struct{}),
		quit:      make(chan struct{}),
	}, nil
}

// Start loads the persisted channel state and launches the periodic
// stale-pending check and store flush. It fails if the store cannot be read.
func (m *Manager) Start() error {
	var startErr error
	m.startOnce.Do(func() {
		mode := "log-only"
		if m.cfg.Enforce {
			mode = "enforcing"
		}
		log.Infof("Reputation manager starting (%s): "+
			"resolution_period=%v revenue_window=%v "+
			"reputation_multiplier=%d revenue_window_count=%d "+
			"general_bucket=%d%% congestion_bucket=%d%%", mode,
			m.cfg.ResolutionPeriod, m.cfg.RevenueWindow,
			m.cfg.ReputationMultiplier, m.cfg.RevenueWindowCount,
			m.cfg.GeneralBucketPercent,
			m.cfg.CongestionBucketPercent)

		if err := m.load(); err != nil {
			startErr = fmt.Errorf("unable to load reputation "+
				"state: %w", err)

			return
		}

		m.wg.Add(1)
		go m.run()
	})

	return startErr
}

// Stop tears down the subsystem, writing any unsaved channel state to the
// store first.
func (m *Manager) Stop() error {
	var stopErr error
	m.stopOnce.Do(func() {
		close(m.quit)
		m.wg.Wait()

		if err := m.flush(); err != nil {
			stopErr = fmt.Errorf("unable to flush reputation "+
				"state: %w", err)
		}

		log.Infof("Reputation manager stopped")
	})

	return stopErr
}

// OnForward decides whether the switch forwards the HTLC described by req and
// whether it offers it as accountable. The HTLC is recorded as pending when it
// is forwarded. With enforcement off the HTLC is always forwarded with the
// accountable signal it arrived with, and the decision is only logged.
func (m *Manager) OnForward(req ForwardRequest) ForwardDecision {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Read the clock under the lock, so that events are stamped in the
	// order they are applied and time never runs backwards between them.
	at := m.clock.Now()

	// Whatever goes wrong, the HTLC is forwarded as it would be without
	// the subsystem.
	passThrough := ForwardDecision{
		Forward: true, Accountable: req.Accountable,
	}

	d, err := m.addHTLC(req, at, false)
	if err != nil {
		log.Warnf("Reputation OnForward(in=%v out=%v) error: %v",
			req.Incoming, req.OutgoingChan, err)

		return passThrough
	}

	// Emit the greppable decision line. It is logged at debug level, like
	// the change line below, since it fires for every forwarded HTLC.
	log.Debugf("reputation decision: chan=%v htlc=%v in_isolation=%v "+
		"with_in_flight=%v bucket=%v forward=%v accountable=%v "+
		"enforce=%v", req.OutgoingChan, req.Incoming, d.inIsolation,
		d.withInFlight, d.bucket, d.forward, d.accountable,
		m.cfg.Enforce)

	log.Debugf("Reputation forward in=%v in_chan=%v out_chan=%v "+
		"amt_in=%v amt_out=%v fee=%v accountable=%v upgrade=%v "+
		"height=%d => %s", req.Incoming, req.IncomingChan,
		req.OutgoingChan, req.IncomingAmt, req.OutgoingAmt, req.Fee,
		req.Accountable, req.UpgradeAccountability, req.Height, d)

	if !m.cfg.Enforce {
		return passThrough
	}

	return ForwardDecision{Forward: d.forward, Accountable: d.accountable}
}

// OnSettle observes the successful resolution of a forwarded HTLC, identified
// by its incoming circuit key.
func (m *Manager) OnSettle(incoming models.CircuitKey) {
	m.resolve(incoming, true)
}

// OnFail observes the failed resolution of a forwarded HTLC, identified by its
// incoming circuit key.
func (m *Manager) OnFail(incoming models.CircuitKey) {
	m.resolve(incoming, false)
}

// resolve applies an HTLC resolution under the lock.
func (m *Manager) resolve(incoming models.CircuitKey, settled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	at := m.clock.Now()

	if err := m.resolveHTLC(incoming, settled, at); err != nil {
		log.Warnf("Reputation resolve(in=%v settled=%v) error: %v",
			incoming, settled, err)
	}
}

// getOrCreateChannel returns the reputation state for a channel, creating it
// lazily (zero reputation, initialised as of at) if it does not yet exist.
// Caller must hold mu.
func (m *Manager) getOrCreateChannel(chanID lnwire.ChannelID,
	at time.Time) *channelReputation {

	if c, ok := m.channels[chanID]; ok {
		return c
	}

	c := newChannelReputation(m.cfg, at)
	m.channels[chanID] = c

	return c
}

// addHTLC evaluates the HTLC described by req against the outgoing channel's
// reputation and the incoming channel's resources, and records it as pending
// when it is forwarded. A refused HTLC leaves no trace, since the switch fails
// it back. With enforcement off a refused HTLC is still recorded, in no
// bucket, since the switch forwards it anyway. A replayed HTLC (replay set)
// is already in flight and is likewise never refused. Caller must hold mu.
func (m *Manager) addHTLC(req ForwardRequest, at time.Time,
	replay bool) (decision, error) {

	// The incoming expiry must be in the future; if it is not, something
	// is badly wrong upstream (the HTLC should never have been accepted)
	// and we cannot bound its hold time, so we refuse to track it.
	if req.IncomingCltv <= req.Height {
		return decision{}, fmt.Errorf("incoming cltv %d not beyond "+
			"current height %d", req.IncomingCltv, req.Height)
	}

	// Initialise any lazily-created channel state as of the event timestamp
	// (a fresh clock read here could be a moment after `at`, causing this
	// event to be rejected as backwards time).
	outChan := m.getOrCreateChannel(req.OutgoingChan, at)
	inChan := m.getOrCreateChannel(req.IncomingChan, at)

	if _, ok := m.htlcIndex[req.Incoming]; ok {
		return decision{}, fmt.Errorf("duplicate htlc %v", req.Incoming)
	}

	// The incoming channel's buckets are sized from its limits the first
	// time a forward reports them.
	if inChan.buckets == nil && req.IncomingLimits != (ChannelLimits{}) {
		inChan.buckets = newResourceBuckets(
			req.IncomingChan, req.IncomingLimits,
			m.cfg.GeneralBucketPercent,
			m.cfg.CongestionBucketPercent, m.cfg.Salt,
		)
	}

	// BOLT #1280 scores reputation on the fee the node advertised, not the
	// offered fee, so a sender cannot inflate or destroy reputation by
	// over/under-paying.
	fee := uint64(req.Fee)
	risk := m.cfg.inFlightRisk(fee, req.IncomingCltv, req.Height)
	htlcRisk := satFromUint(risk)

	// The total risk is this HTLC plus the accountable HTLCs already in
	// flight on the outgoing channel, which is the risk BOLT #1280 uses.
	totalRisk := htlcRisk.Add(outChan.inFlightRisk())

	outReputation := outChan.outgoingReputation.valueAt(at)

	// Score the HTLC both on its own risk and against the channel's total
	// in-flight risk.
	inIsolation, threshold := inChan.sufficientReputation(
		htlcRisk, outReputation, at,
	)
	withInFlight, _ := inChan.sufficientReputation(
		totalRisk, outReputation, at,
	)

	d := decision{
		inIsolation:        inIsolation,
		withInFlight:       withInFlight,
		outgoingReputation: outReputation,
		htlcRisk:           uint64(htlcRisk.Int64()),
		totalRisk:          totalRisk.Int64(),
		threshold:          threshold,
	}

	p := m.placeHTLC(inChan, outChan, req, withInFlight, at)
	d.bucket, d.forward, d.reason = p.bucket, p.reason == "", p.reason
	d.accountable = req.Accountable

	// A refused HTLC is failed back by the switch and never becomes
	// pending, unless the decision is not enforced or the HTLC is already
	// in flight.
	if !d.forward && m.cfg.Enforce && !replay {
		return d, nil
	}

	// The HTLC is offered as accountable if it arrived as accountable, or
	// if it took scarce resources and the sender allows the upgrade.
	if req.UpgradeAccountability && (p.bucket == bucketProtected ||
		p.bucket == bucketCongestion) {

		d.accountable = true
	}
	if !m.cfg.Enforce {
		d.accountable = req.Accountable
	}

	if p.bucket == bucketCongestion {
		outChan.congestionInFlight++
	}

	outChan.pendingHTLCs[req.Incoming] = &pendingHTLC{
		incomingChan: req.IncomingChan,
		fee:          fee,
		accountable:  d.accountable,
		addedAt:      at,
		maxHold:      maxHold(req.IncomingCltv, req.Height),
		risk:         risk,
		incomingAmt:  req.IncomingAmt,
		bucket:       p.bucket,
		slots:        p.slots,
	}
	m.htlcIndex[req.Incoming] = req.OutgoingChan

	return d, nil
}

// resolveHTLC applies an HTLC resolution to reputation and revenue. The pending
// HTLC is looked up by its incoming circuit key alone: the switch's resolution
// paths do not reliably know the outgoing channel, so it is recovered from the
// index recorded at forward time. Caller must hold mu.
func (m *Manager) resolveHTLC(incoming models.CircuitKey, settled bool,
	at time.Time) error {

	outgoingChan, ok := m.htlcIndex[incoming]
	if !ok {
		// Tolerate: we never saw the forward (e.g. enabled mid-flight).
		log.Debugf("Reputation resolve for unmatched htlc %v; ignoring",
			incoming)

		return nil
	}

	// Drop the pending entry up front. The HTLC has resolved, so whatever
	// happens below it must not be left in our in-flight view.
	delete(m.htlcIndex, incoming)

	outChan, ok := m.channels[outgoingChan]
	if !ok {
		return fmt.Errorf("htlc %v indexed to unknown outgoing "+
			"channel %v", incoming, outgoingChan)
	}

	pending, ok := outChan.pendingHTLCs[incoming]
	if !ok {
		return fmt.Errorf("htlc %v indexed to outgoing channel %v "+
			"but not pending on it", incoming, outgoingChan)
	}

	delete(outChan.pendingHTLCs, incoming)
	m.releaseResources(outChan, pending)

	// The resolution cannot predate the add; if it does the clock went
	// backwards, so score the HTLC as resolved instantly rather than with a
	// negative hold time.
	hold := at.Sub(pending.addedAt)
	if hold < 0 {
		log.Errorf("Reputation htlc %v resolved at %v, before it was "+
			"added at %v: clock went backwards, scoring with no "+
			"hold time", incoming, at, pending.addedAt)
		hold = 0
	}

	// Credit the incoming channel's revenue.
	if settled {
		inChan := m.getOrCreateChannel(pending.incomingChan, at)
		inChan.incomingRevenue.add(satFromUint(pending.fee).Int64(), at)
		m.dirty[pending.incomingChan] = struct{}{}
	}

	// A slow resolution of an HTLC from a congestion bucket costs the
	// outgoing channel its access to congestion buckets for a window.
	if pending.bucket == bucketCongestion && hold > m.cfg.ResolutionPeriod {
		outChan.congestionMisusedAt = at
	}

	effFee := m.cfg.effectiveFee(
		pending.fee, hold, pending.accountable, settled,
	)

	newRep := outChan.outgoingReputation.add(effFee, at)
	m.dirty[outgoingChan] = struct{}{}

	// Log a single greppable line per resolution reporting the reputation
	// change, so it can be tracked without matching several phrasings. The
	// phrasing is stable: integration tests match on it.
	log.Debugf("Reputation change: outgoing=%v eff_fee=%d "+
		"new_outgoing_reputation=%d settled=%v", outgoingChan, effFee,
		newRep, settled)

	return nil
}

// run drives the periodic stale-pending check and store flush until the
// manager is stopped.
func (m *Manager) run() {
	defer m.wg.Done()

	staleTicker := time.NewTicker(staleCheckInterval)
	defer staleTicker.Stop()

	flushTicker := time.NewTicker(flushInterval)
	defer flushTicker.Stop()

	for {
		select {
		case <-m.quit:
			return

		case <-staleTicker.C:
			guarded("stale check", func() {
				m.reportStalePendings()
			})

		case <-flushTicker.C:
			guarded("flush", func() {
				if err := m.flush(); err != nil {
					log.Errorf("Reputation flush failed: "+
						"%v", err)
				}
			})
		}
	}
}

// guarded runs fn behind a panic boundary. The subsystem is log-only and must
// never be able to take the node down, so a panic is logged and swallowed, the
// same way the switch guards the forwarding hooks.
func guarded(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("Reputation %s panicked: %v", name, r)
		}
	}()

	fn()
}

// reportStalePendings warns about pending HTLCs that have outlived the worst
// case time they could be held for, and returns how many it found.
//
// These entries are deliberately NOT evicted. Every resolution path removes its
// own pending, so a stale entry means the switch never reported a resolution to
// us, i.e. a bug on our side. Quietly sweeping it away would hide that bug,
// so instead it is reported and left in place, where it keeps contributing to
// the channel's in-flight risk and stays visible.
func (m *Manager) reportStalePendings() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	at := m.clock.Now()

	var stale int
	for chanID, ch := range m.channels {
		for ref, p := range ch.pendingHTLCs {
			if at.Before(p.addedAt.Add(p.maxHold)) {
				continue
			}

			stale++

			log.Warnf("Reputation has pending htlc %v on outgoing "+
				"channel %v that outlived its maximum hold "+
				"time (added_at=%v, max_hold=%v): its "+
				"resolution was never observed", ref, chanID,
				p.addedAt, p.maxHold)
		}
	}

	if stale > 0 {
		log.Warnf("Reputation is tracking %d pending HTLC(s) past "+
			"their maximum hold time; the in-flight view has "+
			"diverged from the switch", stale)
	}

	return stale
}
