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


omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx hG sem package_sem in
theorem take_filter {α : Type} {l : List α} {i : Nat} {x : α} (p : α → Bool)
    (hx : l[i]? = some x) :
    (l.take (i + 1)).filter p = (l.take i).filter p ++ (if p x then [x] else []) := by
  obtain ⟨hi, hx'⟩ := List.getElem?_eq_some_iff.1 hx
  rw [List.take_succ_eq_append_getElem hi, hx', List.filter_append]
  cases h : p x <;> simp [h]

theorem wp_failWaiters (h : InvFsm.Hold) (ws : GoSlice) (l : List InvFsm.Waiter) (why : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ws ↦*□ l.map waiterGo }}
      (App (App (App (Val (@! failWaiters)) (Val #(holdGo h))) (Val #ws)) (Val #why))
    {{ (sl : GoSlice), RET #sl; ownNew sl ((InvFsm.Entry.failWaiters h l why).map effectGo) }} := by
  wp_start as #Hws
  wp_auto
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
  ipersist h
  iStructNamed h
  ipersist why
  wp_apply (wp_slice_range ws (l.map waiterGo) _ rfl (fun i => iprop(
    (∃ v : Waiter, w_ptr ↦ v) ∗
    (∃ sl : GoSlice, effects_ptr ↦ sl ∗
      ownNew sl ((InvFsm.Entry.failWaiters h (l.take i) why).map effectGo)))))
    $$ [] [w effects Hnew]
  · iexact Hws
  · iframe
    simp only [List.take_zero, InvFsm.Entry.failWaiters, InvFsm.Entry.waitersOf,
      List.filter_nil, List.map_nil]
    iexact Hnew
  · imodintro
    iintro %i %v %hv ⟨⟨%w0, w⟩, ⟨%sl, effects, Hnew⟩⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, l[i]? = some x ∧ waiterGo x = v := by simpa using hv
    simp only [InvFsm.Entry.failWaiters, InvFsm.Entry.waitersOf, take_filter _ hx,
      List.map_append]
    wp_auto
    iterate 2 (all_goals (try wp_if_destruct); all_goals (try wp_auto))
    · have hk : x.key = h.key := keyGo_inj.1 (by simp_all [keyGo])
      append_one GoInterface Effect.ty sl _
        (interface.mkOk FailHtlc.ty #(FailHtlc.mk (keyGo h.key) x.sub h.acceptHeight why))
      iapply forRangePostcondition_do
      iframe
      simp only [hk, beq_self_eq_true, ite_true, List.map_cons, List.map_nil, effectGo]
      iexact Hnew
    all_goals
      have hk : ¬ x.key = h.key := fun h => Hif (by rw [h])
      iapply forRangePostcondition_do
      iframe
      simp only [beq_eq_false_iff_ne.2 hk, Bool.false_eq_true, ite_false, List.map_nil,
        List.append_nil]
      iexact Hnew
  · iintro ⟨⟨%w0, w⟩, ⟨%sl, effects, Hnew⟩⟩
    rw [List.length_map, List.take_length]
    wp_auto
    iapply HΦ
    iexact Hnew

theorem wp_pendingOf (l : Loc) (r : InvFsm.Row) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (Val (@! pendingOf)) (Val #l))
    {{ (sl : GoSlice), RET #sl; ownNew sl ((InvFsm.Entry.pendingOf r.htlcs).map keyGo) }} := by
  wp_start as #Hr
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hv, #Hs⟩
  iStructNamed Hv
  wp_auto
  ihave Hnew := ownNew_nil (V := HtlcKey) (GF := GF)
  rw [show (Perennial.zero_val GoSlice) = slice.nil from rfl]
  wp_apply (wp_slice_range rs (r.htlcs.map htlcGo) _ rfl (fun i => iprop(
    (∃ v : Htlc, h_ptr ↦ v) ∗
    (∃ sl : GoSlice, pending_ptr ↦ sl ∗
      ownNew sl ((InvFsm.Entry.pendingOf (r.htlcs.take i)).map keyGo)))))
    $$ [] [h pending Hnew]
  · iexact Hs
  · iframe
    simp only [List.take_zero, InvFsm.Entry.pendingOf, List.filter_nil, List.map_nil]
    iexact Hnew
  · imodintro
    iintro %i %v %hv ⟨⟨%w0, h⟩, ⟨%sl, pending, Hnew⟩⟩
    obtain ⟨x, hx, rfl⟩ : ∃ x, r.htlcs[i]? = some x ∧ htlcGo x = v := by simpa using hv
    simp only [InvFsm.Entry.pendingOf, take_filter _ hx, List.map_append]
    wp_auto
    wp_if_destruct
    · try wp_auto
      append_one HtlcKey HtlcKey.ty sl _ (keyGo x.key)
      iapply forRangePostcondition_do
      iframe
      rw [ite_eq_left (by rw [Hif]; decide)]
      simp only [List.map_cons, List.map_nil]
      iexact Hnew
    · iapply forRangePostcondition_do
      iframe
      rw [ite_eq_right (by simp only [beq_iff_eq]; exact Hif)]
      simp only [List.map_nil, List.append_nil]
      iexact Hnew
  · iintro ⟨⟨%w0, h⟩, ⟨%sl, pending, Hnew⟩⟩
    rw [List.length_map, List.take_length]
    wp_auto
    iapply HΦ
    iexact Hnew
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
