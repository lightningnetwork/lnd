module
public import Lnd.GeneratedProof.github_com.lightningnetwork.lnd.invoices.invfsm
public import Lnd.Proof.github_com.lightningnetwork.lnd.protofsm
public import Perennial.Proof.errors
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE
namespace github_com.lightningnetwork.lnd.invoices.invfsm
section wps
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : invfsm.Assumptions]
/-- After initialization, `ErrUnexpected` holds a fixed non-nil error (persistently). -/
abbrev isInit : IProp GF := iprop("#HErrUnexpected" ∷ ∃ e : GoInterfaceOk, globalAddr ErrUnexpected ↦□ (interface.ok e))
instance isPkgInit_inst : IsPkgInit (IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm :=
  define_is_pkg_init isInit
instance get_isPkgInit_wf_inst : GetIsPkgInitWf (IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm :=
  build_get_is_pkg_init_wf
theorem isInit_access :
    isPkgInit (PROP := IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm ⊢ isInit (GF := GF) := by
  with_unfolding_all exact isPkgInit_access (PROP := IProp GF) pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm
end wps
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
