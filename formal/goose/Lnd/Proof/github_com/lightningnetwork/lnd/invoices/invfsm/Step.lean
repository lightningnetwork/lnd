/-
`ProcessEvent` of every state, against the transition function of the pure
model.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Found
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

/-- The Go value of an event. `l` points to its row, if it has one. -/
def eventGo (l : Loc) : InvFsm.Event → GoInterface
  | .nil => interface.nil
  | .start req => interface.mkOk Start.ty #(Start.mk (reqGo req))
  | .tick now height => interface.mkOk Tick.ty #(Tick.mk now height)
  | .unsubscribe sub => interface.mkOk Unsubscribe.ty #(Unsubscribe.mk sub)
  | .loaded res _ now => interface.mkOk Loaded.ty #(Loaded.mk res l now)
  | .evaluated _ why => interface.mkOk Evaluated.ty #(Evaluated.mk l why)
  | .added res _ now => interface.mkOk Added.ty #(Added.mk res l now)
  | .wrote res _ done now =>
      interface.mkOk Wrote.ty #(Wrote.mk res l (Decision.mk done.act done.why) now)
  | .removed res now => interface.mkOk Removed.ty #(Removed.mk res now)

/-- The row that an event must come with in a state. The caller can pass a nil
pointer with every other event. -/
def neededRow : InvFsm.State → InvFsm.Event → Option InvFsm.Row
  | .loading inv _, .loaded res row _ =>
      if res = W64 0 ∨ (res = W64 1 ∧ inv.memory = true) then some row else none
  | .evaluating _ _, .evaluated row _ => some row
  | .adding _ req _, .added res row _ =>
      if res = W64 0 ∧ ¬(req.op = W64 2 ∧ req.source = W64 2) then some row else none
  | .writing _ _, .wrote res row _ _ => if res = W64 0 then some row else none
  | _, _ => none

def ownNeeded (l : Loc) : Option InvFsm.Row → IProp GF
  | some row => ownRow l row
  | none => iprop(True)

/-- What `ProcessEvent` returns: a transition, or `ErrUnexpected` for an event
that the state doesn't take. -/
def ownResult (t : Loc) (err : GoInterface) : Option InvFsm.Step → IProp GF
  | some st => iprop(⌜err = interface.nil⌝ ∗ ownTransition t st)
  | none => iprop(∃ e : GoInterfaceOk, ⌜err = interface.ok e⌝ ∗
      globalAddr ErrUnexpected ↦□ interface.ok e)

omit [GooseExts] [GooseSemantics] [GooseInterp] go_gctx in
theorem beq_decide (a b : w64) : (a == b) = decide (a = b) := by
  by_cases h : a = b <;> simp [h]

omit package_sem in
theorem ownResult_some (t : Loc) {st : InvFsm.Step} {o : Option InvFsm.Step} (h : some st = o) :
    ownTransition (GF := GF) t st ⊢ ownResult t interface.nil o := by
  subst h
  unfold ownResult
  dsimp only
  iintro Ht
  iframe Ht
  ipureintro; rfl

set_option hygiene false in
/-- `return t, nil`, where `Ht` owns the transition `t`. -/
macro "taken" : tactic => `(tactic| (
  try wp_auto
  iapply HΦ
  iapply ownResult_some _ _ $$ Ht
  first
    | rfl
    | (dsimp only [InvFsm.step, InvFsm.onIdle, InvFsm.onLoading, InvFsm.onEvaluating,
         InvFsm.onAdding, InvFsm.onWriting, InvFsm.onRemoving]
       first | rfl | (spec_consts <;> (intro h; omega)))))

set_option hygiene false in
/-- An event that the state doesn't take. -/
macro "refused" : tactic => `(tactic| (
  ihave #Hinit := isInit_access $$ Hpkg
  icases Hinit with ⟨%eu, #Herr⟩
  wp_auto
  iapply HΦ
  unfold ownResult
  dsimp only [InvFsm.step, InvFsm.onIdle, InvFsm.onLoading, InvFsm.onEvaluating, InvFsm.onAdding,
    InvFsm.onWriting, InvFsm.onRemoving]
  iexists eu
  iframe Herr
  ipureintro; rfl))

omit package_sem in
theorem ownEntry_zero : ⊢ ownEntry (GF := GF) (Perennial.zero_val Entry) {} := by
  unfold ownEntry
  ihave H1 := ownNew_nil (V := Hold) (GF := GF)
  ihave H2 := ownNew_nil (V := Waiter) (GF := GF)
  ihave H3 := ownNew_nil (V := HtlcKey) (GF := GF)
  icases ownNew_elim _ _ $$ H1 with ⟨#H1, -⟩
  icases ownNew_elim _ _ $$ H2 with ⟨#H2, -⟩
  icases ownNew_elim _ _ $$ H3 with ⟨#H3, -⟩
  iexists slice.nil, slice.nil, slice.nil
  isplitl []
  · ipureintro; rfl
  isplitl []
  · rw [show (({} : InvFsm.Entry).holds.map holdGo) = [] from rfl]; iexact H1
  isplitl []
  · rw [show (({} : InvFsm.Entry).waiters.map waiterGo) = [] from rfl]; iexact H2
  · rw [show (({} : InvFsm.Entry).pending.map keyGo) = [] from rfl]; iexact H3

omit package_sem in
theorem needed_elim (l : Loc) {o : Option InvFsm.Row} {row : InvFsm.Row} (h : o = some row) :
    ownNeeded (GF := GF) l o ⊢ ownRow l row := by
  subst h
  exact .rfl

set_option hygiene false in
/-- We own an entry whose fields we know. -/
macro "own_lit" : tactic => `(tactic| (
  unfold ownEntry
  iexists hs, ws, ps
  iframe Hh Hws Hp
  ipureintro; rfl))

set_option hygiene false in
/-- `return conclude(e, s.Req, effects, row, why), nil`. -/
macro "concluded " w:term:max e:term:max effs:term:max why:term:max : tactic => `(tactic| (
  wp_apply wp_conclude $w $e req _ $effs rl row $why $$ [Hnew] as %t Ht
  · iframe Hr
    isplitl []
    · iexact Hw
    · iexact Hnew
  taken))

theorem wp_Loading_ProcessEvent (l rl : Loc) (v : Entry) (inv : InvFsm.Entry) (req : InvFsm.Request)
    (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Loading.mk v (reqGo req) ∗ ownEntry v inv ∗
        ownNeeded rl (neededRow (.loading inv req) ev) }}
      (App (App (Val (l @!! go.GoType.PointerType Loading.ty @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env (.loading inv req) ev) }} := by
  wp_start as ⟨#Hl, #He, Hn⟩
  cases ev
  case loaded res row now =>
    dsimp only [eventGo]
    iStructNamed Hl
    wp_auto
    repeat' (first | wp_if_destruct | wp_auto)
    · dsimp only [neededRow]
      rw [ite_eq_left (Or.inl rfl)]
      dsimp only [ownNeeded]
      wp_apply wp_found l v inv req rl row env $$ [Hn] as %t Ht
      · iframe Hl He Hn
      taken
    · wp_apply wp_missing l v inv req rl row $$ [Hn] as %t Ht
      · iframe Hl He
        dsimp only [neededRow]
        cases hm : inv.memory
        · simp only [Bool.false_eq_true, ite_false]
          ipureintro; trivial
        · rw [ite_eq_left (Or.inr ⟨rfl, rfl⟩)]
          simp only [ite_true]
          dsimp only [ownNeeded]
          iexact Hn
      taken
    · wp_method_call
      wp_call
      wp_auto
      wp_apply wp_failed v inv now env $$ [] as %w #Hw
      · iexact He
      ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
      wp_apply wp_reply _ (inv.failed now env) req _ [] _ _ $$ [] as %t Ht
      · iframe Hw
        simp only [List.map_nil]; iexact Hnew
      taken
  all_goals
    dsimp only [eventGo]
    wp_auto
    refused

theorem wp_Removing_ProcessEvent (l rl : Loc) (v : Entry) (inv : InvFsm.Entry)
    (req : InvFsm.Request) (kind why : w64) (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Removing.mk v (reqGo req) (Reply.mk kind why) ∗
        ownEntry v inv ∗ ownNeeded rl (neededRow (.removing inv req kind why) ev) }}
      (App (App (Val (l @!! go.GoType.PointerType Removing.ty @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env (.removing inv req kind why) ev) }} := by
  wp_start as ⟨#Hl, #He, Hn⟩
  cases ev
  case removed res now =>
    dsimp only [eventGo]
    iStructNamed Hl
    nested Answer
    wp_auto
    wp_if_destruct
    · try wp_auto
      wp_method_call
      wp_call
      wp_auto
      wp_apply wp_gone v inv $$ [] as %w %s1 ⟨#Hw, Hnew⟩
      · iexact He
      repeat' (first | wp_if_destruct | wp_auto)
      · wp_apply wp_without _ {} req _ inv.goneEffects $$ [Hnew] as %t Ht
        · iframe Hw Hnew
        taken
      · wp_apply wp_reply _ {} req _ inv.goneEffects _ _ $$ [Hnew] as %t Ht
        · iframe Hw Hnew
        taken
    · try wp_auto
      wp_method_call
      wp_call
      wp_auto
      wp_apply wp_failed v inv now env $$ [] as %w #Hw
      · iexact He
      ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
      wp_apply wp_reply _ (inv.failed now env) req _ [] _ _ $$ [] as %t Ht
      · iframe Hw
        simp only [List.map_nil]; iexact Hnew
      taken
  all_goals
    dsimp only [eventGo]
    wp_auto
    refused

theorem wp_Evaluating_ProcessEvent (l rl : Loc) (v : Entry) (inv : InvFsm.Entry)
    (req : InvFsm.Request) (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Evaluating.mk v (reqGo req) ∗ ownEntry v inv ∗
        ownNeeded rl (neededRow (.evaluating inv req) ev) }}
      (App (App (Val (l @!! go.GoType.PointerType Evaluating.ty @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env (.evaluating inv req) ev) }} := by
  wp_start as ⟨#Hl, #He, Hn⟩
  cases ev
  case evaluated row why =>
    dsimp only [eventGo, neededRow, ownNeeded]
    icases Hn with #Hr
    icases ownRow_elim _ _ $$ Hr with ⟨%rs, #Hrow, #Hrs⟩
    icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
    subst hv
    dsimp only [entryGo]
    iStructNamed Hl
    nested Inv
    nested Hrow
    wp_auto
    wp_if_destruct
    · try wp_auto
      wp_method_call
      wp_call
      wp_auto
      wp_apply wp_publish _ { inv with memory := true } rl row why env $$ [] as %w %s1 ⟨#Hw, Hnew⟩
      · iframe Hr
        unfold ownEntry
        iexists hs, ws, ps
        iframe Hh Hws Hp
        ipureintro; rfl
      generalize hp : InvFsm.Entry.publish _ row _ env = p
      rcases p with ⟨e2, news⟩
      dsimp only
      try wp_auto
      wp_apply wp_holdsAny rs row.htlcs $$ []
      · iexact Hrs
      cases hh : InvFsm.holdsAny row.htlcs
      · cases hm : inv.memory
        · wp_auto
          ihave #Hw := ownEntry_zero (GF := GF)
          concluded _ {} news why
        · wp_auto
          append_lit
          ihave #Hw := ownEntry_zero (GF := GF)
          rw [show news.map effectGo ++ [interface.mkOk DropSet.ty #(Perennial.zero_val DropSet)] =
            (news ++ [InvFsm.Effect.dropSet]).map effectGo by rw [List.map_append]; rfl]
          concluded _ {} (news ++ [InvFsm.Effect.dropSet]) why
      · wp_auto
        append_lit
        rw [show news.map effectGo ++ [interface.mkOk KeepSet.ty #(Perennial.zero_val KeepSet)] =
          (news ++ [InvFsm.Effect.keepSet]).map effectGo by rw [List.map_append]; rfl]
        concluded _ e2 (news ++ [InvFsm.Effect.keepSet]) why
    · lit_to (.adding inv req why) [.addRow req]
      taken
  all_goals
    dsimp only [eventGo]
    wp_auto
    refused

theorem wp_Idle_ProcessEvent (l rl : Loc) (v : Entry) (inv : InvFsm.Entry)
    (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Idle.mk v ∗ ownEntry v inv }}
      (App (App (Val (l @!! go.GoType.PointerType Idle.ty @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env (.idle inv) ev) }} := by
  wp_start as ⟨#Hl, #He⟩
  cases ev
  case start req =>
    dsimp only [eventGo]
    iStructNamed Hl
    wp_auto
    wp_apply wp_begin v inv req $$ [] as %t Ht
    · iexact He
    taken
  case unsubscribe sub =>
    dsimp only [eventGo]
    iStructNamed Hl
    wp_auto
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_detach v inv sub $$ [] as %w #Hw
    · iexact He
    wp_alloc ns as Hns
    ipersist Hns
    wp_auto
    ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
    icases ownNew_elim _ _ $$ Hnew with ⟨#Hsl, -⟩
    wp_apply wp_to _ (.idle (inv.detach sub)) _ [] $$ [] as %t Ht
    · isplitl []
      · unfold ownState
        iexists ns
        isplitl []
        · ipureintro; rfl
        · unfold ownStruct
          iexists _
          isplitl []
          · iexact Hns
          · iexact Hw
      · simp only [List.map_nil]; iexact Hsl
    taken
  case tick now height =>
    dsimp only [eventGo]
    iStructNamed Hl
    wp_auto
    wp_method_call
    wp_call
    wp_auto
    wp_apply wp_due v inv now height $$ [] as %q %hq
    · iexact He
    subst hq
    repeat' (first | wp_if_destruct | wp_auto)
    all_goals dsimp only [reqGo] at Hif
    · ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
      icases ownNew_elim _ _ $$ Hnew with ⟨#Hsl, -⟩
      wp_apply wp_to _ (.idle inv) _ [] $$ [] as %t Ht
      · isplitl []
        · unfold ownState
          iexists l
          isplitl []
          · ipureintro; rfl
          · unfold ownStruct
            iexists v
            iframe Hl He
        · simp only [List.map_nil]; iexact Hsl
      taken
    · wp_apply wp_begin v inv _ $$ [] as %t Ht
      · iexact He
      taken
  all_goals
    dsimp only [eventGo]
    wp_auto
    refused

set_option hygiene false in
/-- The row of a new invoice is there, and its HTLC comes next. -/
local macro "added_issue" : tactic => `(tactic| (
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  wp_apply wp_issue _ ⟨state, expiresAt, forceExpiry, minExpiry, memory, true, stale, retryAt, fails, cause1, true, doubt, told,
        toldSet, holds, waiters, pending⟩ req _ [] $$ [] as %t Ht
  · isplitl []
    · own_lit
    · simp only [List.map_nil]; iexact Hnew
  taken))

set_option hygiene false in
/-- `inv.publish(...)` after an insert, and the end of the request. -/
local macro "added_publish " effs:term:max : tactic => `(tactic| (
  ihave #Hr := needed_elim (row := row) _ (by dsimp only [neededRow]; simp_all) $$ Hn
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_publish _ ⟨state, expiresAt, forceExpiry, minExpiry, false, unpaid, stale, retryAt, fails, cause1, true, doubt, told,
        toldSet, holds, waiters, pending⟩ rl row why env $$ [] as %w %s1 ⟨#Hw, Hnews⟩
  · iframe Hr
    own_lit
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
  first
    | rw [show ([] : List GoInterface) ++ news.map effectGo =
        ($effs ++ news).map effectGo from rfl]
    | rw [show ([] : List GoInterface) ++ [interface.mkOk DropSet.ty #(Perennial.zero_val DropSet)] ++
        news.map effectGo = ($effs ++ news).map effectGo from rfl]
  concluded _ e2 ($effs ++ news) why))

set_option hygiene false in
/-- The insert of an invoice or of a memory set went through. -/
local macro "added_ok" : tactic => `(tactic| (
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  first
    | (rw [show Perennial.zero_val GoSlice = slice.nil from rfl]
       append_lit
       added_publish ([.dropSet] : List InvFsm.Effect))
    | added_publish ([] : List InvFsm.Effect)))

set_option hygiene false in
/-- Another invoice has the hash of the memory set. -/
local macro "added_gone" : tactic => `(tactic| (
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_gone _ ⟨state, expiresAt, forceExpiry, minExpiry, true, unpaid, stale, retryAt, fails, cause1, fresh, doubt, told,
        toldSet, holds, waiters, pending⟩ $$ [] as %w %s1 ⟨#Hw, Hnew⟩
  · own_lit
  generalize hg : InvFsm.Entry.goneEffects _ = gone
  try wp_auto
  append_lit
  rw [show gone.map effectGo ++ [interface.mkOk DropSet.ty #(Perennial.zero_val DropSet)] =
    (gone ++ [InvFsm.Effect.dropSet]).map effectGo by rw [List.map_append]; rfl]
  repeat' (first | wp_if_destruct | wp_auto)
  all_goals
    wp_apply wp_reply _ {} req _ (gone ++ [InvFsm.Effect.dropSet]) _ _ $$ [Hnew] as %t Ht
    · iframe Hw Hnew
    taken))

set_option hygiene false in
/-- Another invoice has the hash of a new invoice. -/
local macro "added_plain" : tactic => `(tactic| (
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  wp_apply wp_reply _ ⟨state, expiresAt, forceExpiry, minExpiry, false, unpaid, stale, retryAt, fails, cause1, fresh, doubt, told,
        toldSet, holds, waiters, pending⟩ req _ [] _ _ $$ [] as %t Ht
  · isplitl []
    · own_lit
    · simp only [List.map_nil]; iexact Hnew
  taken))

set_option hygiene false in
/-- We don't know whether the row is there. -/
local macro "failed_with " u:term:max f:term:max d:term:max : tactic => `(tactic| (
  wp_method_call
  wp_call
  wp_auto
  wp_apply wp_failed _ ⟨state, expiresAt, forceExpiry, minExpiry, _, $u, stale, retryAt, fails, cause1, $f, $d, _,
        toldSet, holds, waiters, pending⟩ now env $$ [] as %w #Hw
  · own_lit
  try wp_auto
  ihave Hnew := ownNew_nil (V := GoInterface) (GF := GF)
  wp_apply wp_reply _ _ req _ [] _ _ $$ [] as %t Ht
  · isplitl []
    · iexact Hw
    · simp only [List.map_nil]; iexact Hnew
  all_goals
    try wp_auto
    iapply HΦ
    iapply ownResult_some _ _ $$ Ht
    dsimp only [InvFsm.step, InvFsm.onAdding]
    first | rfl | (simp only [beq_decide]; spec_consts <;> congr)))

set_option hygiene false in
/-- The four ways to go on when we don't know whether the row is there. -/
local macro "added_failed" : tactic => `(tactic| first
  | failed_with unpaid fresh doubt
  | failed_with (decide (req.source = W64 2)) true (decide (req.source = W64 2))
  | failed_with false true true
  | failed_with false true false)

set_option maxHeartbeats 2000000 in
theorem wp_Adding_ProcessEvent (l rl : Loc) (v : Entry) (inv : InvFsm.Entry)
    (req : InvFsm.Request) (why : w64) (ev : InvFsm.Event) (env : InvFsm.Env) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ l ↦□ Adding.mk v (reqGo req) why ∗ ownEntry v inv ∗
        ownNeeded rl (neededRow (.adding inv req why) ev) }}
      (App (App (Val (l @!! go.GoType.PointerType Adding.ty @!! go!"ProcessEvent"))
        (Val #(eventGo rl ev))) (Val #(envGo env)))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (InvFsm.step env (.adding inv req why) ev) }} := by
  wp_start as ⟨#Hl, #He, Hn⟩
  cases ev
  case added res row now =>
    icases ownEntry_elim _ _ $$ He with ⟨%hs, %ws, %ps, %hv, #Hh, #Hws, #Hp⟩
    subst hv
    rcases inv with ⟨state, expiresAt, forceExpiry, minExpiry, memory, unpaid, stale, retryAt,
      fails, cause1, fresh, doubt, told, toldSet, holds, waiters, pending⟩
    dsimp only [eventGo, entryGo]
    iStructNamed Hl
    nested Inv
    nested Req
    wp_auto
    repeat' (first | wp_if_destruct | wp_auto)
    all_goals try (exfalso; spec_consts; done)
    all_goals first
      | added_issue
      | added_ok
      | added_plain
      | added_gone
      | added_failed
  all_goals
    dsimp only [eventGo]
    wp_auto
    refused
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
