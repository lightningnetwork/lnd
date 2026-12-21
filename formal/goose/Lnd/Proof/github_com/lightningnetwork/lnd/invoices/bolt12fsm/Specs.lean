/-
Hoare triples of the functions of states.go that `(*AwaitingWrite).ProcessEvent`
calls, each against its pure counterpart in `Bolt12Fsm`. As in Perennial's
layout, a proof takes its callees' specs as hypotheses.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.Rep
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE
namespace github_com.lightningnetwork.lnd.invoices.bolt12fsm
section spec
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : bolt12fsm.Assumptions]
local notation "pkg" => pkg_id.github_com.lightningnetwork.lnd.invoices.bolt12fsm

/-- An effects slice the caller may append to: its elements and its capacity. -/
def ownEffectsCap (sl : GoSlice) (effs : List Bolt12Fsm.Effect) : IProp GF :=
  iprop(ownEffects sl effs ∗ ownSliceCap GoInterface sl (DFrac.own 1))

def isWaiting : Bolt12Fsm.State → Prop
  | .noSet | .holding _ => False
  | _ => True

abbrev processWaiting.spec : Prop :=
  ∀ (sv ev : GoInterface) (σ : Bolt12Fsm.State) (e : Bolt12Fsm.Event), isWaiting σ →
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownState sv σ ∗ ownEvent ev e }}
      (App (App (Val (@! processWaiting)) (Val #sv)) (Val #ev))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (Bolt12Fsm.processWaiting σ e) }}

abbrev to.spec : Prop :=
  ∀ (nv : GoInterface) (σ : Bolt12Fsm.State) (sl : GoSlice) (effs : List Bolt12Fsm.Effect),
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownState nv σ ∗ ownEffects sl effs }}
      (App (App (Val (@! to)) (Val #nv)) (Val #sl))
    {{ (t : Loc), RET #t; ownTransition t σ effs }}

abbrev idle.spec : Prop :=
  ∀ (sv : Set') (set : Bolt12Fsm.HSet),
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownSet sv set }}
      (App (Val (@! idle)) (Val #sv))
    {{ (v : GoInterface), RET #v; ownState v (Bolt12Fsm.idle set) }}

abbrev dropSet.spec : Prop :=
  ∀ (sv : Set') (set : Bolt12Fsm.HSet),
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownSet sv set }}
      (App (Val (@! dropSet)) (Val #sv))
    {{ (v : GoInterface) (sl : GoSlice), RET (PairV #v #sl);
        ownState v (Bolt12Fsm.dropSet set).1 ∗ ownEffectsCap sl (Bolt12Fsm.dropSet set).2 }}

abbrev foreignOutcome.spec : Prop :=
  ∀ (req : Bolt12Fsm.Request),
    {{ isPkgInit (PROP := IProp GF) pkg }}
      (App (Val (@! foreignOutcome)) (Val #(reqGo req)))
    {{ (sl : GoSlice), RET #sl; ownEffects sl (Bolt12Fsm.foreignOutcome req) }}

abbrev writtenOutcome.spec : Prop :=
  ∀ (req : Bolt12Fsm.Request) (nsl : GoSlice) (next : List Bolt12Fsm.Htlc) (c : Contract)
    (v : Bolt12Fsm.Verdict),
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownHtlcs nsl next }}
      (App (App (App (App (Val (@! writtenOutcome)) (Val #(reqGo req))) (Val #nsl)) (Val #c))
        (Val #(verdictGo v)))
    {{ (sl : GoSlice), RET #sl; ownEffects sl (Bolt12Fsm.writtenOutcome req next c v) }}

/-- `(*AwaitingWrite).ProcessEvent` refines `Bolt12Fsm.step`. -/
abbrev AwaitingWrite.ProcessEvent.spec : Prop :=
  ∀ (l : Loc) (set : Bolt12Fsm.HSet) (req : Bolt12Fsm.Request) (next : List Bolt12Fsm.Htlc)
    (c : Contract) (verd : Bolt12Fsm.Verdict) (ev : GoInterface) (e : Bolt12Fsm.Event)
    (env : Environment),
    {{ isPkgInit (PROP := IProp GF) pkg ∗
        (∃ (sv : Set') (nsl : GoSlice),
          l ↦□ AwaitingWrite.mk sv (reqGo req) nsl c (verdictGo verd) ∗ ownSet sv set ∗
          ownHtlcs nsl next) ∗
        ownEvent ev e }}
      (App (App (Val (l @!! go.GoType.PointerType AwaitingWrite.ty @!! go!"ProcessEvent")) (Val #ev))
        (Val #env))
    {{ (t : Loc) (err : GoInterface), RET (PairV #t #err);
        ownResult t err (Bolt12Fsm.step (.awaitingWrite set req next c verd) e) }}

end spec
end github_com.lightningnetwork.lnd.invoices.bolt12fsm
end Perennial
