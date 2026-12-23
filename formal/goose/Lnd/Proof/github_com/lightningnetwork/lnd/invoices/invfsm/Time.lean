/-
The methods of the entry in `entry.go` do what the pure ones do.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Entry
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE Iris.ProofMode
namespace github_com.lightningnetwork.lnd.invoices.invfsm
section proof
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : invfsm.Assumptions]
local notation "pkg" => pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm

attribute [-instance] go.SliceSemantics.composite_literal_slice pure_wp_slice_for_range


theorem wp_Disclosed (s : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg }}
      (App (Val (s @!! HtlcState.ty @!! go!"Disclosed")) (Val #()))
    {{ RET #(InvFsm.disclosedState s); True }} := by
  wp_start
  wp_auto
  haveI : go.NotInterface go.uint64 := ⟨by simp [go.uint64]⟩
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_Released s
  unfold InvFsm.disclosedState
  generalize InvFsm.releasedState s = b
  cases b
  · wp_auto
    rw [Bool.false_or, show (s == InvFsm.HtlcLost) = decide (s = W64 5) from by unfold InvFsm.HtlcLost; rfl]
    iapply HΦ; ipureintro; trivial
  · wp_auto
    rw [Bool.true_or]
    iapply HΦ; ipureintro; trivial

theorem wp_Row_Disclosed (l : Loc) (r : InvFsm.Row) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (Val (l @!! go.GoType.PointerType Row.ty @!! go!"Disclosed")) (Val #()))
    {{ RET #(InvFsm.disclosed r.htlcs); True }} := by
  wp_start as #Hr
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hv, #Hs⟩
  iStructNamed Hv
  wp_auto
  wp_apply (wp_slice_range rs (r.htlcs.map htlcGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val Bool ∗ (∃ v : Htlc, h_ptr ↦ v) ∗
    (True -∗ Φ #(InvFsm.disclosed r.htlcs)) ∗ ⌜InvFsm.disclosed (r.htlcs.take i) = false⌝)))
    $$ [] [«$res0» h HΦ]
  · iexact Hs
  · iframe
    ipureintro; rfl
  · imodintro
    iintro %i %v %hv ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, r.htlcs[i]? = some x ∧ htlcGo x = v := by simpa using hv
    have hsnoc := any_snoc (fun h => InvFsm.disclosedState h.state) hx
    have hat := any_at (fun h => InvFsm.disclosedState h.state) hx
    unfold InvFsm.disclosed at *
    wp_auto
    haveI : go.NotInterface go.uint64 := ⟨by simp [go.uint64]⟩
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_Disclosed x.state
    generalize hb : InvFsm.disclosedState x.state = b
    cases b
    · wp_auto
      iapply forRangePostcondition_do
      iframe
      ipureintro
      rw [hsnoc, HP]; simpa using hb
    · wp_auto
      iapply forRangePostcondition_return
      wp_auto
      rw [hat hb]
      iapply HΦ; ipureintro; trivial
  · iintro ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    rw [List.length_map, List.take_length] at HP
    wp_auto
    rw [HP]
    iapply HΦ; ipureintro; trivial

theorem wp_MinExpiry (l : Loc) (r : InvFsm.Row) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (Val (l @!! go.GoType.PointerType Row.ty @!! go!"MinExpiry")) (Val #()))
    {{ (v : w64), RET #v; ⌜v = InvFsm.minExpiryOf r.htlcs⌝ }} := by
  wp_start as #Hr
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hv, #Hs⟩
  iStructNamed Hv
  wp_auto
  wp_apply (wp_slice_range rs (r.htlcs.map htlcGo) _ rfl (fun i => iprop(
    (∃ v : Htlc, h_ptr ↦ v) ∗ low_ptr ↦ InvFsm.minExpiryOf (r.htlcs.take i)))) $$ [] [h low]
  · iexact Hs
  · iframe
  · imodintro
    iintro %i %v %hv ⟨⟨%w, h⟩, low⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, r.htlcs[i]? = some x ∧ htlcGo x = v := by simpa using hv
    obtain ⟨hi, hx'⟩ := List.getElem?_eq_some_iff.1 hx
    unfold InvFsm.minExpiryOf
    rw [List.take_succ_eq_append_getElem hi, hx', List.foldl_append, List.foldl_cons,
      List.foldl_nil]
    generalize List.foldl InvFsm.lowExpiry 0 (r.htlcs.take i) = low
    generalize hlow : InvFsm.lowExpiry low x = low'
    unfold InvFsm.lowExpiry InvFsm.HtlcAccepted at hlow
    wp_auto
    wp_if_destruct
    · rw [ite_eq_right (by rw [Hif]; decide)] at hlow
      wp_if_destruct
      · rw [ite_eq_left (by simp)] at hlow
        subst hlow
        iapply forRangePostcondition_do
        iframe
      · wp_if_destruct
        · rw [ite_eq_left (by simp_all [BitVec.lt_def])] at hlow
          subst hlow
          iapply forRangePostcondition_do
          iframe
        · rw [ite_eq_right (by simp_all [BitVec.lt_def])] at hlow
          subst hlow
          iapply forRangePostcondition_do
          iframe
    · rw [ite_eq_left (by simp only [bne_iff_ne]; exact Hif)] at hlow
      subst hlow
      iapply forRangePostcondition_continue
      iframe
  · iintro ⟨⟨%w, h⟩, low⟩
    rw [List.length_map, List.take_length]
    wp_auto
    iapply HΦ; ipureintro; rfl

theorem wp_expires (v : Entry) (e : InvFsm.Entry) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (Val (v @!! Entry.ty @!! go!"expires")) (Val #()))
    {{ (b : Bool), RET #b; ⌜b = e.expires⌝ }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  rcases e with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt, fails,
    cause, fresh, doubt, told, toldSet, holds, waiters, pending⟩
  wp_auto
  repeat' (first | wp_if_destruct | wp_auto)
  all_goals
    iapply HΦ
    ipureintro
    simp_all [InvFsm.Entry.expires, InvFsm.InvoiceOpen, InvFsm.InvoiceAccepted]

set_option hygiene false in
/-- What `failed` does after its loop. -/
local macro "failed_end" : tactic => `(tactic| (
  have hr : e.failed now env = { e with
      stale := true, retryAt := now + (if d > env.retryMax then env.retryMax else d),
      fails := e.fails + 1 } := by
    unfold InvFsm.Entry.failed; rw [h]
  rw [hr]
  clear hr h fin stop hd hn
  by_cases hgt : uint.Z env.retryMax < uint.Z d
  · rw [_root_.decide_eq_true hgt, ite_eq_left (by simpa [BitVec.lt_def] using hgt)]
    wp_auto
    iapply HΦ
    unfold ownEntry
    iexists hs, ws, ps
    iframe Hh Hws Hp
    ipureintro; rfl
  · rw [_root_.decide_eq_false hgt, ite_eq_right (by simpa [BitVec.lt_def] using hgt)]
    wp_auto
    iapply HΦ
    unfold ownEntry
    iexists hs, ws, ps
    iframe Hh Hws Hp
    ipureintro; rfl))

theorem wp_failed (v : Entry) (e : InvFsm.Entry) (now : w64) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (App (Val (v @!! Entry.ty @!! go!"failed")) (Val #now)) (Val #(envGo env)))
    {{ (w : Entry), RET #w; ownEntry w (e.failed now env) }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  wp_auto
  ihave Hinv : (∃ (n : Nat) (d : w64),
      "i" ∷ i_ptr ↦ W64 n ∗ "delay" ∷ delay_ptr ↦ d ∗
      "%Hn" ∷ ⌜n ≤ e.fails.toNat ∧ InvFsm.Entry.backoff env.retryMax (e.fails.toNat - n) d =
        InvFsm.Entry.backoff env.retryMax e.fails.toNat env.retryMin⌝ : IProp GF) $$ [i delay]
  · iexists 0, env.retryMin
    iframe
    ipureintro
    exact ⟨Nat.zero_le _, rfl⟩
  wp_for Hinv
  rename_i d
  obtain ⟨hn, hd⟩ := Hn
  have fin : InvFsm.Entry.backoff env.retryMax (e.fails.toNat - n) d = d →
      InvFsm.Entry.retryDelay env e.fails = if d > env.retryMax then env.retryMax else d := by
    intro h
    unfold InvFsm.Entry.retryDelay
    rw [← hd, h]
  have stop : ¬ d < env.retryMax → ∀ k, InvFsm.Entry.backoff env.retryMax k d = d := by
    intro h k
    cases k with
    | zero => rfl
    | succ k => unfold InvFsm.Entry.backoff; rw [ite_eq_right h]
  wp_if_destruct
  · wp_if_destruct
    · iapply wp_for_post_do
      wp_auto
      iframe
      iexists (n + 1), (W64 2 * d)
      rw [show W64 (((n + 1 : Nat) : Int)) = W64 (n : Int) + W64 1 by word]
      iframe
      have hlt : n < e.fails.toNat := by word
      ipureintro
      refine ⟨by omega, ?_⟩
      rw [← hd, show e.fails.toNat - n = (e.fails.toNat - (n + 1)) + 1 by omega]
      conv => rhs; unfold InvFsm.Entry.backoff
      rw [ite_eq_left (by simpa [BitVec.lt_def] using Hif)]
      rfl
    · have h := fin (stop (by simpa [BitVec.lt_def] using Hif) _)
      failed_end
  · have h := fin (by
      rw [show e.fails.toNat - n = 0 by word]; rfl)
    failed_end

omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx hG sem package_sem in
theorem find_snoc {α : Type} {l : List α} {i : Nat} {x : α} (p : α → Bool) (hx : l[i]? = some x)
    (h : (l.take i).find? p = none) :
    (l.take (i + 1)).find? p = if p x then some x else none := by
  obtain ⟨hi, hx'⟩ := List.getElem?_eq_some_iff.1 hx
  rw [List.take_succ_eq_append_getElem hi, hx', List.find?_append, h]
  cases hp : p x <;> simp [hp]

omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx hG sem package_sem in
theorem find_at {α : Type} {l : List α} {i : Nat} {x : α} (p : α → Bool) (hx : l[i]? = some x)
    (h : (l.take i).find? p = none) (hp : p x = true) : l.find? p = some x := by
  obtain ⟨hi, hx'⟩ := List.getElem?_eq_some_iff.1 hx
  conv => lhs; rw [← List.take_append_drop (i + 1) l]
  rw [List.find?_append, find_snoc p hx h, ite_eq_left hp]
  rfl

set_option hygiene false in
/-- The end of `due`, after the loop over the holds. -/
local macro "due_end" : tactic => `(tactic| (
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_expires _ e $$ [] as %b %hb
  · iframe He
  unfold InvFsm.Entry.dueInvoice
  rw [← hb]
  generalize hreq : (if (b && decide (now ≥ e.expiresAt)) = true then _ else _) = req
  rcases e with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt, fails,
    cause, fresh, doubt, told, toldSet, holds, waiters, pending⟩
  dsimp only at *
  cases b <;> repeat' (first | wp_if_destruct | wp_auto)
  all_goals
    iapply HΦ
    ipureintro
    rw [← hreq]
    clear hreq hb
    first
      | rw [ite_eq_left (by simp_all [BitVec.le_def, BitVec.lt_def])]; rfl
      | rw [ite_eq_right (by simp_all [BitVec.le_def, BitVec.lt_def]),
          ite_eq_left (by simp_all [BitVec.le_def, BitVec.lt_def, InvFsm.InvoiceAccepted])]; rfl
      | rw [ite_eq_right (by simp_all [BitVec.le_def, BitVec.lt_def]),
          ite_eq_right (by simp_all [BitVec.le_def, BitVec.lt_def, InvFsm.InvoiceAccepted])]; rfl))

theorem wp_due (v : Entry) (e : InvFsm.Entry) (now height : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (App (Val (v @!! Entry.ty @!! go!"due")) (Val #now)) (Val #height))
    {{ (q : Request), RET #q; ⌜q = reqGo (e.due now height)⌝ }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  wp_auto
  unfold InvFsm.Entry.due
  generalize hst : e.stale = st
  cases st
  · rw [ite_eq_right Bool.false_ne_true]
    wp_auto
    wp_if_destruct
    · rw [ite_eq_left (by rw [Hif]; decide)]
      wp_apply (wp_slice_range hs (e.holds.map holdGo) _ rfl (fun i => iprop(
        «$res0_ptr» ↦ zero_val Request ∗ (∃ v : Hold, h_ptr ↦ v) ∗ now_ptr ↦ now ∗
        (∀ q : Request, ⌜q = reqGo (match e.holds.find? (fun h => decide (now ≥ h.deadline)) with
            | some h => { op := InvFsm.OpTimeout, key := h.key }
            | none => e.dueInvoice now height)⌝ -∗ Φ #q) ∗
        ⌜(e.holds.take i).find? (fun h => decide (now ≥ h.deadline)) = none⌝)))
        $$ [] [«$res0» h now HΦ]
      · iexact Hh
      · iframe
        ipureintro; rfl
      · imodintro
        iintro %i %v %hv ⟨Hres, ⟨%w, h⟩, now, HΦ, %HP⟩
        obtain ⟨x, hx, rfl⟩ : ∃ x, e.holds[i]? = some x ∧ holdGo x = v := by simpa using hv
        wp_auto
        wp_if_destruct
        · iapply forRangePostcondition_return
          wp_auto
          iapply HΦ
          ipureintro
          rw [find_at _ hx HP (by simpa [BitVec.le_def] using Hif)]
          rfl
        · iapply forRangePostcondition_do
          iframe
          ipureintro
          rw [find_snoc _ hx HP, ite_eq_right (by simpa [BitVec.le_def] using Hif)]
      · iintro ⟨«$res0», ⟨%w, h⟩, now, HΦ, %HP⟩
        rw [List.length_map, List.take_length] at HP
        rw [HP]
        dsimp only
        wp_auto
        due_end
    · rw [ite_eq_right (by simp only [beq_iff_eq]; exact Hif)]
      due_end
  · rw [ite_eq_left rfl]
    wp_auto
    wp_if_destruct <;> iapply HΦ <;> ipureintro
    · rw [ite_eq_left (by simpa [BitVec.le_def] using Hif)]; rfl
    · rw [ite_eq_right (by simpa [BitVec.le_def] using Hif)]; rfl
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
