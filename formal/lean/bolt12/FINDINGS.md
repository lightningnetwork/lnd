# Findings

Divergences between the model and Go at #11857, all pinned with exact diffs
in `known_divergences.tsv`.

## D1: zero quantity under offer_quantity_max = 0 (51 vectors)

`checkInvreqQuantity` rejects `invreq_quantity = 0` for every
`offer_quantity_max`. The BOLT 12 reader text quoted at
`bolt12/validate.go:723-731` rejects a zero quantity only for a non-zero
maximum. `computeInvoiceAmount` also rejects an explicit zero, on purpose
(its comment cites CLN), so the handler outcome is the same either way.
Classification: policy choice in the codec reader. Theorem
`checkInvreqQuantity_divergence` shows this is the only difference.

## D2, D3: CLTV aggregation in calcBlindedPathPolicies (removed)

Before 2fe5dbe (#11848) the aggregate `cltv_expiry_delta` was summed in a `uint16` from
a final delta cast down from `uint32`, so a total of at least 2^16 was
advertised modulo 2^16 (D2, 181 vectors; D3, 36 vectors). The model states
the BOLT 4 rule that the aggregate must not overflow. 2fe5dbe checks the
final delta and each running total against the uint16 field, in the order
the model now transcribes (per hop: base fee, fee rate, CLTV total). All
217 pins were removed with it; the blinded path replay shows no divergence.

`wrapPathPolicies` keeps the earlier modulo-2^16 semantics as a model-only
def: `pathPolicies_wrap_diff` proves it differs from the checked rule
exactly where a value does not fit a uint16 (with the fees accepted), and
`pathPolicies_wrap_agrees` that it agrees elsewhere. Mutants M31 and M32
disable the two checks and are killed by the replay.

## Other results

- `issuePrice_sound` and `issuePrice_roundtrip` hold for all inputs: the
  amount of an issued invoice covers the offer price, and its envelope
  passes the reconstructor's price check.
- `feeRateStep_terms_fit`: `sumTermOK` and `productTermOK` in
  `calcNextTotalFeeRate` are unreachable for uint32 inputs (dead guards).
- No divergence in the handler functions (expectedOfferAmount,
  computeInvoiceAmount, checkOfferPrice) or the two codec amount guards.
