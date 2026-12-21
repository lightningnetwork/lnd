module
public import Lnd.GeneratedProof.github_com.lightningnetwork.lnd.invoices.bolt12fsm
public import Lnd.Proof.github_com.lightningnetwork.lnd.protofsm
public import Perennial.Proof.errors
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE
namespace github_com.lightningnetwork.lnd.invoices.bolt12fsm
section wps
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : bolt12fsm.Assumptions]
/-- After initialization, `ErrBusy` holds a fixed non-nil error (persistently). -/
abbrev isInit : IProp GF := iprop("#HErrBusy" ∷ ∃ e : GoInterfaceOk, globalAddr ErrBusy ↦□ (interface.ok e))
instance isPkgInit_inst : IsPkgInit (IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.bolt12fsm :=
  define_is_pkg_init isInit
instance get_isPkgInit_wf_inst : GetIsPkgInitWf (IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.bolt12fsm :=
  build_get_is_pkg_init_wf
theorem isInit_access :
    isPkgInit (PROP := IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.bolt12fsm ⊢ isInit (GF := GF) := by
  with_unfolding_all exact isPkgInit_access (PROP := IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.bolt12fsm
end wps
end github_com.lightningnetwork.lnd.invoices.bolt12fsm
end Perennial
