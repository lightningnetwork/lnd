module
public import Lnd.Spec.InvoiceStep
@[expose] public section
/-
The rules of `invoices/invfsm/rules.go` as pure functions, one per Go function,
and what they allow. `apply` at the end is a model of what the caller does to
the row for each decision. It is not tied to the Go code by a proof.
-/
namespace InvFsm

structure Payment where
  key : Key := {}
  set : Bool := false
  amp : Bool := false
  blankSetID : Bool := false
  addrOk : Bool := false
  keysend : Bool := false
  cancelSet : Bool := false
  amt : W := 0
  total : W := 0
  expiry : W := 0
  height : W := 0
  rejectDelta : W := 0
deriving DecidableEq, Repr

def refuse (why : W) : Decision := { act := ActNone, why }

/-- An HTLC of the set that is held. -/
def Htlc.inSet (h : Htlc) : Bool := h.mine && h.state == HtlcAccepted

def minExpiry (r : Row) (p : Payment) : W :=
  if p.rejectDelta < r.cltvDelta then p.height + r.cltvDelta else p.height + p.rejectDelta

def setHas (htlcs : List Htlc) (state : W) : Bool :=
  htlcs.any (fun h => h.mine && h.state == state)

def sameTotal (htlcs : List Htlc) (total : W) : Bool :=
  !htlcs.any (fun h => h.mine && h.state == HtlcAccepted && h.total != total)

def setAmt (htlcs : List Htlc) : W :=
  htlcs.foldl (fun sum h => if h.mine && h.state == HtlcAccepted then sum + h.amt else sum) 0

def allExpireAfter (htlcs : List Htlc) (low : W) : Bool :=
  !htlcs.any (fun h => h.mine && h.state == HtlcAccepted && decide (h.expiry < low))

def collecting (htlcs : List Htlc) : Bool :=
  htlcs.any (fun h => h.state == HtlcAccepted && decide (h.total > 0))

def released (htlcs : List Htlc) : Bool := htlcs.any (fun h => releasedState h.state)

def decideSet (r : Row) (p : Payment) : Decision :=
  if r.amp != p.amp then refuse ReasonType
  else if r.state != InvoiceOpen then refuse ReasonNotOpen
  else if !p.addrOk then refuse ReasonAddress
  else if p.total == 0 || p.total < r.value then refuse ReasonTotalLow
  else if setHas r.htlcs HtlcSettled then refuse ReasonNotOpen
  else if !sameTotal r.htlcs p.total then refuse ReasonTotalMismatch
  else
    let low := minExpiry r p
    if p.expiry < low then refuse ReasonExpiry
    else
      let complete := decide (setAmt r.htlcs + p.amt ≥ p.total)
      if complete && !allExpireAfter r.htlcs low then { act := ActCancelSet, why := ReasonSetExpiry }
      else if p.amp && p.blankSetID then refuse ReasonAmpError
      else if !complete then { act := ActJoin }
      else if r.hold then { act := ActAccept }
      else if !r.amp && !r.hasPreimage then refuse ReasonType
      else { act := ActRelease }

def decideSingle (r : Row) (p : Payment) : Decision :=
  if r.amp || r.blinded then refuse ReasonType
  else if r.state == InvoiceCanceled then refuse ReasonWasCanceled
  else if p.amt < r.value then refuse ReasonAmount
  else if r.needsAddr && !p.keysend then refuse ReasonAddress
  else if collecting r.htlcs then refuse ReasonMppInProgress
  else if p.expiry < minExpiry r p then refuse ReasonExpiry
  else if r.state == InvoiceAccepted then { act := ActJoin }
  else if r.state == InvoiceOpen && r.hold then { act := ActAccept }
  else if !r.hasPreimage then refuse ReasonType
  else if r.state != InvoiceOpen then { act := ActJoin }
  else { act := ActRelease }

def decidePay (r : Row) (p : Payment) : Decision :=
  if (find r.htlcs p.key).isSome then refuse ReasonRecorded
  else if p.cancelSet then
    if r.state != InvoiceOpen then refuse ReasonNotOpen
    else { act := ActCancelSet, why := ReasonExternal }
  else if p.amp && !p.set then refuse ReasonAmpError
  else if p.set then decideSet r p
  else decideSingle r p

def decideSettle (r : Row) : Decision :=
  if r.state == InvoiceOpen then refuse ReasonStillOpen
  else if r.state == InvoiceCanceled then refuse ReasonWasCanceled
  else if r.state != InvoiceAccepted then refuse ReasonSettled
  else { act := ActSettle }

def decideCancel (r : Row) (force : Bool) : Decision :=
  if r.state == InvoiceCanceled then refuse ReasonWasCanceled
  else if r.state == InvoicePending || r.state == InvoiceSettled then refuse ReasonSettled
  else if r.state == InvoiceAccepted && !force then refuse ReasonNone
  else if released r.htlcs then refuse ReasonSettled
  else { act := ActCancelInvoice, why := ReasonCanceled }

/-- The record of the HTLC has the state. -/
def recordIs (r : Row) (key : Key) (state : W) : Bool :=
  (find r.htlcs key).any (fun h => h.state == state)

def decideTimeout (r : Row) (key : Key) : Decision :=
  if r.state != InvoiceOpen || !recordIs r key HtlcAccepted then refuse ReasonNone
  else { act := ActCancelHtlc, why := ReasonTimeout }

def decideExpire (r : Row) (key : Key) : Decision :=
  if !recordIs r key HtlcAccepted then refuse ReasonNone
  else if r.state == InvoiceAccepted then { act := ActCancelInvoice, why := ReasonExpiry }
  else { act := ActCancelHtlc, why := ReasonExpiry }

def decideOutcome (r : Row) (key : Key) : Decision :=
  if !recordIs r key HtlcPending then refuse ReasonNone else { act := ActFinalize }

/-! ## What a payment has to have -/

/-- The next case of a rule, if this one does not do what we look for. -/
theorem skip {c : Prop} [Decidable c] {a b : Decision} {P : W → Prop}
    (h : P (if c then a else b).act) (ha : ¬ P a.act) : ¬ c ∧ P b.act := by
  by_cases hc : c
  · rw [ite_eq_left hc] at h; exact absurd h ha
  · rw [ite_eq_right hc] at h; exact ⟨hc, h⟩

/-- The act takes the HTLC. -/
def Takes (a : W) : Prop := a = ActJoin ∨ a = ActAccept ∨ a = ActRelease

instance (a : W) : Decidable (Takes a) := by unfold Takes; infer_instance

theorem refuse_takes (why) : ¬ Takes (refuse why).act := by simp only [refuse]; decide

/-- What an HTLC of a set needs. [S-SET-2, S-SET-3, S-PRE-2] -/
theorem set_taken (r : Row) (p : Payment) (h : Takes (decideSet r p).act) :
    r.state = InvoiceOpen ∧ r.amp = p.amp ∧ p.addrOk = true ∧ p.total ≠ 0 ∧ r.value ≤ p.total ∧
    setHas r.htlcs HtlcSettled = false ∧ minExpiry r p ≤ p.expiry ∧
    (∀ x ∈ r.htlcs, x.inSet = true → x.total = p.total) ∧
    ((decideSet r p).act = ActJoin → setAmt r.htlcs + p.amt < p.total) ∧
    ((decideSet r p).act ≠ ActJoin → p.total ≤ setAmt r.htlcs + p.amt ∧
      ∀ x ∈ r.htlcs, x.inSet = true → minExpiry r p ≤ x.expiry) ∧
    ((decideSet r p).act = ActAccept → r.hold = true) ∧
    ((decideSet r p).act = ActRelease →
      r.hold = false ∧ (r.amp = true ∨ r.hasPreimage = true)) := by
  generalize hd : (decideSet r p).act = a at h ⊢
  unfold decideSet at hd; dsimp only at hd; rw [← hd] at h
  have key : ∀ x ∈ r.htlcs, x.inSet = true → x.mine = true ∧ x.state = HtlcAccepted := by
    intro x _ hi; simpa [Htlc.inSet] using hi
  obtain ⟨h1, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h1] at hd
  obtain ⟨h2, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h2] at hd
  obtain ⟨h3, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h3] at hd
  obtain ⟨h4, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h4] at hd
  obtain ⟨h5, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h5] at hd
  obtain ⟨h6, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h6] at hd
  obtain ⟨h7, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h7] at hd
  obtain ⟨h8, h⟩ := skip h (by decide); rw [ite_eq_right h8] at hd
  obtain ⟨h9, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h9] at hd
  have e4 : p.total ≠ 0 ∧ r.value ≤ p.total := by simpa using h4
  have e6 : ∀ x ∈ r.htlcs, x.inSet = true → x.total = p.total := by
    intro x hx hi; obtain ⟨k1, k2⟩ := key x hx hi
    have : sameTotal r.htlcs p.total = true := by simpa using h6
    simp only [sameTotal, Bool.not_eq_true', List.any_eq_false] at this
    simpa [k1, k2] using this x hx
  refine ⟨by simpa using h2, by simpa using h1, by simpa using h3, e4.1, e4.2, by simpa using h5,
    by simpa using h7, e6, ?_⟩
  by_cases hc : p.total ≤ setAmt r.htlcs + p.amt
  · have hl : ∀ x ∈ r.htlcs, x.inSet = true → minExpiry r p ≤ x.expiry := by
      intro x hx hi; obtain ⟨k1, k2⟩ := key x hx hi
      have : allExpireAfter r.htlcs (minExpiry r p) = true := by simpa [hc] using h8
      simp only [allExpireAfter, Bool.not_eq_true', List.any_eq_false] at this
      simpa [k1, k2] using this x hx
    rw [ite_eq_right (by simpa using hc)] at h hd
    by_cases hh : r.hold = true
    · rw [ite_eq_left hh] at hd; subst hd
      exact ⟨fun h => absurd h (by decide), fun _ => ⟨hc, hl⟩, fun _ => hh,
        fun h => absurd h (by decide)⟩
    · rw [ite_eq_right hh] at h hd
      obtain ⟨h10, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h10] at hd; subst hd
      refine ⟨fun h => absurd h (by decide), fun _ => ⟨hc, hl⟩, fun h => absurd h (by decide),
        fun _ => ⟨by simpa using hh, ?_⟩⟩
      cases ha : r.amp
      · right; simpa [ha] using h10
      · exact .inl rfl
  · rw [ite_eq_left (by simpa using hc)] at hd; subst hd
    exact ⟨fun _ => by simpa using hc, fun h => absurd rfl h, fun h => absurd h (by decide),
      fun h => absurd h (by decide)⟩

/-- What an HTLC without a set needs. [S-SET-5, S-PRE-3] -/
theorem single_taken (r : Row) (p : Payment) (h : Takes (decideSingle r p).act) :
    r.amp = false ∧ r.blinded = false ∧ r.state ≠ InvoiceCanceled ∧ r.value ≤ p.amt ∧
    (r.needsAddr = true → p.keysend = true) ∧ collecting r.htlcs = false ∧
    minExpiry r p ≤ p.expiry ∧
    ((decideSingle r p).act = ActAccept → r.state = InvoiceOpen ∧ r.hold = true) ∧
    ((decideSingle r p).act = ActRelease →
      r.state = InvoiceOpen ∧ r.hold = false ∧ r.hasPreimage = true) ∧
    ((decideSingle r p).act = ActJoin → r.state ≠ InvoiceOpen) := by
  generalize hd : (decideSingle r p).act = a at h ⊢
  unfold decideSingle at hd; rw [← hd] at h
  obtain ⟨h1, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h1] at hd
  obtain ⟨h2, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h2] at hd
  obtain ⟨h3, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h3] at hd
  obtain ⟨h4, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h4] at hd
  obtain ⟨h5, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h5] at hd
  obtain ⟨h6, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h6] at hd
  have e1 : r.amp = false ∧ r.blinded = false := by simpa using h1
  refine ⟨e1.1, e1.2, by simpa using h2, by simpa using h3, by simpa using h4, by simpa using h5,
    by simpa using h6, ?_⟩
  by_cases a1 : r.state = InvoiceAccepted
  · rw [ite_eq_left (by simpa using a1)] at hd; subst hd
    exact ⟨fun h => absurd h (by decide), fun h => absurd h (by decide), fun _ => by
      rw [a1]; decide⟩
  rw [ite_eq_right (by simpa using a1)] at h hd
  by_cases a2 : r.state = InvoiceOpen
  · by_cases a3 : r.hold = true
    · rw [ite_eq_left (by simp [a2, a3])] at hd; subst hd
      exact ⟨fun _ => ⟨a2, a3⟩, fun h => absurd h (by decide), fun h => absurd h (by decide)⟩
    · rw [ite_eq_right (by simp [a3])] at h hd
      obtain ⟨h7, h⟩ := skip h (refuse_takes _)
      rw [ite_eq_right h7, ite_eq_right (by simp [a2])] at hd; subst hd
      exact ⟨fun h => absurd h (by decide),
        fun _ => ⟨a2, by simpa using a3, by simpa using h7⟩, fun h => absurd h (by decide)⟩
  · rw [ite_eq_right (by simp [a2])] at h hd
    obtain ⟨h7, h⟩ := skip h (refuse_takes _)
    rw [ite_eq_right h7, ite_eq_left (by simpa using a2)] at hd; subst hd
    exact ⟨fun h => absurd h (by decide), fun h => absurd h (by decide), fun _ => a2⟩

/-- An HTLC that is taken has no record yet and leaves enough time. [S-OUT-4] -/
theorem pay_taken (r : Row) (p : Payment) (h : Takes (decidePay r p).act) :
    find r.htlcs p.key = none ∧ minExpiry r p ≤ p.expiry ∧ (p.amp = true → p.set = true) ∧
    decidePay r p = if p.set then decideSet r p else decideSingle r p := by
  generalize hd : decidePay r p = d at h ⊢
  unfold decidePay at hd; rw [← hd] at h
  obtain ⟨h1, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h1] at hd
  have h2 : ¬ p.cancelSet = true := by
    intro hc; rw [ite_eq_left hc] at h
    obtain ⟨_, h⟩ := skip h (refuse_takes _); exact absurd h (by decide)
  rw [ite_eq_right h2] at h hd
  obtain ⟨h3, h⟩ := skip h (refuse_takes _); rw [ite_eq_right h3] at hd
  refine ⟨by simpa using h1, ?_, by simpa using h3, hd.symm⟩
  split at h
  · exact (set_taken r p h).2.2.2.2.2.2.1
  · exact (single_taken r p h).2.2.2.2.2.2.1

/-! ## The row after a decision -/

def Htlc.become (h : Htlc) (state : W) : Htlc := { h with state }

/-- Moves the held HTLCs that satisfy a condition to a state. -/
def moveHeld (htlcs : List Htlc) (cond : Htlc → Bool) (state : W) : List Htlc :=
  htlcs.map (fun h => if h.state == HtlcAccepted && cond h then h.become state else h)

/-- The state of an invoice after a final outcome. Once no HTLC waits for one, the
invoice is settled, or canceled if a released HTLC was lost. -/
def finalState (state : W) (htlcs : List Htlc) : W :=
  if state == InvoicePending && !htlcs.any (fun h => h.state == HtlcPending) then
    if htlcs.any (fun h => h.state == HtlcLost) then InvoiceCanceled else InvoiceSettled
  else state

/-- The row after a decision about a request with an HTLC. -/
def apply (r : Row) (d : Decision) (new : Htlc) (paid : Bool) : Row :=
  if d.act == ActJoin then
    let state := if r.state == InvoiceOpen || r.state == InvoiceAccepted
      then HtlcAccepted else HtlcPending
    { r with htlcs := r.htlcs ++ [new.become state] }
  else if d.act == ActAccept then
    { r with state := InvoiceAccepted, htlcs := r.htlcs ++ [new.become HtlcAccepted] }
  else if d.act == ActRelease then
    { r with
      state := if r.amp then r.state else InvoicePending
      htlcs := moveHeld r.htlcs (·.mine) HtlcPending ++ [new.become HtlcPending] }
  else if d.act == ActCancelSet then
    { r with htlcs := moveHeld r.htlcs (·.mine) HtlcCanceled }
  else if d.act == ActCancelHtlc then
    { r with htlcs := moveHeld r.htlcs (·.key == new.key) HtlcCanceled }
  else if d.act == ActCancelInvoice then
    { r with state := InvoiceCanceled, htlcs := moveHeld r.htlcs (fun _ => true) HtlcCanceled }
  else if d.act == ActSettle then
    { r with state := InvoicePending, htlcs := moveHeld r.htlcs (fun _ => true) HtlcPending }
  else if d.act == ActFinalize then
    let htlcs := r.htlcs.map (fun h => if h.key == new.key && h.state == HtlcPending
      then h.become (if paid then HtlcSettled else HtlcLost) else h)
    { r with state := finalState r.state htlcs, htlcs }
  else r

/-- The decisions that the rules can take on a row. -/
inductive Decided (r : Row) : Decision → Prop where
  | pay (p) : Decided r (decidePay r p)
  | settle : Decided r (decideSettle r)
  | cancel (force) : Decided r (decideCancel r force)
  | timeout (key) : Decided r (decideTimeout r key)
  | expire (key) : Decided r (decideExpire r key)
  | outcome (key) : Decided r (decideOutcome r key)

/-- The moves of an invoice. [S-INV-1] -/
def Moves (a b : W) : Prop :=
  a = b ∨ (a = InvoiceOpen ∧ (b = InvoiceAccepted ∨ b = InvoicePending ∨ b = InvoiceCanceled)) ∨
  (a = InvoiceAccepted ∧ (b = InvoicePending ∨ b = InvoiceCanceled)) ∨
  (a = InvoicePending ∧ (b = InvoiceSettled ∨ b = InvoiceCanceled))

/-- What a payment can do. -/
def PayAct (a : W) : Prop :=
  a = ActNone ∨ a = ActCancelSet ∨ a = ActJoin ∨ a = ActAccept ∨ a = ActRelease

instance (a : W) : Decidable (PayAct a) := by unfold PayAct; infer_instance

theorem either {c : Prop} [Decidable c] {a b : Decision} {P : W → Prop} (ha : P a.act)
    (hb : P b.act) : P (if c then a else b).act := by
  by_cases hc : c
  · rw [ite_eq_left hc]; exact ha
  · rw [ite_eq_right hc]; exact hb

theorem pay_acts (r : Row) (p : Payment) : PayAct (decidePay r p).act := by
  have hr : ∀ why, PayAct (refuse why).act := fun _ => .inl rfl
  have h1 : PayAct (decideSet r p).act := by
    unfold decideSet
    exact either (hr _) <| either (hr _) <| either (hr _) <| either (hr _) <| either (hr _) <|
      either (hr _) <| either (hr _) <| either (by decide) <| either (hr _) <|
      either (by decide) <| either (by decide) <| either (hr _) (by decide)
  have h2 : PayAct (decideSingle r p).act := by
    unfold decideSingle
    exact either (hr _) <| either (hr _) <| either (hr _) <| either (hr _) <| either (hr _) <|
      either (hr _) <| either (by decide) <| either (by decide) <| either (hr _) <|
      either (by decide) (by decide)
  unfold decidePay
  exact either (hr _) <| either (either (hr _) (by decide)) <| either (hr _) <| either h1 h2

/-- What the state of the row has to be for a decision. -/
theorem decided_state (r : Row) (d : Decision) (hd : Decided r d) :
    (d.act = ActJoin → r.state ≠ InvoiceCanceled) ∧
    (d.act = ActAccept → r.state = InvoiceOpen) ∧
    (d.act = ActRelease → r.state = InvoiceOpen) ∧
    (d.act = ActSettle → r.state = InvoiceAccepted) ∧
    (d.act = ActCancelInvoice → r.state ≠ InvoicePending ∧ r.state ≠ InvoiceSettled ∧
      r.state ≠ InvoiceCanceled) := by
  cases hd with
  | pay p =>
    by_cases ht : Takes (decidePay r p).act
    · obtain ⟨_, _, _, he⟩ := pay_taken r p ht
      rw [he] at ht ⊢; split at ht
      · rename_i hs; simp only [hs, ite_true]
        have := (set_taken r p ht).1; rw [this]
        refine ⟨fun _ => by decide, fun _ => rfl, fun _ => rfl, fun h => ?_, fun h => ?_⟩ <;>
          rw [h] at ht <;> exact absurd ht (by decide)
      · rename_i hs; simp only [hs]
        have := single_taken r p ht
        refine ⟨fun _ => this.2.2.1, fun h => (this.2.2.2.2.2.2.2.1 h).1,
          fun h => (this.2.2.2.2.2.2.2.2.1 h).1, fun h => ?_, fun h => ?_⟩ <;>
          simp only [Bool.false_eq_true, ite_false] at h <;>
          rw [h] at ht <;> exact absurd ht (by decide)
    · have hp := pay_acts r p
      refine ⟨fun h => absurd (.inl h) ht, fun h => absurd (.inr (.inl h)) ht,
        fun h => absurd (.inr (.inr h)) ht, fun h => ?_, fun h => ?_⟩ <;>
        rw [h] at hp <;> exact absurd hp (by decide)
  | _ =>
    simp only [decideSettle, decideCancel, decideTimeout, decideExpire, decideOutcome]
    repeat' split
    all_goals refine ⟨?_, ?_, ?_, ?_, ?_⟩ <;> intro h <;>
      first
        | exact absurd h (by simp only [refuse]; decide)
        | (simp_all; try decide)

/-- An invoice with a state that the store knows. -/
def Row.Known (r : Row) : Prop :=
  r.state = InvoiceOpen ∨ r.state = InvoiceAccepted ∨ r.state = InvoicePending ∨
  r.state = InvoiceSettled ∨ r.state = InvoiceCanceled

theorem final_moves (state : W) (htlcs : List Htlc) : Moves state (finalState state htlcs) := by
  unfold finalState
  split
  · rename_i h; simp only [Bool.and_eq_true, beq_iff_eq] at h
    split
    · exact .inr (.inr (.inr ⟨h.1, .inr rfl⟩))
    · exact .inr (.inr (.inr ⟨h.1, .inl rfl⟩))
  · exact .inl rfl

/-- Every decision moves the invoice along its states. [S-INV-1] -/
theorem invoice_moves (r : Row) (d : Decision) (hd : Decided r d) (known : r.Known) (new paid) :
    Moves r.state (apply r d new paid).state := by
  obtain ⟨_, h2, h3, h7, h6⟩ := decided_state r d hd
  unfold apply; dsimp only
  split
  · exact .inl rfl
  split
  · rename_i h; rw [h2 (beq_iff_eq.1 h)]; exact .inr (.inl ⟨rfl, .inl rfl⟩)
  split
  · rename_i h; dsimp only; split
    · exact .inl rfl
    · rw [h3 (beq_iff_eq.1 h)]; exact .inr (.inl ⟨rfl, .inr (.inl rfl)⟩)
  split
  · exact .inl rfl
  split
  · exact .inl rfl
  split
  · rename_i h; obtain ⟨a, b, c⟩ := h6 (beq_iff_eq.1 h)
    rcases known with h | h | h | h | h
    · exact .inr (.inl ⟨h, .inr (.inr rfl)⟩)
    · exact .inr (.inr (.inl ⟨h, .inr rfl⟩))
    · exact absurd h a
    · exact absurd h b
    · exact absurd h c
  split
  · rename_i h; rw [h7 (beq_iff_eq.1 h)]; exact .inr (.inr (.inl ⟨rfl, .inl rfl⟩))
  split
  · exact final_moves _ _
  · exact .inl rfl

theorem holdsAny_map (l : List Htlc) (f : Htlc → Htlc) (hh : holdsAny l = false)
    (hf : ∀ h, h.state ≠ HtlcAccepted → (f h).state ≠ HtlcAccepted) :
    holdsAny (l.map f) = false := by
  simp only [holdsAny, List.any_eq_false, List.mem_map, beq_iff_eq] at hh ⊢
  rintro _ ⟨x, hx, rfl⟩; exact hf x (hh x hx)

/-- The row of a canceled invoice never holds an HTLC again. -/
theorem canceled_state (r : Row) (d : Decision) (hd : Decided r d)
    (hc : r.state = InvoiceCanceled) (hh : holdsAny r.htlcs = false) (new paid) :
    holdsAny (apply r d new paid).htlcs = false := by
  obtain ⟨h1, h2, h3, h7, _⟩ := decided_state r d hd
  have move : ∀ cond st, st ≠ HtlcAccepted → holdsAny (moveHeld r.htlcs cond st) = false := by
    intro cond st hst; refine holdsAny_map _ _ hh (fun h hn => ?_)
    split
    · exact hst
    · exact hn
  unfold apply; dsimp only
  split
  · rename_i h; exact absurd hc (h1 (beq_iff_eq.1 h))
  split
  · rename_i h; exact absurd (hc.symm.trans (h2 (beq_iff_eq.1 h))) (by decide)
  split
  · rename_i h; exact absurd (hc.symm.trans (h3 (beq_iff_eq.1 h))) (by decide)
  split
  · exact move _ _ (by decide)
  split
  · exact move _ _ (by decide)
  split
  · exact move _ _ (by decide)
  split
  · exact move _ _ (by decide)
  split
  · refine holdsAny_map _ _ hh (fun h hn => ?_)
    split
    · cases paid <;> simp only [Htlc.become] <;> decide
    · exact hn
  · exact hh

/-- A cancel leaves no held HTLC, so the row of a canceled invoice can go
(`Next.collect`). [S-INV-3] -/
theorem cancel_resolves (r : Row) (why : W) (new paid) :
    holdsAny (apply r ⟨ActCancelInvoice, why⟩ new paid).htlcs = false := by
  have : (apply r ⟨ActCancelInvoice, why⟩ new paid).htlcs =
      moveHeld r.htlcs (fun _ => true) HtlcCanceled := rfl
  rw [this]; simp only [holdsAny, moveHeld, List.any_map, List.any_eq_false, Function.comp]
  intro x _; split <;> simp_all [Htlc.become, HtlcCanceled, HtlcAccepted]

/-- The HTLC still has a record in the list, which is released, or lost if the
final outcome said so. -/
def Survives (h : Htlc) (paid : Bool) (l : List Htlc) : Prop :=
  ∃ h' ∈ l, h'.key = h.key ∧
    (releasedState h'.state = true ∨ (paid = false ∧ h'.state = HtlcLost))

theorem survives_map (l : List Htlc) (h : Htlc) (paid : Bool) (f : Htlc → Htlc) (hm : h ∈ l)
    (hr : releasedState h.state = true)
    (hf : f h = h ∨ f h = h.become (if paid then HtlcSettled else HtlcLost)) :
    Survives h paid (l.map f) := by
  refine ⟨f h, List.mem_map.2 ⟨h, hm, rfl⟩, ?_⟩
  rcases hf with e | e <;> rw [e]
  · exact ⟨rfl, .inl hr⟩
  · cases paid
    · exact ⟨rfl, .inr ⟨rfl, rfl⟩⟩
    · exact ⟨rfl, .inl (show releasedState HtlcSettled = true by decide)⟩

/-- No decision fails an HTLC whose preimage was let go: a released record stays
released, unless the final outcome says that it was lost. [S-OUT-1, S-INV-3] -/
theorem released_stays (r : Row) (d : Decision) (new : Htlc) (paid : Bool) (h : Htlc)
    (hm : h ∈ r.htlcs) (hr : releasedState h.state = true) :
    Survives h paid (apply r d new paid).htlcs := by
  have hn : (h.state == HtlcAccepted) = false := by
    revert hr; simp only [releasedState, Bool.or_eq_true, beq_iff_eq]
    rintro (h | h) <;> rw [h] <;> decide
  have old : ∀ l, h ∈ l → Survives h paid l := fun l hl => ⟨h, hl, rfl, .inl hr⟩
  have move : ∀ cond st, h ∈ moveHeld r.htlcs cond st := by
    intro cond st; exact List.mem_map.2 ⟨h, hm, by rw [hn]; rfl⟩
  unfold apply
  by_cases c1 : (d.act == ActJoin) = true
  · rw [ite_eq_left c1]; exact old _ (List.mem_append_left _ hm)
  rw [ite_eq_right c1]
  by_cases c2 : (d.act == ActAccept) = true
  · rw [ite_eq_left c2]; exact old _ (List.mem_append_left _ hm)
  rw [ite_eq_right c2]
  by_cases c3 : (d.act == ActRelease) = true
  · rw [ite_eq_left c3]; exact old _ (List.mem_append_left _ (move _ _))
  rw [ite_eq_right c3]
  by_cases c4 : (d.act == ActCancelSet) = true
  · rw [ite_eq_left c4]; exact old _ (move _ _)
  rw [ite_eq_right c4]
  by_cases c5 : (d.act == ActCancelHtlc) = true
  · rw [ite_eq_left c5]; exact old _ (move _ _)
  rw [ite_eq_right c5]
  by_cases c6 : (d.act == ActCancelInvoice) = true
  · rw [ite_eq_left c6]; exact old _ (move _ _)
  rw [ite_eq_right c6]
  by_cases c7 : (d.act == ActSettle) = true
  · rw [ite_eq_left c7]; exact old _ (move _ _)
  rw [ite_eq_right c7]
  by_cases c8 : (d.act == ActFinalize) = true
  · rw [ite_eq_left c8]
    refine survives_map r.htlcs h paid _ hm hr ?_
    by_cases c : (h.key == new.key && h.state == HtlcPending) = true
    · exact .inr (ite_eq_left c)
    · exact .inl (ite_eq_right c)
  · rw [ite_eq_right c8]; exact old _ hm

end InvFsm
