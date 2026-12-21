# Goose proofs of the BOLT 12 receive states

A spike: can we prove that the Go code of `invoices/bolt12fsm` does what a
Lean specification says, for every input? The other Lean model
(`formal/lean/bolt12`) is tied to the Go code by test vectors. Here
[Goose](https://github.com/mit-pdos/perennial/tree/lean/goose) translates the
Go code itself to Lean, and [Perennial](https://github.com/mit-pdos/perennial/tree/lean)
gives the translation a semantics to prove things about.

The answer is yes. One whole transition is done, under the assumptions below.
The rest of the package is open.

## What is proved

| Theorem | Statement |
|---|---|
| `AwaitingWrite.ProcessEvent.wp_proof` | `(*AwaitingWrite).ProcessEvent` returns what the pure `Bolt12Fsm.step` returns, for all 13 events and every result of the row write |
| `wp_failCurrent` | the leaf function `failCurrent` returns the `FailHtlc` effect it is documented to return |
| `Bolt12Fsm.step_protocol` | for every state and event, `step` emits at most one query, as the last effect; without a query the next state is idle or the same state |
| `Bolt12Fsm.step_inv` | `step` keeps the shape invariant `inv` |
| `Bolt12Fsm.wellFormed_not_inductive` | the check `WellFormed` alone is not kept by every transition (see Findings) |

What the first theorem assumes:

* **The functions it calls.** `processWaiting`, `to`, `idle`, `dropSet`,
  `foreignOutcome` and `writtenOutcome` have a specification in `Specs.lean`,
  but no proof yet. The theorem takes the six specifications as hypotheses.
* **The translation.** Goose, the Perennial semantics of Go, and the generated
  `Assumptions` class of the package are trusted.
* **Termination.** The theorems are about partial correctness.

`step_protocol` and `step_inv` are about the Lean function `step`. They become
theorems about the Go code once every `ProcessEvent` has a proof.

## Layout

| Path | Content |
|---|---|
| `Lnd/Code` | the translation by `goose`, and one `.toml` per package that selects what is translated |
| `Lnd/GeneratedProof` | the output of `proofgen` for the same packages |
| `Lnd/Spec` | `step`, a transcription of `states.go` as a pure Lean function, and its theorems |
| `Lnd/Proof` | how Go values represent Lean ones (`Rep.lean`), the specifications (`Specs.lean`) and one file per proved function |
| `Lnd/Audit.lean` | fails the build when a headline theorem depends on an axiom other than the listed ones |
| `guards` | Goose settings that translate the amount, price and CLTV guards; nothing is proved about them |

## Running it

```
formal/goose/check.sh             # compare the translation, build the proofs
UPDATE=1 formal/goose/check.sh    # rewrite the translation first
```

`check.sh` needs elan or Lake with Lean 4.34.1 and the Go version of lnd. Lake
fetches Perennial at the commit in `lakefile.toml`. The first run builds the
part of Perennial that the proofs use, which takes about 10 minutes on 4 cores
and 1 GB of disk. Later runs take about 20 seconds.

The script translates the current Go code and compares the result with the
checked-in files byte for byte. So a change of the logic in
`invoices/bolt12fsm`, `protofsm` or the used part of `fn/v2` fails the check
until the translation is rewritten and the proofs hold again.

The generated files of `fn/v2` and `protofsm` hold 74 `sorry`, for generic
types that the settings leave out. No headline theorem depends on them;
`Audit.lean` would report `sorryAx`.

## What translates

66 of the 74 functions of `invoices/bolt12fsm` are translated, without an
error: the protofsm generics, the sealed interfaces and their type switches,
closures, `fn.Option`, `errors.New` and variadic `append`. The other 8 are
left out by the settings.

* **The `String` and `Name` methods are left out.** They reach `%v` of `fmt`,
  which Perennial cannot reason about.
* **`fn/v2` and `protofsm` need an allowlist.** All of `fn/v2` fails on `Sum`,
  which converts a constant to a type parameter.
* **A struct field must not have the name of its own type.** With a field
  `Set` of the type `Set`, the generated Lean does not compile. The fields are
  named `HtlcSet` for this reason. The type is still `Set`, which Lean writes
  as `Set'`.
* **The guards need a refactor first.** The checks in `bolt12`,
  `bolt12handler` and `routing/blindedpath` translate, but their packages
  import `tlv`, `lnwire` and `btcec`, which are not translated. The pure rules
  over `uint64` and `bool` would move to a package without these imports.

## Findings

* **`WellFormed` is not inductive.** `AwaitingRow` with one canceled HTLC in
  its set passes the check, and a lookup fault takes it to a `Holding` that
  fails it. The state is not reachable, since a waiting state gets its set
  from `Holding`. The invariant `inv` in `Bolt12FsmTheorems.lean` also asks
  for an accepted HTLC in the set of a waiting state, and every transition
  keeps it.
* **States share memory.** A stray answer returns the same state, and
  `Holding` hands its HTLC slice to the waiting state. So the proofs treat
  the memory of a state as read-only and shared (`↦□`), not as owned.
* **The 51 known divergences of `formal/lean/bolt12` are not Go bugs.** All
  have `offer_quantity_max = 0` and `invreq_quantity = 0`. The code rejects
  the zero, as BOLT 12 requires of the writer ("MUST set `invreq_quantity` to
  greater than zero"). The Lean model has only the reader rule, which rejects
  a zero for a non-zero maximum only. The model should state both rules, and
  then no divergence is left.

## Notes for the next proof

The proof of `AwaitingWrite.ProcessEvent` is mostly `wp_auto`, `wp_apply` and
framing. What cost time:

1. `go.SliceSemantics.composite_literal_slice` must be off for
   `wp_slice_literal` to apply, as in Perennial's `slices/AppendSeq.lean`.
2. `zero_val GoSlice` must be rewritten to `slice.nil`.
3. `wp_slice_append_persistent` needs the appended list as an explicit
   argument, or framing fails.
4. `iStructNamed` comes before a field load from a `↦□` struct.
5. `ipersist` makes a new slice or allocation persistent.
6. `interface.mkOk T #l` has no usable injectivity. A method specification
   states the points-to of its receiver instead of using `ownState`.

## Next steps

1. Prove the six assumed functions, then the other helpers, about 15 in
   total. About 8 have a loop over a slice and need a loop invariant.
2. Prove the other six `ProcessEvent` methods: `NoSet`, `Holding`,
   `AwaitingArrival`, `AwaitingRebuild`, `AwaitingRow` and
   `AwaitingEvaluation`.
3. Carry `step_protocol` and `step_inv` over to the Go methods.
4. Run `check.sh` in CI when `invoices/bolt12fsm`, `protofsm`, `fn` or this
   directory changes, with `.lake` cached by the Perennial commit and the
   Lean version.
5. Move the pure rules of the guards to their own package and prove them.

The generic driver `protofsm.ApplyEvents` is translated, but not in scope.

The setup follows `lean-goose` of
[libp521](https://github.com/roasbeef/libp521) and the btcd proofs of
[btclean](https://github.com/roasbeef/btclean), and uses the same Perennial
commit and Lean version, so the three can share a build.
