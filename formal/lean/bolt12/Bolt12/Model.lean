/-
BOLT 12 receive: amount, quantity and price guards.

One `def` per Go function, one `Err` constructor per Go rejection site.
Go `uint64` values are `Nat` below `W64`; every `bits.Mul64` overflow guard
is an explicit branch on `a * b ≥ W64`. Line numbers are at #11857 (1d0b4c1ed).

The model states the Go behaviour, except `checkInvreqQuantity`, which
states the BOLT 12 reader rule that the Go code quotes at
bolt12/validate.go:723-731 (see FINDINGS.md, D1).
-/
namespace Bolt12

/-- 2^64: every Go `uint64` is below it. -/
def W64 : Nat := 18446744073709551616

/-- 2^32. -/
def W32 : Nat := 4294967296

/-- 2^16. -/
def W16 : Nat := 65536

/-- One constructor per Go rejection site. -/
inductive Err where
  /-- bolt12handler/generate.go:443 `bolt12.ErrQuantityZero`. -/
  | genQuantityZero
  /-- bolt12handler/generate.go:456 `errCurrencyConversion`. -/
  | genCurrency
  /-- bolt12handler/generate.go:461 `bolt12.ErrMissingAmount`. -/
  | genMissingAmount
  /-- bolt12handler/generate.go:476 `errAmountOverflow` (expectedOfferAmount). -/
  | amountOverflow
  /-- bolt12handler/reconstruct.go:255 `errCurrencyConversion`. -/
  | priceCurrency
  /-- bolt12handler/reconstruct.go:279 `errAmountBelowOffer`. -/
  | priceBelowOffer
  /-- bolt12handler/validate.go:154 `errCurrencyConversion`. -/
  | offerCurrency
  /-- bolt12/validate.go:835 `ErrQuantityWithoutMax`. -/
  | quantityWithoutMax
  /-- bolt12/validate.go:846 `ErrQuantityMissing`. -/
  | quantityMissing
  /-- bolt12/validate.go:856 `ErrQuantityZero`. -/
  | quantityZero
  /-- bolt12/validate.go:869 `ErrQuantityExceedsMax`. -/
  | quantityExceedsMax
  /-- bolt12/validate.go:608 `ErrAmountBelowExpected` "overflows uint64". -/
  | invreqAmountOverflow
  /-- bolt12/validate.go:613 `ErrAmountBelowExpected` "below expected". -/
  | invreqAmountBelow
  /-- bolt12/validate.go:739 `ErrMissingAmount`. -/
  | readerMissingAmount
  /-- bolt12/validate.go:1834 `ErrAmountBelowExpected` "overflows uint64". -/
  | invoiceAmountOverflow
  /-- bolt12/validate.go:1839 `ErrAmountBelowExpected` "below expected". -/
  | invoiceAmountBelow
  /-- routing/blindedpath/blinded_path.go:965 aggregate base fee overflows uint64. -/
  | baseFeeOverflow
  /-- routing/blindedpath/blinded_path.go:971 aggregate base fee exceeds uint32. -/
  | baseFeeExceeds
  /-- routing/blindedpath/blinded_path.go:1002 aggregate fee rate overflows uint64. -/
  | feeRateOverflow
  /-- routing/blindedpath/blinded_path.go:1008 aggregate fee rate exceeds uint32. -/
  | feeRateExceeds
  /-- routing/blindedpath/blinded_path.go:933 total CLTV delta exceeds the
  uint16 payinfo field (BOLT 4: the sums MUST not overflow). -/
  | cltvOverflow
  /-- routing/blindedpath/blinded_path.go:902 final CLTV delta exceeds the
  uint16 payinfo field. -/
  | finalCltvOverflow
  deriving DecidableEq, Repr

/-- The wire name of each constructor, used in vectors.jsonl. -/
def Err.name : Err → String
  | .genQuantityZero => "genQuantityZero"
  | .genCurrency => "genCurrency"
  | .genMissingAmount => "genMissingAmount"
  | .amountOverflow => "amountOverflow"
  | .priceCurrency => "priceCurrency"
  | .priceBelowOffer => "priceBelowOffer"
  | .offerCurrency => "offerCurrency"
  | .quantityWithoutMax => "quantityWithoutMax"
  | .quantityMissing => "quantityMissing"
  | .quantityZero => "quantityZero"
  | .quantityExceedsMax => "quantityExceedsMax"
  | .invreqAmountOverflow => "invreqAmountOverflow"
  | .invreqAmountBelow => "invreqAmountBelow"
  | .readerMissingAmount => "readerMissingAmount"
  | .invoiceAmountOverflow => "invoiceAmountOverflow"
  | .invoiceAmountBelow => "invoiceAmountBelow"
  | .baseFeeOverflow => "baseFeeOverflow"
  | .baseFeeExceeds => "baseFeeExceeds"
  | .feeRateOverflow => "feeRateOverflow"
  | .feeRateExceeds => "feeRateExceeds"
  | .cltvOverflow => "cltvOverflow"
  | .finalCltvOverflow => "finalCltvOverflow"

/-- The first failing guard of an ordered list, as Go returns it. -/
def firstFailure : List (Bool × Err) → Except Err Unit
  | [] => .ok ()
  | (bad, e) :: rest => if bad then .error e else firstFailure rest

/-- The price fields of an invoice request: the mirrored offer fields and
the invreq fields. `currency` is `offer_currency` present; its value is
never read by these guards. -/
structure Req where
  offerAmount : Option Nat
  currency : Bool
  qtyMax : Option Nat
  qty : Option Nat
  invreqAmount : Option Nat
  deriving DecidableEq, Repr

/-- The price fields of an invoice (bolt12/validate.go:1816). -/
structure Inv where
  offerAmount : Option Nat
  currency : Bool
  qty : Option Nat
  invoiceAmount : Option Nat
  deriving DecidableEq, Repr

/-- The price fields of a stored offer (reconstruct.go:250). -/
structure Offer where
  currency : Bool
  amount : Option Nat
  deriving DecidableEq, Repr

/-- The price fields of an invoice envelope. `quantity = 0` means no
invreq_quantity (generate.go:216). -/
structure Env where
  amount : Nat
  quantity : Nat
  deriving DecidableEq, Repr

/-- bolt12handler/generate.go:473 expectedOfferAmount. -/
def expectedOfferAmount (offerAmount quantity : Nat) : Except Err Nat :=
  if offerAmount * quantity ≥ W64 then .error .amountOverflow
  else .ok (offerAmount * quantity)

/-- bolt12handler/generate.go:438 computeInvoiceAmount. -/
def computeInvoiceAmount (r : Req) : Except Err Nat :=
  let q := r.qty.getD 1
  if q = 0 then .error .genQuantityZero
  else match r.invreqAmount with
    | some a => .ok a
    | none =>
      if r.currency then .error .genCurrency
      else match r.offerAmount with
        | none => .error .genMissingAmount
        | some o => expectedOfferAmount o q

/-- bolt12handler/reconstruct.go:250 checkOfferPrice. -/
def checkOfferPrice (o : Offer) (e : Env) : Except Err Unit :=
  if o.currency then .error .priceCurrency
  else match o.amount with
    | none => .ok ()
    | some a =>
      let q := if e.quantity = 0 then 1 else e.quantity
      match expectedOfferAmount a q with
      | .error err => .error err
      | .ok price => if e.amount < price then .error .priceBelowOffer else .ok ()

/-- bolt12/validate.go:829 checkInvreqQuantity, stated as the BOLT 12 reader
rule quoted at validate.go:723-731: with `offer_quantity_max` present the
request needs `invreq_quantity`; only a NON-ZERO maximum rejects a zero or
larger quantity. -/
def checkInvreqQuantity (qtyMax qty : Option Nat) : Except Err Unit :=
  match qtyMax, qty with
  | none, none => .ok ()
  | none, some _ => .error .quantityWithoutMax
  | some _, none => .error .quantityMissing
  | some m, some q =>
    firstFailure [(m != 0 && q == 0, .quantityZero),
                  (m != 0 && decide (q > m), .quantityExceedsMax)]

/-- MODEL-ONLY: the Go body of checkInvreqQuantity, which rejects a zero
quantity also under `offer_quantity_max = 0`. Used only to prove that the
pinned divergence D1 is the whole difference. -/
def checkInvreqQuantityGo (qtyMax qty : Option Nat) : Except Err Unit :=
  match qtyMax, qty with
  | none, none => .ok ()
  | none, some _ => .error .quantityWithoutMax
  | some _, none => .error .quantityMissing
  | some m, some q =>
    firstFailure [(q == 0, .quantityZero),
                  (m != 0 && decide (q > m), .quantityExceedsMax)]

/-- bolt12/validate.go:579 checkInvreqAmountMeetsOffer. -/
def checkInvreqAmountMeetsOffer (r : Req) : Except Err Unit :=
  match r.offerAmount, r.invreqAmount with
  | some o, some a =>
    if r.currency then .ok ()
    else
      let q := r.qty.getD 1
      firstFailure [(decide (o * q ≥ W64), .invreqAmountOverflow),
                    (decide (a < o * q), .invreqAmountBelow)]
  | _, _ => .ok ()

/-- bolt12/validate.go:1816 checkInvoiceAmountMeetsOffer. -/
def checkInvoiceAmountMeetsOffer (i : Inv) : Except Err Unit :=
  match i.offerAmount with
  | none => .ok ()
  | some o =>
    if i.currency then .ok ()
    else
      let q := i.qty.getD 1
      let a := i.invoiceAmount.getD 0
      firstFailure [(decide (o * q ≥ W64), .invoiceAmountOverflow),
                    (decide (a < o * q), .invoiceAmountBelow)]

/-- The price guards of ValidateInvoiceRequestRead for a response to an
offer, in Go order (bolt12/validate.go:722-742). The rest of the reader
(keys, TLV ranges, features, chain, UTF-8, signature) is held valid. -/
def readerPrice (r : Req) : Except Err Unit := do
  checkInvreqQuantity r.qtyMax r.qty
  checkInvreqAmountMeetsOffer r
  firstFailure [(r.offerAmount.isNone && r.invreqAmount.isNone,
                 .readerMissingAmount)]

/-- bolt12handler/validate.go:153 the currency guard of
validateInvoiceRequestForOffer (offer enabled and unexpired). -/
def offerSide (r : Req) : Except Err Unit :=
  firstFailure [(r.currency, .offerCurrency)]

/-- MODEL-ONLY composition: the price path of Handler.issueInvoice
(handler.go:313-326 then generate.go:199). Each part is replayed against
Go; the composition itself is not. The key epoch check of the offer path
id (handler.go:303) and the wait for the best block height (handler.go:330)
read no price field and are held passing. -/
def issuePrice (r : Req) : Except Err Nat := do
  readerPrice r
  offerSide r
  computeInvoiceAmount r

/-- The envelope that GenerateInvoice writes for an accepted request
(generate.go:215-216). Its creation height (generate.go:218) is not a
price field. -/
def envelopeOf (r : Req) (amount : Nat) : Env :=
  { amount := amount, quantity := r.qty.getD 0 }

/-- The offer that the request mirrors. The handler found it by the offer
hash of the request, so its fields equal the mirrored ones. -/
def offerOf (r : Req) : Offer :=
  { currency := r.currency, amount := r.offerAmount }

end Bolt12
