/-
The methods of the entry in `entry.go` do what the pure ones do.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Resolve
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Time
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


set_option maxHeartbeats 1000000 in
theorem wp_tell (v : Entry) (e : InvFsm.Entry) (l : Loc) (r : InvFsm.Row) (sl : GoSlice)
    (effs : List InvFsm.Effect) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownRow l r ∗
        ownNew sl (effs.map effectGo) }}
      (App (App (App (Val (v @!! Entry.ty @!! go!"tell")) (Val #l)) (Val #sl)) (Val #(envGo env)))
    {{ (w : Entry) (s' : GoSlice), RET (PairV #w #s');
        ownEntry w (e.tell r env).1 ∗ ownNew s' ((effs ++ (e.tell r env).2).map effectGo) }} := by
  wp_start as ⟨#He, #Hr, Hnew⟩
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hrow, #Hrs⟩
  iStructNamed Hrow
  subst hv
  generalize ht : e.tell r env = res
  rcases e with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt, fails,
    cause, fresh, doubt, told, toldSet, holds, waiters, pending⟩
  dsimp only
  iclear He
  wp_auto
  rcases env with ⟨retryMin, retryMax, collect⟩
  cases fresh <;> repeat' (first | wp_if_destruct | wp_auto | append_lit |
    simp only [Bool.not_true, Bool.not_false] |
    (simp only [InvoiceOpen]; wp_auto) |
    (wp_apply wp_Row_Disclosed l r $$ [$Hr]
     cases hd : InvFsm.disclosed r.htlcs <;> simp only [Bool.not_true, Bool.not_false]))
  all_goals
    simp_all [-Nat.not_lt, InvFsm.Entry.tell, InvFsm.Entry.tellFresh, InvFsm.Entry.tellState,
      InvFsm.Entry.tellSets, InvFsm.InvoiceOpen, InvFsm.InvoiceCanceled, BitVec.lt_def]
    try subst ht
    iapply HΦ
    dsimp only
    simp only [List.map_nil, List.append_nil, List.map_cons, List.append_assoc,
      List.cons_append, List.nil_append, effectGo]
    iframe Hnew
    unfold ownEntry
    iexists hs, ws, ps
    iframe Hh Hws Hp
    ipureintro; rfl

set_option hygiene false in
/-- The end of `publish`: the clients of an invoice with a row learn of it. -/
local macro "publish_end " p:ident m:term:max pend:term:max : tactic => `(tactic| (
  try wp_auto
  cases memory
  · simp only [Bool.false_eq_true, ite_false]
    wp_auto
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_tell _ ⟨r.state, r.expiresAt, r.forceExpiry, $m, false, unpaid, stale, retryAt,
      fails, cause1, fresh, doubt, told, toldSet, holds, waiters, $pend⟩ l r s1 eff1 env $$ [Hnew] as %w2 %s2 ⟨#Hw2, Hnew2⟩
    · iframe Hr Hnew
      unfold ownEntry
      iexists hs, ws, $p
      iframe Hh Hws Hps
      ipureintro; rfl
    iapply HΦ
    iframe Hw2
    iexact Hnew2
  · simp only [ite_true]
    wp_auto
    iapply HΦ
    iframe Hnew
    unfold ownEntry
    iexists hs, ws, $p
    iframe Hh Hws Hps
    ipureintro; rfl))

theorem wp_publish (v : Entry) (e : InvFsm.Entry) (l : Loc) (r : InvFsm.Row) (cause : w64)
    (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownRow l r }}
      (App (App (App (Val (v @!! Entry.ty @!! go!"publish")) (Val #l)) (Val #cause))
        (Val #(envGo env)))
    {{ (w : Entry) (s' : GoSlice), RET (PairV #w #s');
        ownEntry w (e.publish r cause env).1 ∗
        ownNew s' ((e.publish r cause env).2.map effectGo) }} := by
  wp_start as ⟨#He, #Hr⟩
  have hres := wp_resolve (GF := GF) v e l r cause
  unfold InvFsm.Entry.publish
  generalize e.resolve r cause = a at hres ⊢
  rcases a with ⟨⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt, fails,
    cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩, eff1⟩
  dsimp only at hres ⊢
  unfold InvFsm.Entry.copyRow
  wp_auto
  wp_method_call
  wp_call
  wp_auto
  wp_apply hres $$ [] as %w %s1 ⟨#Hw, Hnew⟩
  · iframe He Hr
  icases ownEntry_elim _ _ $$ Hw with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hrow, #Hrs⟩
  iStructNamed Hrow
  dsimp only [entryGo]
  wp_auto
  cases hp : r.isPartial
  · wp_auto
    wp_apply wp_MinExpiry l r $$ [$Hr] as %m %hm
    subst hm
    wp_apply wp_pendingOf l r $$ [$Hr] as %ps' Hps
    icases ownNew_elim _ _ $$ Hps with ⟨#Hps, -⟩
    simp only [Bool.false_eq_true, ite_false]
    publish_end ps' (InvFsm.minExpiryOf r.htlcs) (InvFsm.Entry.pendingOf r.htlcs)
  · wp_auto
    simp only [ite_true]
    irename Hp => Hps
    publish_end ps minExpiry pending
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
