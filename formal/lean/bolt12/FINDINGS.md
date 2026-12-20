# Findings

Divergences between the model and Go at 701fb05, all pinned with exact diffs
in `known_divergences.tsv`.

## D1: zero quantity under offer_quantity_max = 0 (51 vectors)

`checkInvreqQuantity` rejects `invreq_quantity = 0` for every
`offer_quantity_max`. The BOLT 12 reader text quoted at
`bolt12/validate.go:723-731` rejects a zero quantity only for a non-zero
maximum. `computeInvoiceAmount` also rejects an explicit zero, on purpose
(its comment cites CLN), so the handler outcome is the same either way.
Classification: policy choice in the codec reader. Theorem
`checkInvreqQuantity_divergence` shows this is the only difference.

## D2: CLTV aggregation in calcBlindedPathPolicies (181 vectors)

The aggregate `cltv_expiry_delta` is summed in a `uint16`, so a sum of at
least 2^16 is advertised modulo 2^16. The model states the BOLT 4 rule that
the aggregate must not overflow and rejects the path. Example:
`cltv_wrap_example` (one relay with delta 65535 and a final delta of 1).

## D3: MinFinalCLTVExpiryDelta cast (36 vectors)

`buildBlindedPaymentPath` casts the `uint32` final delta to `uint16`. The
model rejects a value of at least 2^16. Example: `minFinal_cast_example`.
The value is local configuration.

`buildPathPolicies_go_wraps` proves that, once the fees are accepted, D2
and D3 are the only differences, and gives the Go value exactly.

## Other results

- `issuePrice_sound` and `issuePrice_roundtrip` hold for all inputs: the
  amount of an issued invoice covers the offer price, and its envelope
  passes the reconstructor's price check.
- `feeRateStep_terms_fit`: `sumTermOK` and `productTermOK` in
  `calcNextTotalFeeRate` are unreachable for uint32 inputs (dead guards).
- No divergence in the handler functions (expectedOfferAmount,
  computeInvoiceAmount, checkOfferPrice) or the two codec amount guards.
