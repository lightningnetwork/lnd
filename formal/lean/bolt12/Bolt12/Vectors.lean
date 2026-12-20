/-
Vector generation from the same definitions the theorems are about. One
JSON object per line: kind, id, in, out. `out` is {"ok":...} or
{"err":"<Err constructor>"}.
-/
import Bolt12.Enum

namespace Bolt12

def jNat (n : Nat) : String := toString n

def jOpt : Option Nat → String
  | none => "null"
  | some n => toString n

def jBool (b : Bool) : String := if b then "true" else "false"

def jStr (s : String) : String := "\"" ++ s ++ "\""

def jObj (fields : List (String × String)) : String :=
  "{" ++ ",".intercalate (fields.map fun (k, v) => jStr k ++ ":" ++ v) ++ "}"

def idOpt : Option Nat → String
  | none => "-"
  | some n => toString n

def jOut {α : Type} (show_ : α → String) : Except Err α → String
  | .ok a => jObj [("ok", show_ a)]
  | .error e => jObj [("err", jStr e.name)]

def jUnit (_ : Unit) : String := "true"

def jPayInfo (p : PayInfo) : String :=
  jObj [("base", jNat p.base), ("rate", jNat p.rate), ("cltv", jNat p.cltv)]

def jRelay (r : Relay) : String :=
  jObj [("base", jNat r.base), ("rate", jNat r.rate), ("cltv", jNat r.cltv)]

def idRelays (rs : List Relay) : String :=
  "[" ++ ",".intercalate (rs.map fun r =>
    toString r.base ++ ":" ++ toString r.rate ++ ":" ++ toString r.cltv) ++ "]"

def line (kind id inp out : String) : String :=
  jObj [("kind", jStr kind), ("id", jStr (kind ++ "/" ++ id)), ("in", inp),
        ("out", out)]

def jReq (r : Req) : String :=
  jObj [("offer_amount", jOpt r.offerAmount), ("currency", jBool r.currency),
        ("qty_max", jOpt r.qtyMax), ("qty", jOpt r.qty),
        ("invreq_amount", jOpt r.invreqAmount)]

def idReq (r : Req) : String :=
  "o=" ++ idOpt r.offerAmount ++ ",c=" ++ jBool r.currency ++ ",m=" ++
    idOpt r.qtyMax ++ ",q=" ++ idOpt r.qty ++ ",a=" ++ idOpt r.invreqAmount

def vExpected : List String :=
  (prod dom64 dom64).map fun (a, q) =>
    line "expected_offer_amount" ("o=" ++ jNat a ++ ",q=" ++ jNat q)
      (jObj [("offer_amount", jNat a), ("quantity", jNat q)])
      (jOut jNat (expectedOfferAmount a q))

def vCompute : List String :=
  reqsCompute.map fun r =>
    line "compute_invoice_amount" (idReq r) (jReq r)
      (jOut jNat (computeInvoiceAmount r))

def vPrice : List String :=
  offerEnvs.map fun (o, e) =>
    line "check_offer_price"
      ("c=" ++ jBool o.currency ++ ",o=" ++ idOpt o.amount ++ ",q=" ++
        jNat e.quantity ++ ",a=" ++ jNat e.amount)
      (jObj [("currency", jBool o.currency), ("offer_amount", jOpt o.amount),
             ("quantity", jNat e.quantity), ("amount", jNat e.amount)])
      (jOut jUnit (checkOfferPrice o e))

def vQuantity : List String :=
  (prod (opt dom64) (opt dom64)).map fun (m, q) =>
    line "invreq_quantity" ("m=" ++ idOpt m ++ ",q=" ++ idOpt q)
      (jObj [("qty_max", jOpt m), ("qty", jOpt q)])
      (jOut jUnit (checkInvreqQuantity m q))

def vInvreqAmount : List String :=
  reqsCodec.map fun r =>
    line "invreq_amount_meets_offer" (idReq r) (jReq r)
      (jOut jUnit (checkInvreqAmountMeetsOffer r))

def vInvoiceAmount : List String :=
  invs.map fun i =>
    line "invoice_amount_meets_offer"
      ("o=" ++ idOpt i.offerAmount ++ ",c=" ++ jBool i.currency ++ ",q=" ++
        idOpt i.qty ++ ",a=" ++ idOpt i.invoiceAmount)
      (jObj [("offer_amount", jOpt i.offerAmount), ("currency", jBool i.currency),
             ("qty", jOpt i.qty), ("invoice_amount", jOpt i.invoiceAmount)])
      (jOut jUnit (checkInvoiceAmountMeetsOffer i))

def vReader : List String :=
  reqsReader.map fun r =>
    line "reader_price" (idReq r) (jReq r) (jOut jUnit (readerPrice r))

def vBaseFee : List String :=
  (prod dom32 (prod domBase dom32)).map fun (c, b, f) =>
    line "base_fee_step" ("c=" ++ jNat c ++ ",b=" ++ jNat b ++ ",f=" ++ jNat f)
      (jObj [("cur", jNat c), ("base", jNat b), ("rate", jNat f)])
      (jOut jNat (baseFeeStep c b f))

def vFeeRate : List String :=
  (prod dom32 dom32).map fun (c, f) =>
    line "fee_rate_step" ("c=" ++ jNat c ++ ",f=" ++ jNat f)
      (jObj [("cur", jNat c), ("rate", jNat f)])
      (jOut jNat (feeRateStep c f))

def vPolicies : List String :=
  (prod domFinal (paths relayAtoms)).map fun (m, rs) =>
    line "path_policies" ("m=" ++ jNat m ++ ",r=" ++ idRelays rs)
      (jObj [("min_final", jNat m),
             ("relays", "[" ++ ",".intercalate (rs.map jRelay) ++ "]")])
      (jOut jPayInfo (pathPolicies rs m))

def vBlindedPath : List String :=
  (prod domMinFinal (paths relayAtomsWire)).map fun (m, rs) =>
    line "blinded_path" ("m=" ++ jNat m ++ ",r=" ++ idRelays rs)
      (jObj [("min_final", jNat m),
             ("relays", "[" ++ ",".intercalate (rs.map jRelay) ++ "]")])
      (jOut jPayInfo (buildPathPolicies rs m))

def allVectors : List String :=
  vExpected ++ vCompute ++ vPrice ++ vQuantity ++ vInvreqAmount ++
    vInvoiceAmount ++ vReader ++ vBaseFee ++ vFeeRate ++ vPolicies ++
    vBlindedPath

end Bolt12
