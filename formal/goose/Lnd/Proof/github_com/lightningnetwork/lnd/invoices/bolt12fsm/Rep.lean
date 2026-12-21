/-
Representation predicates: a Go value of package bolt12fsm represents a value of
the pure spec `Bolt12Fsm` (Lnd/Spec/Bolt12FsmStep.lean).

States are immutable in Go (TestStatesTotal checks it), and a transition may
return its own receiver or share the receiver's slices (`to(self)`, `Holding`
to a waiting state), so state memory is owned persistently (`↦□`, `↦*□`).
For this spike, effect and event slices are also persistent; the stronger
"fresh outbox" claim (the caller may write the effect slices) would own them
with `↦*` instead.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.Base
public import Lnd.Spec.Bolt12FsmStep
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE
namespace github_com.lightningnetwork.lnd.invoices.bolt12fsm
section rep
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : bolt12fsm.Assumptions]

def htlcGo (h : Bolt12Fsm.Htlc) : Htlc := Htlc.mk h.key h.state
def reqGo (r : Bolt12Fsm.Request) : Request :=
  Request.mk r.op r.key r.material r.refHasHash r.spontaneous r.inMemory r.rebuilt
def verdictGo (v : Bolt12Fsm.Verdict) : Verdict := Verdict.mk v.res v.setFailure v.notify

/-- `sl` holds the records `l`, read-only. -/
def ownHtlcs (sl : GoSlice) (l : List Bolt12Fsm.Htlc) : IProp GF :=
  iprop(sl ↦*□ l.map htlcGo)

/-- A Go `Set` value represents `set`. -/
def ownSet (v : Set') (set : Bolt12Fsm.HSet) : IProp GF :=
  iprop(⌜v.Held' = set.held⌝ ∗ ownHtlcs v.Htlcs' set.htlcs)

/-- The `State` interface value `v` represents the spec state `σ`: a non-nil
pointer to the state struct, whose contents never change. -/
def ownState (v : GoInterface) : Bolt12Fsm.State → IProp GF
  | .noSet => iprop(∃ l : Loc, ⌜v = interface.mkOk (go.GoType.PointerType NoSet.ty) #l⌝ ∗
      l ↦□ NoSet.mk)
  | .holding htlcs => iprop(∃ (l : Loc) (sl : GoSlice),
      ⌜v = interface.mkOk (go.GoType.PointerType Holding.ty) #l⌝ ∗
      l ↦□ Holding.mk sl ∗ ownHtlcs sl htlcs)
  | .awaitingArrival set req => iprop(∃ (l : Loc) (sv : Set'),
      ⌜v = interface.mkOk (go.GoType.PointerType AwaitingArrival.ty) #l⌝ ∗
      l ↦□ AwaitingArrival.mk sv (reqGo req) ∗ ownSet sv set)
  | .awaitingRebuild set req => iprop(∃ (l : Loc) (sv : Set'),
      ⌜v = interface.mkOk (go.GoType.PointerType AwaitingRebuild.ty) #l⌝ ∗
      l ↦□ AwaitingRebuild.mk sv (reqGo req) ∗ ownSet sv set)
  | .awaitingRow set req => iprop(∃ (l : Loc) (sv : Set'),
      ⌜v = interface.mkOk (go.GoType.PointerType AwaitingRow.ty) #l⌝ ∗
      l ↦□ AwaitingRow.mk sv (reqGo req) ∗ ownSet sv set)
  | .awaitingEvaluation set req => iprop(∃ (l : Loc) (sv : Set'),
      ⌜v = interface.mkOk (go.GoType.PointerType AwaitingEvaluation.ty) #l⌝ ∗
      l ↦□ AwaitingEvaluation.mk sv (reqGo req) ∗ ownSet sv set)
  | .awaitingWrite set req next c verd => iprop(∃ (l : Loc) (sv : Set') (nsl : GoSlice),
      ⌜v = interface.mkOk (go.GoType.PointerType AwaitingWrite.ty) #l⌝ ∗
      l ↦□ AwaitingWrite.mk sv (reqGo req) nsl c (verdictGo verd) ∗ ownSet sv set ∗
      ownHtlcs nsl next)

/-- The `Event` interface value `v` represents `e`. -/
def ownEvent (v : GoInterface) : Bolt12Fsm.Event → IProp GF
  | .nil => iprop(⌜v = interface.nil⌝)
  | .htlcArrived k m r s => iprop(⌜v = interface.mkOk HtlcArrived.ty #(HtlcArrived.mk k m r s)⌝)
  | .htlcUpdate k r => iprop(⌜v = interface.mkOk HtlcUpdate.ty #(HtlcUpdate.mk k r)⌝)
  | .timerFired k => iprop(⌜v = interface.mkOk TimerFired.ty #(TimerFired.mk k)⌝)
  | .cancelRequested => iprop(⌜v = interface.mkOk CancelRequested.ty #CancelRequested.mk⌝)
  | .spontaneousInvoice k =>
      iprop(⌜v = interface.mkOk SpontaneousInvoice.ty #(SpontaneousInvoice.mk k)⌝)
  | .addInvoice => iprop(⌜v = interface.mkOk AddInvoice.ty #AddInvoice.mk⌝)
  | .foreignRowFound k => iprop(⌜v = interface.mkOk ForeignRowFound.ty #(ForeignRowFound.mk k)⌝)
  | .restart => iprop(⌜v = interface.mkOk Restart.ty #Restart.mk⌝)
  | .rowLookedUp l o c => iprop(⌜v = interface.mkOk RowLookedUp.ty #(RowLookedUp.mk l o c)⌝)
  | .rebuilt ok => iprop(⌜v = interface.mkOk Rebuilt.ty #(Rebuilt.mk ok)⌝)
  | .evaluated err c htlcs verd => iprop(∃ sl : GoSlice,
      ⌜v = interface.mkOk Evaluated.ty #(Evaluated.mk err c sl (verdictGo verd))⌝ ∗
      ownHtlcs sl htlcs)
  | .written w => iprop(⌜v = interface.mkOk Written.ty #(Written.mk w)⌝)

/-- The `Effect` interface value `v` represents `e`. -/
def ownEffect (v : GoInterface) : Bolt12Fsm.Effect → IProp GF
  | .lookupReference k => iprop(⌜v = interface.mkOk LookupReference.ty #(LookupReference.mk k)⌝)
  | .lookupByHash => iprop(⌜v = interface.mkOk LookupByHash.ty #LookupByHash.mk⌝)
  | .rebuild k => iprop(⌜v = interface.mkOk Rebuild.ty #(Rebuild.mk k)⌝)
  | .evaluate k b set => iprop(∃ sl : GoSlice,
      ⌜v = interface.mkOk Evaluate.ty #(Evaluate.mk k b sl)⌝ ∗ ownHtlcs sl set)
  | .writeRow k c htlcs => iprop(∃ sl : GoSlice,
      ⌜v = interface.mkOk WriteRow.ty #(WriteRow.mk k c sl)⌝ ∗ ownHtlcs sl htlcs)
  | .keepSet htlcs => iprop(∃ sl : GoSlice,
      ⌜v = interface.mkOk KeepSet.ty #(KeepSet.mk sl)⌝ ∗ ownHtlcs sl htlcs)
  | .deleteSet => iprop(⌜v = interface.mkOk DeleteSet.ty #DeleteSet.mk⌝)
  | .failHtlc k c cur se => iprop(⌜v = interface.mkOk FailHtlc.ty #(FailHtlc.mk k c cur se)⌝)
  | .settleHtlc k cur => iprop(⌜v = interface.mkOk SettleHtlc.ty #(SettleHtlc.mk k cur)⌝)
  | .holdHtlc k => iprop(⌜v = interface.mkOk HoldHtlc.ty #(HoldHtlc.mk k)⌝)
  | .startTimer k => iprop(⌜v = interface.mkOk StartTimer.ty #(StartTimer.mk k)⌝)
  | .proceed k b => iprop(⌜v = interface.mkOk Proceed.ty #(Proceed.mk k b)⌝)
  | .useRow k => iprop(⌜v = interface.mkOk UseRow.ty #(UseRow.mk k)⌝)
  | .notifyOpen => iprop(⌜v = interface.mkOk NotifyOpen.ty #NotifyOpen.mk⌝)
  | .notifyClients => iprop(⌜v = interface.mkOk NotifyClients.ty #NotifyClients.mk⌝)
  | .returnError k c => iprop(⌜v = interface.mkOk ReturnError.ty #(ReturnError.mk k c)⌝)

/-- `sl` holds interface values representing `effs`, in order. -/
def ownEffects (sl : GoSlice) (effs : List Bolt12Fsm.Effect) : IProp GF :=
  iprop(∃ vs : List GoInterface, sl ↦*□ vs ∗ [∗list] v;e ∈ vs;effs, ownEffect v e)

/-- `t` points to a `Transition` whose next state represents `σ` and whose
outbox represents `effs`: no `NewEvents` for an empty outbox, otherwise
`Some(EmittedEvent{Outbox: effs})` with no internal or daemon events. -/
def ownTransition (t : Loc) (σ : Bolt12Fsm.State) (effs : List Bolt12Fsm.Effect) : IProp GF :=
  iprop(∃ (nv : GoInterface) (ne : fn.v2.Option (protofsm.EmittedEvent GoInterface GoInterface)),
    t ↦ (protofsm.StateTransition.mk nv ne : protofsm.StateTransition GoInterface GoInterface Environment) ∗ ownState nv σ ∗
    (⌜effs = [] ∧ ne.isSome' = false⌝ ∨
     ∃ out : GoSlice, ⌜ne = fn.v2.Option.mk true (protofsm.EmittedEvent.mk slice.nil slice.nil out)⌝ ∗
       ownEffects out effs))

/-- The two results of `ProcessEvent`, against `Bolt12Fsm.Result`. -/
def ownResult (t : Loc) (err : GoInterface) : Bolt12Fsm.Result → IProp GF
  | .ok σ effs => iprop(⌜err = interface.nil⌝ ∗ ownTransition t σ effs)
  | .busy => iprop(∃ e : GoInterfaceOk, ⌜err = interface.ok e⌝ ∗ globalAddr ErrBusy ↦□ interface.ok e)

end rep
end github_com.lightningnetwork.lnd.invoices.bolt12fsm
end Perennial
