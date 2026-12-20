/-
Blinded payment path policy aggregation (routing/blindedpath/blinded_path.go).

The fee steps mirror Go, with each `mulUint64`/`addUint64` overflow flag as
an explicit branch on the wrapped value that Go computes. The CLTV sum states
the INTENDED rule: BOLT 4 says the aggregate sums MUST not overflow, and the
payinfo field is a uint16, so an aggregate that does not fit is an error
(`cltvOverflow`), as is a final delta that does not fit the uint16 it is cast
to (`minFinalTruncated`). Go computes both modulo 2^16; the replay pins
every vector where the two differ (FINDINGS.md, D2 and D3).
-/
import Bolt12.Model

namespace Bolt12

/-- 10^6, `oneMillion` (blinded_path.go:25). -/
def million : Nat := 1000000

/-- `mulUint64` (blinded_path.go:1001): the wrapped product and its ok flag. -/
def mul64 (a b : Nat) : Nat × Bool := ((a * b) % W64, decide (a * b < W64))

/-- `addUint64` (blinded_path.go:1008): the wrapped sum and its ok flag. -/
def add64 (a b : Nat) : Nat × Bool := ((a + b) % W64, decide (a + b < W64))

/-- blinded_path.go:932 calcNextTotalBaseFee. `base` is a uint64
(MilliSatoshi); `cur` and `rate` are uint32. -/
def baseFeeStep (cur base rate : Nat) : Except Err Nat :=
  let baseTerm := mul64 base million
  let totalTerm := mul64 cur (million + rate)
  let num := add64 baseTerm.1 totalTerm.1
  let rounded := add64 num.1 (million - 1)
  if !baseTerm.2 || !totalTerm.2 || !num.2 || !rounded.2 then
    .error .baseFeeOverflow
  else
    let total := rounded.1 / million
    if total > W32 - 1 then .error .baseFeeExceeds else .ok total

/-- blinded_path.go:968 calcNextTotalFeeRate. `cur` and `rate` are uint32. -/
def feeRateStep (cur rate : Nat) : Except Err Nat :=
  let sumTerm := mul64 (cur + rate) million
  let prodTerm := mul64 cur rate
  let num := add64 sumTerm.1 prodTerm.1
  let rounded := add64 num.1 (million - 1)
  if !sumTerm.2 || !prodTerm.2 || !num.2 || !rounded.2 then
    .error .feeRateOverflow
  else
    let total := rounded.1 / million
    if total > W32 - 1 then .error .feeRateExceeds else .ok total

/-- record.PaymentRelayInfo: base fee (uint64), fee rate (uint32), CLTV
delta (uint16). -/
structure Relay where
  base : Nat
  rate : Nat
  cltv : Nat
  deriving DecidableEq, Repr

/-- The aggregate payinfo of a path: base fee, fee rate, CLTV delta. -/
structure PayInfo where
  base : Nat
  rate : Nat
  cltv : Nat
  deriving DecidableEq, Repr

/-- The loop of calcBlindedPathPolicies (blinded_path.go:904-922) over the
relays in the order Go visits them (last hop first). The CLTV sum is kept in
`Nat`; the intended overflow check is in `pathPolicies`. -/
def foldRelays : List Relay → Nat → Nat → Nat → Except Err PayInfo
  | [], b, f, c => .ok ⟨b, f, c⟩
  | r :: rs, b, f, c => do
    let b' ← baseFeeStep b r.base r.rate
    let f' ← feeRateStep f r.rate
    foldRelays rs b' f' (c + r.cltv)

/-- blinded_path.go:891 calcBlindedPathPolicies with the INTENDED CLTV rule:
an aggregate CLTV delta that does not fit the uint16 payinfo field is an
error, checked after the fee loop. `relays` is in path order. -/
def pathPolicies (relays : List Relay) (minFinal : Nat) : Except Err PayInfo := do
  let p ← foldRelays relays.reverse 0 0 minFinal
  if p.cltv ≥ W16 then .error .cltvOverflow else .ok p

/-- The payinfo part of buildBlindedPaymentPath (blinded_path.go:198-200)
with the INTENDED rule for the uint16 cast of MinFinalCLTVExpiryDelta (a
uint32): a value that does not fit is an error, not truncated. -/
def buildPathPolicies (relays : List Relay) (minFinal : Nat) : Except Err PayInfo :=
  if minFinal ≥ W16 then .error .minFinalTruncated
  else pathPolicies relays minFinal

/-- MODEL-ONLY: the Go semantics of the CLTV sum, which wraps the cast and
every addition modulo 2^16. Used only to prove that D2 and D3 are the whole
difference from the intended rule. -/
def buildPathPoliciesGo (relays : List Relay) (minFinal : Nat) : Except Err PayInfo := do
  let p ← foldRelays relays.reverse 0 0 (minFinal % W16)
  .ok { p with cltv := p.cltv % W16 }

/-- The sum of the CLTV deltas of the relays. -/
def cltvSum : List Relay → Nat
  | [] => 0
  | r :: rs => r.cltv + cltvSum rs

/-- The sum of the base fees of the relays. -/
def baseSum : List Relay → Nat
  | [] => 0
  | r :: rs => r.base + baseSum rs

/-- The sum of the fee rates of the relays. -/
def rateSum : List Relay → Nat
  | [] => 0
  | r :: rs => r.rate + rateSum rs

end Bolt12
