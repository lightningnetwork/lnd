/-
fsmworld step invariants (protocol, shape) proved for every state and event of
the pure spec `step`, not only along simulated traces.
-/
import Lnd.Spec.Bolt12FsmStep
namespace Bolt12Fsm

def noQ (l : List Effect) : Prop := ∀ e ∈ l, e.isQuery = false

/-- The protocol of a transition (fsmworld `checkProtocol`, states_test.go
`checkProtocol`): either no query and an idle next state (or the state itself,
for a stray answer), or exactly one query, last, and a waiting next state. -/
def Protocol (s : State) : Result → Prop
  | .busy => True
  | .ok n effs =>
    (noQ effs ∧ (isIdle n = true ∨ n = s)) ∨
    (∃ pre q, effs = pre ++ [q] ∧ noQ pre ∧ q.isQuery = true ∧ isIdle n = false)

@[simp] theorem noQ_nil : noQ [] := by simp [noQ]
@[simp] theorem noQ_cons e l : noQ (e :: l) ↔ e.isQuery = false ∧ noQ l := by simp [noQ]
@[simp] theorem noQ_append a b : noQ (a ++ b) ↔ noQ a ∧ noQ b := by
  simp [noQ]; constructor
  · intro h; exact ⟨fun e he => h e (Or.inl he), fun e he => h e (Or.inr he)⟩
  · rintro ⟨h1, h2⟩ e (he | he)
    · exact h1 e he
    · exact h2 e he
theorem noQ_map {α} (l : List α) (f : α → Effect) (h : ∀ a, (f a).isQuery = false) :
    noQ (l.map f) := by simp [noQ]; intro a _; exact h a
theorem noQ_filter_map {α} (l : List α) (p : α → Bool) (f : α → Effect)
    (h : ∀ a, (f a).isQuery = false) : noQ ((l.filter p).map f) := noQ_map _ _ h

theorem noQ_failHeld h c : noQ (failHeld h c) := noQ_filter_map _ _ _ (fun _ => rfl)
theorem noQ_dropSet s : noQ (dropSet s).2 := by
  unfold dropSet; split
  · simp
  · simp [Effect.isQuery, noQ_failHeld]
theorem dropSet_fst s : (dropSet s).1 = .noSet := by unfold dropSet; split <;> rfl
theorem noQ_foreignOutcome r : noQ (foreignOutcome r) := by
  unfold foreignOutcome; split
  · simp [failCurrent, Effect.isQuery]
  · split <;> simp [Effect.isQuery]
theorem noQ_htlcOutcome k a v w : noQ (htlcOutcome k a v w) := by
  have hn : noQ (notifyEff v) := by unfold notifyEff; split <;> simp [Effect.isQuery]
  unfold htlcOutcome; simp only
  split
  · simp only [noQ_append, noQ_cons]; refine ⟨⟨rfl, ?_⟩, hn⟩; split <;> simp [Effect.isQuery]
  · split
    · split
      · simp [Effect.isQuery]
      · simp only [noQ_append, noQ_cons]
        exact ⟨⟨rfl, noQ_filter_map _ _ _ (fun _ => rfl)⟩, hn⟩
    · split
      · simp only [noQ_append, noQ_cons]
        refine ⟨⟨rfl, ?_⟩, hn⟩
        split
        · exact noQ_filter_map _ _ _ (fun _ => rfl)
        · simp
      · simp [Effect.isQuery]
theorem noQ_openOutcome r b a v : noQ (openOutcome r b a v) := by
  unfold openOutcome; split
  · exact noQ_htlcOutcome _ _ _ _
  · split
    · split <;> simp [failCurrent, Effect.isQuery]
    · simp
theorem noQ_writtenOutcome r a c v : noQ (writtenOutcome r a c v) := by
  unfold writtenOutcome; split
  · exact noQ_htlcOutcome _ _ _ _
  · split
    · simp only [noQ_append]
      exact ⟨noQ_filter_map _ _ _ (fun _ => rfl), by simp [Effect.isQuery]⟩
    · simp
theorem noQ_replayOutcome h k : noQ (replayOutcome h k) := by
  unfold replayOutcome; simp only
  split
  · simp [Effect.isQuery]
  · split <;> simp [failCurrent, Effect.isQuery]
theorem idle_isIdle s : isIdle (idle s) = true := by unfold idle; split <;> rfl

theorem protocol_idleNoQ {s n effs} (hn : isIdle n = true) (he : noQ effs) :
    Protocol s (.ok n effs) := Or.inl ⟨he, Or.inl hn⟩
theorem protocol_query {s n} (pre : List Effect) (q : Effect) (hp : noQ pre)
    (hq : q.isQuery = true) (hn : isIdle n = false) : Protocol s (.ok n (pre ++ [q])) :=
  Or.inr ⟨pre, q, rfl, hp, hq, hn⟩

theorem processIdle_protocol (s : State) (set : HSet) (ev : Event) :
    Protocol s (ok (processIdle set ev)) := by
  cases ev <;> simp only [processIdle, ok]
  all_goals first
    | exact protocol_query [] _ (by simp) rfl rfl
    | (unfold startUpdate; split
       · split
         · exact protocol_idleNoQ rfl (by simp [Effect.isQuery])
         · exact protocol_query [] _ (by simp) rfl rfl
       · exact protocol_query [] _ (by simp) rfl rfl)
    | (unfold foreignOnArrival; simp only
       exact protocol_idleNoQ (by rw [dropSet_fst]; rfl)
         (by simp [noQ_dropSet, failCurrent, Effect.isQuery]))
    | (split <;> exact protocol_idleNoQ (idle_isIdle _) (by simp [failCurrent, Effect.isQuery]))
    | exact protocol_idleNoQ (idle_isIdle _) (by simp)
    | exact protocol_idleNoQ rfl (by simp)

end Bolt12Fsm
namespace Bolt12Fsm
theorem waiting_protocol (s : State) (ev : Event) :
    Protocol s (processWaiting s ev) := by
  cases ev <;> simp only [processWaiting]
  all_goals first | trivial | exact protocol_idleNoQ rfl (by simp) | exact Or.inl ⟨by simp, Or.inr rfl⟩

theorem ok_dropSet_append (s : State) (set : HSet) (l : List Effect) (hl : noQ l) :
    Protocol s (.ok (dropSet set).1 ((dropSet set).2 ++ l)) :=
  protocol_idleNoQ (by rw [dropSet_fst]; rfl) (by simp [noQ_dropSet, hl])

theorem step_protocol (s : State) (ev : Event) : Protocol s (step s ev) := by
  cases s with
  | noSet => exact processIdle_protocol _ _ _
  | holding h => exact processIdle_protocol _ _ _
  | awaitingArrival set req =>
    cases ev <;> simp only [step]
    all_goals first
      | exact waiting_protocol _ _
      | skip
    split
    · exact protocol_idleNoQ (idle_isIdle _) (by simp [Effect.isQuery])
    · split
      · exact processIdle_protocol _ set (.foreignRowFound req.key)
      · split
        · unfold classifyNoRow; simp only
          split
          · exact protocol_idleNoQ (idle_isIdle _) (noQ_replayOutcome _ _)
          · split
            · exact protocol_query [] _ (by simp) rfl rfl
            · split
              · exact protocol_idleNoQ (idle_isIdle _) (by simp [failCurrent, Effect.isQuery])
              · split <;> exact protocol_idleNoQ (idle_isIdle _) (by simp [failCurrent, Effect.isQuery])
        · exact protocol_idleNoQ (idle_isIdle _) (by simp [Effect.isQuery])
  | awaitingRebuild set req =>
    cases ev <;> simp only [step]
    all_goals first
      | exact waiting_protocol _ _
      | skip
    split
    · exact protocol_idleNoQ (idle_isIdle _) (by simp [failCurrent, Effect.isQuery])
    · split <;> exact protocol_idleNoQ (idle_isIdle _) (by simp [Effect.isQuery])
  | awaitingRow set req =>
    cases ev <;> simp only [step]
    all_goals first
      | exact waiting_protocol _ _
      | skip
    split
    · refine protocol_idleNoQ rfl ?_
      simp only [noQ_cons, noQ_append]
      refine ⟨⟨rfl, ?_⟩, by simp [Effect.isQuery]⟩
      split
      · exact noQ_failHeld _ _
      · simp
    · split
      · exact ok_dropSet_append _ _ _ (noQ_foreignOutcome _)
      · split
        · exact protocol_idleNoQ (idle_isIdle _) (noQ_foreignOutcome _)
        · split
          · exact protocol_query [] _ (by simp) rfl rfl
          · exact protocol_idleNoQ (idle_isIdle _) (by simp [Effect.isQuery])
  | awaitingEvaluation set req =>
    cases ev <;> simp only [step]
    all_goals first
      | exact waiting_protocol _ _
      | skip
    split
    · exact protocol_idleNoQ (idle_isIdle _) (by simp [Effect.isQuery])
    · split
      · exact protocol_query [] _ (by simp) rfl rfl
      · split
        · refine protocol_idleNoQ rfl ?_
          simp only [noQ_append]
          refine ⟨?_, noQ_openOutcome _ _ _ _⟩
          split <;> simp [Effect.isQuery]
        · refine protocol_idleNoQ rfl ?_
          simp only [noQ_cons]
          exact ⟨rfl, noQ_openOutcome _ _ _ _⟩
  | awaitingWrite set req next contract verdict =>
    cases ev <;> simp only [step]
    all_goals first
      | exact waiting_protocol _ _
      | skip
    split
    · refine protocol_idleNoQ rfl ?_
      simp only [noQ_append]
      refine ⟨⟨?_, by simp [Effect.isQuery]⟩, noQ_writtenOutcome _ _ _ _⟩
      split <;> simp [Effect.isQuery]
    · split
      · exact ok_dropSet_append _ _ _ (noQ_foreignOutcome _)
      · exact protocol_idleNoQ (idle_isIdle _) (by simp [Effect.isQuery])
end Bolt12Fsm
namespace Bolt12Fsm


def setInv (set : HSet) : Bool := setShapeOk set && (!set.held || anyAccepted set.htlcs)

/-- The inductive strengthening of `WellFormed`: the held set of a waiting
state has an accepted record, as the `Holding` it came from had. -/
def inv : State → Bool
  | .noSet => true
  | .holding htlcs => !htlcs.isEmpty && anyAccepted htlcs
  | .awaitingArrival set _ | .awaitingRebuild set _ | .awaitingRow set _
  | .awaitingEvaluation set _ | .awaitingWrite set _ _ _ _ => setInv set

def InvR : Result → Prop
  | .busy => True
  | .ok n _ => inv n = true

theorem inv_wellFormed (s : State) (h : inv s = true) : wellFormed s = true := by
  cases s <;> simp_all [inv, wellFormed, setInv]

theorem anyAccepted_ne_nil {l : List Htlc} (h : anyAccepted l = true) : l.isEmpty = false := by
  cases l <;> simp_all [anyAccepted]

theorem inv_holding {l : List Htlc} (h : anyAccepted l = true) : inv (.holding l) = true := by
  simp [inv, anyAccepted_ne_nil h, h]

theorem inv_idle (set : HSet) (h : setInv set = true) : inv (idle set) = true := by
  unfold idle; split
  · rfl
  · rename_i hh
    have : set.held = true := by simpa using hh
    simp [setInv, this] at h
    exact inv_holding h.2

theorem setInv_noSet : setInv ⟨false, []⟩ = true := rfl
theorem setInv_holding {l : List Htlc} (h : inv (.holding l) = true) : setInv ⟨true, l⟩ = true := by
  simp [inv] at h; simp [setInv, setShapeOk, h]

theorem invR_dropSet set l : InvR (.ok (dropSet set).1 l) := by
  simp only [InvR]; rw [dropSet_fst]; rfl

theorem processIdle_inv (set : HSet) (hs : setInv set = true) (ev : Event) :
    InvR (ok (processIdle set ev)) := by
  cases ev <;> simp only [processIdle, ok, InvR]
  all_goals first
    | rfl
    | exact hs
    | exact inv_idle _ hs
    | (split <;> exact inv_idle _ hs)
    | (unfold foreignOnArrival; simp only; rw [dropSet_fst]; rfl)
    | (unfold startUpdate; split
       · split
         · rfl
         · exact hs
       · exact hs)

theorem waiting_inv (s : State) (hs : inv s = true) (ev : Event) : InvR (processWaiting s ev) := by
  cases ev <;> simp only [processWaiting, InvR] <;> first | trivial | rfl | exact hs

theorem step_inv (s : State) (ev : Event) (hs : inv s = true) : InvR (step s ev) := by
  cases s with
  | noSet => exact processIdle_inv _ setInv_noSet _
  | holding h => exact processIdle_inv _ (setInv_holding hs) _
  | awaitingArrival set req =>
    simp only [inv] at hs
    cases ev <;> simp only [step]
    all_goals first | exact waiting_inv _ (by exact hs) _ | skip
    split
    · exact inv_idle _ hs
    · split
      · exact processIdle_inv set hs (.foreignRowFound req.key)
      · split
        · unfold classifyNoRow; simp only
          repeat' (first | exact inv_idle _ hs | exact hs | split)
        · exact inv_idle _ hs
  | awaitingRebuild set req =>
    simp only [inv] at hs
    cases ev <;> simp only [step]
    all_goals first | exact waiting_inv _ (by exact hs) _ | skip
    repeat' (first | exact inv_idle _ hs | split)
  | awaitingRow set req =>
    simp only [inv] at hs
    cases ev <;> simp only [step]
    all_goals first | exact waiting_inv _ (by exact hs) _ | skip
    split
    · rfl
    · split
      · exact invR_dropSet _ _
      · repeat' (first | exact inv_idle _ hs | exact hs | split)
  | awaitingEvaluation set req =>
    simp only [inv] at hs
    cases ev <;> simp only [step]
    all_goals first | exact waiting_inv _ (by exact hs) _ | skip
    split
    · exact inv_idle _ hs
    · split
      · exact hs
      · split
        · rfl
        · rename_i h; exact inv_holding (by simpa using h)
  | awaitingWrite set req next contract verdict =>
    simp only [inv] at hs
    cases ev <;> simp only [step]
    all_goals first | exact waiting_inv _ (by exact hs) _ | skip
    split
    · rfl
    · split
      · exact invR_dropSet _ _
      · exact inv_idle _ hs

/-- `WellFormed` alone is not preserved: a waiting state whose held set has
records but no accepted one passes `WellFormed`, and a store fault returns it
to a `Holding` without an accepted record. -/
theorem wellFormed_not_inductive :
    wellFormed (.awaitingRow ⟨true, [⟨1, HtlcCanceled⟩]⟩ { op := OpTimer, key := 1 }) = true ∧
    step (.awaitingRow ⟨true, [⟨1, HtlcCanceled⟩]⟩ { op := OpTimer, key := 1 })
        (.rowLookedUp LookupFault false 0) =
      .ok (.holding [⟨1, HtlcCanceled⟩]) [.returnError 1 CauseStore] ∧
    wellFormed (.holding [⟨1, HtlcCanceled⟩]) = false := by
  decide +kernel

end Bolt12Fsm
