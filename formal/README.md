# Formal models of the BOLT 12 receive path

This directory holds three models of the BOLT 12 receive path, in TLA+, P and
Lean, and a mutation run that measures how much of the guarded code the Go
tests pin down. Each model directory has its own README with the full
step-to-code table, the abstractions and the results; this file is the
overview.

All file:line references are anchored at #11857 (`1fa6033ad`): the BOLT 12
set handling is the pure state machine in `invoices/bolt12fsm` (#11855),
interpreted by one actor per hash in `invoices/bolt12_set_actor.go`, and the
invoice of a spontaneous AMP HTLC is stored under `AMPRowKey` of its payment
address (#11857). The receive key family, the offer `key_epoch` and the
envelope creation height (#11854) leave the modelled guards unchanged.
The PRs #11854 to #11857 sit on #11870, which retries an MPP timer
that hits a store error and hands a replayed HTLC a resolution that came
before its hodl subscription. The TLA+ and P models have a `Version` for
the code before and after each registry fix: `V0` to `V3` are the steps of
#11848, `V4` is #11857 before #11870 and `V5` is #11857
on it.

| Directory | Tool | Scope | Tie to the Go code |
|---|---|---|---|
| `tla/bolt12link` | TLA+ (TLC) | link, peer and invoice registry for one BOLT 12 payment | step-to-code table only |
| `p/bolt12sets` | P | invoice registry: memory sets, rows, timers, restarts | Go replay of an exported table |
| `lean/bolt12` | Lean 4 | amount, price and quantity guards, blinded path aggregation | Go replay of generated vectors |
| `goose` | Goose, Lean 4 | one transition of `invoices/bolt12fsm`, a spike | translation of the Go code itself |
| `mutation` | Go tests | registry, handler and blinded path guards | mutants of the production code |

The Go replay tests read only checked-in files (`traces/registry_table.json`,
`vectors.jsonl`, `known_divergences.tsv`), so `go test` runs them without
TLC, P or Lean installed. The model tools are needed only to change a model
or to check that its checked-in output is current.

## TLA+: `tla/bolt12link`

A model of one channel between an upstream peer and an lnd node that receives
a BOLT 12 payment in one or two HTLCs. The link hands each HTLC to the invoice
registry, which keeps an incomplete set in memory and writes the invoice row
when the set completes or is canceled. A registry error fails the link; the
peer either force closes or waits for a reconnect, after which the link
replays its unacked adds. Crashes, link flaps, lost write acks, rejected
writes and writers of another invoice under the same hash are scenarios.

It checks invariants (no preimage without a durable row, no channel closed by
a receiver error, no open set dropped for a row of another invoice) and
liveness properties (every HTLC resolves, the payment settles). A `Version`
constant selects the code before and after each registry fix, and canary
mutations must violate the property they target.

```
TLA2TOOLS_JAR=/path/to/tla2tools.jar formal/tla/bolt12link/check.sh
TLA2TOOLS_JAR=... formal/tla/bolt12link/check.sh 'V5 Flap'    # a subset
```

`check.sh` needs Java 17 or newer and the `tla2tools.jar` whose SHA-256 it
pins. It runs one TLC check per line of `expected.txt` and fails on any
outcome other than the expected one.

## P: `p/bolt12sets`

A model of the registry alone, at a finer grain than the TLA+ model: the
durable rows, the memory sets under their mutex, one registry per node
incarnation, the MPP timer as a separate event loop, links that replay their
HTLCs, an operator that cancels or adds a hold invoice, and a spontaneous AMP
HTLC under the same hash, whose invoice from `V4` on has a row of its own. Its monitors state that an error reaches a link
only after a store fault, that a settle is backed by a durable row, that no
HTLC gets two outcomes, that every held HTLC resolves, and that an open set
ends only by its own row. A matrix of versions, scenarios and monitor groups
runs under the random and the PCT scheduler.

```
formal/p/scripts/check.sh                 # matrix, table export, Go replay
SKIP_MATRIX=1 formal/p/scripts/check.sh   # table export and Go replay only
```

`check.sh` needs the P compiler 3.0.4 (`dotnet tool install --global P
--version 3.0.4`) and a .NET 8 SDK.

The tie to the code is `invoices/pmodel_bolt12sets_test.go`. The model
exports the outcome of every script of one to three registry calls to
`p/bolt12sets/traces/registry_table.json`, with a SHA-256 of the model
sources. `TestPModelBolt12SetsRegistryTable` fails when the digest does not
match the sources, then replays each script against a real `InvoiceRegistry`
over SQLite and compares the HTLC resolutions, the stored invoice under the
hash and the one under `AMPRowKey` with the model's after every call.

## Lean: `lean/bolt12`

A core Lean model of the pure arithmetic and validation guards: the offer
price, quantity and amount checks of the codec and the handler, and the fee
and CLTV aggregation of a blinded path. Each Go rejection site has its own
error constructor, and every overflow flag is an explicit branch. Theorems
state, for all inputs, that an accepted request is priced at least at the
offer price without overflow, that the issued envelope passes the
reconstructor's price check, and that an accepted path advertises exactly the
sum of its CLTV deltas.

```
formal/lean/bolt12/check.sh     # build, axioms, vectors, Go replays
formal/lean/bolt12/mutate.sh    # guard mutations of mutations.tsv
```

`check.sh` needs Lean 4.21.0 with Lake (`lean-toolchain` pins it). It builds
with warnings as errors, bans `sorry` and `native_decide`, compares the axioms
of every theorem with `axioms.txt`, and checks that `vectors.jsonl` is what
the model generates.

The tie to the code is the vectors: the same Lean definitions the theorems
are about generate `vectors.jsonl` over bounded domains, and three Go tests
replay them against the production functions with the loader in `leanvec`:
`TestBolt12LeanVectors` (`bolt12`), `TestBolt12HandlerLeanVectors`
(`bolt12handler`) and `TestBlindedPathLeanVectors` (`routing/blindedpath`).
A vector where Go and the model differ must be pinned with its exact diff in
`known_divergences.tsv`; an unpinned, changed or vanished divergence fails
the replay. `FINDINGS.md` explains each pinned divergence.

## Goose: `goose`

A spike that translates `invoices/bolt12fsm` to Lean with Goose and proves
that `(*AwaitingWrite).ProcessEvent` returns what a pure Lean `step` returns.
The proof assumes the specifications of the functions it calls. Its README
lists what is proved, what is assumed and what is open.

```
formal/goose/check.sh     # translation is current, proofs, axioms
```

## Mutation run: `mutation`

`mutants.py` lists mutants of the states of `invoices/bolt12fsm`, the set
actor that interprets their effects, the registry's lookups, its
`AddInvoice` and the AMP row key, the reconstructor, the path ids, the request
validation and the CLTV checks of the blinded path aggregation. `run.py`
applies each mutant alone, runs the tests of its package (for the state
machine also `fsmworld` and `invoices`), and restores the file. `REPORT.md` records the last run and the surviving mutants.

```
formal/mutation/run.py              # every mutant
formal/mutation/run.py S01 C01      # the named mutants
```

## What the models do not show

The models are hand transcriptions of the Go code. The replay tests tie them
to the code on the scripts and bounded domains they cover; outside those, a
difference between a model and the code shows only in review. Each model
README lists its abstractions and the parts that are model-only.

## Next steps

The models describe the registry as the Go code looked before #11855: calls,
locks and a memory set beside the rows. Since #11855 every transition of a
set is a pure `ProcessEvent` of `invoices/bolt12fsm` that returns the next
state and an outbox of effects (queries such as `LookupByHash`, `Evaluate`
and `WriteRow` whose answer is the next event, and commands such as
`KeepSet`, `DeleteSet` and `FailHtlc`). The models can be retargeted to that
alphabet: one model step per transition, with the states, events and outbox
effects named as in the code, and the actor and the store as the
environment. The replay would then compare transitions, not registry calls,
and the `fsmworld` simulation could drive the same scripts. That retarget is
not done here.
