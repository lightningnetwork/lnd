reputation
==========

[![Build Status](http://img.shields.io/travis/lightningnetwork/lnd.svg)](https://travis-ci.org/lightningnetwork/lnd)
[![MIT licensed](https://img.shields.io/badge/license-MIT-blue.svg)](https://github.com/lightningnetwork/lnd/blob/master/LICENSE)
[![GoDoc](https://img.shields.io/badge/godoc-reference-blue.svg)](http://godoc.org/github.com/lightningnetwork/lnd/reputation)

The reputation package implements local reputation tracking to help mitigate
channel jamming, following the scoring recommended in [BOLT
\#1280](https://github.com/lightning/bolts/pull/1280) (local resource
conservation). A forwarding node uses it to build an unforgeable history of how
each channel has behaved as an outgoing peer, so that it can later distinguish
peers that are likely being used to jam its channels from those that are not.

The package watches the HTLCs the node forwards, maintains a per-channel
reputation score and resource buckets, and decides for each HTLC whether it is
forwarded and whether it is offered as accountable. By default the decisions are
only logged and forwarding is unaffected; with `routing.reputation.enforce` set
the switch acts on them.

Channels are identified by their `channel_id` rather than their short channel
id, so a zero-conf channel confirming (or, in future, a splice) does not split
the channel's history.

## Reputation scoring

Every forwarded HTLC contributes an `effective_fee` to its outgoing channel's
reputation, adjusted for how long it was held: HTLCs that resolve within a
`resolution_period` contribute their full fee, while slower ones are penalised
by an `opportunity_cost` that grows with the overrun. Unaccountable HTLCs can
only ever help reputation, never harm it.

Three quantities determine whether a channel has sufficient reputation for a
given HTLC:

  * **Outgoing channel reputation**: the sum of effective fees the outgoing
    channel has earned over a long rolling window, tracked as a decaying
    average.
  * **Incoming channel revenue threshold**: the routing revenue the incoming
    channel has generated over a shorter window, aggregated over several
    windows so a peer cannot cheaply move its own threshold.
  * **In-flight risk**: the worst-case opportunity cost of the HTLC assuming it
    is held until just before its incoming CLTV expiry.

An HTLC's outgoing channel is considered to have sufficient reputation when:

    outgoing_channel_reputation - in_flight_risk >= incoming_revenue_threshold

This is evaluated two ways for each forward: against the HTLC's own risk alone,
and against that plus the risk of the accountable HTLCs already in flight on the
outgoing channel. Both verdicts are logged at debug level (subsystem `REPM`),
as is the reputation change applied on each resolution, since these lines fire
once per forwarded HTLC.

The rolling windows are implemented as decaying averages to avoid storing
per-HTLC history; see `decaying_average.go`.

## Resource buckets

Each incoming channel's `max_accepted_htlcs` and `max_htlc_value_in_flight_msat`
are split into three buckets, sized by `routing.reputation.general-bucket-percent`
and `routing.reputation.congestion-bucket-percent` with the protected bucket
taking the rest (40%, 20% and 40% by default):

  * **General**: open to all traffic, but each pair of incoming and outgoing
    channels is assigned only a few of its slots, `max(5, 5%)`, chosen with a
    ChaCha20 stream keyed by a salt derived from the node's keys. An HTLC takes
    as many slots as its amount covers of the bucket's liquidity per slot.
  * **Protected**: reserved for outgoing channels with sufficient reputation.
  * **Congestion**: one shot for outgoing channels without reputation once the
    whole general bucket is full. It is only given to HTLCs the sender allows to
    be upgraded to accountable, one at a time per outgoing channel, and is
    withdrawn for a revenue window after a slow resolution.

An HTLC that arrives as accountable is forwarded only on reputation, from the
protected bucket. Any other HTLC uses the pair's general slots first, then the
protected bucket on reputation, then the congestion bucket. An HTLC that fits
nowhere is failed with `temporary_channel_failure`. An HTLC that used protected
or congestion resources is offered as accountable when the onion carries
`upgrade_accountability`.

Channels too small for the general bucket to give each pair its minimum
allocation put everything in the general bucket. Resources are released when
the HTLC resolves or its channel closes, and in-flight HTLCs take their place
in the buckets again after a restart. The congestion bucket's one shot and the
window after a misuse are not persisted.

## Integration with the switch

The subsystem is driven by three hooks the switch calls at the circuit layer:
`OnForward` when it is about to forward an HTLC, which returns the decision,
and `OnSettle`/`OnFail` when the HTLC resolves. The hooks run synchronously and
do only a handful of map lookups and floating-point operations, so they sit on
the forwarding path without a background worker.

When the subsystem is disabled the switch skips the hooks behind a nil check.
When it is enabled the manager is wrapped in a panic boundary before being
handed to the switch, so a bug in this package can never take down HTLC
forwarding: a hook that panics forwards the HTLC unchanged.

Every resolution removes its own pending HTLC, so a pending entry that outlives
the worst case time it could be held for means a resolution was never reported
to us. Such entries are logged as a warning and deliberately left in place
rather than swept away, so the underlying bug stays visible.

## Persistence

Channel state is persisted through the `Store` interface so that peers keep
the reputation they built when the node restarts. The SQL implementation is
used when the node runs with `db.use-native-sql`; otherwise a no-op store is
used, reputation lives in memory only and re-accrues from live traffic after
a restart.

Only the two averages are stored, one row per `channel_id`, each as its
running value and the time it was last updated, plus the revenue start time
for the warm-up factor. Decay is applied lazily on read, so restoring those
verbatim is all that is needed for the downtime to be accounted for: the first
read after a restart decays the value over the whole gap. Timestamps that lie
in the future on load (the clock went backwards) are clamped to the load time.

Channels whose state changed are written every minute and on shutdown, so an
unclean shutdown loses at most the last minute of changes. When a channel
closes its state is removed from memory and from the store. Rows of channels
that are no longer open when the node starts, left behind by a crash or a
failed delete at close time, are not restored and are deleted.

Pending HTLCs are not persisted. On startup they are rebuilt from the switch's
in-flight circuits, so in-flight risk survives a restart too.

## Operational notes

The subsystem is enabled by default and can be disabled with the
`routing.no-reputation` configuration flag. Its decisions only take effect with
`routing.reputation.enforce`. The `routing.reputation.resolution-period` setting
is the time an HTLC may take to resolve without counting as slow.

## Installation and Updating

```shell
$  go get -u github.com/lightningnetwork/lnd/reputation
```
