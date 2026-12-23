/-
The states of states.go after a load: with a row, and without one.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.States
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Resolve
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

set_option hygiene false in
/-- Read access to the fields of a struct in a persistent struct. -/
macro "nested " h:ident : tactic => `(tactic| (
  ihave #Hnested := $h:ident
  iStructNamed Hnested))

set_option hygiene false in
/-- `return reply(...)` without other effects, where `He` owns the entry `e`. -/
macro "end_none " e:term:max : tactic => `(tactic| (
  wp_apply wp_reply _ $e _ _ [] _ _ $$ [] as %t Ht
  · isplitl []
    · iexact He
    · simp only [List.map_nil]; iexact Hnew
  by_spec))

/-- The entry of a memory set that has no row. -/
@[simp] def keptSet (e : InvFsm.Entry) : InvFsm.Entry :=
  { e with stale := false, fails := W64 0, cause := W64 0, fresh := false }

theorem wp_missing (l : Loc) (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (sl : Loc)
    (set : InvFsm.Row) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Loading.mk v (reqGo r) ∗ ownEntry v e ∗
        (if e.memory then ownRow sl set else iprop(True)) }}
      (App (Val (l @!! go.GoType.PointerType Loading.ty @!! go!"missing")) (Val #sl))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.missing e r set) }} := by
  wp_start as ⟨#Hl, #He, Hr⟩
  iStructNamed Hl
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  dsimp only [entryGo]
  nested Inv
  nested Req
  wp_auto
  generalize hres : InvFsm.missing e r set = res
  unfold InvFsm.missing at hres
  cases hme : e.memory
  · wp_auto
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_gone _ e $$ [] as %w %sl1 ⟨#Hw, Hnew⟩
    · iexact He
    repeat' (first | wp_if_destruct | wp_auto)
    all_goals first
      | (append_lit
         irename Hw => He
         end_to (.evaluating {} r) (e.goneEffects ++ [.evaluate r]))
      | (wp_apply wp_without _ {} _ _ e.goneEffects $$ [Hnew] as %t Ht
         · isplitl []
           · iexact Hw
           · iexact Hnew
         by_spec)
  · simp only [ite_true]
    icases Hr with #Hr
    ihave #Hw : ownEntry (GF := GF) (Entry.mk e.state e.expiresAt e.forceExpiry e.minExpiry true
        e.unpaid false e.retryAt (W64 0) (W64 0) false e.doubt e.told e.toldSet hs ws ps)
        (keptSet e) $$ []
    · unfold ownEntry
      iexists hs, ws, ps
      dsimp only [keptSet]
      iframe Hh Hws Hp
      ipureintro; rw [← hme]; rfl
    ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
    wp_auto
    dsimp only
    simp only [ReasonNone]
    wp_auto
    dsimp only
    irename He => He0
    irename Hw => He
    cases hf : InvFsm.find set.htlcs r.key <;> rw [hf] at hres
    all_goals repeat' (first | wp_if_destruct | wp_auto |
      (wp_apply wp_Find sl set r.key $$ [$Hr]; rw [hf]
       simp only [foundGo, Option.isSome_none, Option.isSome_some]))
    all_goals first
      | end_none (keptSet e)
      | (wp_apply wp_answer _ (keptSet e) _ _ [] _ $$ [] as %t Ht
         · isplitl []
           · iexact He
           · simp only [List.map_nil]; iexact Hnew
         by_spec)
      | end_lit (.evaluating (keptSet e) r) [.evaluate r]
theorem wp_settleDoubt (v : Entry) (e : InvFsm.Entry) (l : Loc) (row : InvFsm.Row) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownRow l row }}
      (App (Val (v @!! Entry.ty @!! go!"settleDoubt")) (Val #l))
    {{ (w : Entry), RET #w; ownEntry w (InvFsm.settleDoubt e row) }} := by
  wp_start as ⟨#He, #Hr⟩
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hrow, #Hrs⟩
  ihave %Hlen := ownSlice_len $$ Hrs
  rw [List.length_map] at Hlen
  subst hv
  have hz : (rs.len = W64 0) ↔ row.htlcs.length = 0 := by rw [Hlen.1]; word
  rcases e with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt, fails,
    cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩
  dsimp only [entryGo]
  iStructNamed Hrow
  wp_auto
  cases doubt
  all_goals repeat' (first | wp_if_destruct | wp_auto)
  all_goals
    try dsimp only
    iapply HΦ
    unfold ownEntry
    iexists hs, ws, ps
    simp_all [InvFsm.settleDoubt, InvFsm.InvoiceOpen]
    try iframe Hh Hws Hp
    try (ipureintro; rfl)

set_option hygiene false in
/-- `inv.publish(r, cause, env)`, and what `found` does after it. -/
macro "publish_row " m:term:max : tactic => `(tactic| (
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_publish _ ⟨state, expiresAt, forceExpiry, minExpiry, memory, false, stale, retryAt,
    fails, W64 0, fresh, doubt, told, toldSet, holds, waiters, pending⟩ rl row _ env
    $$ [] as %w %s1 ⟨#Hpub, Hnews⟩
  · isplitl []
    · unfold ownEntry
      iexists hs, ws, ps
      iframe Hh Hws Hp
      ipureintro; rfl
    · iexact Hr
  generalize hp : InvFsm.Entry.publish _ row _ env = p
  rcases p with ⟨e2, news⟩
  dsimp only
  icases ownNew_elim _ _ $$ Hnews with ⟨#Hs1, -⟩
  try wp_auto
  try rw [show Perennial.zero_val GoSlice = slice.nil from rfl]
  wp_apply wp_append_new _ _ _ _ DFrac.discard $$ [Hnew] as %s2 Hnew
  · iframe Hnew
    iexact Hs1
  try wp_auto
  wp_method_call
  wp_call
  try wp_auto
  wp_apply wp_own r $$ [] as %b %hb
  irename He => He1
  irename Hpub => He
  first
    | rw [show ([] : List GoInterface) ++ news.map effectGo =
        (InvFsm.dropEff $m ++ news).map effectGo from rfl]
    | rw [show ([] : List GoInterface) ++ [interface.mkOk DropSet.ty #(Perennial.zero_val DropSet)] ++
        news.map effectGo = (InvFsm.dropEff $m ++ news).map effectGo from rfl]
  cases hf : InvFsm.find row.htlcs r.key <;> cases b
  all_goals repeat' (first
    | wp_if_destruct
    | wp_auto
    | (wp_apply wp_Find rl row r.key $$ []
       · iexact Hr
       rw [hf]
       try simp only [foundGo, Option.isSome_none, Option.isSome_some]))
  all_goals first
    | end_reply e2 (InvFsm.dropEff $m ++ news)
    | (wp_apply wp_answer _ e2 _ _ (InvFsm.dropEff $m ++ news) _ $$ [Hnew] as %t Ht
       · isplitl []
         · iexact He
         · iexact Hnew
       by_spec)
    | (wp_apply wp_issue _ e2 _ _ (InvFsm.dropEff $m ++ news) $$ [Hnew] as %t Ht
       · isplitl []
         · iexact He
         · iexact Hnew
       by_spec)
    | trace_state))

set_option maxHeartbeats 2000000 in
theorem wp_found (l : Loc) (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (rl : Loc)
    (row : InvFsm.Row) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Loading.mk v (reqGo r) ∗ ownEntry v e ∗
        ownRow rl row }}
      (App (App (Val (l @!! go.GoType.PointerType Loading.ty @!! go!"found")) (Val #rl))
        (Val #(envGo env)))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.found e r row env) }} := by
  wp_start as ⟨#Hl, #He0, #Hr⟩
  iStructNamed Hl
  icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hrow, #Hrs⟩
  ihave %Hlen := ownSlice_len $$ Hrs
  rw [List.length_map] at Hlen
  have hz : (rs.len = W64 0) ↔ row.htlcs.length = 0 := by rw [Hlen.1]; word
  ihave %hmem : ⌜v.Memory' = e.memory⌝ $$ []
  · icases ownEntry_elim _ _ $$ He0 with ⟨%hs, %ws, %ps, %hv, -⟩
    subst hv
    ipureintro; rfl
  nested Inv
  nested Req
  nested Hrow
  wp_auto
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_settleDoubt v e rl row $$ [] as %v1 #He
  · iframe He0 Hr
  generalize hres : InvFsm.found e r row env = res
  unfold InvFsm.found InvFsm.foundRow at hres
  dsimp only at hres
  generalize InvFsm.settleDoubt e row = e1 at hres ⊢
  rcases e1 with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt, fails,
    cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  dsimp only [entryGo]
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  rw [hmem]
  cases unpaid <;> cases hm : e.memory
  all_goals repeat' (first
    | wp_if_destruct
    | wp_auto
    | (simp only [ReasonNone, ReasonCanceled]; wp_auto))
  all_goals first
    | end_lit (.removing ⟨state, expiresAt, forceExpiry, minExpiry, memory, true, stale, retryAt,
         fails, cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩ r 0 0) [.remove]
    | (rw [show Perennial.zero_val GoSlice = slice.nil from rfl]
       append_lit
       publish_row true)
    | publish_row false
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
