/-
How Go values represent the states and the events of the pure spec, and the
result of a transition.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Entry
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE Iris.ProofMode
namespace github_com.lightningnetwork.lnd.invoices.invfsm
section rep
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : invfsm.Assumptions]
local notation "pkg" => pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm

/-- `l` points to the struct of the state. Its contents never change. -/
def ownStruct (l : Loc) : InvFsm.State → IProp GF
  | .idle inv => iprop(∃ v : Entry, l ↦□ Idle.mk v ∗ ownEntry v inv)
  | .loading inv req => iprop(∃ v : Entry, l ↦□ Loading.mk v (reqGo req) ∗ ownEntry v inv)
  | .evaluating inv req => iprop(∃ v : Entry, l ↦□ Evaluating.mk v (reqGo req) ∗ ownEntry v inv)
  | .adding inv req why => iprop(∃ v : Entry, l ↦□ Adding.mk v (reqGo req) why ∗ ownEntry v inv)
  | .writing inv req => iprop(∃ v : Entry, l ↦□ Writing.mk v (reqGo req) ∗ ownEntry v inv)
  | .removing inv req kind why => iprop(∃ v : Entry,
      l ↦□ Removing.mk v (reqGo req) (Reply.mk kind why) ∗ ownEntry v inv)

/-- The Go type of a state. -/
def stateTy : InvFsm.State → go.GoType
  | .idle _ => Idle.ty
  | .loading _ _ => Loading.ty
  | .evaluating _ _ => Evaluating.ty
  | .adding _ _ _ => Adding.ty
  | .writing _ _ => Writing.ty
  | .removing _ _ _ _ => Removing.ty

/-- The `State` interface value `v` represents `σ`. -/
def ownState (v : GoInterface) (σ : InvFsm.State) : IProp GF :=
  iprop(∃ l : Loc, ⌜v = interface.mkOk (go.GoType.PointerType (stateTy σ)) #l⌝ ∗ ownStruct l σ)

/-- `t` points to a `Transition` to `σ` whose outbox is `effs`. -/
def ownTransition (t : Loc) (st : InvFsm.Step) : IProp GF :=
  iprop(∃ (nv : GoInterface) (ne : fn.v2.Option (protofsm.EmittedEvent GoInterface GoInterface)),
    t ↦ (protofsm.StateTransition.mk nv ne :
      protofsm.StateTransition GoInterface GoInterface Environment) ∗ ownState nv st.1 ∗
    (⌜st.2 = [] ∧ ne.isSome' = false⌝ ∨
     ∃ out : GoSlice, ⌜ne = fn.v2.Option.mk true (protofsm.EmittedEvent.mk slice.nil slice.nil out)⌝ ∗
       out ↦*□ st.2.map effectGo))

instance (l σ) : Persistent (ownStruct (GF := GF) l σ) := by
  cases σ <;> unfold ownStruct <;> infer_instance
instance (v σ) : Persistent (ownState (GF := GF) v σ) := by unfold ownState; infer_instance

theorem wp_to (nv : GoInterface) (σ : InvFsm.State) (sl : GoSlice) (effs : List InvFsm.Effect) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownState nv σ ∗ sl ↦*□ effs.map effectGo }}
      (App (App (Val (@! to)) (Val #nv)) (Val #sl))
    {{ (t : Loc), RET #t; ownTransition t (σ, effs) }} := by
  wp_start as ⟨#Hs, #Hsl⟩
  ihave %Hlen := ownSlice_len $$ Hsl
  ihave %Hwf := ownSlice_wf $$ Hsl
  rw [List.length_map] at Hlen
  wp_auto
  wp_if_destruct
  · iapply HΦ
    unfold ownTransition
    iexists nv, _
    iframe
    iframe Hs
    ileft
    ipureintro
    refine ⟨List.length_eq_zero_iff.1 (by rw [Hlen.1, Hif]; decide), rfl⟩
  · wp_func_call
    wp_call
    wp_auto
    iapply HΦ
    unfold ownTransition
    iexists nv, _
    iframe
    iframe Hs
    iright
    iexists sl
    iframe Hsl
    ipureintro; rfl
end rep
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
