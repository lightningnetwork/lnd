/-
Theorems about the models in Model.lean and Path.lean.

Universal theorems quantify over every Nat input; the Go link for each
function is the vector replay, which covers the bounded domains in Enum.lean.
Negative results are concrete terms checked by `decide`.
-/
import Bolt12.Path

namespace Bolt12

deriving instance DecidableEq for Except

/-! ## Prices -/

theorem expectedOfferAmount_ok {a q n : Nat} (h : expectedOfferAmount a q = .ok n) :
    n = a * q ∧ n < W64 := by
  unfold expectedOfferAmount at h
  split at h <;> simp_all <;> omega

theorem expectedOfferAmount_overflow {a q : Nat} :
    expectedOfferAmount a q = .error .amountOverflow ↔ a * q ≥ W64 := by
  unfold expectedOfferAmount
  split <;> simp_all

/-- Without invreq_amount, an accepted amount is exactly the offer price,
for a non-zero quantity, a msat offer, and without overflow. -/
theorem computeInvoiceAmount_offer {r : Req} {n : Nat}
    (h : computeInvoiceAmount r = .ok n) (ha : r.invreqAmount = none) :
    ∃ o, r.offerAmount = some o ∧ r.currency = false ∧ r.qty.getD 1 ≠ 0 ∧
      n = o * r.qty.getD 1 ∧ n < W64 := by
  unfold computeInvoiceAmount at h
  simp only [ha] at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · split at h
      · simp at h
      · rename_i o ho
        have := expectedOfferAmount_ok h
        exact ⟨o, ho, by simp_all, by assumption, this.1, this.2⟩

/-- An accepted price check means the amount covers the offer price for the
quantity (none counts as one) without overflow. -/
theorem checkOfferPrice_sound {o : Offer} {e : Env} {a : Nat}
    (h : checkOfferPrice o e = .ok ()) (ho : o.amount = some a) :
    o.currency = false ∧
      a * (if e.quantity = 0 then 1 else e.quantity) < W64 ∧
      a * (if e.quantity = 0 then 1 else e.quantity) ≤ e.amount := by
  unfold checkOfferPrice at h
  split at h
  · simp at h
  · rename_i hc
    simp only [ho] at h
    split at h
    · simp at h
    · rename_i p hp
      have := expectedOfferAmount_ok hp
      split at h
      · simp at h
      · refine ⟨by simp_all, ?_, ?_⟩ <;> omega

theorem checkInvreqAmountMeetsOffer_sound {r : Req} {o a : Nat}
    (h : checkInvreqAmountMeetsOffer r = .ok ()) (ho : r.offerAmount = some o)
    (ha : r.invreqAmount = some a) (hc : r.currency = false) :
    o * r.qty.getD 1 < W64 ∧ o * r.qty.getD 1 ≤ a := by
  unfold checkInvreqAmountMeetsOffer at h
  simp only [ho, ha, hc] at h
  simp [firstFailure] at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · constructor <;> simp_all <;> omega

theorem checkInvoiceAmountMeetsOffer_sound {i : Inv} {o : Nat}
    (h : checkInvoiceAmountMeetsOffer i = .ok ()) (ho : i.offerAmount = some o)
    (hc : i.currency = false) :
    o * i.qty.getD 1 < W64 ∧ o * i.qty.getD 1 ≤ i.invoiceAmount.getD 0 := by
  unfold checkInvoiceAmountMeetsOffer at h
  simp only [ho, hc] at h
  simp [firstFailure] at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · constructor <;> simp_all <;> omega

/-- The quantity rule of the BOLT 12 reader and the Go body differ exactly on
`offer_quantity_max = 0` with `invreq_quantity = 0` (divergence D1). -/
theorem checkInvreqQuantity_divergence (m q : Option Nat) :
    checkInvreqQuantity m q ≠ checkInvreqQuantityGo m q ↔
      m = some 0 ∧ q = some 0 := by
  cases m <;> cases q <;>
    simp [checkInvreqQuantity, checkInvreqQuantityGo, firstFailure]
  rename_i m q
  by_cases hm : m = 0 <;> by_cases hq : q = 0 <;> simp_all

theorem issuePrice_parts {r : Req} {n : Nat} (h : issuePrice r = .ok n) :
    readerPrice r = .ok () ∧ offerSide r = .ok () ∧ computeInvoiceAmount r = .ok n := by
  unfold issuePrice at h
  cases h1 : readerPrice r with
  | error e => simp [h1, bind, Except.bind] at h
  | ok u =>
    cases h2 : offerSide r with
    | error e => simp [h1, h2, bind, Except.bind] at h
    | ok v => simp [h1, h2, bind, Except.bind] at h; exact ⟨rfl, rfl, h⟩

theorem readerPrice_parts {r : Req} (h : readerPrice r = .ok ()) :
    checkInvreqQuantity r.qtyMax r.qty = .ok () ∧
      checkInvreqAmountMeetsOffer r = .ok () ∧
      (r.offerAmount.isNone && r.invreqAmount.isNone) = false := by
  unfold readerPrice at h
  cases h1 : checkInvreqQuantity r.qtyMax r.qty with
  | error e => simp [h1, bind, Except.bind] at h
  | ok u =>
    cases h2 : checkInvreqAmountMeetsOffer r with
    | error e => simp [h1, h2, bind, Except.bind] at h
    | ok v =>
      simp only [h1, h2, bind, Except.bind] at h
      refine ⟨rfl, rfl, ?_⟩
      cases hb : (r.offerAmount.isNone && r.invreqAmount.isNone) <;>
        simp_all [firstFailure]

theorem offerSide_ok {r : Req} (h : offerSide r = .ok ()) : r.currency = false := by
  cases hc : r.currency <;> simp_all [offerSide, firstFailure]

/-- Price soundness of the handler: a request priced by a msat offer gets an
invoice amount of at least offer_amount * quantity, computed without
overflow. Holds for every input, whichever of invreq_amount or the offer
sets the amount. -/
theorem issuePrice_sound {r : Req} {n o : Nat} (h : issuePrice r = .ok n)
    (ho : r.offerAmount = some o) :
    r.currency = false ∧ o * r.qty.getD 1 < W64 ∧ o * r.qty.getD 1 ≤ n := by
  obtain ⟨hr, hs, hg⟩ := issuePrice_parts h
  obtain ⟨_, hm, _⟩ := readerPrice_parts hr
  have hc := offerSide_ok hs
  refine ⟨hc, ?_⟩
  cases ha : r.invreqAmount with
  | none =>
    obtain ⟨o', ho', _, _, hn, hlt⟩ := computeInvoiceAmount_offer hg ha
    rw [ho] at ho'; cases ho'
    constructor <;> omega
  | some a =>
    have hq := checkInvreqAmountMeetsOffer_sound hm ho ha hc
    unfold computeInvoiceAmount at hg
    simp only [ha] at hg
    split at hg
    · simp at hg
    · simp at hg; omega

theorem issuePrice_qty {r : Req} {n : Nat} (h : issuePrice r = .ok n) :
    r.qty.getD 1 ≠ 0 := by
  have hg := (issuePrice_parts h).2.2
  intro hq
  simp [computeInvoiceAmount, hq] at hg

/-- Round trip: the envelope that the handler writes for an accepted
request passes the price check of the reconstructor, so an issued invoice
is payable. -/
theorem issuePrice_roundtrip {r : Req} {n : Nat} (h : issuePrice r = .ok n) :
    checkOfferPrice (offerOf r) (envelopeOf r n) = .ok () := by
  have hq := issuePrice_qty h
  have hc := offerSide_ok (issuePrice_parts h).2.1
  have hqe : (if r.qty.getD 0 = 0 then 1 else r.qty.getD 0) = r.qty.getD 1 := by
    cases hr : r.qty <;> simp_all
  cases ho : r.offerAmount with
  | none => simp [checkOfferPrice, offerOf, ho, hc]
  | some o =>
    obtain ⟨_, hlt, hle⟩ := issuePrice_sound h ho
    simp only [checkOfferPrice, offerOf, envelopeOf, ho, hc, hqe, expectedOfferAmount,
      Bool.false_eq_true, if_false]
    rw [if_neg (by omega)]
    simp only []
    rw [if_neg (by omega)]

/-! ## Blinded path aggregation -/

theorem flags_overflow (X Y k : Nat) :
    (!decide (X < W64) || !decide (Y < W64) || !decide (X % W64 + Y % W64 < W64) ||
      !decide ((X % W64 + Y % W64) % W64 + k < W64)) = decide (X + Y + k ≥ W64) := by
  by_cases hb : X < W64
  · by_cases hy : Y < W64
    · rw [Nat.mod_eq_of_lt hb, Nat.mod_eq_of_lt hy]
      by_cases hs : X + Y < W64
      · rw [Nat.mod_eq_of_lt hs]
        by_cases hk : X + Y + k < W64 <;> simp [hb, hy, hs, hk] <;> omega
      · simp [hb, hy, hs]; omega
    · simp [hb, hy]; omega
  · simp [hb]; omega

/-- calcNextTotalBaseFee without the wrapped flags: an overflow error iff
the rounded numerator does not fit a uint64. -/
theorem baseFeeStep_eq (c b f : Nat) :
    baseFeeStep c b f =
      if b * million + c * (million + f) + (million - 1) ≥ W64 then .error .baseFeeOverflow
      else if (b * million + c * (million + f) + (million - 1)) / million > W32 - 1 then
        .error .baseFeeExceeds
      else .ok ((b * million + c * (million + f) + (million - 1)) / million) := by
  rw [baseFeeStep.eq_1]
  unfold mul64 add64
  dsimp only
  rw [flags_overflow]
  by_cases h1 : b * million + c * (million + f) + (million - 1) ≥ W64
  · rw [if_pos (by simpa using h1), if_pos h1]
  · have hb : b * million < W64 := by omega
    have hy : c * (million + f) < W64 := by omega
    rw [if_neg (by simpa using h1), if_neg h1]
    have hs : b * million + c * (million + f) < W64 := by omega
    have hr : b * million + c * (million + f) + (million - 1) < W64 := by omega
    rw [Nat.mod_eq_of_lt hb, Nat.mod_eq_of_lt hy, Nat.mod_eq_of_lt hs,
      Nat.mod_eq_of_lt hr]

/-- calcNextTotalFeeRate without the wrapped flags. -/
theorem feeRateStep_eq (c f : Nat) :
    feeRateStep c f =
      if (c + f) * million + c * f + (million - 1) ≥ W64 then .error .feeRateOverflow
      else if ((c + f) * million + c * f + (million - 1)) / million > W32 - 1 then
        .error .feeRateExceeds
      else .ok (((c + f) * million + c * f + (million - 1)) / million) := by
  rw [feeRateStep.eq_1]
  unfold mul64 add64
  dsimp only
  rw [flags_overflow]
  by_cases h1 : (c + f) * million + c * f + (million - 1) ≥ W64
  · rw [if_pos (by simpa using h1), if_pos h1]
  · have hb : (c + f) * million < W64 := by omega
    have hy : c * f < W64 := by omega
    rw [if_neg (by simpa using h1), if_neg h1]
    have hs : (c + f) * million + c * f < W64 := by omega
    have hr : (c + f) * million + c * f + (million - 1) < W64 := by omega
    rw [Nat.mod_eq_of_lt hb, Nat.mod_eq_of_lt hy, Nat.mod_eq_of_lt hs,
      Nat.mod_eq_of_lt hr]

theorem baseFeeStep_ok {c b f t : Nat} (h : baseFeeStep c b f = .ok t) :
    t = (b * million + c * (million + f) + (million - 1)) / million ∧
      t < W32 ∧ c + b ≤ t := by
  rw [baseFeeStep_eq] at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · simp at h
      subst h
      have hm : million = 1000000 := rfl
      have hw : W32 = 4294967296 := rfl
      refine ⟨rfl, by omega, ?_⟩
      rw [hm, Nat.mul_add]
      omega

theorem feeRateStep_ok {c f t : Nat} (h : feeRateStep c f = .ok t) :
    t = ((c + f) * million + c * f + (million - 1)) / million ∧
      t < W32 ∧ c + f ≤ t := by
  rw [feeRateStep_eq] at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · simp at h
      subst h
      have hm : million = 1000000 := rfl
      have hw : W32 = 4294967296 := rfl
      refine ⟨rfl, by omega, ?_⟩
      rw [hm]
      omega

/-- For uint32 inputs, the two product terms of calcNextTotalFeeRate always
fit a uint64, so its `sumTermOK` and `productTermOK` flags never fire. The
mutation table lists those two guards as equivalent mutants. -/
theorem feeRateStep_terms_fit {c f : Nat} (hc : c < W32) (hf : f < W32) :
    (c + f) * million < W64 ∧ c * f < W64 := by
  have h1 : c * f ≤ (W32 - 1) * (W32 - 1) := Nat.mul_le_mul (by omega) (by omega)
  have h2 : (c + f) * million ≤ (2 * W32 - 2) * million :=
    Nat.mul_le_mul_right _ (by omega)
  have h3 : (W32 - 1) * (W32 - 1) < W64 := by decide
  have h4 : (2 * W32 - 2) * million < W64 := by decide
  omega

/-- For a uint32 fee so far and a uint32 rate, the base-fee step can still
overflow in its total term, so that guard is live: a concrete witness. -/
theorem baseFeeStep_total_term_live :
    (W32 - 1) * (million + (W32 - 1)) ≥ W64 := by decide

/-- The aggregate base fee does not decrease when the fee so far grows. -/
theorem baseFeeStep_mono {c₁ c₂ b f t₁ t₂ : Nat} (hc : c₁ ≤ c₂)
    (h₁ : baseFeeStep c₁ b f = .ok t₁) (h₂ : baseFeeStep c₂ b f = .ok t₂) :
    t₁ ≤ t₂ := by
  have e₁ := (baseFeeStep_ok h₁).1
  have e₂ := (baseFeeStep_ok h₂).1
  have : c₁ * (million + f) ≤ c₂ * (million + f) := Nat.mul_le_mul_right _ hc
  subst e₁ e₂
  exact Nat.div_le_div_right (by omega)

/-- The aggregate fee rate does not decrease when the rate so far grows. -/
theorem feeRateStep_mono {c₁ c₂ f t₁ t₂ : Nat} (hc : c₁ ≤ c₂)
    (h₁ : feeRateStep c₁ f = .ok t₁) (h₂ : feeRateStep c₂ f = .ok t₂) :
    t₁ ≤ t₂ := by
  have e₁ := (feeRateStep_ok h₁).1
  have e₂ := (feeRateStep_ok h₂).1
  have : c₁ * f ≤ c₂ * f := Nat.mul_le_mul_right _ hc
  have : (c₁ + f) * million ≤ (c₂ + f) * million :=
    Nat.mul_le_mul_right _ (by omega)
  subst e₁ e₂
  exact Nat.div_le_div_right (by omega)

theorem foldRelays_cons (r : Relay) (rs : List Relay) (b f c : Nat) :
    foldRelays (r :: rs) b f c =
      (baseFeeStep b r.base r.rate).bind fun b' =>
        (feeRateStep f r.rate).bind fun f' => foldRelays rs b' f' (c + r.cltv) := by
  rw [foldRelays.eq_2]; rfl

/-- The CLTV argument of the fold only adds to the result: fees and errors do
not depend on it. -/
theorem foldRelays_cltv (rs : List Relay) (b f c : Nat) :
    foldRelays rs b f c =
      (foldRelays rs b f 0).map (fun p => { p with cltv := p.cltv + c }) := by
  induction rs generalizing b f c with
  | nil => rw [foldRelays.eq_1, foldRelays.eq_1]; simp [Except.map]
  | cons r rs ih =>
    rw [foldRelays_cons, foldRelays_cons]
    cases baseFeeStep b r.base r.rate with
    | error e => rfl
    | ok b' =>
      cases feeRateStep f r.rate with
      | error e => rfl
      | ok f' =>
        simp only [Except.bind]
        rw [ih b' f' (c + r.cltv), ih b' f' (0 + r.cltv)]
        cases foldRelays rs b' f' 0 with
        | error e => rfl
        | ok q => simp only [Except.map, Except.ok.injEq]; congr 1; omega

theorem foldRelays_ok {rs : List Relay} {b f c : Nat} {p : PayInfo}
    (h : foldRelays rs b f c = .ok p) :
    p.cltv = c + cltvSum rs ∧ b + baseSum rs ≤ p.base ∧ f + rateSum rs ≤ p.rate := by
  induction rs generalizing b f c with
  | nil =>
    rw [foldRelays.eq_1] at h
    cases h
    simp [cltvSum, baseSum, rateSum]
  | cons r rs ih =>
    rw [foldRelays_cons] at h
    cases hb : baseFeeStep b r.base r.rate with
    | error e => rw [hb] at h; cases h
    | ok b' =>
      rw [hb] at h
      cases hf : feeRateStep f r.rate with
      | error e => rw [hf] at h; cases h
      | ok f' =>
        rw [hf] at h
        have := ih h
        have := (baseFeeStep_ok hb).2.2
        have := (feeRateStep_ok hf).2.2
        simp only [cltvSum, baseSum, rateSum]
        omega

theorem cltvSum_append (xs ys : List Relay) :
    cltvSum (xs ++ ys) = cltvSum xs + cltvSum ys := by
  induction xs with
  | nil => simp [cltvSum]
  | cons x xs ih => simp [cltvSum, ih]; omega

theorem cltvSum_reverse (rs : List Relay) : cltvSum rs.reverse = cltvSum rs := by
  induction rs with
  | nil => rfl
  | cons r rs ih => simp [List.reverse_cons, cltvSum_append, ih, cltvSum]; omega

theorem foldChecked_cons (r : Relay) (rs : List Relay) (b f c : Nat) :
    foldChecked (r :: rs) b f c =
      (baseFeeStep b r.base r.rate).bind fun b' =>
        (feeRateStep f r.rate).bind fun f' =>
          if c + r.cltv ≥ W16 then .error .cltvOverflow
          else foldChecked rs b' f' (c + r.cltv) := by
  rw [foldChecked.eq_2]; rfl

/-- An accepted checked fold is the plain fold, and its total fits. -/
theorem foldChecked_ok {rs : List Relay} {b f c : Nat} {p : PayInfo}
    (hc : c < W16) (h : foldChecked rs b f c = .ok p) :
    foldRelays rs b f c = .ok p ∧ p.cltv < W16 := by
  induction rs generalizing b f c with
  | nil =>
    rw [foldChecked.eq_1] at h
    cases h
    exact ⟨foldRelays.eq_1 _ _ _, hc⟩
  | cons r rs ih =>
    rw [foldChecked_cons] at h
    rw [foldRelays_cons]
    cases hb : baseFeeStep b r.base r.rate with
    | error e => rw [hb] at h; cases h
    | ok b' =>
      rw [hb] at h
      cases hf : feeRateStep f r.rate with
      | error e => rw [hf] at h; cases h
      | ok f' =>
        rw [hf] at h
        simp only [Except.bind] at h ⊢
        by_cases ho : c + r.cltv ≥ W16
        · rw [if_pos ho] at h; cases h
        · rw [if_neg ho] at h
          exact ih (by omega) h

/-- A plain fold whose total fits is accepted by the checked fold. -/
theorem foldChecked_of_fold {rs : List Relay} {b f c : Nat} {p : PayInfo}
    (h : foldRelays rs b f c = .ok p) (hp : p.cltv < W16) :
    foldChecked rs b f c = .ok p := by
  induction rs generalizing b f c with
  | nil => rw [foldRelays.eq_1] at h; rw [foldChecked.eq_1]; exact h
  | cons r rs ih =>
    rw [foldRelays_cons] at h
    rw [foldChecked_cons]
    cases hb : baseFeeStep b r.base r.rate with
    | error e => rw [hb] at h; cases h
    | ok b' =>
      rw [hb] at h
      cases hf : feeRateStep f r.rate with
      | error e => rw [hf] at h; cases h
      | ok f' =>
        rw [hf] at h
        simp only [Except.bind] at h ⊢
        have := (foldRelays_ok h).1
        rw [if_neg (by omega)]
        exact ih h

/-- A plain fold whose total does not fit is rejected by the checked fold
with cltvOverflow, when the start fits. -/
theorem foldChecked_overflow {rs : List Relay} {b f c : Nat} {p : PayInfo}
    (hc : c < W16) (h : foldRelays rs b f c = .ok p) (hp : W16 ≤ p.cltv) :
    foldChecked rs b f c = .error .cltvOverflow := by
  induction rs generalizing b f c with
  | nil => rw [foldRelays.eq_1] at h; cases h; simp at hp; omega
  | cons r rs ih =>
    rw [foldRelays_cons] at h
    rw [foldChecked_cons]
    cases hb : baseFeeStep b r.base r.rate with
    | error e => rw [hb] at h; cases h
    | ok b' =>
      rw [hb] at h
      cases hf : feeRateStep f r.rate with
      | error e => rw [hf] at h; cases h
      | ok f' =>
        rw [hf] at h
        simp only [Except.bind] at h ⊢
        by_cases ho : c + r.cltv ≥ W16
        · rw [if_pos ho]
        · rw [if_neg ho]
          exact ih (by omega) h

theorem pathPolicies_ok {rs : List Relay} {m : Nat} {p : PayInfo}
    (h : pathPolicies rs m = .ok p) :
    m < W16 ∧ foldRelays rs.reverse 0 0 m = .ok p ∧ p.cltv < W16 := by
  unfold pathPolicies at h
  by_cases hm : m ≥ W16
  · rw [if_pos hm] at h; cases h
  · rw [if_neg hm] at h
    exact ⟨by omega, foldChecked_ok (by omega) h⟩

/-- An accepted path advertises the exact CLTV sum, and it fits the uint16
payinfo field. -/
theorem pathPolicies_cltv {rs : List Relay} {m : Nat} {p : PayInfo}
    (h : pathPolicies rs m = .ok p) : p.cltv = m + cltvSum rs ∧ p.cltv < W16 := by
  obtain ⟨_, hq, hlt⟩ := pathPolicies_ok h
  have := (foldRelays_ok hq).1
  rw [cltvSum_reverse] at this
  exact ⟨this, hlt⟩

/-- The fee fold is monotone in the fees so far. -/
theorem foldRelays_mono {rs : List Relay} {b₁ f₁ c₁ b₂ f₂ c₂ : Nat} {p₁ p₂ : PayInfo}
    (hb : b₁ ≤ b₂) (hf : f₁ ≤ f₂)
    (h₁ : foldRelays rs b₁ f₁ c₁ = .ok p₁) (h₂ : foldRelays rs b₂ f₂ c₂ = .ok p₂) :
    p₁.base ≤ p₂.base ∧ p₁.rate ≤ p₂.rate := by
  induction rs generalizing b₁ f₁ c₁ b₂ f₂ c₂ with
  | nil =>
    rw [foldRelays.eq_1] at h₁ h₂
    cases h₁; cases h₂
    exact ⟨hb, hf⟩
  | cons r rs ih =>
    rw [foldRelays_cons] at h₁ h₂
    cases e₁ : baseFeeStep b₁ r.base r.rate with
    | error e => rw [e₁] at h₁; cases h₁
    | ok b₁' =>
      cases e₂ : baseFeeStep b₂ r.base r.rate with
      | error e => rw [e₂] at h₂; cases h₂
      | ok b₂' =>
        cases g₁ : feeRateStep f₁ r.rate with
        | error e => rw [e₁, g₁] at h₁; cases h₁
        | ok f₁' =>
          cases g₂ : feeRateStep f₂ r.rate with
          | error e => rw [e₂, g₂] at h₂; cases h₂
          | ok f₂' =>
            rw [e₁, g₁] at h₁
            rw [e₂, g₂] at h₂
            exact ih (baseFeeStep_mono hb e₁ e₂) (feeRateStep_mono hf g₁ g₂) h₁ h₂

/-- Adding a hop at the recipient end of a path (the hop that Go visits
first) never lowers the aggregate fees. -/
theorem foldRelays_cons_mono {r : Relay} {rs : List Relay} {b f c : Nat}
    {p p' : PayInfo} (h : foldRelays rs b f c = .ok p)
    (h' : foldRelays (r :: rs) b f c = .ok p') :
    p.base ≤ p'.base ∧ p.rate ≤ p'.rate := by
  rw [foldRelays_cons] at h'
  cases e : baseFeeStep b r.base r.rate with
  | error x => rw [e] at h'; cases h'
  | ok b' =>
    cases g : feeRateStep f r.rate with
    | error x => rw [e, g] at h'; cases h'
    | ok f' =>
      rw [e, g] at h'
      have := (baseFeeStep_ok e).2.2
      have := (feeRateStep_ok g).2.2
      exact foldRelays_mono (by omega) (by omega) h h'
/-- Where the checked rule accepts, the modulo-2^16 semantics computes the
same payinfo. -/
theorem pathPolicies_wrap_agrees {rs : List Relay} {m : Nat} {p : PayInfo}
    (h : pathPolicies rs m = .ok p) : wrapPathPolicies rs m = .ok p := by
  obtain ⟨hm, hq, hlt⟩ := pathPolicies_ok h
  unfold wrapPathPolicies
  rw [Nat.mod_eq_of_lt hm, hq]
  simp only [bind, Except.bind]
  rw [Nat.mod_eq_of_lt hlt]

/-- The modulo-2^16 semantics and the checked rule differ exactly when the
final delta or the total does not fit a uint16, with the fees accepted:
the checked rule then rejects with finalCltvOverflow or cltvOverflow. -/
theorem pathPolicies_wrap_diff {rs : List Relay} {m : Nat} {p : PayInfo}
    (h : wrapPathPolicies rs m = .ok p) :
    p.cltv = (m % W16 + cltvSum rs) % W16 ∧
      (m < W16 ∧ m + cltvSum rs < W16 → pathPolicies rs m = .ok p) ∧
      (W16 ≤ m → pathPolicies rs m = .error .finalCltvOverflow) ∧
      (m < W16 → W16 ≤ m + cltvSum rs →
        pathPolicies rs m = .error .cltvOverflow) := by
  unfold wrapPathPolicies at h
  cases hq : foldRelays rs.reverse 0 0 (m % W16) with
  | error e => rw [hq] at h; cases h
  | ok q =>
    rw [hq] at h
    simp only [bind, Except.bind, Except.ok.injEq] at h
    subst h
    have hf := (foldRelays_ok hq).1
    rw [cltvSum_reverse] at hf
    have hq' : foldRelays rs.reverse 0 0 m = .ok { q with cltv := m + cltvSum rs } := by
      rw [foldRelays_cltv] at hq ⊢
      cases hz : foldRelays rs.reverse 0 0 0 with
      | error e => rw [hz] at hq; cases hq
      | ok z =>
        rw [hz] at hq
        simp only [Except.map, Except.ok.injEq] at hq ⊢
        subst hq
        dsimp only at hf ⊢
        congr 1
        omega
    refine ⟨by dsimp only; rw [hf], ?_, ?_, ?_⟩
    · intro ⟨hm, hs⟩
      unfold pathPolicies
      rw [if_neg (by omega), foldChecked_of_fold hq' (by dsimp only; omega)]
      congr 1
      rw [hf, Nat.mod_eq_of_lt hm, Nat.mod_eq_of_lt hs]
    · intro hm
      unfold pathPolicies
      rw [if_pos hm]
    · intro hm hs
      unfold pathPolicies
      rw [if_neg (by omega)]
      exact foldChecked_overflow hm hq' (by dsimp only; omega)

/-! ## Negative results on concrete terms -/

/-- One hop with the uint16 maximum delta and a final delta of 1: the
modulo-2^16 semantics gives a total of 0, the checked rule rejects. -/
theorem cltv_wrap_example :
    wrapPathPolicies [⟨0, 0, 65535⟩] 1 = .ok ⟨0, 0, 0⟩ ∧
      pathPolicies [⟨0, 0, 65535⟩] 1 = .error .cltvOverflow := by
  decide

/-- A typical hop (delta 144) behind a final delta of 65536: the
modulo-2^16 semantics gives 144, the checked rule rejects. -/
theorem minFinal_wrap_example :
    wrapPathPolicies [⟨1000, 100, 144⟩] 65536 = .ok ⟨1000, 100, 144⟩ ∧
      pathPolicies [⟨1000, 100, 144⟩] 65536 = .error .finalCltvOverflow := by
  decide

/-- The CLTV check runs per hop, after that hop's fees: a total that
overflows at the first hop Go visits is reported before a fee error of a
later hop. -/
theorem cltv_before_later_fee_example :
    pathPolicies [⟨18446744073709551615, 0, 0⟩, ⟨0, 0, 65535⟩] 1 =
      .error .cltvOverflow := by
  decide

/-- BOLT 12 lets `offer_quantity_max = 0` take `invreq_quantity = 0`; Go
rejects it. -/
theorem quantity_zero_example :
    checkInvreqQuantity (some 0) (some 0) = .ok () ∧
      checkInvreqQuantityGo (some 0) (some 0) = .error .quantityZero := by
  decide

/-- The reader alone does not bound a quantity under `offer_quantity_max = 0`:
offer_amount * quantity overflowing a uint64 is caught only by the amount
guards. -/
theorem quantity_unbounded_example :
    checkInvreqQuantity (some 0) (some 18446744073709551615) = .ok () ∧
      computeInvoiceAmount ⟨some 2, false, some 0, some 18446744073709551615, none⟩ =
        .error .amountOverflow := by
  decide

end Bolt12
