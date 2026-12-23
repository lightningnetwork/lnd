/-
The loops of the rules over the records of a row.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Loop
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

attribute [-instance] pure_wp_slice_for_range

omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx in
theorem any_snoc {α} {l : List α} {i : Nat} {x : α} (p : α → Bool) (h : l[i]? = some x) :
    (l.take (i + 1)).any p = ((l.take i).any p || p x) := by
  obtain ⟨hi, rfl⟩ := List.getElem?_eq_some_iff.1 h
  rw [List.take_succ_eq_append_getElem hi, List.any_append]; simp

omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx in
theorem any_at {α} {l : List α} {i : Nat} {x : α} (p : α → Bool) (h : l[i]? = some x)
    (hp : p x = true) : l.any p = true :=
  List.any_eq_true.2 ⟨x, List.mem_of_getElem? h, hp⟩

/-- The constants of the Go code and of the spec have the same values. -/
local macro "consts" : tactic => `(tactic| simp_all [InvFsm.releasedState, InvFsm.HtlcAccepted,
  InvFsm.HtlcPending, InvFsm.HtlcSettled, BitVec.lt_def, ← BitVec.toNat_inj])

theorem wp_Released (s : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg }}
      (App (Val (s @!! HtlcState.ty @!! go!"Released")) (Val #()))
    {{ RET #(InvFsm.releasedState s); True }} := by
  wp_start
  wp_auto
  have h : InvFsm.releasedState s = (decide (s = W64 2) || decide (s = W64 3)) := by
    unfold InvFsm.releasedState; rfl
  wp_if_destruct
  · rw [show InvFsm.releasedState (W64 2) = true from by decide]
    iapply HΦ; ipureintro; trivial
  · rw [h, decide_eq_false Hif, Bool.false_or]
    iapply HΦ; ipureintro; trivial

set_option hygiene false in
/-- A loop that returns `r` at the first record with `p`. -/
local macro "any_loop " r:term:max p:term:max : tactic => `(tactic| (
  wp_apply (wp_slice_range sl (l.map htlcGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val Bool ∗ (∃ v : Htlc, h_ptr ↦ v) ∗
    (True -∗ Φ #(if l.any $p then $r else !$r)) ∗ ⌜(l.take i).any $p = false⌝))) $$ [] [«$res0» h HΦ]
  · iexact Hs
  · iframe
    ipureintro; rfl
  · imodintro
    iintro %i %v %hv ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, l[i]? = some x ∧ htlcGo x = v := by simpa using hv
    have hsnoc := any_snoc $p hx
    have hat := any_at $p hx
    clear hv hx
    rcases x with ⟨key, state, mine, amt, tot, expiry, acceptHeight, deadline⟩
    wp_auto
    iterate 3 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    all_goals first
      | (iapply forRangePostcondition_return
         wp_auto
         rw [ite_eq_left (hat (by consts))]
         iapply HΦ; ipureintro; trivial)
      | (iapply forRangePostcondition_do
         iframe
         ipureintro
         rw [hsnoc, HP]; consts)
  · iintro ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    rw [List.length_map, List.take_length] at HP
    wp_auto
    simp only [HP, Bool.false_eq_true, ite_false, Bool.not_false, Bool.not_true]
    iapply HΦ; ipureintro; trivial))

theorem wp_holdsAny (sl : GoSlice) (l : List InvFsm.Htlc) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (Val (@! holdsAny)) (Val #sl))
    {{ RET #(InvFsm.holdsAny l); True }} := by
  rw [show InvFsm.holdsAny l = if l.any (fun h => h.state == InvFsm.HtlcAccepted)
      then true else !true by unfold InvFsm.holdsAny; cases l.any _ <;> rfl]
  wp_start as #Hs
  wp_auto
  any_loop true (fun h => h.state == InvFsm.HtlcAccepted)

theorem wp_sameTotal (sl : GoSlice) (l : List InvFsm.Htlc) (total : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (App (Val (@! sameTotal)) (Val #sl)) (Val #total))
    {{ RET #(InvFsm.sameTotal l total); True }} := by
  rw [show InvFsm.sameTotal l total = if l.any (fun h => h.mine && h.state == InvFsm.HtlcAccepted && h.total != total)
      then false else !false by unfold InvFsm.sameTotal; cases l.any _ <;> rfl]
  wp_start as #Hs
  wp_auto
  ipersist total
  any_loop false (fun h => h.mine && h.state == InvFsm.HtlcAccepted && h.total != total)

theorem wp_setHas (sl : GoSlice) (l : List InvFsm.Htlc) (st : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (App (Val (@! setHas)) (Val #sl)) (Val #st))
    {{ RET #(InvFsm.setHas l st); True }} := by
  rw [show InvFsm.setHas l st = if l.any (fun h => h.mine && h.state == st)
      then true else !true by unfold InvFsm.setHas; cases l.any _ <;> rfl]
  wp_start as #Hs
  wp_auto
  ipersist state
  any_loop true (fun h => h.mine && h.state == st)

theorem wp_allExpireAfter (sl : GoSlice) (l : List InvFsm.Htlc) (low : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (App (Val (@! allExpireAfter)) (Val #sl)) (Val #low))
    {{ RET #(InvFsm.allExpireAfter l low); True }} := by
  rw [show InvFsm.allExpireAfter l low = if l.any (fun h => h.mine && h.state == InvFsm.HtlcAccepted && decide (h.expiry < low))
      then false else !false by unfold InvFsm.allExpireAfter; cases l.any _ <;> rfl]
  wp_start as #Hs
  wp_auto
  ipersist low
  any_loop false (fun h => h.mine && h.state == InvFsm.HtlcAccepted && decide (h.expiry < low))

theorem wp_collecting (sl : GoSlice) (l : List InvFsm.Htlc) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (Val (@! collecting)) (Val #sl))
    {{ RET #(InvFsm.collecting l); True }} := by
  rw [show InvFsm.collecting l = if l.any (fun h => h.state == InvFsm.HtlcAccepted && decide (h.total > 0))
      then true else !true by unfold InvFsm.collecting; cases l.any _ <;> rfl]
  wp_start as #Hs
  wp_auto
  any_loop true (fun h => h.state == InvFsm.HtlcAccepted && decide (h.total > 0))

theorem wp_released (sl : GoSlice) (l : List InvFsm.Htlc) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (Val (@! released)) (Val #sl))
    {{ RET #(InvFsm.released l); True }} := by
  wp_start as #Hs
  wp_auto
  wp_apply (wp_slice_range sl (l.map htlcGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val Bool ∗ (∃ v : Htlc, h_ptr ↦ v) ∗
    (True -∗ Φ #(InvFsm.released l)) ∗ ⌜InvFsm.released (l.take i) = false⌝))) $$ [] [«$res0» h HΦ]
  · iexact Hs
  · iframe
    ipureintro; rfl
  · imodintro
    iintro %i %v %hv ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, l[i]? = some x ∧ htlcGo x = v := by simpa using hv
    have hsnoc := any_snoc (fun h => InvFsm.releasedState h.state) hx
    have hat := any_at (fun h => InvFsm.releasedState h.state) hx
    wp_auto
    haveI : go.NotInterface go.uint64 := ⟨by simp [go.uint64]⟩
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_Released x.state
    generalize hr : InvFsm.releasedState x.state = b at *
    cases b
    · wp_auto
      iapply forRangePostcondition_do
      iframe
      ipureintro
      unfold InvFsm.released at HP ⊢
      rw [hsnoc, HP]
    · wp_auto
      iapply forRangePostcondition_return
      wp_auto
      rw [show InvFsm.released l = true from hat rfl]
      iapply HΦ; ipureintro; trivial
  · iintro ⟨Hres, ⟨%w, h⟩, HΦ, %HP⟩
    rw [List.length_map, List.take_length] at HP
    wp_auto
    rw [HP]
    iapply HΦ; ipureintro; trivial

theorem wp_setAmt (sl : GoSlice) (l : List InvFsm.Htlc) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ sl ↦*□ l.map htlcGo }}
      (App (Val (@! setAmt)) (Val #sl))
    {{ RET #(InvFsm.setAmt l); True }} := by
  wp_start as #Hs
  wp_auto
  wp_apply (wp_slice_range sl (l.map htlcGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val w64 ∗ (∃ v : Htlc, h_ptr ↦ v) ∗
    (True -∗ Φ #(InvFsm.setAmt l)) ∗ sum_ptr ↦ InvFsm.setAmt (l.take i)))) $$ [] [«$res0» h HΦ sum]
  · iexact Hs
  · iframe
  · imodintro
    iintro %i %v %hv ⟨Hres, ⟨%w, h⟩, HΦ, sum⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, l[i]? = some x ∧ htlcGo x = v := by simpa using hv
    have hsnoc : InvFsm.setAmt (l.take (i + 1)) =
        if x.mine && x.state == InvFsm.HtlcAccepted then InvFsm.setAmt (l.take i) + x.amt
        else InvFsm.setAmt (l.take i) := by
      obtain ⟨hi, rfl⟩ := List.getElem?_eq_some_iff.1 hx
      unfold InvFsm.setAmt
      rw [List.take_succ_eq_append_getElem hi, List.foldl_append]; rfl
    clear hv hx
    rcases x with ⟨key, state, mine, amt, tot, expiry, acceptHeight, deadline⟩
    rw [hsnoc]
    wp_auto
    iterate 3 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    all_goals
      iapply forRangePostcondition_do
      iframe
    rw [show (true && state == InvFsm.HtlcAccepted) = false from beq_eq_false_iff_ne.2 Hif]
    iframe
  · iintro ⟨Hres, ⟨%w, h⟩, HΦ, sum⟩
    rw [List.length_map, List.take_length]
    wp_auto
    iapply HΦ; ipureintro; trivial

/-- The record that `Find` returns, which is blank if there is none. -/
def foundGo : Option InvFsm.Htlc → Htlc
  | some h => htlcGo h
  | none => zero_val Htlc

theorem wp_Find (r : Loc) (row : InvFsm.Row) (key : InvFsm.Key) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow r row }}
      (App (Val (r @!! go.GoType.PointerType Row.ty @!! go!"Find")) (Val #(keyGo key)))
    {{ RET (PairV #(foundGo (InvFsm.find row.htlcs key)) #(InvFsm.find row.htlcs key).isSome);
        True }} := by
  wp_start as #Hr
  unfold ownRow
  icases Hr with ⟨%sl, #Hr, #Hs⟩
  iStructNamed Hr
  wp_auto
  ipersist key
  wp_apply (wp_slice_range sl (row.htlcs.map htlcGo) _ rfl (fun i => iprop(
    «$res0_ptr» ↦ zero_val Htlc ∗ «$res1_ptr» ↦ zero_val Bool ∗ (∃ v : Htlc, h_ptr ↦ v) ∗
    (True -∗ Φ (PairV #(foundGo (InvFsm.find row.htlcs key))
      #(InvFsm.find row.htlcs key).isSome)) ∗
    ⌜InvFsm.find (row.htlcs.take i) key = none⌝))) $$ [] [«$res0» «$res1» h HΦ]
  · iexact Hs
  · iframe
    ipureintro; rfl
  · imodintro
    iintro %i %v %hv ⟨Hres0, Hres1, ⟨%w, h⟩, HΦ, %HP⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, row.htlcs[i]? = some x ∧ htlcGo x = v := by simpa using hv
    have hsnoc : InvFsm.find (row.htlcs.take (i + 1)) key =
        if x.key == key then some x else none := by
      obtain ⟨hi, rfl⟩ := List.getElem?_eq_some_iff.1 hx
      unfold InvFsm.find at HP ⊢
      rw [List.take_succ_eq_append_getElem hi, List.find?_append, HP]
      simp [List.find?_cons]; split <;> simp_all
    have hat : x.key = key → InvFsm.find row.htlcs key = some x := by
      intro hk
      unfold InvFsm.find at hsnoc ⊢
      rw [← List.take_append_drop (i + 1) row.htlcs, List.find?_append, hsnoc, hk]; simp
    wp_auto
    iterate 2 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    · have hk : x.key = key := keyGo_inj.1 (by simp only [keyGo, *])
      iapply forRangePostcondition_return
      wp_auto
      simp only [hat hk, foundGo, Option.isSome_some]
      iapply HΦ; ipureintro; trivial
    all_goals
      have hk : ¬ x.key = key := fun h => Hif (by rw [← h])
      iapply forRangePostcondition_do
      iframe
      ipureintro
      rw [hsnoc, ite_eq_right (by simpa using hk)]
  · iintro ⟨Hres0, Hres1, ⟨%w, h⟩, HΦ, %HP⟩
    rw [List.length_map, List.take_length] at HP
    wp_auto
    simp only [HP, foundGo, Option.isSome_none]
    iapply HΦ; ipureintro; trivial

omit package_sem in
theorem ownRow_elim (l : Loc) (r : InvFsm.Row) :
    ownRow (GF := GF) l r ⊢ ∃ sl : GoSlice, l ↦□ rowGo r sl ∗ sl ↦*□ r.htlcs.map htlcGo := by
  unfold ownRow; exact .rfl
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
