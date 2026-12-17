# Release Notes
- [Bug Fixes](#bug-fixes)
- [New Features](#new-features)
    - [Functional Enhancements](#functional-enhancements)
    - [RPC Additions](#rpc-additions)
    - [lncli Additions](#lncli-additions)
- [Improvements](#improvements)
    - [Functional Updates](#functional-updates)
    - [RPC Updates](#rpc-updates)
    - [lncli Updates](#lncli-updates)
    - [Breaking Changes](#breaking-changes)
    - [Performance Improvements](#performance-improvements)
    - [Deprecations](#deprecations)
- [Technical and Architectural Updates](#technical-and-architectural-updates)
    - [BOLT Spec Updates](#bolt-spec-updates)
    - [BOLT 12 (Offers)](#bolt-12-offers)
    - [Testing](#testing)
    - [Database](#database)
    - [Code Health](#code-health)
    - [Tooling and Documentation](#tooling-and-documentation)
    - [Experimental](#experimental)
- [Security Acknowledgments](#security-acknowledgments)
- [Contributors (Alphabetical Order)](#contributors-alphabetical-order)

# Bug Fixes

* [Fixed an overflow](https://github.com/lightningnetwork/lnd/pull/11290)
  in the accumulated fee calculation for blinded paths. The aggregate base fee
  and fee rate advertised in a blinded path's payinfo were computed with
  `uint32` arithmetic, which wrapped once the summed fees exceeded about 4295
  msat or 4295 ppm. The under-reported fees made payers underpay, so payments
  to such invoices failed. The aggregates are now computed with checked
  arithmetic, and a candidate path whose aggregate fees don't fit in the
  invoice's `uint32` payinfo fields is skipped instead of being advertised
  with under-reported fees.

* Bitcoind outbound peer health checks [now use](https://github.com/lightningnetwork/lnd/pull/10686)
  `getnetworkinfo.connections_out` instead of `getpeerinfo`. The same PR also
  [clarifies](https://github.com/lightningnetwork/lnd/issues/10568) the ZMQ
  port-mismatch warnings so they no longer suggest that the connection failed.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/10890)
  where `ListChannels` reported 100% `uptime` for channels whose peer
  was offline. The channel fitness store assumed a peer was online when
  it first started tracking it, but channels are loaded on startup
  regardless of peer connectivity. Uptime is now seeded from the peer's
  actual connection state.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/10897) in the
  sweeper whereby inputs that receive an extra budget from an aux sweeper
  (such as custom channel outputs, whose value is mostly carried off-chain)
  were filtered against their own budget alone. This could permanently
  exclude such inputs from sweeping even though their input set could
  comfortably pay its fees.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/10963) in
  `GetNetworkInfo` where encountering an already-seen channel skipped the
  rest of that node's channels instead of just that channel, undercounting
  the reported network statistics such as total network capacity, channel
  count and max out degree.

* lnd [no longer keeps one Postgres connection for each schema
  migration](https://github.com/lightningnetwork/lnd/pull/11267). Startup
  no longer hangs on a fresh database when `db.postgres.maxconnections` is
  set to a low value.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/11219) in the
  `NodeAnnouncement2` address decoders, where all decoded addresses aliased
  one scratch array and truncated records decoded without an error.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/11268) where a
  channel didn't persist the updates the peer had acknowledged but not yet
  signed for until we first revoked a commitment of our own. If the
  initiator's first update was a fee update and the connection dropped in
  that window, the initiator restored without it, rejected the peer's valid
  signature, and force closed the channel.

* [`FinalizePsbt` now signs non-wallet inputs using BIP32 derivation paths
  before finalization](https://github.com/lightningnetwork/lnd/pull/10584),
  allowing inputs such as multisig P2WSH outputs or internal key families not
  tracked in the wallet's UTXO database to be signed and finalized
  automatically, and `SignPsbt` now iterates all `Bip32Derivation` entries
  without producing duplicate signatures.

* The sweeper [isolates rejected inputs](https://github.com/lightningnetwork/lnd/pull/10842)
  with diagnostic transactions that are never broadcast. Valid batch inputs
  remain retryable after isolating an invalid input or backend-reported mempool
  conflict. Inconclusive RBF fee checks remain retryable at the fee cap, and
  survivors keep their requested starting rates. Rejected replacements retain
  monitoring of the accepted transaction; terminal results release its monitor.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/10998) in the
  watchtower client where a retried `AckUpdate` transaction could commit an
  acknowledgment everywhere except in the acked-update index it belongs in,
  after which the client would consider a state backed up that the tower had
  never been told about. Only the SQL backends could retry a transaction, so
  `bbolt` was never affected.

* Fixed a restart ordering bug that could leave a force-closed channel stuck in
  `waiting_close_channels`, or a funded channel stuck in
  `pending_open_channels`, after the transaction had reached the required
  confirmation depth. The bug could occur when subscriptions for the same
  transaction or outpoint supplied different height hints. A later
  subscription with an earlier hint now scans the range the existing scan
  skipped, and cached hints record the range their scans covered.

  A node that was already [affected before
  upgrading](https://github.com/lightningnetwork/lnd/issues/11182) can retain a
  legacy cached hint without this coverage information. If the channel remains
  stuck after upgrading, restart `lnd` once with
  `--height-hint-cache-query-disable`, wait for the channel to recover, and
  then remove the option to restore normal rescan performance. See
  [PR #11247](https://github.com/lightningnetwork/lnd/pull/11247) for details.

* The [cooperative close fee is now derived from the rounded up virtual
  size](https://github.com/lightningnetwork/lnd/pull/11279) of the close
  transaction instead of its raw weight. For a taproot channel the weight
  based fee could fall one satoshi below the relay floor at 1 sat/vbyte, and
  the close transaction was rejected by the mempool.

* lnd [now exits with a non-zero
  code](https://github.com/lightningnetwork/lnd/pull/11304) when it shuts
  itself down because of a
  [failure](https://github.com/lightningnetwork/lnd/issues/5625), so process
  managers such as systemd restart it instead of treating the stop as
  deliberate. A critical error exits with 1, and a failed health check exits
  with a code that identifies it: 10 chain backend, 11 disk space, 12 TLS
  certificate, 13 tor connection, 14 remote signer, 15 leader status. A
  health check code always names the real cause, but a failure can surface
  elsewhere before the check gives up, and then lnd exits with 1 instead. The
  code is logged when the shutdown starts. An OS signal or `lncli stop` exits
  with 0, including a signal received while lnd is still waiting for the
  wallet to be unlocked, which previously exited with 1.

* The ordering of the transactions returned by `GetTransactions` and
  `lncli listchaintxns` is now
  [guaranteed to be stable](https://github.com/lightningnetwork/lnd/pull/11365):
  transactions with the same number of confirmations (e.g. transactions in the
  same block, or several unconfirmed transactions) keep their relative order,
  so the order within a page is deterministic. The default ordering itself is
  unchanged.

* Incoming on-chain HTLC resolution now [defers height-sensitive invoice
  processing](https://github.com/lightningnetwork/lnd/pull/11516) until the
  current chain height is available, while still recovering persisted
  settlements.

* [The expiries of all accepted HTLCs in an MPP or AMP set are now
  revalidated](https://github.com/lightningnetwork/lnd/pull/11551) when the
  set becomes complete, and the set is canceled if any of them no longer meets
  the final CLTV requirements.

* [Ordinary invoices](https://github.com/lightningnetwork/lnd/pull/11555), including MPP, keysend and hold invoices, now wait for
  final HTLC outcomes before reporting settlement.
  Releasing the preimage moves the invoice and its HTLCs to `PENDING_SETTLE`.
  The invoice stays pending until every released payment HTLC is final,
  including any on-chain claim. It becomes `SETTLED` only if all were
  collected. If any failed, it becomes `CANCELED` while retaining the amount
  actually received; cancellation does not refund successful HTLCs. Attempts
  canceled before preimage release do not prevent a later payment from
  settling. Automatic startup cleanup and the canceled-invoice deletion RPC
  preserve ordinary release history, even when all released HTLCs failed and
  no funds were collected.
  AMP retains its existing release-time set settlement semantics;
  AMP finality is deferred.

* [RBF cooperative close fee bumps](https://github.com/lightningnetwork/lnd/pull/11575)
  are now buffered inside the `RbfChanCloser` state machine instead of being
  dropped during shutdown or flushing or blocking the peer's `channelManager`
  goroutine while waiting on an in-flight offer. Confirmed RBF closes also now
  tear down the channel's active state and switch link for both local and
  remote-initiated closes.

* `lnd` [no longer fails to
  start](https://github.com/lightningnetwork/lnd/pull/11585) when a peer given
  via the `addpeer` config option connects to the node before the node connects
  to it. Previously, the resulting "already connected" error aborted the
  startup.

* The wallet now [compares both the block height and hash when reporting its
  chain synchronization state](https://github.com/lightningnetwork/lnd/pull/11588),
  avoiding false synchronized results while processing a chain reorganization.

* [Fixed](https://github.com/lightningnetwork/lnd/pull/11607) the weight
  estimate for sweeping revoked HTLC outputs that lnd offered, which could
  leave a justice transaction at the minimum fee rate just below a 1 sat/vB
  min relay fee and get it rejected on every rebroadcast. Reported by
  Nuhiat-Arefin.

* [Fixed a set of bugs](https://github.com/lightningnetwork/lnd/pull/11609)
  that mostly hit nodes running the neutrino backend:
  * A zombie channel whose stale side was `node2` stored the wrong key in the
    zombie index, so `node2`'s fresh updates could never resurrect it, and a
    zombie revived by `FilterKnownChanIDs` was never queried for again.
  * With `AssumeChannelValid`, our own closed channels were never pruned from
    the graph and kept being re-announced. They're now pruned once channeldb
    has a close summary for them.
  * With `tor.skip-proxy-for-clearnet-targets`, clearnet host names (e.g. in
    `neutrino.connect`) are now resolved directly instead of through Tor.
  * The sqlite, postgres and etcd `kvdb` backends now run every `OnCommit`
    callback registered in a transaction, not only the last one.

* Neutrino now stops supplemental confirmation scans at the surviving tip
  after a reorg. When a subscriber needs an earlier scan, LND clears a
  returned legacy confirmation or spend hint that would skip the prefix.
  This purge is skipped when cache queries are disabled. Re-enabling queries
  can therefore reuse a legacy height. If clearing a hint fails, the live
  scan continues, but a restart can reuse that height.
  A script confirmation can still be delivered while an earlier scan is
  pending. If the newer payment disconnects, a restart can find the older
  payment even when its scan result arrived before the disconnect.
  [PR #11613](https://github.com/lightningnetwork/lnd/pull/11613)

* Improved detection of confirmed spends on nodes without a transaction index.
  ([commits](https://github.com/lightningnetwork/lnd/compare/9bda60ae891c0d34c77bfd699a27b1fb9b7facd9...1d2fdfe41a7db47197abd4bb73bac1028dfda12b))

* A subscriber to all invoices that supplies an add or settle index no longer
  receives the same settled or added invoice twice when it subscribes while
  that invoice is being added or settled. The subscription now skips [live
  events that are already part of its
  backlog](https://github.com/lightningnetwork/lnd/pull/11629). AMP invoices
  and subscribers that supply only an add index are not covered.

* Invoice lookups and listings now work even when a stored payment request cannot be decoded.
  ([commits](https://github.com/lightningnetwork/lnd/compare/9bda60ae891c0d34c77bfd699a27b1fb9b7facd9...1d2fdfe41a7db47197abd4bb73bac1028dfda12b))

* [Channel announcement validation](https://github.com/lightningnetwork/lnd/pull/11632)
  rejects node IDs that are out of lexicographic order, as BOLT 7 requires.

* [Funding validates the remote HTLC constraints](https://github.com/lightningnetwork/lnd/pull/11632)
  before accepting a channel. If the configured minimum exceeds the usable
  maximum, lnd caps the advertised minimum and logs both values.

* [Local announcement signatures](https://github.com/lightningnetwork/lnd/pull/11632)
  stay out of the evictable premature-gossip cache, so a restart or cache
  eviction cannot lose them. The cache also accounts for decoded feature-map
  memory when enforcing its limits.

* [Failed and timed-out pending channels](https://github.com/lightningnetwork/lnd/pull/11632)
  release discovery signals, initial forwarding policies, opening state,
  chain-arbitration watches, persistent reconnects, and on-disk backups.
  Funding timeouts also free pending channel slots for offline peers.

* lnd now [requests a five-minute overlap for live gossip
  updates](https://github.com/lightningnetwork/lnd/pull/11634) to reduce the
  chance of missing recent channel updates during graph sync. Previously, an
  update signed before live gossip began could arrive at a peer too late for
  its sync reply and then be excluded by its live gossip filter. Missing a
  channel update can leave lnd without the policy it needs to route in that
  direction. As a side effect, peers may resend up to five minutes of gossip
  whenever a gossip sync with them starts or rotates, which shows up as a
  burst of stale updates in debug logs.

* The `clock` module's `Clock` interface now has a
  [`TickAt`](https://github.com/lightningnetwork/lnd/pull/11638) method that
  registers a trigger for an absolute time in a single atomic step. Waiting for
  a deadline with `TickAfter(deadline.Sub(Now()))` sampled the clock and
  registered the trigger in two separate steps, so a clock that was adjusted in
  between scheduled the trigger after the deadline and the wakeup could be
  missed entirely. The invoice registry's HTLC auto-release timer, the invoice
  expiry watcher and the htlcswitch mailbox expiry now use `TickAt`. Behaviour
  with the default clock is unchanged.

* WalletKit now [honors the hybrid address type when importing an account
  key](https://github.com/lightningnetwork/lnd/pull/11667) with an `xpub`,
  `tpub`, or `spub` prefix. New hybrid imports use nested SegWit receive
  addresses and native SegWit change addresses, matching a hardware wallet
  that uses the same hybrid scheme. Previously, both branches used native
  SegWit. Existing accounts keep their address scheme.

* [Funding cleanup](https://github.com/lightningnetwork/lnd/pull/11671) now
  discards inbound (responder) pending channels whose confirmed funding outputs
  fail validation (outpoint, script, or amount mismatch). These invalid
  channels no longer hold a pending channel slot forever; they are removed from
  `pendingchannels` and channel backups, appear in `closedchannels` as
  `FUNDING_CANCELED`, and emit `CHANNEL_FUNDING_TIMEOUT` to
  `SubscribeChannelEvents` clients (initiator channels and commitment script
  validation failures remain pending for manual intervention). Closing a
  channel also removes any remaining opening state and initial forwarding
  policy, including when the channel closes before announcement.

* The global [pending-channel limit is now enforced against in-flight
  reservations](https://github.com/lightningnetwork/lnd/pull/11677), not only
  against channels already in the database. Before, `pendingChansLimit` could
  be exceeded because reservations between `open_channel` and
  `funding_created` were not counted, and the check accepted one channel more
  than the limit.

* Three funding log messages [now print what they
  intend](https://github.com/lightningnetwork/lnd/pull/11678): the
  channel-ready retry warning logs the actual send error instead of `<nil>`,
  the pending-channel failure log prints the real channel ID instead of a
  zero ID, and the funding-confirmation timeout message no longer loses a
  space.

* Incoming on-chain HTLC resolution now [recovers preimages for already-settled
  exit-hop HTLCs during launch](https://github.com/lightningnetwork/lnd/pull/11688)
  via a read-only invoice lookup so claims are offered to the sweeper before
  its block pass.

* [Gossip replies keep serving channel data](https://github.com/lightningnetwork/lnd/pull/11699)
  when a stored node alias no longer passes validation after an upgrade.

* The legacy cooperative closer now rejects peer `shutdown` messages with an
  empty delivery script ([#11712](https://github.com/lightningnetwork/lnd/pull/11712)).

* Fixed a [watchtower server
  race](https://github.com/lightningnetwork/lnd/pull/11720) where a client that
  reconnected immediately after the tower's final reply on a connection
  (session creation, session deletion, or the last state update) could be
  rejected with `ErrPeerAlreadyConnected` and delayed by reconnect backoff.

* [`CloseChannel` no longer rejects a cooperative close as "peer is
  offline"](https://github.com/lightningnetwork/lnd/pull/11767) when it is
  called directly after the peer reconnects, before the peer has finished
  loading its channels. The RPC now waits for the peer to finish starting.

* [The watchtower client no longer uses a session with a tower that was
  removed or deactivated](https://github.com/lightningnetwork/lnd/pull/11768)
  while that session was being negotiated. Before, such a session could still
  become the active session, so backups kept going to the removed tower.

* [A force close of a public zero-conf channel no longer hangs when it is
  requested while the channel's alias edge is being replaced by its confirmed
  edge](https://github.com/lightningnetwork/lnd/pull/11770). The gossiper now
  fails a local channel update whose edge is gone, instead of holding it
  forever, which blocked all later channel enable, disable and force close
  requests until restart.

* [A public zero-conf channel can no longer end up unable to forward under
  its confirmed SCID](https://github.com/lightningnetwork/lnd/pull/11771).
  A commitment update persisted at the moment the channel reached six
  confirmations could overwrite the stored confirmed SCID with zero.

* The neutrino backend picks up [several sync
  fixes](https://github.com/lightningnetwork/lnd/pull/11772): the filter header
  quorum no longer stalls when peers on a chain ruled out by the checkpoints
  are disconnected, and peers that connect mid-round are counted toward it.
  The header sync also releases memory held for disconnected peers. A query
  timeout no longer stops all queries for 30 seconds when every peer is
  cooling down, which a node with a single peer hit on one slow reply.

* Fixed [`lncli wallet
  releaseoutput`](https://github.com/lightningnetwork/lnd/pull/11783) so
  passing `--outpoint` and `--lockid` together without positional arguments
  no longer prints help and exits without calling `ReleaseOutput`.

* lnd now builds against [btcwallet
  v0.19.1](https://github.com/lightningnetwork/lnd/pull/11785) (updated from
  `v0.19.1-rc1` in [pull/11826](https://github.com/lightningnetwork/lnd/pull/11826)),
  which picks up several wallet fixes. A neutrino wallet records confirmed spends of
  coins it held before a restart again, even when the spend pays nothing back
  to the wallet. Catch-up on a pruned bitcoind backend fetches pruned blocks
  from peers instead of retrying forever, and a burst of more than 100 blocks
  no longer stops the wallet. On kvdb wallets, a late mempool notification no
  longer leaves a phantom unconfirmed coin, legacy remote signer wallets can
  sign their own coins again, seed-derived child addresses report the real
  root fingerprint, and the change output of a funded PSBT is watched even
  when another party publishes the transaction. An unconfirmed transaction
  whose inputs were spent by a confirmed transaction that pays nothing to the
  wallet, such as an incoming payment the sender replaced, is now marked
  failed instead of staying around as a spendable unconfirmed coin. Shallow
  reorgs no longer push wallet sync into an exponential backoff that could
  leave the wallet unsynced, and so unable to fund channels or sweep, for
  minutes. Updating to the final `v0.19.1` release also picks up BIP 32 byte
  order for wallet-built PSBT master key fingerprints, proper propagation of
  Neutrino broadcast rejection errors, compact-filter foreign-input script
  derivation with per-block fallback, returned errors instead of panics on
  nil wallet inputs, and recovered `btcd` session notification resyncs.

* The neutrino backend no longer [stalls header
  sync](https://github.com/lightningnetwork/lnd/pull/11785) when its only peer
  is a full node that is itself still syncing. Neutrino now asks its peers
  again while its header tip is not current, and a peer that answers with
  fewer headers than requested is held back for a cooldown instead of being
  disconnected. Several other header sync stalls are fixed as well: peers
  that send an empty reply stay sync candidates and the tip probe rotates
  across peers, a range lease that survives a rewind no longer blocks the
  commit of later headers, a lost header request for an announced block is
  retried with another peer that announced it, and the tip probe no longer
  waits out another peer's two minute cooldown.

* Wallet transactions such as `SendCoins` and `SendMany` [sign taproot inputs
  with `SIGHASH_DEFAULT` again](https://github.com/lightningnetwork/lnd/pull/11787).
  Since the btcwallet v0.19 migration they used an explicit `SIGHASH_ALL`,
  which added a byte to each taproot input's witness and made lnd's sends
  stand out on chain.

* Fixed [the native SQL wallet probe](https://github.com/lightningnetwork/lnd/pull/11789)
  to fail fast with `ErrDirtyNativeSQLWallet` when `schema_migrations` records
  a dirty schema state rather than reporting that no wallet exists. The error
  names the affected SQLite file or the `btcwallet` PostgreSQL schema. It only
  suggests removing it when it holds no wallet yet, and never the whole
  PostgreSQL database, which also holds lnd's channel state.

  Nodes that do not use `--db.use-native-sql-wallet` also run this probe to
  detect a stray `wallet.sqlite` in their wallet directory. Such a file left
  in a dirty state by an interrupted wallet creation now blocks startup until
  it is removed, where it was previously ignored.

* Fixed [script-only spend hint updates and ascending historical scan
  ordering](https://github.com/lightningnetwork/lnd/pull/11792) in `chainntnfs`
  so zero-outpoint script spend hints advance safely past active spends and
  prefix scans preserve intermediate ranges across restarts.

* Fixed an issue in RBF cooperative close where failing to disable the
  channel edge in the graph during shutdown [caused the close to fail
  with a peer error](https://github.com/lightningnetwork/lnd/pull/11797)
  instead of logging a warning and continuing.

* [Retry concurrent bucket
  creation](https://github.com/lightningnetwork/lnd/pull/11810) on the Postgres
  backend when Postgres reports the conflict as a unique constraint violation
  instead of a serialization failure.

* [Fixed a bug](https://github.com/lightningnetwork/lnd/pull/11812) where a
  Postgres serialization failure hit while persisting an incoming revocation
  was reported to the remote peer as an `invalid revocation` protocol error,
  which prompted the peer to force close the channel. Local database errors now
  fail the link silently: no error is sent on the wire and no force close is
  triggered, we simply disconnect and let the channel reestablish flow resync
  the state. The cooperative close path no longer relays raw internal error text
  to the peer either.

  The `kvdb` retry loop is also far more patient, bounding retries by a two
  minute time budget rather than by a fixed count of 50 attempts. This applies
  to SQLite as well as Postgres, since a busy SQLite database is classified as
  the same kind of retriable error, so waiting out lock contention can now take
  up to two minutes instead of roughly 46 seconds. Retries abort immediately
  once the daemon starts shutting down, so the longer budget never delays
  shutdown.

* Fixed wallet startup on custom Signet networks that use long challenges.
  ([commits](https://github.com/lightningnetwork/lnd/compare/234bc1759677e89768a674716e7e125f5266fef6...856a1b518f98f94ae21d951333a8b9adccd7e8e8))

# New Features

## Functional Enhancements

* lnd now supports an [outbound remote
  signer](https://github.com/lightningnetwork/lnd/pull/8754).
  Instead of the watch-only node dialing the signer, the signer opens a single
  outbound connection to the watch-only node, so the signer needs no open
  inbound port. The watch-only node enables this with
  `remotesigner.allowinboundconnection` and
  `remotesigner.rpclisten`, and the signer with
  `watchonlynode.enable`. See
  [remote-signing.md](https://github.com/lightningnetwork/lnd/blob/master/docs/remote-signing.md)
  for setup.

* A new `watchonlyrpc.WatchOnly` service with a
  [`SignCoordinatorStreams`](https://github.com/lightningnetwork/lnd/pull/8754)
  RPC, used by an outbound remote signer to connect to its watch-only node.

* Add [graph-based pathfinding for onion
  messages](https://github.com/lightningnetwork/lnd/pull/10612), which finds
  the shortest path to a destination through nodes that advertise onion
  message support.

* A new experimental [local reputation
  subsystem](https://github.com/lightningnetwork/lnd/pull/10919) tracks the
  historical forwarding behaviour of peers, following the scoring recommended in
  BOLT [#1280](https://github.com/lightning/bolts/pull/1280). It is enabled by
  default but is purely observational and does not affect routing in any way.
  For every HTLC the node forwards it records whether the outgoing channel has
  earned enough fees in the past to be trusted with that HTLC, and logs the
  answer. The per-HTLC lines are logged at debug level under the `REPM`
  subsystem, so operators who want to see them should run with
  `--debuglevel=REPM=debug`. Nothing is persisted and no action is needed from
  operators in this release; the output exists so that the scoring can be
  evaluated against real traffic before any enforcement is added. The subsystem
  can be disabled with `routing.no-reputation`.

* [Added a shared "freebie" onion message
  bucket](https://github.com/lightningnetwork/lnd/pull/10735) as a narrower
  third admission path for peers without a fully open channel, tunable via
  `protocol.onion-msg-freebie-kbps` and
  `protocol.onion-msg-freebie-burst-bytes`. Both default to `0`, which
  disables the freebie slot and restores strict channel gating. Setting only
  one of the pair is rejected at startup, as is enabling the freebie slot
  alongside `protocol.onion-msg-relay-all` (which already admits strangers to
  the full per-peer pipeline, so layering a narrower bucket on top has no
  effect). When the freebie slot is enabled, onion messages from no-channel
  peers are routed through the freebie bucket first; on a pass the global
  bucket is also debited, keeping the freebie lane a sub-cap of the global
  cap rather than a parallel pipeline. Once the bucket is drained, further
  no-channel peer traffic is dropped with `ErrFreebieRateLimit` (tracked in
  `dropped_freebie`) until the bucket refills.

* The [RBF cooperative close flow now drives the aux channel closer
  hooks](https://github.com/lightningnetwork/lnd/pull/11279): the shutdown
  message carries the aux custom records, the aux close outputs are requested
  once per negotiation through the new `AuxCloseTemplate` hook and included
  in the fee estimate and the close transaction of every RBF iteration, which
  has to keep the output structure the aux closer signed for, and the final
  close update reports the close outputs. Aux (taproot overlay) channels use the RBF flow once the aux
  closer reports support for the channel, and fall back to the legacy
  negotiate closer otherwise. As a consequence, `protocol.rbf-coop-close` is
  now also enabled automatically when taproot overlay channels are enabled.
  The aux closer hooks of the RBF flow only run for channels with a
  tapscript root.

* Introduced a [`RouteOrigin`
  interface](https://github.com/lightningnetwork/lnd/pull/10764) that
  generalizes where routes can originate from. The pathfinder previously
  terminated at a single concrete source vertex; `RouteOrigin` replaces this
  with a predicate so the backward search can terminate at any vertex in a
  caller-provided set, selecting whichever provides the cheapest path. The
  default `singleOrigin` preserves existing behavior for all callers. This is
  the source-end counterpart to `AdditionalEdge`, which extends the graph at
  the destination end via route hints.

* A node can now [receive BOLT 12
  payments](https://github.com/lightningnetwork/lnd/pull/11713) to its own
  offers. Receive is off by default. To turn it on, set
  `protocol.bolt12-offers` and `db.use-native-sql`. Onion messages and route
  blinding must stay on, and `bitcoin.timelockdelta` must be at most 65,532.
  A node that does not meet these rules refuses to start. KV nodes cannot
  receive BOLT 12 payments.

  All peers share one node-wide limit of 10 invoice requests per second,
  with a burst of 20. No peer has its own limit yet. One peer can use the
  whole limit, and then the node drops the requests of other payers, so
  they get no invoice. The node logs a warning at most once a minute while
  it drops requests.

  By default, an offer is blinded: it names no node, and its blinded message
  paths start at a channel peer. If no path through a peer exists, the node
  creates no blinded offer. `CreateOffer` with `public_node_id` creates an
  offer that names the node and has no paths. The `routing.blinding` settings
  shape the offer paths and the blinded payment paths of the invoices.
  `CreateOffer` can override them for one offer with `blinded_path_config`.

  The Invoices sub-server has the offer RPCs `CreateOffer`, `DecodeOffer`,
  `ListOffers`, `DisableOffer` and `EnableOffer`, with REST paths under
  `/v2/invoices/`. The `lncli` commands are `createoffer`, `decodeoffer`,
  `listoffers`, `disableoffer` and `enableoffer`. A disabled offer gets no new
  invoice and takes no new payment, also for an invoice that it issued
  before. The invoice RPCs show BOLT 12 invoices with the `bolt12_detail`
  field.

  The node stores nothing when it answers an invoice request. It keeps the HTLC
  set of a BOLT 12 invoice in memory, and [writes the invoice when the set
  completes](https://github.com/lightningnetwork/lnd/pull/11700). A partial or
  failing set leaves no invoice. After a restart, the node rebuilds the set from
  the HTLCs in its channels. `SubscribeInvoices` sends the Open event of a
  BOLT 12 invoice when the node writes it. It sends the Settled event when its
  HTLCs are final.

  `CancelInvoice` also cancels a BOLT 12 invoice before its HTLC set
  completes, but only while the node holds a part of the set. The node fails
  the held HTLCs and writes the canceled invoice. `SubscribeInvoices` sends its
  Open event, and `SubscribeSingleInvoice` then sends its Canceled event. The
  canceled-invoice garbage collection keeps canceled BOLT 12 invoices, so a
  later payment to a canceled invoice fails. For the same reason,
  `DeleteCanceledInvoice` refuses a BOLT 12 invoice. When the node holds no
  part, `CancelInvoice` does not find the invoice, and the payer can still pay
  it. To stop an invoice that an offer issued, disable the offer with
  `DisableOffer`.

  The node answers a rejected invoice request with an `invoice_error` over
  the reply path of the request, for example for a disabled or expired
  offer, an amount below the offer price, or an offer priced in a currency.
  A request without a reply path, for an unknown offer, or on a path that
  does not belong to the offer gets no answer.

  This release has no BOLT 12 payer, no hold invoices for offers, and no
  offers priced in a currency.

* The node derives the payment preimages of [BOLT 12
  invoices](https://github.com/lightningnetwork/lnd/pull/11713) from an ECDH
  with the node key, which `signrpc.DeriveSharedKey` also gives. A caller with
  the `signer:generate` permission can therefore derive every BOLT 12
  preimage of the node.

* **Opt-in native SQL wallet storage (SQLite and PostgreSQL):** Added
  `--db.use-native-sql-wallet` to run the on-chain wallet natively on SQLite
  (`wallet.sqlite`) or PostgreSQL (`btcwallet` schema) instead of the legacy
  KVDB wallet adapter (https://github.com/lightningnetwork/lnd/pull/11717,
  https://github.com/lightningnetwork/lnd/pull/11718,
  https://github.com/lightningnetwork/lnd/pull/11719). Legacy KVDB remains the
  default so existing nodes continue working unchanged. For underlying SQL
  storage, sync modes, and `btcwallet` library changes, see the
  [`btcwallet` v0.19.0 release notes](https://github.com/btcsuite/btcwallet/releases/tag/v0.19.0).
* **Recommended Bitcoin backend configuration for fast catch-up:** All wallets
  (both legacy KVDB and native SQL) now use BIP 157/158 compact block filters
  by default (`Auto` sync mode) during startup catch-up and rescans, falling
  back automatically to full-block downloads when compact filters are
  unavailable
  (https://github.com/lightningnetwork/lnd/pull/11719). To get compact-filter
  catch-up speed on `bitcoind`, set `blockfilterindex=1` in `bitcoind` (`btcd`
  serves compact filters by default unless `--nocfilters` is set, and
  `neutrino` serves them natively).

## RPC Additions

* The `routerrpc.EstimateRouteFee` RPC now supports [restricting fee estimates
  to specific first-hop outgoing
  channels](https://github.com/lightningnetwork/lnd/pull/10501) via the new
  `outgoing_chan_ids` field in `RouteFeeRequest`.

* The `Peer` message returned by `ListPeers` now includes [a new
  `onion_message_stats`
  field](https://github.com/lightningnetwork/lnd/pull/10735) carrying six
  `uint64` counters for the current connection: the on-the-wire bytes of
  admitted onion traffic in each direction, plus per-reason drop counts split
  between the per-peer bucket, the freebie bucket, the global bucket, and the
  channel-presence gate. Counters are cumulative for the lifetime of the
  current connection and reset when the peer reconnects, giving operators a
  per-peer view of where the onion-message admission policy is actually
  engaging.

* The `GetTransactions` RPC now accepts a
  [`reverse` flag](https://github.com/lightningnetwork/lnd/pull/11365) to
  return wallet transactions oldest-first, with unconfirmed transactions last.
  Previously, transactions were always returned newest-first
  ([#7316](https://github.com/lightningnetwork/lnd/issues/7316)). The flag only
  changes the order of the transactions within the response; pagination
  selects the same page either way.

* WalletKit [adds explicit no-expiry
  leases](https://github.com/lightningnetwork/lnd/pull/11396). Set
  `LeaseOutput.no_expiry` or `FundPsbt.input_lease_no_expiry` to reserve unused
  outputs without a timeout. The owner can release the reservation, and the
  wallet removes the lease at the first confirmed spend.
  New no-expiry leases therefore do not expose confirmation progress through
  `confirmed_spend_height`.

* The `signrpc.SignMessage` RPC gets the optional `schnorr_sig_mul_tweak`
  field. It is a 32-byte scalar that multiplies the private key modulo the
  curve order before a Schnorr signature, and before the Taproot tweak. A
  remote signer or a watch-only node can sign with such a key.

## lncli Additions

* The `estimateroutefee` command now supports [restricting fee estimates to
  specific first-hop outgoing
  channels](https://github.com/lightningnetwork/lnd/pull/10501) via the new
  `--outgoing_chan_id` flag.

* `lncli listchaintxns` gained a
  [`--reverse` flag](https://github.com/lightningnetwork/lnd/pull/11365) that
  exposes the new `GetTransactions` ordering option.

# Improvements

## Functional Updates

* [Remote signing](https://github.com/lightningnetwork/lnd/pull/11529) verifies
  connection-bound registration, bounds concurrent signing work, and applies
  the recovery guard during startup.

* **Startup wallet readiness and fail-fast checks:** `lnd` now waits for live
  wallet readiness (and, on `neutrino`, a fresh block filter tip) before
  starting the peer server, and fails startup when `bitcoind` client
  initialization errors occur instead of ignoring them
  (https://github.com/lightningnetwork/lnd/pull/11717,
  https://github.com/lightningnetwork/lnd/pull/11719).
* **Upgrade safety and coexistence checks:** Automatic migration between legacy
  KVDB and native SQL wallets is not supported. Startup performs fail-fast
  coexistence checks so native SQL databases cannot be opened without
  `--db.use-native-sql-wallet`, and enabling `--db.use-native-sql-wallet`
  against an existing KVDB wallet is rejected
  (https://github.com/lightningnetwork/lnd/pull/11719).

* [Dummy hops of blinded paths in BOLT 11
  invoices](https://github.com/lightningnetwork/lnd/pull/11778) have zero fees.
  The payer pays only the fees of the real hops. The dummy hops keep
  their CLTV delta, so the payer cannot tell them from real hops.

## RPC Updates

* [Add `source_pub_key` to `Route` proto message](https://github.com/lightningnetwork/lnd/pull/9153)
  so that routes can be constructed and unmarshalled from the perspective of
  different nodes. Defaults to the node's own public key.

* `UpdateChannelPolicy` [can now update individual
  fields](https://github.com/lightningnetwork/lnd/pull/11528). If the new
  `partial_update` message is set, `base_fee_msat`, `fee_rate`/`fee_rate_ppm`
  and `time_lock_delta` are only applied when marked in it, and an unmarked
  field keeps its current value. Requests without `partial_update` behave as
  before.

* [StopDaemon](https://github.com/lightningnetwork/lnd/pull/11529) returns
  `FailedPrecondition` while wallet recovery is in progress.

* With `invoices.usestatuspendingsettle` enabled, the
  [invoice and HTLC state enums](https://github.com/lightningnetwork/lnd/pull/11555)
  expose `PENDING_SETTLE` for ordinary preimage releases.
  Single-invoice subscriptions then report this intermediate state, while
  `SubscribeInvoices` waits for the first final settlement. The settlement
  index is assigned at finalization. Pending HTLCs have no RPC resolution
  timestamp. Applications must distinguish released preimages from final
  payment credit and check the final paid amount.

* [Released collection failures](https://github.com/lightningnetwork/lnd/pull/11555)
  are exposed as HTLC `FAILED` with `invoices.usestatuspendingsettle` enabled.
  The output-only `preimage_released` flag derives the release decision from
  existing ordinary invoice and HTLC states, including failed collection.
  A known `r_preimage` alone does not establish release. The flag is not
  supported for AMP invoices and is false for them.

* An [already-settled ordinary invoice](https://github.com/lightningnetwork/lnd/pull/11555) can receive later
  duplicate HTLCs
  that are pending settlement.
  Its parent stays `SETTLED`, and finalizing those children preserves the
  original settlement index. A settled parent therefore does not imply that
  every later child is final. Its paid amount includes pending children until
  their outcomes are known and excludes children that fail.

* Upgraded `grpc-gateway` to `v2.29.0` and regenerated the REST gateway and
  OpenAPI/Swagger specs
  ([#11654](https://github.com/lightningnetwork/lnd/pull/11654)). The REST wire
  format and stock `lnd` startup behavior are unchanged, though several
  generated Swagger type definitions are renamed (such as `rpcStatus` to
  `googleRpcStatus` and `routerrpcHtlcEventEventType` to
  `HtlcEventEventType`), which affects clients generated from the Swagger
  definitions.

  For Go applications that embed `lnd`'s generated
  `Register*HandlerFromEndpoint` helpers, `grpc-gateway` `v2.29.0` now calls
  `grpc.NewClient` instead of `grpc.DialContext`, which introduces two startup
  behavior changes:

  * **Default name resolver (`passthrough` to `dns`)**: Targets without an
    explicit scheme now use DNS resolution by default rather than passing the
    raw target string to a custom dialer. Applications whose custom dialer
    expects the original endpoint string (such as a tunnel key, in-memory
    name, or literal `localhost:<port>`) should prefix the endpoint with
    `passthrough:///`.
  * **Lazy connection and ignored `grpc.WithBlock()`**: Registration returns
    before the first dial and ignores `grpc.WithBlock()`, so a `nil` return no
    longer proves the gRPC backend is reachable. Keep the registration context
    alive for the lifetime of the gateway, as cancelling or expiring it still
    closes the underlying `*grpc.ClientConn`. Applications that rely on
    registration for startup readiness should run an explicit readiness RPC
    with a separate deadline, or manage their own `*grpc.ClientConn` and pass
    it to the corresponding `Register*Handler` helper.

* [`invoices.usestatuspendingsettle` is
  introduced](https://github.com/lightningnetwork/lnd/pull/11739) to signal
  that the invoice state `PENDING_SETTLE` and the invoice HTLC states
  `PENDING_SETTLE` and `FAILED` should be used in invoice RPCs. It is off by
  default for clients that don't know the new states. A pending-settle
  invoice and its pending HTLCs are then reported as `ACCEPTED`, a failed
  HTLC as `CANCELED`. A single-invoice subscription sends the current
  state when it starts and skips later pending-settle updates in the
  default mode. An ordinary invoice reaches `SETTLED` once all released
  HTLCs for the original payment are collected. Set the option once your
  clients handle the new states.

* [`walletrpc.ListAccounts` now also returns the birthday of the wallet's master
  key](https://github.com/lightningnetwork/lnd/pull/11741) in the new
  `master_key_birthday_timestamp` field. The accounts themselves are extended
  public keys, which say nothing about when they were created, so a watch-only
  wallet importing them had no birthday to work with and had to rescan the chain
  from lnd's default of 2017-08-24. On mainnet that's hundreds of thousands of
  blocks and several hours, even for a node with no history at all.

## lncli Updates

* `lncli updatechanpolicy` [no longer requires `base_fee_msat`, `fee_rate` and
  `time_lock_delta` on every
  call](https://github.com/lightningnetwork/lnd/pull/11528). Fields that aren't
  passed keep their current value, and the help no longer shows a misleading
  `(default: 0)`. Individual fields are set with the flags. Positional
  arguments are only accepted when `base_fee_msat`, `fee_rate` and
  `time_lock_delta` are all set, and an argument left over after the policy
  values and one channel point is now an error. Against an older lnd, lncli
  refuses an update that leaves out a fee field instead of letting lnd reset
  it to 0.

* [`createwatchonly` now offers the birthday from the accounts
  file](https://github.com/lightningnetwork/lnd/pull/11741) as the default for
  its birthday prompt, so an accounts file exported by a recent enough lnd
  carries the master key birthday through without the operator having to look it
  up manually (operators with older accounts added via `ImportAccount` can still
  enter an earlier timestamp or `0` to override it). An older file leaves the
  field unset and the prompt behaves as before. The updated `createwatchonly`
  also ignores unknown JSON fields when reading the accounts file so future
  additions to `ListAccountsResponse` do not break it.

## Breaking Changes

* [PR #10889](https://github.com/lightningnetwork/lnd/pull/10889) removed the
  deprecated `--sat_per_byte` flag. Use `--sat_per_vbyte` instead.

  RPC clients must use `sat_per_vbyte`. Requests with a nonzero
  `sat_per_byte` now return the gRPC status `InvalidArgument`.

  The following RPCs were impacted:

  | RPC Method | Messages | Removed Option |
  |----------------------|----------------|-------------|
  | [`lnrpc.CloseChannel`](https://lightning.engineering/api-docs/api/lnd/lightning/close-channel/) | [`lnrpc.CloseChannelRequest`](https://lightning.engineering/api-docs/api/lnd/lightning/close-channel/#lnrpcclosechannelrequest) | sat_per_byte |
  | [`lnrpc.OpenChannelSync`](https://lightning.engineering/api-docs/api/lnd/lightning/open-channel-sync/) | [`lnrpc.OpenChannelRequest`](https://lightning.engineering/api-docs/api/lnd/lightning/open-channel-sync/#lnrpcopenchannelrequest) | sat_per_byte |
  | [`lnrpc.OpenChannel`](https://lightning.engineering/api-docs/api/lnd/lightning/open-channel/) | [`lnrpc.OpenChannelRequest`](https://lightning.engineering/api-docs/api/lnd/lightning/open-channel/#lnrpcopenchannelrequest) | sat_per_byte |
  | [`lnrpc.SendCoins`](https://lightning.engineering/api-docs/api/lnd/lightning/send-coins/) | [`lnrpc.SendCoinsRequest`](https://lightning.engineering/api-docs/api/lnd/lightning/send-coins/#lnrpcsendcoinsrequest) | sat_per_byte |
  | [`lnrpc.SendMany`](https://lightning.engineering/api-docs/api/lnd/lightning/send-many/) | [`lnrpc.SendManyRequest`](https://lightning.engineering/api-docs/api/lnd/lightning/send-many/#lnrpcsendmanyrequest) | sat_per_byte |
  | [`walletrpc.BumpFee`](https://lightning.engineering/api-docs/api/lnd/wallet-kit/bump-fee/) | [`walletrpc.BumpFeeRequest`](https://lightning.engineering/api-docs/api/lnd/wallet-kit/bump-fee/#walletrpcbumpfeerequest) | sat_per_byte |

* [PR#10889](https://github.com/lightningnetwork/lnd/pull/10889) also removed the `--sat_per_byte` lncli flag from `openchannel`, `sendcoins`, `sendmany`, `closechannel`, `closeallchannels`, `bumpfee`, `bumpclosefee`, and `bumpforceclosefee`.

* WalletKit [replaces the confirmation-count RPC
  parameters](https://github.com/lightningnetwork/lnd/pull/11396)
  `LeaseOutput.release_after_spend_confs` and
  `FundPsbt.input_release_after_spend_confs` with the explicit no-expiry flags
  and removes the `release_after_spend_confs` response fields from
  `LeaseOutputResponse` and `UtxoLease`.
  The retired fields were introduced in v0.21.4-beta by
  [#11125](https://github.com/lightningnetwork/lnd/pull/11125).
  Callers must migrate and verify the returned `no_expiry` acknowledgement;
  requests using the retired count parameters now fail explicitly, including
  requests from old protobuf clients, instead of falling back to timed leases.
  After a confirmed spend, a reorg does not restore the removed lease. If the
  spending transaction is later removed, an otherwise unspent input can become
  selectable again.
  Pre-upgrade leases created with the retired `v0.21.4-beta` confirmation-count
  parameters (`LeaseOutput.release_after_spend_confs` or
  `FundPsbt.input_release_after_spend_confs`) with a depth above one are
  reported by `ListLeases` as `no_expiry=true` while unspent, but retain their
  original confirmation-depth policy in legacy KVDB storage. They are omitted
  from `ListLeases` and cannot be released via `ReleaseOutput` while a spending
  tx exists, are deleted only once that spend reaches the original confirmation
  depth, and remain leased (and releasable via `ReleaseOutput`) if the spend is
  reorged out and removed before reaching depth.

* lnd [no longer opens or accepts](https://github.com/lightningnetwork/lnd/pull/11422)
  new channels that use the static remote key commitment type. Explicit RPC
  requests and peer proposals are rejected, and automatic negotiation now
  requires both peers to support anchor channels.

  Existing static remote key and legacy channels are unaffected. They remain
  operable and report their original commitment type through the RPC. The
  `STATIC_REMOTE_KEY` enum value remains for this reporting, while the
  `tweakless` value of `lncli openchannel --channel_type` has been removed.

  To open new channels from Loop static addresses with lnd v0.22, upgrade to
  Loop v0.36.0-beta
  or later. This version defaults to anchor channels. If you pass
  `--channel_type=tweakless` to `loop static openchannel`, remove it to use
  the new default.

  Applications using LDK with anchor negotiation disabled cannot open new
  channels with lnd v0.22. LDK 0.2.8 disables anchor negotiation by default.
  Check whether your application enables `negotiate_anchors_zero_fee_htlc_tx`
  and handles on-chain fee bumping for anchor channels.

* An [ordinary invoice](https://github.com/lightningnetwork/lnd/pull/11555)
  can now become `CANCELED` after its preimage was
  released if collection failed. Clients must check `preimage_released` and
  HTLC outcomes; cancellation alone must not trigger a counterpart refund or
  hash reuse on the assumption that the secret stayed private. The release
  flag records lnd's decision, not proof that the payer received the secret;
  false does not guarantee the secret is unknown elsewhere.

* [Upgrading](https://github.com/lightningnetwork/lnd/pull/11555) does not require settling existing invoices first.
  Existing
  `OPEN` and `ACCEPTED` invoices, including hold invoices, continue normally;
  preimages released after the upgrade use `PENDING_SETTLE`. Payments an older
  version already released and marked `SETTLED` retain their old state and
  remain claimable on chain. Their finality is not retroactively reconciled,
  and historical outcome records that were never stored are not recreated.

* Before [downgrading](https://github.com/lightningnetwork/lnd/pull/11555) to a version without the pending states,
  enable `invoices.usestatuspendingsettle` so RPC responses include
  `PENDING_SETTLE` and `FAILED`. Ensure that no ordinary invoice or HTLC
  remains `PENDING_SETTLE`. List all invoices across every
  parent state and follow pagination using `last_index_offset` until all
  records have been inspected. Check each invoice's HTLC states as well as its
  parent state. `listinvoices --pending_only` is insufficient because it omits
  pending duplicate children beneath settled parents. Wait for pending work
  to finalize before downgrading. A failed released HTLC is persisted with
  the new internal `HtlcStateFailed` value, exposed as `FAILED` over RPC.
  Downgrade to a binary without that state is unsupported once such a failure
  has been stored, even if its parent is terminal. Include failed children in
  the paginated inspection; a terminal parent alone does not establish
  downgrade safety.

* `lnd` now [enforces the simple taproot close feature
  dependencies](https://github.com/lightningnetwork/lnd/pull/11586) at
  startup and when connecting to peers. Configurations that previously
  started now fail with a `missing feature dependency` error if
  `protocol.simple-taproot-chans` or `protocol.rbf-coop-close` is combined
  with `protocol.no-any-segwit`. Peers whose `init` message advertises final
  simple taproot channels (bits 80/81) without simple close (bits 60/61), or
  simple close without `option_shutdown_anysegwit` (bits 26/27), are now
  disconnected as required by BOLT 1. This affects nodes running earlier `lnd`
  versions with both `protocol.simple-taproot-chans` and
  `protocol.simple-taproot-overlay-chans` enabled (e.g. Lightning Terminal
  with taproot assets channels), which did not enable RBF cooperative close
  before [#11279](https://github.com/lightningnetwork/lnd/pull/11279); they
  must upgrade to stay connected.

* [BOLT text validation](https://github.com/lightningnetwork/lnd/pull/11632)
  rejects disallowed Unicode characters in node aliases, BOLT 11 invoice
  descriptions, and BOLT 12 descriptions, issuers, and payer notes. This
  includes newlines in invoice memos and zero-width joiners used by some
  emoji. lnd cannot pay an invoice with a disallowed description, including
  invoices generated by older lnd versions or other wallets. Ask the recipient
  to reissue the invoice with a compatible description.

  Before upgrading, remove any disallowed characters from your configured
  `alias=` value. An invalid configured alias prevents startup. If you set
  your alias through `peersrpc.UpdateNodeAnnouncement` and it is now invalid,
  lnd logs a warning and uses the default alias derived from the node public
  key.

* Custom implementations of `clock.Clock` must now implement `TickAt(time.Time)`
  with the return type `<-chan time.Time`. A required method ensures that
  deadline callers can rely on atomic scheduling. An optional method with a
  `TickAfter(deadline.Sub(Now()))` fallback would retain the race for custom
  clocks. The root `go.mod` can drop its local `clock` replacement after a new
  `clock` module tag containing `TickAt` is published and the dependency is
  updated to that tag.

* The Go method `keychain.MessageSignerRing.SignMessageSchnorr`, part of
  `keychain.SecretKeyRing`, takes a new `mulTweak []byte` argument before
  `tag`. Callers that want the old behavior pass `nil`. Implementations must
  multiply the private key by the scalar first and then apply the Taproot
  tweak.

* **`newaddress --unused` ordering:** `lncli newaddress --unused` / `UNUSED_*`
  now returns the oldest (lowest-index) unused external address across both
  native SQL and legacy KVDB wallets, replacing KVDB's previous latest-unused
  behavior (https://github.com/lightningnetwork/lnd/pull/11718).
* **Watch-only custody on native SQL wallets:** Watch-only custody must be
  configured at wallet creation time on native SQL wallets;
  `--remotesigner.migrate-wallet-to-watch-only` applies only to legacy KVDB
  wallets. Unlike legacy KVDB watch-only wallets, native SQL watch-only wallets
  retain encrypted vault metadata and verify the wallet password for
  `UnlockWallet` and `ChangePassword`
  (https://github.com/lightningnetwork/lnd/pull/11719).
* **Explicit derivation for custom key families above `255`:** Signing
  (`SignMessage*`, raw input signing) and `ECDH` no longer implicitly create
  missing purpose-1017 accounts above `255` and now return
  `ErrAccountNotFound`; `SignPsbt` leaves inputs targeting an un-derived custom
  family above `255` unsigned. Applications restoring from seed with persisted
  locators above `255` must call `DeriveKey` for the custom family first
  (https://github.com/lightningnetwork/lnd/pull/11717).

* Because [`walletrpc.ListAccounts` now always emits
  `master_key_birthday_timestamp`](https://github.com/lightningnetwork/lnd/pull/11741)
  (including when `"0"`), accounts JSON files exported by `lncli wallet accounts
  list` from this version fail with
  `unknown field "master_key_birthday_timestamp"` when read by already-released
  `lncli createwatchonly` versions or existing `lndinit` releases that reject
  unknown JSON fields. When upgrading a remote-signing setup, upgrade `lncli` on
  the importing watch-only side first, use an `lndinit` release that supports
  the new field once available, or strip `master_key_birthday_timestamp` from
  the exported JSON file (for example with
  `jq 'del(.master_key_birthday_timestamp)'`) before importing with a strict
  older reader.

## Performance Improvements

* [Brontide now writes the encrypted header and payload together](https://github.com/lightningnetwork/lnd/pull/10450) on TCP connections that support vectored I/O, reducing write calls.

* The HTLC switch now [loads forwarding packages for all active channels in a
  single batched read
  transaction](https://github.com/lightningnetwork/lnd/pull/10826) at startup
  via `LoadChannelFwdPkgsSet`, avoiding one read transaction per channel.

* Reduced memory use when processing custom payment records.
  ([commits](https://github.com/lightningnetwork/lnd/compare/9bda60ae891c0d34c77bfd699a27b1fb9b7facd9...1d2fdfe41a7db47197abd4bb73bac1028dfda12b))

* [Read-only Postgres transactions now run at `REPEATABLE READ` instead of
  `SERIALIZABLE`](https://github.com/lightningnetwork/lnd/pull/10997). In
  Postgres that is snapshot isolation: a read-only transaction still reads from
  a single consistent snapshot for its whole lifetime, taken when its first
  statement runs. That snapshot is no longer guaranteed to correspond to a
  serial ordering of the writers running alongside it, which is acceptable
  because `lnd`'s read paths only consume a point-in-time view and never
  depended on being ordered against writers in other transactions. In exchange,
  such a transaction takes no part in Postgres' serializable snapshot isolation
  conflict graph: it acquires no `SIRead` predicate locks, is not itself subject
  to SSI serialization failures, and can no longer cause a concurrent writer to
  be aborted as a pivot. Since `lnd` is very read heavy, this removes a large
  amount of needless abort pressure. Read-write transactions are unaffected and
  remain `SERIALIZABLE`, and the SQLite backend is untouched. See
  [docs/postgres.md](../postgres.md) for the operator-facing note on long-lived
  read transactions.

* [Historical graph
  synchronization](https://github.com/lightningnetwork/lnd/pull/11174) now
  requests channel ranges in fixed-size block pages and releases each page
  before continuing. This bounds temporary range state while processing long
  chain histories.

* The neutrino backend now uses the new neutrino sync stack
  ([#11429](https://github.com/lightningnetwork/lnd/pull/11429)). Block and
  filter headers sync in parallel across peers, through a unified query layer.

* **Native SQL wallet query and catch-up performance:** Compared against both
  legacy `bbolt` KVDB (current default) and legacy SQL KVDB adapters, native
  SQLite and PostgreSQL wallets deliver substantial latency and memory
  reductions (https://github.com/lightningnetwork/lnd/pull/11719):

  | Workload (Native vs. Baseline) | SQLite | PostgreSQL |
  | --- | --- | --- |
  | `ListAddresses` vs. legacy `bbolt` KVDB | `342x–447x` faster (`15x–17x` less memory) | `61x–356x` faster (`14x–16x` less memory) |
  | `ListAddresses` vs. legacy SQL adapter | `296x–472x` faster (`22x–24x` less memory) | `93x–1,254x` faster (`23x–24x` less memory) |
  | `ListUnspent` vs. legacy `bbolt` KVDB | `2.4x–3.3x` faster (`3.2x–3.7x` less memory) | `1.6x` slower–`3.1x` faster (`3.2x–3.7x` less memory) |
  | `ListUnspent` vs. legacy SQL adapter | `19x–29x` faster (`7x–8x` less memory) | `81x–330x` faster (`8x–9x` less memory) |
  | Populated catch-up (full-block fallback) | `~7.6x` faster vs. `bbolt` & legacy SQL | `~7.3x` vs. `bbolt`, `~7.1x` vs. legacy SQL |
  | Populated catch-up (`bitcoind` `blockfilterindex=1`) | `~263x` vs. `bbolt`, `~264x` vs. legacy SQL (`~35x` vs. full-block) | `~156x` vs. `bbolt`, `~151x` vs. legacy SQL (`~21x` vs. full-block) |

  See the
  [`lnd` wallet benchmark guide](https://github.com/lightningnetwork/lnd/blob/master/docs/bench/wallet-benchmarks.md)
  for the WalletKit RPC microbenchmarks,
  [PR #11719](https://github.com/lightningnetwork/lnd/pull/11719) for the
  1,000-block populated `bitcoind` catch-up results, and the
  [`btcwallet` benchmark reports](https://github.com/btcsuite/btcwallet/blob/master/docs/developer/benchmark/README.md)
  for upstream per-API and multi-density catch-up methodology and breakdowns.

* The [btcwallet bump](https://github.com/lightningnetwork/lnd/pull/11785)
  makes funding a transaction or PSBT from an explicit coin list, and leasing
  and releasing outputs, much faster on kvdb wallets, removing a slowdown
  relative to btcwallet v0.18.1. Listing transactions on kvdb wallets no
  longer decrypts a private key for every owned address it checks, and
  wallet catch-up holds at most a few blocks in memory at a time instead of
  a whole fetch batch, which cuts peak memory during a long catch-up.

## Deprecations

* The `etcd` database backend will be deprecated in the release following
  v0.22.

* The `protocol.no-anchors` configuration option is deprecated and no longer
  has any effect. New channels require anchor support. A node that previously
  set `protocol.no-anchors=true` now advertises anchor support, along with the
  features that depend on it such as script enforced leases, and only logs a
  warning at startup. The on-chain reserve for anchor channels is then
  enforced when opening public channels. Peers that don't support anchor channels can no longer
  open new channels with this node, and this node can no longer open new
  channels with them.

* The `--reset-wallet-transactions` startup flag (a workaround for legacy
  wallet tx-history bugs) is now deprecated
  (https://github.com/lightningnetwork/lnd/pull/11719). On startup, it clears
  unconfirmed txns and rewinds confirmed wallet sync state back to the birthday
  block for an in-place rescan across all supported wallet storage backends,
  preserving keys, address labels, and confirmed tx metadata. The reset runs
  after initial chain sync completes (before the peer server starts) rather
  than during unlock, and also applies when unlocking via `lncli
  changepassword`. To clear an individual unconfirmed tx without a full
  rescan, use `lncli wallet removetx <txid>`.

# Technical and Architectural Updates

## BOLT Spec Updates

* lnd now writes node aliases, BOLT 11 descriptions and BOLT 12 text fields
  following the BOLT 1 Unicode writer rules, but accepts any valid UTF-8 in
  these fields from others. It does not apply the BOLT 1 reader rule that
  rejects control and format characters, so an invoice or node alias
  containing a zero-width joiner emoji such as 👩‍💻 is still accepted. A
  configured alias that breaks the writer rules is kept with a warning.

* The fundee now [enforces the BOLT-02 bound on
  `push_msat`](https://github.com/lightningnetwork/lnd/pull/10765),
  rejecting incoming `open_channel` messages where `push_msat` exceeds
  `1000 * funding_satoshis`. Oversized pushes were previously caught
  later in the reservation flow as a funder-balance-dust error; they now
  surface a clearer, spec-aligned error string up front.

* The fundee now [rejects absurdly high channel
  feerates](https://github.com/lightningnetwork/lnd/pull/11151), covering the
  two BOLT-02 checks that bound the commitment feerate an initiator can impose.
  An incoming `open_channel` is failed if its `feerate_per_kw` exceeds ten times
  our own estimate (never below 100 sat/vbyte, so a low or stale estimate can't
  turn away sane channels), or if its `to_local` and `to_remote` amounts both
  land at or under the `channel_reserve_satoshis` it proposed. Both amounts
  are compared against that one reserve, as BOLT-02 specifies, rather than
  against the reserve we name in our own `accept_channel`. Because all
  channels are single funder, an initiator proposing such a feerate mostly
  burns its own capacity; the checks stop it from also spending one of our
  pending channel slots on a channel that could never be used.

* The gossip v2 wire messages in `lnwire`
  ([#11164](https://github.com/lightningnetwork/lnd/pull/11164)) have been
  pulled in line with the BOLT taproot-gossip extension
  ([lightning/bolts#1059](https://github.com/lightning/bolts/pull/1059)).
  Signature TLVs move from type 160 to 240, and the signed TLV range widens
  from `0..=159` to `0..=239` to match BOLT 12. Each gossip v2 reader now
  rejects a message that is missing a compulsory field. `channel_update_2`
  encodes its fees as `tu32` and its HTLC bounds as `tu64`. Its experimental
  inbound-fee TLV is replaced by two `tu32` records at types 20 and 22, and
  its `short_channel_id` uses the `sciddir` form of BOLT 1's
  `sciddir_or_pubkey`, whose direction byte replaces the old `second_peer`
  TLV. `channel_announcement_2` encodes its capacity as `tu64`, and encodes
  its optional `features` only when the sender included them.
  `node_announcement_2` encodes `dns_hostnames` as a list of length-prefixed
  entries, and an address with a zero port is ignored instead of causing the
  whole announcement to be rejected. `announcement_signatures_2` gains a
  required `funding_txid` TLV and carries two raw MuSig2 partial signatures
  (64 bytes) rather than a single pre-aggregated 32-byte value.
  `gossip_timestamp_filter`'s two block-height TLVs collapse into a single
  `block_height_range` TLV.

* The BOLT 11 invoice decoder now [rejects invoices that the spec marks
  invalid](https://github.com/lightningnetwork/lnd/pull/11357) but were
  previously accepted: fixed-length fields (`p`, `h`, `s`, `n`) with the wrong
  length, more than one payment address (`s`) field, and a high-S signature on
  an invoice with an explicit destination (`n`) field. The spec's invoice test
  vectors are now part of the test suite.

* Onion-message forwarding now [enforces the BOLT 4 payload
  rules](https://github.com/lightningnetwork/lnd/pull/11445) for outer TLVs and
  `path_id` records at intermediate hops.

* Final simple taproot channel support now [requires the complete feature
  dependency chain](https://github.com/lightningnetwork/lnd/pull/11586):
  `option_simple_taproot` requires `option_simple_close`, which in turn
  requires `option_shutdown_anysegwit`. The dependency chain is enforced for
  local, remote, and custom feature vectors while preserving `lnd`'s existing
  automatic simple-close enablement for final taproot channels.

## BOLT 12 (Offers)

* [Initial BOLT 12 Offer
  codec](https://github.com/lightningnetwork/lnd/pull/10789): add a new
  `bolt12/` package with the BOLT 12 `offer` TLV codec and full reader/writer
  validation, plus a typed `lnwire.BlindedPath` introduction-node codec shared
  by HTLC routing and onion messaging.

* [BOLT 12 invoice request
  codec](https://github.com/lightningnetwork/lnd/pull/10832): add the
  `invoice_request` TLV message to the `bolt12/` package with structural
  reader/writer validation. This includes an observable RPC behavior change
  in `SubscribeOnionMessages`, ensuring a nil reply path remains nil in the
  RPC response rather than being emitted as an empty struct.

* [BOLT 12 invoice
  codec](https://github.com/lightningnetwork/lnd/pull/10941): add the
  `invoice` TLV message to the `bolt12/` package with structural
  reader/writer validation.

* [BOLT 12 invoice_error
  codec](https://github.com/lightningnetwork/lnd/pull/10958): add the
  `invoice_error` TLV message to `bolt12/` for onion-message replies.

* [BOLT 12 string codec](https://github.com/lightningnetwork/lnd/pull/11001):
  add checksumless bech32 encoding/decoding for BOLT 12 `lno`, `lnr`, and `lni`
  strings with continuation line handling.

* [BOLT 12 Merkle tree and BIP-340
  signatures](https://github.com/lightningnetwork/lnd/pull/11061): add Merkle
  tree construction over TLV records and BIP-340 Schnorr message signatures for
  invoice requests and invoices, and verify the signature on read so a decoded
  message with an invalid signature is rejected.

* [BOLT 12 string codecs and payment
  validation](https://github.com/lightningnetwork/lnd/pull/11146): add
  validated `Decode`/`Encode` string entry points for offers, invoice
  requests, and invoices, and `ValidateInvoiceForPayment` to bundle the
  payer-side invoice checks into one call.

* [BOLT 12 offer
  store](https://github.com/lightningnetwork/lnd/pull/11278): add the
  `offers` package with a SQL-backed store for BOLT 12 offers. The store
  keeps the encoded offer, a disabled flag and the creation time. It finds
  an offer by its hash. `CreateOffer` validates the parameters, encodes the
  offer and stores it.

* [BOLT 12 invoice request
  handler](https://github.com/lightningnetwork/lnd/pull/11340): add a handler
  that answers an invoice request for a stored offer with a signed invoice.

## Testing

* [BOLT 12 spec test
  vectors](https://github.com/lightningnetwork/lnd/pull/11001): add spec test
  vectors for offer decoding and format string parsing in
  `bolt12/test-vectors/`.

* [BOLT 12 signature test
  vectors](https://github.com/lightningnetwork/lnd/pull/11061): add spec test
  vectors pinning Merkle tree construction and BIP-340 signature verification
  in `bolt12/test-vectors/`.

* [BOLT 12 fuzz
  harnesses](https://github.com/lightningnetwork/lnd/pull/11146): fuzz the
  `bolt12/` decoders for panics and encode/decode bijection, and pin Merkle
  root determinism.

* `TestGossipSyncerSyncTransitions` [no longer asserts an exact
  `FirstTimestamp`](https://github.com/lightningnetwork/lnd/pull/11574)
  for the `GossipTimestampRange` message sent when (re)entering active
  sync. The syncer stamps the message with its own clock, so a
  wall-clock second boundary crossed before the test sampled its
  expectation made the exact comparison flaky. The stamped timestamp is
  now asserted to fall within the test's execution window instead.

* `TestWalletRebroadcaster` [no longer races on its mock
  rebroadcaster's start-up](https://github.com/lightningnetwork/lnd/pull/11723).
  The mock closed its start signal before setting its started flag, so a
  transaction published right after the signal could skip the rebroadcaster
  and fail the `rebroadcast normal` subtest.

* The decayed log garbage collector tests [now wait for the garbage
  collector instead of sleeping](https://github.com/lightningnetwork/lnd/pull/11756).
  They sent an expiring block, slept 500ms, and asserted the entry was gone,
  which failed with "CLTV was not deleted" when a loaded runner ran the
  garbage collector late.

* The unit test jobs [now fetch the embedded Postgres archive ahead of the
  tests](https://github.com/lightningnetwork/lnd/pull/11760), with retries
  and a cached copy. The kvdb Postgres fixtures used to download it from Maven
  Central when the first test started, in a single attempt, and a refused
  download failed every Postgres test in the job with "no version found
  matching 15.3.0".

* The `peer_bootstrapping` itest now
  [waits](https://github.com/lightningnetwork/lnd/pull/11761) until the
  restarted node knows an address for each of its future peers. A channel edge
  is stored before the node announcements of its two ends, so the edge count
  the test used to wait on could be reached while the announcements were still
  being written, and the restart then cancelled those writes.

* Three unit test flakes [are
  fixed](https://github.com/lightningnetwork/lnd/pull/11764): the funding
  manager peer timeout tests now wait for the reservation to be unlocked
  instead of sleeping, the link trim circuit tests synchronize with the link
  event loop instead of sleeping, and test channels get distinct funding
  output indexes so two of them can no longer share a channel ID.

* The itest harness [now sends
  SIGQUIT](https://github.com/lightningnetwork/lnd/pull/11765) to a node that
  doesn't exit within the shutdown timeout, so the node's log ends with the
  stack of every goroutine and a shutdown hang can be diagnosed from a single
  occurrence.

* The multi-hop local claim itests now mine an empty block after Bob's
  restart, as his commit sweep can be registered after his sweeper has
  handled the startup block.

* Five tests [are back in
  CI](https://github.com/lightningnetwork/lnd/pull/11766) now that the flakes
  that got them quarantined are fixed.

* [`TestSwitchHoldForward` now runs in a `testing/synctest`
  bubble](https://github.com/lightningnetwork/lnd/pull/11769), so its delivery
  checks no longer depend on real-time waits, and it is no longer quarantined.

* [The backwards compatibility test now waits until every node knows both
  policies of every channel](https://github.com/lightningnetwork/lnd/pull/11773)
  before it sends payments, re-advertising the policies until they arrive, and
  is no longer quarantined.

* [A nightly integration test leg now runs the Postgres backend at `REPEATABLE
  READ`](https://github.com/lightningnetwork/lnd/pull/11812). The new itest
  flag `-postgrestxisolation` (`txisolation=` in the Makefile) passes
  `db.postgres.tx-isolation` to every node, so the write paths hardened for
  snapshot isolation are exercised end to end.

## Database

* [Database write and cache paths were hardened against snapshot
  isolation](https://github.com/lightningnetwork/lnd/pull/10998), preparing for
  read-write Postgres transactions to move from `SERIALIZABLE` to `REPEATABLE
  READ`, the way [read-only transactions already
  did](https://github.com/lightningnetwork/lnd/pull/10997). Under snapshot
  isolation a pair of transactions that each read what the other writes, but
  whose write sets don't overlap, both commit rather than one of them being
  aborted, so each of these paths was changed to conflict on a shared row or to
  serialize in process instead:

  * A channel open now always writes the peer's link node row, so that it can't
    race a link node prune that runs when the peer's last channel is closed.

  * `PruneGraphNodes` and `SQLStore.DisconnectBlockAtHeight` now take the graph
    store's cache mutex before opening their write transactions, like every
    other graph mutator does. Both graph stores also track a monotonic cache
    generation counter under `cacheMu` so `ChanUpdatesInHorizon` skips
    re-populating `chanCache` if a concurrent mutation committed between the
    read batch and the cache update.

  * Bucket creation in the SQL kvdb backends is now phrased as an upsert, so
    that two transactions racing to create the same bucket see a retryable
    serialization failure rather than a unique constraint violation, which is
    not retried. Foreign key violations (`23503`) from a concurrently deleted
    cached parent bucket are also mapped to a retryable serialization failure
    after invalidating the bucket ID cache, and `Get` now distinguishes a SQL
    `NULL` value column (a sub-bucket row) from an empty byte slice.

  * The watchtower client now evaluates a session for closability when it acks
    an update for a channel that has already been closed, and the channel close
    and ack paths conflict on a shared row. This also fixes a pre-existing leak
    where a session that acked its first update for a channel only after that
    channel was closed would never be marked closable, and so would hold on to
    the tower's storage forever.

  * `UtxoNursery.RemoveChannel` now acquires `UtxoNursery.mu` before mutating
    `NurseryStore`, serializing channel abandonment against concurrent
    incubation and confirmation handlers.

  * `ControlTower.InitPayment` now acquires `paymentsMtx` before calling into
    the payments DB, and `DeletePayment` and `DeleteAllPayments` now route
    through `ControlTower` (guarded by `paymentsMtx` and a bulk-deletion
    `RWMutex`) so payment initialization, attempt updates, and deletions cannot
    race.

* [Read-write Postgres transactions can now optionally be run at `REPEATABLE
  READ`](https://github.com/lightningnetwork/lnd/pull/10999) via the new
  `db.postgres.tx-isolation` option, which accepts `serializable` (the default)
  and `repeatable-read`. This is the final piece of the work that
  [moved read-only transactions to `REPEATABLE
  READ`](https://github.com/lightningnetwork/lnd/pull/10997) and then [hardened
  the write paths that snapshot isolation
  exposes](https://github.com/lightningnetwork/lnd/pull/10998); both of those
  are prerequisites for it.

  Snapshot isolation can reduce retries under contention, but permits
  write skew when transactions read data the other changes and write
  different rows. At `REPEATABLE READ`, kvdb's `Put` now locks the row
  visible in its snapshot within the upsert. If another transaction
  deleted the key and committed, the managed update retries instead of
  silently reinserting the key based on a stale read.

  **The option is experimental and stays off by default** until it has
  accumulated soak time on real nodes. See `docs/postgres.md` before enabling
  it.

* [`KVStore.DeleteNode` and `SQLStore.DeleteNode` now take the graph store's
  cache mutex](https://github.com/lightningnetwork/lnd/pull/10999) like every
  other graph mutator, so that a node deletion can't interleave with a channel
  edge being added for that node, and `SQLStore.DeleteNode` now evicts
  cascade-deleted channels from `rejectCache` and `chanCache`. The method is
  currently only reachable from tests, so this isn't a live bug, but it's the
  same shape as the `PruneGraphNodes` fix above.

* Make the [graph `Store` interface
  cross-version](https://github.com/lightningnetwork/lnd/pull/11175) so that
  `ForEachNode`, `ForEachChannel`, and `ForEachNodeDirectedChannel` work across
  gossip v1 and v2. Add `Preferred` fetch helpers so callers can retrieve
  channels without knowing which gossip version announced them.

* [On-chain final HTLC outcomes](https://github.com/lightningnetwork/lnd/pull/11555) are persisted regardless of
  `--store-final-htlc-resolutions`
  so restart recovery can distinguish a reclaim from success. Off-chain
  outcome storage remains controlled by that option. Ordinary recovery uses
  recorded outcomes before channel inference, rechecks records after a scan,
  and periodically retries unresolved channel evidence. The existing processed
  forwarding-package marker is persisted before an exit-hop callback can
  release a preimage, preserving the replay path across restart.

* At upgrade, every native SQL node adds the [`offers` and `bolt12_invoices`
  tables](https://github.com/lightningnetwork/lnd/pull/11713) to its
  database, also with BOLT 12 receive off.

* Every invoice read on a native SQL node uses the [`bolt12_invoices`
  table](https://github.com/lightningnetwork/lnd/pull/11713). A node with
  `db.sqlite.skipmigrations` or `db.postgres.skipmigrations` must add the
  `offers` and `bolt12_invoices` tables before it starts.

* lnd now [refuses to start on a native SQL
  database](https://github.com/lightningnetwork/lnd/pull/11788) that was
  migrated by a newer lnd version. If the database's schema version or
  migration version is higher than the latest one this binary knows, startup
  fails with `database downgrade detected` before any migration runs or any
  data is written. Previously an older binary would silently run on top of the
  newer schema.

  This protection only applies when downgrading *to* a version that includes
  this check. lnd v0.21.x and earlier do not have it and will still open a
  database written by v0.22.

  ⚠️ **Downgrade warning.** On SQLite or Postgres with `db.use-native-sql`,
  downgrading from v0.22 to v0.21.x is not supported. v0.21 writes graph
  updates without maintaining the `graph_preferred_nodes` and
  `graph_preferred_channels` lookup tables added in v0.22. After upgrading
  again, `DescribeGraph` and related graph queries can miss the nodes and
  channels that changed while v0.21 was running.

  If a migration added by a future version fails, the database is left in a
  dirty state at that newer version. Rolling back to an earlier binary is then
  also refused and needs manual intervention. Setting `skipmigrations=true`
  disables this check together with all migrations.

## Code Health

* [Stopped signaling and
  negotiating](https://github.com/lightningnetwork/lnd/pull/10891) the staging
  feature bits for the RBF-based co-op close protocol (`rbf-coop-close-x`,
  bits 160/161). RBF co-op close remains opt-in (`--protocol.rbf-coop-close`,
  also enabled automatically with taproot channels), so this only affects
  nodes running with it. The final feature bits (`rbf-coop-close`, bits 60/61)
  have been signaled since `v0.20.0`, so the staging bits are no longer
  advertised by `lnd` nor taken into account when deciding whether the RBF
  co-op close protocol can be used. Peers that only advertise
  `rbf-coop-close-x` (`lnd` `v0.19.x`) will fall back to the legacy co-op close
  flow; the bits are still recognized on the wire, so no connection is rejected
  because of them. Note that a co-op close that is already in flight with such
  a peer at the time of the upgrade also falls back to the legacy flow on both
  ends, since the closer is re-derived from the negotiated features when the
  peer reconnects. If the RBF flow had already broadcast a closing transaction,
  that transaction can no longer be fee-bumped through RBF and has to confirm
  at its current fee rate or be bumped with a child transaction spending the
  local close output (if this node has a non-dust output in it).

* The `actor` module gains [non-blocking and shutdown-safe
  primitives](https://github.com/lightningnetwork/lnd/pull/11431). `TryTell`
  and `TryAsk` never block from any goroutine and report `ErrMailboxFull`,
  `ErrMailboxClosed` or `ErrActorTerminated` instead of waiting for room.
  `Tell` and `Ask` made with the context of a receive turn no longer park on a
  full mailbox: they spill into a bounded overflow queue, configurable with
  `ActorConfig.MailboxOverflowLimit`, and fail with `ErrMailboxOverflow` at the
  cap. A blocking `Send` from outside the actor now waits for that overflow to
  drain so it can't overtake accepted messages, and draining the overflow on
  shutdown [no longer races with such a
  `Send`](https://github.com/lightningnetwork/lnd/pull/11465). `AskThen`
  delivers an `Ask` reply to the caller as a later message, and `Actor.Done`,
  `Actor.StopAndWait` and `ActorSystem.ShutdownAndWait` let an owner wait for
  the last `Receive` to return before closing resources. The `actor` module
  now requires `lnd/queue` v1.2.1.

* [Migrated `bolt12`'s `bech32` import to
  `github.com/btcsuite/btcd/address/v2/bech32`](https://github.com/lightningnetwork/lnd/pull/11798),
  removing the unused direct `github.com/btcsuite/btcd/btcutil` v1 module
  dependency from `go.mod`. Callers inspecting base-conversion failures should
  check `errors.Is(err, bolt12.ErrBaseConversion)` instead of matching legacy
  `btcd/btcutil/bech32` concrete error types.

## Tooling and Documentation

* [`dev.Dockerfile` now uses](https://github.com/lightningnetwork/lnd/pull/10903)
  [cache mounts](https://docs.docker.com/build/cache/optimize/#use-cache-mounts)
  to cache the `GOMODCACHE` and `GOCACHE` directories so that dependencies don't
  need to be re-downloaded and re-built every time the image is re-created.
  As a result of this change, `dev.Dockerfile` now requires
  [BuildKit](https://docs.docker.com/build/buildkit) to build. When using
  `docker build`, this can be enabled by setting the environmental variable
  `DOCKER_BUILDKIT=1`. BuildKit also does not unnecessarily rebuild images when
  the build context is a remote git repository because COPY layers are more
  smartly compared to cache.

* CI is [split into three
  tiers](https://github.com/lightningnetwork/lnd/pull/11489): pull requests
  only run the fast checks, the merge queue runs the full unit test matrix,
  the basic itests and the key database itests, and a new nightly workflow
  runs the complete set on master, including the Windows and macOS itests and
  the coverage report. The `full-ci` label runs the merge queue tier on a pull
  request.

* CI [no longer runs right away on new pull
  requests](https://github.com/lightningnetwork/lnd/pull/11498): they get the
  `ci-hold` label, and CI only runs once a maintainer removes it. Adding the
  `full-ci` label now re-runs CI on its own.

* CI now [points Go's temporary build
  directory](https://github.com/lightningnetwork/lnd/pull/11499) at the
  runner's disk instead of `/tmp`, which is a small RAM backed tmpfs on the
  `ubuntu-26.04` runner image. Large builds such as the per-commit unit test
  check no longer fail with "disk quota exceeded" there.

* CI [no longer occupies runners for jobs that don't run on a pull
  request](https://github.com/lightningnetwork/lnd/pull/11501): the unit test,
  basic itest, cross compilation and pinned dependency jobs are now skipped
  entirely when they aren't part of the pull request tier, when CI is held and
  for documentation-only changes. `CI result` is the only required status
  check.

* CI now [caches the custom `golangci-lint`
  build](https://github.com/lightningnetwork/lnd/pull/11504) in the GitHub
  Actions cache store instead of recompiling it from source on every lint
  run, cutting several minutes off the lint job whenever the `tools/`
  dependencies are unchanged.

* CI now [persists `golangci-lint`'s per-file analysis
  cache](https://github.com/lightningnetwork/lnd/pull/11505) between lint
  runs, so the lint job only re-analyzes packages whose sources changed
  instead of re-typechecking the whole repository from scratch every time.

* A new [CI guide](https://github.com/lightningnetwork/lnd/pull/11506),
  `docs/ci-runs.md`, describes the CI tiers, which jobs run in each, how the
  `ci-hold` and `full-ci` labels work, and the caches the jobs share.

* [Update to Go 1.27.5](https://github.com/lightningnetwork/lnd/pull/11736)
  for release builds, CI, and Docker images. Building lnd from source
  now requires Go 1.27.5 or later.

## Experimental

* Added an experimental `switchrpc` sub-server, compiled only with the
  non-default `switchrpc` build tag, that lets an external process dispatch
  HTLCs through the node's switch
  ([#9489](https://github.com/lightningnetwork/lnd/pull/9489),
  [#10049](https://github.com/lightningnetwork/lnd/pull/10049),
  [#10178](https://github.com/lightningnetwork/lnd/pull/10178),
  [#10472](https://github.com/lightningnetwork/lnd/pull/10472),
  [#10473](https://github.com/lightningnetwork/lnd/pull/10473),
  [#10545](https://github.com/lightningnetwork/lnd/pull/10545),
  [#10602](https://github.com/lightningnetwork/lnd/pull/10602),
  [#10621](https://github.com/lightningnetwork/lnd/pull/10621),
  [#11282](https://github.com/lightningnetwork/lnd/pull/11282)). It is intended
  for integrators building external payment controllers. It is not yet
  recommended for production use, as its API is expected to change in
  upcoming releases without a deprecation period. Release binaries do not
  include it. Starting a node with a `switchrpc` build marks its database,
  after which a build without the tag refuses to start on it. Only one
  dispatcher, either the built-in router or a single external client, may
  send through the switch at a time. Running both can lead to loss of funds.

# Security Acknowledgments

We thank **Anthropic OSS Scanner**, **Dickson Wu**, **Erick**,
**Matt Morehouse**, **Nuhiat Arefin**, and **Pinsdorf** for helping
make lnd more secure. We also thank everyone else who reported or
reviewed security issues for this release.

# Contributors (Alphabetical Order)

* Abdullahi Yunus
* Alex Akselrod
* Allen Piscitello
* Andras Banki-Horvath
* bitromortac
* Boris Nagaev
* Calvin Zachman
* Dario Anongba Varela
* Elle Mouton
* elnosh
* elsirion
* Erick Cestari
* George Tsagkarelis
* Gijs van Dam
* hieblmi
* Jaewook Lee
* Jared Tobin
* Kevin Cai
* litbot-9000
* LNBiG
* Nishant Bansal
* Olaoluwa Osuntokun
* Oliver Gugger
* Pins
* Roy Lee
* Ryan Loomba
* s1ns3nz0
* Suheb
* Vandit Singh
* Viktor Torstensson
* Vincenzo Palazzo
* Yong Yu
* Ziggie
* ZZiigguurraatt
