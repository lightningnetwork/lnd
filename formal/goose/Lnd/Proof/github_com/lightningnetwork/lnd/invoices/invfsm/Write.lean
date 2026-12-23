/-
`ProcessEvent` of the state that waits for an update of the row, and the
theorem for all states.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Step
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

theorem wp_unpaid (l : Loc) (v : Entry) (inv : InvFsm.Entry) (req : InvFsm.Request)
    (kind why : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Writing.mk v (reqGo req) ∗ ownEntry v inv }}
      (App (App (Val (l @!! go.GoType.PointerType Writing.ty @!! go!"unpaid")) (Val #kind))
        (Val #why))
    {{ (t : Loc), RET #t; ownTransition t (.removing inv req kind why, [.remove]) }} := by
  wp_start as ⟨#Hl, #He⟩
  iStructNamed Hl
  wp_auto
  lit_to (.removing inv req kind why) [.remove]
  try wp_auto
  iapply HΦ
  iexact Ht

set_option hygiene false in
/-- The end of an update that failed. -/
local macro "write_end" : tactic => `(tactic| (
  repeat' (first | wp_if_destruct | wp_auto)
  all_goals first
    | (wp_apply wp_without _ _ req _ [] $$ [] as %t Ht
       · isplitl []
         · iexact Hw
         · simp only [List.map_nil]; iexact Hnew
       taken)
    | (wp_apply wp_reply _ _ req _ [] _ _ $$ [] as %t Ht
       · isplitl []
         · iexact Hw
         · simp only [List.map_nil]; iexact Hnew
       taken)))

set_option hygiene false in
/-- The row may have the update, or the entry has to wait before it tries again. -/
local macro "write_unsure" : tactic => `(tactic| (
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_unsure _ ⟨state, expiresAt, forceExpiry, minExpiry, memory, false, stale, retryAt,
    fails, done.why, fresh, doubt, told, toldSet, holds, waiters, pending⟩ req $$ [] as %w0 #Hw0
  · own_lit
  try wp_auto
  wp_apply wp_failed _ _ now env $$ [] as %w #Hw
  · iexact Hw0
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  write_end))

set_option hygiene false in
/-- The transition is the one of the pure model. -/
local macro "write_done" : tactic => `(tactic| (
  try wp_auto
  iapply HΦ
  iapply ownResult_some _ _ $$ Ht
  rcases req with ⟨rop, ⟨rkc, rkh⟩, rsub, rsource, rforce, rpaid, rdue⟩
  dsimp only [InvFsm.step, InvFsm.onWriting]
  dsimp only at *
  rw [hp]
  dsimp only
  have hd' : e2.due now (~~~(0 : InvFsm.W)) = _ := hd
  rw [hd']
  first
    | rfl
    | (spec_consts; done)
    | (simp_all [InvFsm.ActNone, InvFsm.ResultOk]; done)))

set_option hygiene false in
/-- The update went through, on a row that we keep. -/
local macro "write_ok " u:term:max : tactic => `(tactic| (
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_publish _ ⟨state, expiresAt, forceExpiry, minExpiry, memory, false, stale, retryAt,
    fails, cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩ rl row done.why env
    $$ [] as %w1 %s1 ⟨#Hw1, Hnew⟩
  · iframe Hr
    own_lit
  generalize hp : InvFsm.Entry.publish _ row _ env = p
  rcases p with ⟨e2, news⟩
  dsimp only
  try wp_auto
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_due _ e2 now _ $$ [] as %q %hq
  · iexact Hw1
  subst hq
  generalize hd : e2.due now _ = q
  rcases q with ⟨op, ⟨kc, kh⟩, sub, source, force, paid, due⟩
  rcases done with ⟨act, dwhy⟩
  dsimp only [reqGo, keyGo]
  repeat' (first | wp_if_destruct | wp_auto)
  all_goals rw [show Request.mk req.op (HtlcKey.mk req.key.chan req.key.index) req.sub req.source
    req.force req.paid req.due = reqGo req from rfl]
  all_goals first
    | (wp_apply wp_conclude _ e2 req _ news rl row dwhy $$ [Hnew] as %t Ht
       · iframe Hr
         isplitl []
         · iexact Hw1
         · iexact Hnew
       write_done)
    | (wp_method_call
       wp_call
       wp_auto
       wp_apply wp_failed _ e2 now env $$ [] as %w2 #Hw2
       · iexact Hw1
       try wp_auto
       wp_apply wp_conclude _ (e2.failed now env) req _ news rl row dwhy $$ [Hnew] as %t Ht
       · iframe Hr
         isplitl []
         · iexact Hw2
         · iexact Hnew
       write_done)))

set_option maxHeartbeats 2000000 in
theorem wp_Writing_ProcessEvent (l rl : Loc) (v : Entry) (inv : InvFsm.Entry)
    (req : InvFsm.Request) (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Writing.mk v (reqGo req) ∗ ownEntry v inv ∗
        ownNeeded rl (neededRow (.writing inv req) ev) }}
      (App (App (Val (l @!! go.GoType.PointerType Writing.ty @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env (.writing inv req) ev) }} := by
  wp_start as ⟨#Hl, #He, Hn⟩
  cases ev
  case wrote res row done now =>
    icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
    subst hv
    rcases inv with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt,
      fails, cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩
    dsimp only [eventGo, entryGo]
    iStructNamed Hl
    nested Inv
    nested Req
    wp_auto
    wp_if_destruct
    · ihave #Hr := needed_elim (row := row) _ (by simp [neededRow]) $$ Hn
      try wp_auto
      wp_apply wp_Find rl row req.key $$ [$Hr]
      cases unpaid <;> cases hf : InvFsm.find row.htlcs req.key <;>
        (try simp only [Option.isSome_none, Option.isSome_some]) <;> (try wp_auto)
      · write_ok false
      · write_ok false
      · wp_apply wp_unpaid l _ _ req _ _ $$ [] as %t Ht
        · iframe Hl He
        taken
      · write_ok true
    · cases unpaid
      · by_cases hu : res = W64 3 ∨ req.own = true
        · repeat' (first
            | wp_if_destruct
            | wp_auto
            | (wp_method_call
               wp_call
               wp_auto
               wp_apply wp_own req $$ [] as %b %hb
               cases b))
          all_goals try (exfalso; spec_consts; done)
          all_goals write_unsure
        · repeat' (first
            | wp_if_destruct
            | wp_auto
            | (wp_method_call
               wp_call
               wp_auto
               wp_apply wp_own req $$ [] as %b %hb
               cases b))
          all_goals try (exfalso; spec_consts; done)
          all_goals
            ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
            irename He => Hw
            write_end
      · wp_auto
        repeat' (first | wp_if_destruct | wp_auto)
        all_goals
          wp_apply wp_unpaid l _ _ req _ _ $$ [] as %t Ht
          · iframe Hl He
          taken
  all_goals
    dsimp only [eventGo]
    wp_auto
    refused

set_option hygiene false in
/-- Start the case of one state: take out the struct and its entry. -/
local macro "open_state" : tactic => `(tactic| (
  dsimp only [stateTy]
  wp_start_folded as ⟨Hs, Hn⟩
  dsimp only [ownStruct]
  icases Hs with ⟨%v, #Hl, #He⟩))

/-- `ProcessEvent` of every state does what `InvFsm.step` says: the same next
state and the same effects in the same order, or `ErrUnexpected` where `step`
has no transition. Everything it reads is only borrowed, and it can't panic:
the triple says that no path gets stuck, given the row that `neededRow` asks
for. -/
theorem wp_ProcessEvent (l rl : Loc) (σ : InvFsm.State) (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownStruct l σ ∗ ownNeeded rl (neededRow σ ev) }}
      (App (App (Val (l @!! go.GoType.PointerType (stateTy σ) @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env σ ev) }} := by
  cases σ with
  | idle inv =>
    open_state
    wp_apply wp_Idle_ProcessEvent l rl v inv ev env $$ [Hn] as %t %err Hr
    · iframe Hl He
    iapply HΦ
    iexact Hr
  | loading inv req =>
    open_state
    wp_apply wp_Loading_ProcessEvent l rl v inv req ev env $$ [Hn] as %t %err Hr
    · iframe Hl He Hn
    iapply HΦ
    iexact Hr
  | evaluating inv req =>
    open_state
    wp_apply wp_Evaluating_ProcessEvent l rl v inv req ev env $$ [Hn] as %t %err Hr
    · iframe Hl He Hn
    iapply HΦ
    iexact Hr
  | adding inv req why =>
    open_state
    wp_apply wp_Adding_ProcessEvent l rl v inv req why ev env $$ [Hn] as %t %err Hr
    · iframe Hl He Hn
    iapply HΦ
    iexact Hr
  | writing inv req =>
    open_state
    wp_apply wp_Writing_ProcessEvent l rl v inv req ev env $$ [Hn] as %t %err Hr
    · iframe Hl He Hn
    iapply HΦ
    iexact Hr
  | removing inv req kind why =>
    open_state
    wp_apply wp_Removing_ProcessEvent l rl v inv req kind why ev env $$ [Hn] as %t %err Hr
    · iframe Hl He Hn
    iapply HΦ
    iexact Hr
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
