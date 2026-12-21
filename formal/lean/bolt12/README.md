# Lean model: BOLT 12 receive amount guards and blinded path aggregation

A core-Lean (no Mathlib) model of the pure arithmetic and validation guards
on the BOLT 12 receive path, with vectors replayed against the production Go
functions.

| Lean def | Go function |
|---|---|
| `expectedOfferAmount` | `bolt12handler/generate.go` expectedOfferAmount |
| `computeInvoiceAmount` | `bolt12handler/generate.go` computeInvoiceAmount |
| `checkOfferPrice` | `bolt12handler/reconstruct.go` checkOfferPrice |
| `checkInvreqQuantity` | `bolt12/validate.go` checkInvreqQuantity (BOLT 12 reader rule, see D1) |
| `checkInvreqAmountMeetsOffer` | `bolt12/validate.go` checkInvreqAmountMeetsOffer |
| `checkInvoiceAmountMeetsOffer` | `bolt12/validate.go` checkInvoiceAmountMeetsOffer |
| `readerPrice` | the price guards of `bolt12.ValidateInvoiceRequestRead` (response branch) |
| `baseFeeStep`, `feeRateStep` | `routing/blindedpath` calcNextTotalBaseFee, calcNextTotalFeeRate |
| `pathPolicies` | calcBlindedPathPolicies (per-hop fee and CLTV checks) |
| `buildPathPolicies` | the payinfo of BuildBlindedPaymentPaths |

Each Go rejection site has its own `Err` constructor; the replays map each
constructor to an `errors.Is` sentinel plus a message regexp, so a guard that
rejects for the wrong reason is a divergence. Every `bits.Mul64`/`Add64`
overflow flag is an explicit branch on the value Go computes.

## Run

```
formal/lean/bolt12/check.sh     # build, axioms, vectors, Go replays
formal/lean/bolt12/mutate.sh    # guard mutations (mutations.tsv), ~10 min
```

`check.sh` builds with warnings as errors, bans `native_decide` and `sorry`,
compares `#print axioms` with `axioms.txt`, regenerates `vectors.jsonl` and
compares, checks that every vector kind is loaded by a replay, and runs the
three replays by exact name, failing on "no tests to run".

## Files

- `Bolt12/Model.lean`, `Bolt12/Path.lean`: the transcription, with file:line.
- `Bolt12/Enum.lean`: bounded domains (0, 1, 2, max-1, max per width and the
  points where products cross a width).
- `Bolt12/Vectors.lean`, `Main.lean`: `vectors.jsonl` from the same defs.
- `Bolt12/Theorems.lean`: universal theorems and concrete `decide` results.
- `known_divergences.tsv`: every vector where Go and the model differ, with
  the exact diff. The replay fails on an unexpected, changed or vanished
  entry; a code change that moves one deletes or edits its lines in the
  same commit. `LEANVEC_OBSERVED=<file>` makes a replay write what it
  observed, as a review aid.
- `formal/leanvec`: the Go loader and divergence check the replays share.

## Abstractions

- Only the price fields of requests, invoices and offers are modelled. The
  reader replay holds every other field valid (keys, metadata, TLV ranges,
  chain, signature), so it exercises only the accepting branch of those
  checks. `offer_currency` is a presence bit; its value is never read.
- `issuePrice` (the order reader, offer checks, computeInvoiceAmount in
  `Handler.issueInvoice`) is a model-only composition: each part is replayed,
  the composition is not. The same holds for `envelopeOf`/`offerOf`, which
  assume the stored offer equals the mirrored offer fields (the handler finds
  it by the offer hash of the request).
- The `blinded_path` replay uses an identity policy buffer and real-hop
  routes of 0 to 2 relays with wire-width policies. Go drops a route for any
  reason with one error, so at that level every model rejection matches the
  Go rejection; the `path_policies` replay checks the exact class.
- The receive key family and the envelope creation height (#11854) leave
  the modelled guards unchanged: `expectedOfferAmount`,
  `computeInvoiceAmount`, `checkOfferPrice` and the currency guard of
  `validateInvoiceRequestForOffer` read the same fields. The checks that
  #11854 adds read no price field and are not modelled, like the wall
  clock expiry: the key epoch of an offer path id, the wait for the best
  block height before `GenerateInvoice`, and the height bound of an
  envelope (`checkEnvelopeHeight`, which `ReconstructInvoice` runs before
  `checkOfferPrice`). `issuePrice_roundtrip` therefore states that the
  envelope passes the price check, not that it rebuilds at any height.
- `checkInvreqQuantityGo` (the Go quantity rule) and `wrapPathPolicies`
  (the CLTV semantics before 2fe5dbe, #11848) are model-only, used only to
  characterise D1 and the removed D2/D3 exactly.

## Theorems (see axioms.txt for the full list)

- `issuePrice_sound`: an accepted request priced by a msat offer gets an
  amount of at least offer_amount * quantity, computed without overflow.
- `issuePrice_roundtrip`: the envelope written for an accepted request passes
  checkOfferPrice.
- `checkOfferPrice_sound`, `checkInvreqAmountMeetsOffer_sound`,
  `checkInvoiceAmountMeetsOffer_sound`, `expectedOfferAmount_ok`.
- `baseFeeStep_eq`, `feeRateStep_eq`: the wrapped-flag guards equal a single
  bound on the exact numerator. `baseFeeStep_mono`, `feeRateStep_mono`,
  `foldRelays_mono`, `foldRelays_cons_mono`: aggregation is monotone.
- `feeRateStep_terms_fit`: two overflow flags of calcNextTotalFeeRate cannot
  fire for uint32 inputs (equivalent mutants M27, M28).
- `pathPolicies_cltv`: an accepted path advertises exactly min_final + sum.
- `foldChecked_ok`, `foldChecked_of_fold`, `foldChecked_overflow`: the
  per-hop CLTV check accepts exactly the folds whose total fits.
- `checkInvreqQuantity_divergence`, `pathPolicies_wrap_agrees`,
  `pathPolicies_wrap_diff`: D1 and the removed D2/D3 classes exactly.
- `cltv_wrap_example`, `minFinal_wrap_example`,
  `cltv_before_later_fee_example`, `quantity_zero_example`,
  `quantity_unbounded_example`: concrete terms by `decide`.

What the theorems do not cover: that the Go bodies equal the Lean defs
(only the vectors tie them, on the bounded domains); Goose/Perennial proofs
of the Go bodies are not done.

## Toolchain

`lean-toolchain` pins `leanprover/lean4:v4.21.0`. On a box where that
toolchain is linked under the local name `lean-4.21.0`, `check.sh` sets
`ELAN_TOOLCHAIN` to it.
