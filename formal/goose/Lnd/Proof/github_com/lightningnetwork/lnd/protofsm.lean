module
public import Lnd.GeneratedProof.github_com.lightningnetwork.lnd.protofsm
public import Lnd.Proof.github_com.lightningnetwork.lnd.fn.v2
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE
namespace github_com.lightningnetwork.lnd.protofsm
section wps
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : protofsm.Assumptions]
instance isPkgInit_inst : IsPkgInit (IProp GF) pkg_id.github_com.lightningnetwork.lnd.protofsm :=
  define_is_pkg_init iprop(True)
instance get_isPkgInit_wf_inst : GetIsPkgInitWf (IProp GF) pkg_id.github_com.lightningnetwork.lnd.protofsm :=
  build_get_is_pkg_init_wf
end wps
end github_com.lightningnetwork.lnd.protofsm
end Perennial
