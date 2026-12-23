/-
The methods of `states.go` do what the pure ones do.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.StateRep
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Tell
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


theorem wp_own (r : InvFsm.Request) :
    {{ isPkgInit (PROP := IProp GF) pkg }}
      (App (Val ((reqGo r) @!! Request.ty @!! go!"own")) (Val #()))
    {{ (b : Bool), RET #b; ⌜b = r.own⌝ }} := by
  wp_start
  rcases r with ⟨op, key, sub, source, force, paid, due⟩
  wp_auto
  cases due <;> repeat' (first | wp_if_destruct | wp_auto)
  all_goals
    iapply HΦ
    ipureintro
    simp_all [InvFsm.Request.own, InvFsm.OpTimeout, InvFsm.OpRefresh]

set_option hygiene false in
/-- `return to(&S{...}, effects...)`, where `Hsl` owns the effects and `He` the entry. -/
macro "go_to " st:term:max effs:term:max : tactic => `(tactic| (
  wp_alloc ns as Hns
  ipersist Hns
  wp_auto
  wp_apply wp_to _ $st _ $effs $$ [] as %t Ht
  · isplitl []
    · unfold ownState
      iexists ns
      isplitl []
      · ipureintro; rfl
      · unfold ownStruct
        iexists _
        isplitl []
        · iexact Hns
        · iexact He
    · try simp only [List.map_append, List.map_cons, List.map_nil, effectGo]
      iexact Hsl
  iapply HΦ
  iexact Ht))

set_option hygiene false in
/-- The same, where `Hnew` owns the effects. -/
macro "go_new " st:term:max effs:term:max : tactic => `(tactic| (
  icases ownNew_elim _ _ $$ Hnew with ⟨#Hsl, -⟩
  go_to $st $effs))

omit package_sem in
theorem ownTransition_eq (t : Loc) {a b : InvFsm.Step} (h : a = b) :
    ownTransition (GF := GF) t a ⊢ ownTransition t b := by rw [h]

theorem wp_reply (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (sl : GoSlice)
    (effs : List InvFsm.Effect) (kind why : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownNew sl (effs.map effectGo) }}
      (App (App (App (App (App (Val (@! reply)) (Val #v)) (Val #(reqGo r))) (Val #sl)) (Val #kind))
        (Val #why))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.reply e r effs kind why) }} := by
  wp_start as ⟨#He, Hnew⟩
  wp_auto
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_own r $$ [] as %b %hb
  unfold InvFsm.reply
  rw [← hb]
  cases b
  · simp only [Bool.not_false, ite_true]
    wp_auto
    append_lit
    go_new (.idle e) (effs ++ [.reply kind why])
  · simp only [Bool.not_true, Bool.false_eq_true, ite_false]
    wp_auto
    go_new (.idle e) effs

set_option hygiene false in
/-- `return reply(w, req, effects, kind, why)`, where `Hw` owns the entry. -/
macro "go_reply " w:term:max e:term:max effs:term:max k:num y:term:max : tactic => `(tactic| (
  wp_apply wp_reply $w $e r _ $effs (W64 $k) $y $$ [Hnew] as %t Ht
  · iframe Hw Hnew
  iapply HΦ
  iapply ownTransition_eq _ _ $$ Ht
  first | rfl | (simp only [ite_true, Bool.false_eq_true, ite_false]; rfl)))

theorem wp_issue (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (sl : GoSlice)
    (effs : List InvFsm.Effect) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownNew sl (effs.map effectGo) }}
      (App (App (App (Val (@! issue)) (Val #v)) (Val #(reqGo r))) (Val #sl))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.issue e r effs) }} := by
  wp_start as ⟨#He, Hnew⟩
  wp_auto
  unfold InvFsm.issue
  wp_if_destruct
  · rw [ite_eq_left (by rw [Hif]; decide)]
    append_lit
    go_new (.adding e r 0) (effs ++ [.addRow r])
  · rw [ite_eq_right (by simp only [beq_iff_eq]; exact Hif)]
    append_lit
    go_new (.writing e r) (effs ++ [.write r])

theorem wp_answer (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (sl : GoSlice)
    (effs : List InvFsm.Effect) (h : InvFsm.Htlc) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownNew sl (effs.map effectGo) }}
      (App (App (App (App (Val (@! answer)) (Val #v)) (Val #(reqGo r))) (Val #sl)) (Val #(htlcGo h)))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.answer e r effs h) }} := by
  wp_start as ⟨#He, Hnew⟩
  wp_auto
  unfold InvFsm.answer
  wp_if_destruct
  · rw [ite_eq_left (by rw [Hif]; decide)]
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_attach v e h r.sub $$ [] as %w #Hw
    · iexact He
    go_reply w (e.attach h r.sub) effs 8 (W64 0)
  · rw [ite_eq_right (by simp only [beq_iff_eq]; exact Hif)]
    haveI : go.NotInterface go.uint64 := ⟨by simp [go.uint64]⟩
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_Released h.state
    irename He => Hw
    cases InvFsm.releasedState h.state
    · wp_auto
      go_reply v e effs 7 (W64 1)
    · wp_auto
      go_reply v e effs 6 (W64 0)

/-- The constants of the spec in a goal without Go code. -/
macro "spec_consts" : tactic => `(tactic| (
  simp_all [-Nat.not_lt, InvFsm.OpNone, InvFsm.OpLook, InvFsm.OpPay, InvFsm.OpAdd,
    InvFsm.OpSettle, InvFsm.OpCancel, InvFsm.OpExpire, InvFsm.OpRefresh, InvFsm.SourceSpontaneous,
    InvFsm.SourceRebuilt, InvFsm.ReasonNone, InvFsm.ReasonSettled, InvFsm.ReasonNotFound,
    InvFsm.ReasonRecorded, InvFsm.ReasonCanceled, InvFsm.ReplyDone, InvFsm.ReplyRefused,
    InvFsm.ReplyError, InvFsm.ReplyFresh, InvFsm.ReplyMissing, InvFsm.ReplySettle,
    InvFsm.ReplyFail, InvFsm.ReplyHeld, InvFsm.ResultOk, InvFsm.ResultMissing,
    InvFsm.ResultUnknown, InvFsm.InvoiceOpen, InvFsm.ActNone,
    InvFsm.dropEff]))

set_option hygiene false in
/-- `Ht` owns the transition that we return, and `hres` says what the spec returns. -/
macro "by_spec" : tactic => `(tactic| (
  try wp_auto
  iapply HΦ
  iapply ownTransition_eq _ _ $$ Ht
  rw [← hres]
  clear hres
  first | rfl | (spec_consts <;> (intro h; omega))))

set_option hygiene false in
/-- `return reply(...)` with the entry `e`, where `He` owns it. -/
macro "end_reply " e:term:max effs:term:max : tactic => `(tactic| (
  wp_apply wp_reply _ $e _ _ $effs _ _ $$ [Hnew] as %t Ht
  · isplitl []
    · iexact He
    · iexact Hnew
  by_spec))

set_option hygiene false in
/-- `return to(&S{...}, effects...)`, where `Hsl` owns the effects. -/
macro "end_state " st:term:max effs:term:max : tactic => `(tactic| (
  wp_alloc ns as Hns
  ipersist Hns
  wp_auto
  wp_apply wp_to _ $st _ $effs $$ [] as %t Ht
  · isplitl []
    · unfold ownState
      iexists ns
      isplitl []
      · ipureintro; rfl
      · unfold ownStruct
        iexists _
        isplitl []
        · iexact Hns
        · iexact He
    · try simp only [List.map_append, List.map_cons, List.map_nil, effectGo]
      iexact Hsl
  by_spec))

set_option hygiene false in
/-- The same, where `Hnew` owns the effects. -/
macro "end_to " st:term:max effs:term:max : tactic => `(tactic| (
  icases ownNew_elim _ _ $$ Hnew with ⟨#Hsl, -⟩
  end_state $st $effs))

set_option hygiene false in
/-- `return to(&S{...}, Eff{...})`, with a literal list of effects. -/
macro "lit_to " st:term:max effs:term:max : tactic => `(tactic| (
  wp_alloc ns as Hns
  ipersist Hns
  wp_auto
  wp_apply wp_slice_literal
  isplitr
  · ipureintro; first | rfl | trivial
  iintro %lit ⟨Hsl, -⟩
  wp_auto
  ipersist Hsl
  wp_apply wp_to _ $st _ $effs $$ [] as %t Ht
  · isplitl []
    · unfold ownState
      iexists ns
      isplitl []
      · ipureintro; rfl
      · unfold ownStruct
        iexists _
        isplitl []
        · iexact Hns
        · iexact He
    · try simp only [List.map_cons, List.map_nil, effectGo]
      iexact Hsl))

set_option hygiene false in
/-- The same, and the end of the function. -/
macro "end_lit " st:term:max effs:term:max : tactic => `(tactic| (
  lit_to $st $effs
  by_spec))

theorem wp_without (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (sl : GoSlice)
    (effs : List InvFsm.Effect) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownNew sl (effs.map effectGo) }}
      (App (App (App (Val (@! without)) (Val #v)) (Val #(reqGo r))) (Val #sl))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.without e r effs) }} := by
  wp_start as ⟨#He, Hnew⟩
  wp_auto
  generalize hres : InvFsm.without e r effs = res
  unfold InvFsm.without at hres
  repeat' (first | wp_if_destruct | wp_auto)
  all_goals first
    | end_reply e effs
    | (append_lit; end_to (.adding e r 0) (effs ++ [.addRow r]))

theorem wp_begin (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e }}
      (App (App (Val (@! begin)) (Val #v)) (Val #(reqGo r)))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.begin_ e r) }} := by
  wp_start as #He
  icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
  subst hv
  dsimp only [entryGo]
  wp_auto
  generalize hres : InvFsm.begin_ e r = res
  unfold InvFsm.begin_ at hres
  cases hst : e.stale <;> cases hme : e.memory <;> try simp only [hst, hme]
  all_goals repeat' (first | wp_if_destruct | wp_auto)
  all_goals first
    | (ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
       wp_apply wp_without _ e _ _ [] $$ [] as %t Ht
       · isplitl []
         · iexact He
         · simp only [List.map_nil]; iexact Hnew
       by_spec)
    | (ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
       wp_apply wp_issue _ e _ _ [] $$ [] as %t Ht
       · isplitl []
         · iexact He
         · simp only [List.map_nil]; iexact Hnew
       by_spec)
    | end_lit (.loading e r) [.load]

theorem wp_conclude (v : Entry) (e : InvFsm.Entry) (r : InvFsm.Request) (sl : GoSlice)
    (effs : List InvFsm.Effect) (l : Loc) (row : InvFsm.Row) (why : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownEntry v e ∗ ownNew sl (effs.map effectGo) ∗
        ownRow l row }}
      (App (App (App (App (App (Val (@! conclude)) (Val #v)) (Val #(reqGo r))) (Val #sl)) (Val #l))
        (Val #why))
    {{ (t : Loc), RET #t; ownTransition t (InvFsm.conclude e r effs row why) }} := by
  wp_start as ⟨#He, Hnew, #Hr⟩
  wp_auto
  wp_apply wp_Find l row r.key $$ [$Hr]
  generalize hres : InvFsm.conclude e r effs row why = res
  unfold InvFsm.conclude at hres
  haveI : go.NotInterface go.uint64 := ⟨by simp [go.uint64]⟩
  cases hf : InvFsm.find row.htlcs r.key with
  | none =>
    rw [hf] at hres
    simp only [foundGo, Option.isSome_none]
    repeat' (first | wp_if_destruct | wp_auto)
    all_goals end_reply e effs
  | some h =>
    rw [hf] at hres
    simp only [foundGo, Option.isSome_some]
    cases hrel : InvFsm.releasedState h.state <;>
    repeat' (first | wp_if_destruct | wp_auto |
      (wp_method_call; wp_call; wp_auto; wp_apply wp_Released h.state; rw [hrel]))
    all_goals first
      | end_reply e effs
      | (wp_apply wp_answer _ e _ _ effs h $$ [Hnew] as %t Ht
         · isplitl []
           · iexact He
           · iexact Hnew
         by_spec)
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
