/-
How Go values of package invfsm represent values of the pure spec `InvFsm`
(Lnd/Spec/InvoiceStep.lean).

The core never writes to memory that it was given or that it handed out: a
transition copies the entry and builds new slices. So the memory of states,
rows and slices is owned read-only and shared (`↦□`, `↦*□`).
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Base
public import Lnd.Spec.InvoiceRules
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE
namespace github_com.lightningnetwork.lnd.invoices.invfsm
section rep
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : invfsm.Assumptions]

def keyGo (k : InvFsm.Key) : HtlcKey := HtlcKey.mk k.chan k.index
def htlcGo (h : InvFsm.Htlc) : Htlc :=
  Htlc.mk (keyGo h.key) h.state h.mine h.amt h.total h.expiry h.acceptHeight h.deadline
def reqGo (r : InvFsm.Request) : Request :=
  Request.mk r.op (keyGo r.key) r.sub r.source r.force r.paid r.due
def decisionGo (d : InvFsm.Decision) : Decision := Decision.mk d.act d.why
def holdGo (h : InvFsm.Hold) : Hold := Hold.mk (keyGo h.key) h.acceptHeight h.deadline
def waiterGo (w : InvFsm.Waiter) : Waiter := Waiter.mk (keyGo w.key) w.sub
def envGo (e : InvFsm.Env) : Environment := Environment.mk e.retryMin e.retryMax e.collect

theorem keyGo_inj {a b : InvFsm.Key} : keyGo a = keyGo b ↔ a = b := by
  cases a; cases b; simp [keyGo]

def rowGo (r : InvFsm.Row) (sl : GoSlice) : Row :=
  Row.mk r.state r.hold r.amp r.blinded r.needsAddr r.hasPreimage r.value r.cltvDelta
    r.expiresAt r.forceExpiry r.setSettle r.isPartial sl

/-- `l` points to the row `r`. -/
def ownRow (l : Loc) (r : InvFsm.Row) : IProp GF :=
  iprop(∃ sl : GoSlice, l ↦□ rowGo r sl ∗ sl ↦*□ r.htlcs.map htlcGo)

def entryGo (e : InvFsm.Entry) (hs ws ps : GoSlice) : Entry :=
  Entry.mk e.state e.expiresAt e.forceExpiry e.minExpiry e.memory e.unpaid e.stale e.retryAt
    e.fails e.cause e.fresh e.doubt e.told e.toldSet hs ws ps

/-- The Go entry `v` represents `e`. -/
def ownEntry (v : Entry) (e : InvFsm.Entry) : IProp GF :=
  iprop(∃ hs ws ps : GoSlice, ⌜v = entryGo e hs ws ps⌝ ∗ hs ↦*□ e.holds.map holdGo ∗
    ws ↦*□ e.waiters.map waiterGo ∗ ps ↦*□ e.pending.map keyGo)

instance (l r) : Persistent (ownRow (GF := GF) l r) := by unfold ownRow; infer_instance
instance (v e) : Persistent (ownEntry (GF := GF) v e) := by unfold ownEntry; infer_instance

/-- Every effect is a plain value. -/
def effectGo : InvFsm.Effect → GoInterface
  | .load => interface.mkOk Load.ty #Load.mk
  | .evaluate r => interface.mkOk Evaluate.ty #(Evaluate.mk (reqGo r))
  | .addRow r => interface.mkOk AddRow.ty #(AddRow.mk (reqGo r))
  | .write r => interface.mkOk Write.ty #(Write.mk (reqGo r))
  | .remove => interface.mkOk Remove.ty #Remove.mk
  | .keepSet => interface.mkOk KeepSet.ty #KeepSet.mk
  | .dropSet => interface.mkOk DropSet.ty #DropSet.mk
  | .settleHtlc k sub => interface.mkOk SettleHtlc.ty #(SettleHtlc.mk (keyGo k) sub)
  | .failHtlc k sub acc why => interface.mkOk FailHtlc.ty #(FailHtlc.mk (keyGo k) sub acc why)
  | .tellAdded => interface.mkOk TellAdded.ty #TellAdded.mk
  | .tellState => interface.mkOk TellState.ty #TellState.mk
  | .tellSets a => interface.mkOk TellSets.ty #(TellSets.mk a)
  | .collectRow => interface.mkOk CollectRow.ty #CollectRow.mk
  | .reply kind why => interface.mkOk Reply.ty #(Reply.mk kind why)

/-- A slice that the function built: more can be appended to it. -/
def ownNew {V : Type} [ZeroVal V] [TypedPointsto (GF := GF) V] (sl : GoSlice) (vs : List V) :
    IProp GF :=
  iprop(sl ↦*□ vs ∗ ownSliceCap V sl (DFrac.own 1))

end rep
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
