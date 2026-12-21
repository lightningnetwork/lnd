module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.Base
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE Iris.ProofMode
namespace github_com.lightningnetwork.lnd.invoices.bolt12fsm
section proof
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : bolt12fsm.Assumptions]
local notation "pkg" => pkg_id.github_com.lightningnetwork.lnd.invoices.bolt12fsm

theorem wp_failCurrent (key : HtlcKey) (code : FailCode) :
    {{ isPkgInit (PROP := IProp GF) pkg }}
      (App (App (Val (@! failCurrent)) (Val #key)) (Val #code))
    {{ RET #(FailHtlc.mk key code true false); True }} := by
  wp_start
  wp_auto
  wp_end
end proof
end github_com.lightningnetwork.lnd.invoices.bolt12fsm
end Perennial
