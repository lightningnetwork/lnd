/-
Bounded domains. Each width gets 0, 1, 2, max-1 and max, plus the values
where the products and the uint32/uint16 fields cross a width.
-/
import Bolt12.Path

namespace Bolt12

/-- uint64 values: 0, 1, 2, a typical price, 2^32-1, 2^32, max-1, max.
(2^32-1)*2^32 fits a uint64 and 2^32*2^32 does not. -/
def dom64 : List Nat :=
  [0, 1, 2, 1000, W32 - 1, W32, W64 - 2, W64 - 1]

/-- uint32 values: 0, 1, 2, 10^6-1, 10^6 (the fee unit), max-1, max. -/
def dom32 : List Nat :=
  [0, 1, 2, 999999, 1000000, W32 - 2, W32 - 1]

/-- uint16 values: 0, 1, 2, a typical delta, max-1, max. -/
def dom16 : List Nat :=
  [0, 1, 2, 144, W16 - 2, W16 - 1]

/-- Base fees (uint64): the uint64 domain plus the two values around the
point where base * 10^6 crosses 2^64. -/
def domBase : List Nat :=
  dom64 ++ [(W64 - 1) / 1000000, (W64 - 1) / 1000000 + 1]

/-- MinFinalCLTVExpiryDelta for calcBlindedPathPolicies: a uint32 checked
against the uint16 payinfo field, so both widths' boundaries. -/
def domFinal : List Nat :=
  dom16 ++ [W16, W32 - 2, W32 - 1]

/-- MinFinalCLTVExpiryDelta for the whole-path replay. -/
def domMinFinal : List Nat :=
  [0, 1, 144, W16 - 1, W16, W32 - 1]

def opt (xs : List Nat) : List (Option Nat) := none :: xs.map some

def bools : List Bool := [false, true]

/-- Cartesian product. -/
def prod {α β : Type} (xs : List α) (ys : List β) : List (α × β) :=
  xs.flatMap fun x => ys.map fun y => (x, y)

/-- With offer_currency the codec guards stop before any arithmetic, so a
currency row keeps the quantity grid and one price and amount. -/
def currencyRow (c : Bool) (o a : Option Nat) : Bool :=
  !c || ((o == none || o == some 1000) && (a == none || a == some 0))

/-- Requests for the codec guards: every field over its domain. -/
def reqsCodec : List Req :=
  ((prod (opt dom64) (prod bools (prod (opt dom64) (opt dom64)))).filter
    fun (o, c, _, a) => currencyRow c o a).map
    fun (o, c, q, a) =>
      { offerAmount := o, currency := c, qtyMax := none, qty := q,
        invreqAmount := a }

/-- Requests for computeInvoiceAmount: invreq_amount only passes through,
so it takes absent, 0, 1 and max. -/
def reqsCompute : List Req :=
  (prod (opt [0, 1, W64 - 1]) (prod (opt dom64) (prod bools (opt dom64)))).map
    fun (a, q, c, o) =>
      { offerAmount := o, currency := c, qtyMax := none, qty := q,
        invreqAmount := a }

/-- Requests for the reader composite. Each field takes the values around
the others: a price of 1000 with amounts 999 and 1000 and quantities 1 and
2, plus the zero and max boundaries. -/
def reqsReader : List Req :=
  (prod (opt [0, 1, 1000, W64 - 1])
    (prod bools
      (prod (opt [0, 1, 2, W64 - 1])
        (prod (opt [0, 1, 2, W32, W64 - 1]) (opt [0, 999, 1000, W64 - 1]))))).map
    fun (o, c, m, q, a) =>
      { offerAmount := o, currency := c, qtyMax := m, qty := q,
        invreqAmount := a }

def invs : List Inv :=
  ((prod (opt dom64) (prod bools (prod (opt dom64) (opt dom64)))).filter
    fun (o, c, _, a) => currencyRow c o a).map
    fun (o, c, q, a) =>
      { offerAmount := o, currency := c, qty := q, invoiceAmount := a }

def offerEnvs : List (Offer × Env) :=
  ((prod bools (prod (opt dom64) (prod dom64 dom64))).filter
    fun (c, o, _, a) => currencyRow c o (some a)).map
    fun (c, o, q, a) => ({ currency := c, amount := o }, { amount := a, quantity := q })

/-- Relay atoms: zero, one, typical, and each field at max-1 or max with the
others zero. -/
def relayAtoms : List Relay :=
  [⟨0, 0, 0⟩, ⟨1, 1, 1⟩, ⟨1000, 100, 144⟩,
   ⟨0, 0, W16 - 2⟩, ⟨0, 0, W16 - 1⟩,
   ⟨W32 - 1, 0, 0⟩, ⟨0, W32 - 1, 0⟩, ⟨W64 - 1, 0, 0⟩]

/-- Relay atoms that a channel_update can carry (uint32 base fee), for the
whole-path replay. -/
def relayAtomsWire : List Relay :=
  [⟨0, 0, 0⟩, ⟨1000, 100, 144⟩, ⟨0, 0, W16 - 1⟩, ⟨W32 - 1, W32 - 1, 0⟩]

/-- Every list of length 0, 1 or 2 over the atoms. -/
def paths (atoms : List Relay) : List (List Relay) :=
  [[]] ++ atoms.map (fun a => [a]) ++
    (prod atoms atoms).map fun (a, b) => [a, b]

end Bolt12
