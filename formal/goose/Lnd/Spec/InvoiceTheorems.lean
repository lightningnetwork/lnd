module
public import Lnd.Spec.InvoiceStep
@[expose] public section
/-
What `InvFsm.step` keeps, for every state, event and configuration. The names in
brackets are the properties of docs/invoice_registry_requirements.md.
-/
namespace InvFsm

/-! ## The protocol between the core and its caller -/

def Effect.isQuery : Effect → Bool
  | .load | .evaluate _ | .addRow _ | .write _ | .remove => true
  | _ => false

def Effect.isReply : Effect → Bool
  | .reply _ _ => true
  | _ => false

def State.isIdle : State → Bool
  | .idle _ => true
  | _ => false

def State.inv : State → Entry
  | .idle e | .loading e _ | .evaluating e _ | .adding e _ _ | .writing e _
  | .removing e _ _ _ => e

/-- The commands of a step: neither a query nor a reply. -/
def Commands (l : List Effect) : Prop := ∀ e ∈ l, e.isQuery = false ∧ e.isReply = false

/-- How a step ends: a waiting state with its query as the last effect, or an
idle state, after one reply if a caller waits for it. -/
inductive Ends : Step → Prop where
  | query (s cmds q) : s.isIdle = false → Commands cmds → q.isQuery = true →
      Ends (s, cmds ++ [q])
  | done (e cmds) : Commands cmds → Ends (.idle e, cmds)
  | reply (e cmds kind why) : Commands cmds → Ends (.idle e, cmds ++ [.reply kind why])

theorem Commands.nil : Commands [] := by simp [Commands]
theorem Commands.app {a b} (ha : Commands a) (hb : Commands b) : Commands (a ++ b) := by
  intro e he; rcases List.mem_append.1 he with h | h
  · exact ha e h
  · exact hb e h

theorem commands_fail (h ws why) : Commands (Entry.failWaiters h ws why) := by
  intro e he; simp only [Entry.failWaiters, List.mem_map] at he
  obtain ⟨_, _, rfl⟩ := he; exact ⟨rfl, rfl⟩

theorem commands_settle (h ws) : Commands (Entry.settleWaiters h ws) := by
  intro e he; simp only [Entry.settleWaiters, List.mem_map] at he
  obtain ⟨_, _, rfl⟩ := he; exact ⟨rfl, rfl⟩

theorem commands_gone (e : Entry) : Commands e.goneEffects := by
  intro x hx; simp only [Entry.goneEffects, List.mem_flatMap] at hx
  obtain ⟨h, _, hx⟩ := hx; exact commands_fail _ _ _ x hx

theorem commands_hold (r cause ws h) : Commands (Entry.resolveHold r cause ws h).2.2 := by
  unfold Entry.resolveHold
  repeat' split
  all_goals first | exact Commands.nil | exact commands_settle _ _ | exact commands_fail _ _ _

theorem commands_resolve (e : Entry) (r cause) : Commands (e.resolve r cause).2 := by
  intro x hx
  simp only [Entry.resolve, List.mem_flatMap, List.mem_map] at hx
  obtain ⟨_, ⟨h, _, rfl⟩, hx⟩ := hx; exact commands_hold _ _ _ _ x hx

theorem commands_tell (e : Entry) (r env) : Commands (e.tell r env).2 := by
  unfold Entry.tell Entry.tellFresh Entry.tellState Entry.tellSets
  intro x hx
  repeat' split at hx
  all_goals simp_all
  all_goals (repeat' split at hx) <;> simp_all <;>
    (try rcases hx with hx | hx | hx | hx) <;> (try rcases hx with hx | hx) <;>
    simp_all [Effect.isQuery, Effect.isReply]

theorem commands_publish (e : Entry) (r cause env) : Commands (e.publish r cause env).2 := by
  unfold Entry.publish; dsimp only; split
  · exact commands_resolve _ _ _
  · exact (commands_resolve _ _ _).app (commands_tell _ _ _)

theorem commands_drop (b : Bool) : Commands (dropEff b) := by
  cases b <;> simp [dropEff, Commands, Effect.isQuery, Effect.isReply]

theorem ends_reply (e req effs kind why) (h : Commands effs) : Ends (reply e req effs kind why) := by
  unfold reply; split
  · exact .reply _ _ _ _ h
  · exact .done _ _ h

theorem ends_answer (e req effs h) (hc : Commands effs) : Ends (answer e req effs h) := by
  unfold answer; repeat' split
  all_goals exact ends_reply _ _ _ _ _ hc

theorem ends_issue (e req effs) (hc : Commands effs) : Ends (issue e req effs) := by
  unfold issue; split <;> exact .query _ _ _ rfl hc rfl

theorem ends_without (e req effs) (hc : Commands effs) : Ends (without e req effs) := by
  unfold without; repeat' split
  all_goals first | exact .query _ _ _ rfl hc rfl | exact ends_reply _ _ _ _ _ hc

theorem ends_conclude (e req effs r why) (hc : Commands effs) :
    Ends (conclude e req effs r why) := by
  unfold conclude; dsimp only; repeat' split
  all_goals first | exact ends_answer _ _ _ _ hc | exact ends_reply _ _ _ _ _ hc

theorem ends_query (s q) (h : s.isIdle = false) (hq : q.isQuery = true) : Ends (s, [q]) :=
  .query s [] q h Commands.nil hq

theorem ends_begin (e req) : Ends (begin_ e req) := by
  unfold begin_; repeat' split
  · exact ends_query _ _ rfl rfl
  · exact ends_without _ _ _ Commands.nil
  · exact ends_issue _ _ _ Commands.nil

theorem ends_found (e req r env) : Ends (found e req r env) := by
  unfold found; dsimp only; split
  · exact ends_query _ _ rfl rfl
  have hc : Commands (foundRow (settleDoubt e r) e.memory r env).2 :=
    (commands_drop _).app (commands_publish _ _ _ _)
  revert hc; generalize foundRow (settleDoubt e r) e.memory r env = p; intro hc
  repeat' split
  all_goals first
    | exact ends_reply _ _ _ _ _ hc
    | exact ends_answer _ _ _ _ hc
    | exact ends_issue _ _ _ hc

theorem ends_missing (e req set) : Ends (missing e req set) := by
  unfold missing; dsimp only; repeat' split
  all_goals first
    | exact .query _ _ _ rfl (commands_gone _) rfl
    | exact ends_without _ _ _ (commands_gone _)
    | exact ends_reply _ _ _ _ _ Commands.nil
    | exact ends_answer _ _ _ _ Commands.nil
    | exact ends_query _ _ rfl rfl

/-- Each step ends in an idle state with at most one reply, or in a waiting
state with exactly one query. Both come last. -/
theorem step_protocol (env : Env) (s : State) (ev : Event) (r : Step)
    (h : step env s ev = some r) : Ends r := by
  have keep : Commands [Effect.keepSet] := by simp [Commands, Effect.isQuery, Effect.isReply]
  cases s <;> cases ev <;> simp only [step, onIdle, onLoading, onEvaluating, onAdding,
    onWriting, onRemoving, reduceCtorEq] at h
  all_goals (repeat' split at h) <;> cases h
  all_goals first
    | exact .done _ _ Commands.nil
    | exact ends_begin _ _
    | exact ends_found _ _ _ _
    | exact ends_missing _ _ _
    | exact ends_query _ _ rfl rfl
    | exact ends_issue _ _ _ Commands.nil
    | exact ends_reply _ _ _ _ _ Commands.nil
    | exact ends_reply _ _ _ _ _ (commands_gone _)
    | exact ends_reply _ _ _ _ _ ((commands_gone _).app (commands_drop true))
    | exact ends_without _ _ _ Commands.nil
    | exact ends_without _ _ _ (commands_gone _)
    | exact ends_conclude _ _ _ _ _ ((commands_publish _ _ _ _).app keep)
    | exact ends_conclude _ _ _ _ _ ((commands_publish _ _ _ _).app (commands_drop _))
    | exact ends_conclude _ _ _ _ _ ((commands_publish _ _ _ _).app Commands.nil)
    | exact ends_conclude _ _ _ _ _ ((commands_drop _).app (commands_publish _ _ _ _))
    | exact ends_conclude _ _ _ _ _ (commands_publish _ _ _ _)

/-- A waiting state takes the answer to its own query, so a caller that runs each
query never sees `ErrUnexpected`. -/
theorem step_answers (env : Env) (e : Entry) (req : Request) :
    (∀ res row now, (step env (.loading e req) (.loaded res row now)).isSome) ∧
    (∀ row why, (step env (.evaluating e req) (.evaluated row why)).isSome) ∧
    (∀ w res row now, (step env (.adding e req w) (.added res row now)).isSome) ∧
    (∀ res row done now, (step env (.writing e req) (.wrote res row done now)).isSome) ∧
    (∀ k w res now, (step env (.removing e req k w) (.removed res now)).isSome) := by
  refine ⟨?_, ?_, ?_, ?_, ?_⟩ <;> intros <;>
    simp only [step, onLoading, onEvaluating, onAdding, onWriting, onRemoving] <;>
    (repeat' split) <;> rfl

end InvFsm
