/-
The methods of the entry in `entry.go` do what the pure ones do.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Publish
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


omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx hG sem package_sem in
theorem take_flatMap {α β γ : Type} {l : List α} {i : Nat} {x : α} (R : α → β) (f : β → List γ)
    (hx : l[i]? = some x) :
    ((l.take (i + 1)).map R).flatMap f = ((l.take i).map R).flatMap f ++ f (R x) := by
  obtain ⟨hi, hx'⟩ := List.getElem?_eq_some_iff.1 hx
  rw [List.take_succ_eq_append_getElem hi, hx']
  simp

theorem wp_gone (v : Entry) (e : InvFsm.Entry) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (Val (v @!! Entry.ty @!! go!"gone")) (Val #()))
    {{ (w : Entry) (sl : GoSlice), RET (PairV #w #sl);
        ownEntry w {} ∗ ownNew sl (e.goneEffects.map effectGo) }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  wp_auto
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
  wp_apply (wp_slice_range hs (e.holds.map holdGo) _ rfl (fun i => iprop(
    e_ptr ↦ entryGo e hs ws ps ∗ (∃ v : Hold, h_ptr ↦ v) ∗
    (∃ sl : GoSlice, effects_ptr ↦ sl ∗ ownNew sl ((((e.holds.take i).map id).flatMap
      (fun h => InvFsm.Entry.failWaiters h e.waiters InvFsm.ReasonNotFound)).map effectGo)))))
    $$ [] [e h effects Hnew]
  · iexact Hh
  · iframe
    simp only [List.take_zero, List.map_nil, List.flatMap_nil]
    iexact Hnew
  · imodintro
    iintro %i %v %hv ⟨e, ⟨%w0, h⟩, ⟨%sl, effects, Hnew⟩⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, e.holds[i]? = some x ∧ holdGo x = v := by simpa using hv
    rw [take_flatMap _ _ hx, List.map_append]
    wp_auto
    wp_apply wp_failWaiters x ws e.waiters $$ [$Hws] as %s2 Hs2
    icases ownNew_elim _ _ $$ Hs2 with ⟨#Hs2, -⟩
    wp_apply wp_append_new sl _ s2 _ DFrac.discard $$ [$Hnew $Hs2] as %s3 Hs3
    iapply forRangePostcondition_do
    iframe
    dsimp only [id]
    rw [show InvFsm.ReasonNotFound = W64 2 by unfold InvFsm.ReasonNotFound; rfl]
    iexact Hs3
  · iintro ⟨e, ⟨%w0, h⟩, ⟨%sl, effects, Hnew⟩⟩
    rw [List.length_map, List.take_length, List.map_id]
    wp_auto
    iapply HΦ
    unfold InvFsm.Entry.goneEffects
    iframe Hnew
    unfold ownEntry
    iexists slice.nil, slice.nil, slice.nil
    ihave #H1 := ownSlice_nil (V := Hold) (GF := GF) DFrac.discard
    ihave #H2 := ownSlice_nil (V := Waiter) (GF := GF) DFrac.discard
    ihave #H3 := ownSlice_nil (V := HtlcKey) (GF := GF) DFrac.discard
    simp only [List.map_nil]
    iframe H1 H2 H3
    ipureintro; rfl

set_option hygiene false in
/-- The loop that adds the waiters of the HTLC `x` to one of the lists. -/
local macro "waiter_loop " y:term:max ptr:ident l:ident go:term:max f:term:max add:tacticSeq : tactic => `(tactic| (
  wp_apply (wp_slice_range ws (e.waiters.map waiterGo) _ rfl (fun j => iprop(
    e_ptr ↦ entryGo e hs ws ps ∗ h_ptr ↦ holdGo $y ∗ (∃ v : Waiter, w_ptr ↦ v) ∗
    (∃ sl : GoSlice, $ptr ↦ sl ∗ ownNew sl ((List.map $go $l) ++
      (((e.waiters.take j).filter (fun w => w.key == ($y).key)).map $f).map $go)))))
    $$ [] [e h w Hacc Hptr]
  · iexact Hws
  · iframe
    simp only [List.take_zero, List.filter_nil, List.map_nil, List.append_nil]
    iexact Hacc
  · imodintro
    iintro %j %v %hv ⟨e, h, ⟨%w1, w⟩, ⟨%sl, Hptr, Hnew⟩⟩
    obtain ⟨y, hy, rfl⟩ : ∃ y, e.waiters[j]? = some y ∧ waiterGo y = v := by simpa using hv
    rw [take_filter _ hy, List.map_append, List.map_append, ← List.append_assoc]
    wp_auto
    iterate 2 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    · have hk : y.key = ($y).key := keyGo_inj.1 (by simp_all [keyGo])
      ($add)
      iapply forRangePostcondition_do
      iframe
      simp only [hk, beq_self_eq_true, ite_true, List.map_cons, List.map_nil, effectGo, id]
      iexact Hnew
    all_goals
      have hk : ¬ y.key = ($y).key := fun h => Hif (by rw [h])
      iapply forRangePostcondition_do
      iframe
      simp only [beq_eq_false_iff_ne.2 hk, Bool.false_eq_true, ite_false, List.map_nil,
        List.append_nil]
      iexact Hnew
  · iintro ⟨e, h, ⟨%w1, w⟩, ⟨%sl, Hptr, Hnew⟩⟩
    rw [List.length_map, List.take_length]
    iapply forRangePostcondition_do
    dsimp only
    simp only [List.map_nil, List.append_nil, List.map_cons, List.map_id,
      InvFsm.Entry.waitersOf, InvFsm.Entry.settleWaiters]
    iframe))

set_option hygiene false in
/-- The hold `x'` stays, and so do its waiters. -/
local macro "keep_hold " y:term:max : tactic => `(tactic| (
  repeat wp_auto
  try rw [show Hold.mk (keyGo x.key) rc.acceptHeight rc.deadline =
    holdGo ⟨x.key, rc.acceptHeight, rc.deadline⟩ from rfl]
  irename H1 => Hnew
  append_one Hold Hold.ty s1 _ (holdGo $y)
  irename Hnew => H1
  irename H2 => Hacc
  irename waiters => Hptr
  waiter_loop $y waiters_ptr l2 waiterGo id
    (append_one Waiter Waiter.ty sl _ (waiterGo y))))

set_option hygiene false in
/-- The hold fails to all its waiters. -/
local macro "fail_all " why:term:max : tactic => `(tactic| (
  repeat wp_auto
  try (simp only [ReasonNotFound]; wp_auto; rw [show InvFsm.ReasonNotFound = W64 2 by unfold InvFsm.ReasonNotFound; rfl])
  wp_apply wp_failWaiters x ws e.waiters $why $$ [] as %s4 Hs4
  · iframe Hws
  icases ownNew_elim _ _ $$ Hs4 with ⟨#Hs4, -⟩
  wp_apply wp_append_new s3 _ s4 _ DFrac.discard $$ [H3] as %s5 Hs5
  · iframe H3 Hs4
  iapply forRangePostcondition_do
  simp only [List.map_nil, List.append_nil]
  iframe
  try iexact Hs5))

theorem wp_resolve (v : Entry) (e : InvFsm.Entry) (l : Loc) (r : InvFsm.Row) (cause : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownRow l r }}
      (App (App (Val (v @!! Entry.ty @!! go!"resolve")) (Val #l)) (Val #cause))
    {{ (w : Entry) (sl : GoSlice), RET (PairV #w #sl);
        ownEntry w (e.resolve r cause).1 ∗ ownNew sl ((e.resolve r cause).2.map effectGo) }} := by
  wp_start as ⟨#He, #Hr⟩
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  wp_auto
  ihave Hn1 := ownNew_nil (V := Hold) (GF := GF)
  ihave Hn2 := ownNew_nil (V := Waiter) (GF := GF)
  ihave Hn3 := ownNew_nil (V := GoInterface) (GF := GF)
  rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
  ipersist cause
  ipersist r
  let R := InvFsm.Entry.resolveHold r cause e.waiters
  wp_apply (wp_slice_range hs (e.holds.map holdGo) _ rfl (fun i => iprop(
    e_ptr ↦ entryGo e hs ws ps ∗ (∃ v : Hold, h_ptr ↦ v) ∗
    (∃ sl : GoSlice, holds_ptr ↦ sl ∗
      ownNew sl ((((e.holds.take i).map R).flatMap (·.1)).map holdGo)) ∗
    (∃ sl : GoSlice, waiters_ptr ↦ sl ∗
      ownNew sl ((((e.holds.take i).map R).flatMap (·.2.1)).map waiterGo)) ∗
    (∃ sl : GoSlice, effects_ptr ↦ sl ∗
      ownNew sl ((((e.holds.take i).map R).flatMap (·.2.2)).map effectGo)))))
    $$ [] [e h holds waiters effects Hn1 Hn2 Hn3]
  · iexact Hh
  · iframe
    simp only [List.take_zero, List.map_nil, List.flatMap_nil]
    iframe Hn1 Hn2 Hn3
  · imodintro
    iintro %i %v %hv ⟨e, ⟨%w0, h⟩, ⟨%s1, holds, H1⟩, ⟨%s2, waiters, H2⟩, ⟨%s3, effects, H3⟩⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, e.holds[i]? = some x ∧ holdGo x = v := by simpa using hv
    simp only [take_flatMap R _ hx, List.map_append]
    generalize ((e.holds.take i).map R).flatMap (·.1) = l1
    generalize ((e.holds.take i).map R).flatMap (·.2.1) = l2
    generalize ((e.holds.take i).map R).flatMap (·.2.2) = l3
    generalize hRx : R x = px
    unfold R InvFsm.Entry.resolveHold at hRx
    clear R
    wp_auto
    wp_apply wp_Find l r x.key $$ [$Hr]
    icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hrow, #Hrs⟩
    iStructNamed Hrow
    rcases hf : InvFsm.find r.htlcs x.key with _ | rc
    · rw [hf] at hRx
      simp only [foundGo, Option.isSome_none]
      wp_auto
      cases hp : r.isPartial
      · rw [hp, ite_eq_right Bool.false_ne_true] at hRx
        subst hRx
        fail_all (W64 2)
      · rw [hp, ite_eq_left rfl] at hRx
        subst hRx
        keep_hold x
    · rw [hf] at hRx
      simp only [foundGo, Option.isSome_some]
      wp_auto
      by_cases ha : rc.state = 1#64
      · dsimp only at hRx
        rw [ite_eq_left (by rw [ha]; decide)] at hRx
        subst hRx
        rw [ha]
        keep_hold (InvFsm.Hold.mk x.key rc.acceptHeight rc.deadline)
      · dsimp only at hRx
        rw [ite_eq_right (by simp only [beq_iff_eq]; exact ha)] at hRx
        rw [_root_.decide_eq_false (p := rc.state = W64 1) ha]
        wp_auto
        haveI : go.NotInterface go.uint64 := ⟨by simp [go.uint64]⟩
        wp_method_call
        wp_call
        wp_auto
        wp_apply wp_Released rc.state
        cases hr : InvFsm.releasedState rc.state
        · rw [hr, ite_eq_right Bool.false_ne_true] at hRx
          subst hRx
          fail_all cause
        · rw [hr, ite_eq_left rfl] at hRx
          subst hRx
          wp_auto
          irename H3 => Hacc
          irename effects => Hptr
          waiter_loop x effects_ptr l3 effectGo (fun w => InvFsm.Effect.settleHtlc x.key w.sub)
            (append_one GoInterface Effect.ty sl _
              (interface.mkOk SettleHtlc.ty #(SettleHtlc.mk (keyGo x.key) y.sub)))
  · iintro ⟨e, ⟨%w0, h⟩, ⟨%s1, holds, H1⟩, ⟨%s2, waiters, H2⟩, ⟨%s3, effects, H3⟩⟩
    rw [List.length_map, List.take_length]
    wp_auto
    iapply HΦ
    unfold InvFsm.Entry.resolve
    dsimp only
    iframe H3
    unfold ownEntry
    iexists s1, s2, ps
    icases ownNew_elim _ _ $$ H1 with ⟨#H1, -⟩
    icases ownNew_elim _ _ $$ H2 with ⟨#H2, -⟩
    iframe Hp
    isplitl []
    · ipureintro; rfl
    · isplitl []
      · iexact H1
      · iexact H2
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
