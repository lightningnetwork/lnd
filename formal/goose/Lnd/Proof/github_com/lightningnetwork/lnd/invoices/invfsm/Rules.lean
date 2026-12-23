/-
The rules of `rules.go` return what the pure rules return.
-/
module
public import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Loops
@[expose] public section
noncomputable section
namespace Perennial
open Iris Iris.BI Iris.ProgramLogic Iris.Std OFE Iris.ProofMode
namespace github_com.lightningnetwork.lnd.invoices.invfsm
section proof
variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics] [package_sem : invfsm.Assumptions]
local notation "pkg" => pkg_id.github_com.lightningnetwork.lnd.invoices.invfsm

def payGo (p : InvFsm.Payment) : Payment :=
  Payment.mk (keyGo p.key) p.set p.amp p.blankSetID p.addrOk p.keysend p.cancelSet p.amt p.total
    p.expiry p.height p.rejectDelta

theorem wp_refuse (why : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg }}
      (App (Val (@! refuse)) (Val #why))
    {{ RET #(Decision.mk (W64 0) why); True }} := by
  wp_start
  wp_auto
  iapply HΦ
  ipureintro; trivial

set_option hygiene false in
/-- Open the row that a rule reads. -/
local macro "open_row" : tactic => `(tactic| (
  icases ownRow_elim _ _ $$ Hr with ⟨%sl, #Hv, #Hs⟩
  iStructNamed Hv
  wp_auto))

/-- Two rounds of a branch that returns a refusal. -/
local macro "branch" : tactic => `(tactic| (
  all_goals (try wp_if_destruct)
  all_goals (try wp_auto)))

theorem wp_minExpiry (l : Loc) (r : InvFsm.Row) (p : InvFsm.Payment) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! minExpiry)) (Val #l)) (Val #(payGo p)))
    {{ (v : w64), RET #v; ⌜v = InvFsm.minExpiry r p⌝ }} := by
  wp_start as #Hr
  open_row
  wp_if_destruct <;>
  · iapply HΦ; ipureintro
    unfold InvFsm.minExpiry
    first
      | rw [ite_eq_left (by simpa [BitVec.lt_def] using Hif)]; done
      | rw [ite_eq_right (by simpa [BitVec.lt_def] using Hif)]; done

set_option hygiene false in
/-- Return the value, and check it against the pure rule on this path. -/
local macro "ret_rule" : tactic => `(tactic| (
  iapply HΦ; ipureintro
  simp_all [-Nat.not_lt, -BitVec.toNat_add, decisionGo, InvFsm.refuse, BitVec.lt_def, BitVec.le_def,
    InvFsm.HtlcAccepted, InvFsm.HtlcPending, InvFsm.HtlcSettled, InvFsm.HtlcCanceled,
    InvFsm.HtlcLost, InvFsm.InvoiceOpen, InvFsm.InvoiceAccepted, InvFsm.InvoicePending,
    InvFsm.InvoiceSettled, InvFsm.InvoiceCanceled, InvFsm.ActNone, InvFsm.ActJoin,
    InvFsm.ActAccept, InvFsm.ActRelease, InvFsm.ActCancelSet, InvFsm.ActCancelHtlc,
    InvFsm.ActCancelInvoice, InvFsm.ActSettle, InvFsm.ActFinalize, InvFsm.ReasonNone,
    InvFsm.ReasonRecorded, InvFsm.ReasonNotFound, InvFsm.ReasonStillOpen, InvFsm.ReasonNotOpen,
    InvFsm.ReasonCanceled, InvFsm.ReasonSettled, InvFsm.ReasonTimeout, InvFsm.ReasonExternal,
    InvFsm.ReasonAmpError, InvFsm.ReasonAmpShares, InvFsm.ReasonType, InvFsm.ReasonAddress,
    InvFsm.ReasonAmount, InvFsm.ReasonTotalLow, InvFsm.ReasonTotalMismatch,
    InvFsm.ReasonMppInProgress, InvFsm.ReasonExpiry, InvFsm.ReasonSetExpiry,
    InvFsm.ReasonWasCanceled,
    InvFsm.decideSettle, InvFsm.decideCancel, InvFsm.decideTimeout, InvFsm.decideExpire,
    InvFsm.decideOutcome, InvFsm.recordIs, foundGo, htlcGo]))

/-- Walk every path of a rule that has no more calls than refusals. -/
local macro "walk" : tactic => `(tactic|
  repeat' (first | wp_if_destruct | wp_auto | wp_apply wp_refuse |
    simp only [Bool.not_true, Bool.not_false, Option.isSome_none, Option.isSome_some, foundGo]))

theorem wp_DecideSettle (l : Loc) (r : InvFsm.Row) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (Val (@! DecideSettle)) (Val #l))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideSettle r)⌝ }} := by
  wp_start as #Hr
  open_row
  walk
  all_goals ret_rule

theorem wp_DecideCancel (l : Loc) (r : InvFsm.Row) (force : Bool) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! DecideCancel)) (Val #l)) (Val #force))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideCancel r force)⌝ }} := by
  wp_start as #Hr
  open_row
  cases force <;>
  repeat' (first | wp_if_destruct | wp_auto | wp_apply wp_refuse |
    simp only [Bool.not_true, Bool.not_false] |
    (wp_apply wp_released sl r.htlcs $$ [$Hs]; generalize hrel : InvFsm.released r.htlcs = b))
  all_goals ret_rule

theorem wp_DecideTimeout (l : Loc) (r : InvFsm.Row) (key : InvFsm.Key) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! DecideTimeout)) (Val #l)) (Val #(keyGo key)))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideTimeout r key)⌝ }} := by
  wp_start as #Hr
  open_row
  wp_apply wp_Find l r key $$ [$Hr]
  rcases hf : InvFsm.find r.htlcs key with _ | h
  · walk
    all_goals ret_rule
  · walk
    all_goals ret_rule

theorem wp_DecideExpire (l : Loc) (r : InvFsm.Row) (key : InvFsm.Key) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! DecideExpire)) (Val #l)) (Val #(keyGo key)))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideExpire r key)⌝ }} := by
  wp_start as #Hr
  open_row
  wp_apply wp_Find l r key $$ [$Hr]
  rcases hf : InvFsm.find r.htlcs key with _ | h
  · walk
    all_goals ret_rule
  · walk
    all_goals ret_rule

theorem wp_DecideOutcome (l : Loc) (r : InvFsm.Row) (key : InvFsm.Key) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! DecideOutcome)) (Val #l)) (Val #(keyGo key)))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideOutcome r key)⌝ }} := by
  wp_start as #Hr
  open_row
  wp_apply wp_Find l r key $$ [$Hr]
  rcases hf : InvFsm.find r.htlcs key with _ | h
  · walk
    all_goals ret_rule
  · walk
    all_goals ret_rule

theorem wp_decideSingle (l : Loc) (r : InvFsm.Row) (p : InvFsm.Payment) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! decideSingle)) (Val #l)) (Val #(payGo p)))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideSingle r p)⌝ }} := by
  wp_start as #Hr
  open_row
  unfold InvFsm.decideSingle
  generalize hc : InvFsm.collecting r.htlcs = c
  generalize hm : InvFsm.minExpiry r p = m
  rcases r with ⟨state, hold, amp, blinded, needsAddr, hasPreimage, value, cltvDelta,
    expiresAt, forceExpiry, setSettle, isPartial, htlcs⟩
  rcases p with ⟨key, set, pamp, blankSetID, addrOk, keysend, cancelSet, amt, total,
    expiry, height, rejectDelta⟩
  repeat' (first | wp_if_destruct | wp_auto | wp_apply wp_refuse |
    (cases keysend <;> simp only [Bool.not_true, Bool.not_false]) |
    (cases hasPreimage <;> simp only [Bool.not_true, Bool.not_false]) |
    (wp_apply wp_collecting sl htlcs $$ [$Hs]; rw [hc]) |
    (wp_apply wp_minExpiry $$ [$Hr] as %m' %hm'; rw [hm] at hm'; subst m'))
  all_goals ret_rule

set_option maxHeartbeats 1000000 in
theorem wp_decideSet (l : Loc) (r : InvFsm.Row) (p : InvFsm.Payment) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! decideSet)) (Val #l)) (Val #(payGo p)))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decideSet r p)⌝ }} := by
  wp_start as #Hr
  open_row
  unfold InvFsm.decideSet
  generalize hs : InvFsm.setHas r.htlcs InvFsm.HtlcSettled = has
  generalize ht : InvFsm.sameTotal r.htlcs p.total = same
  generalize ha : InvFsm.setAmt r.htlcs = sum
  generalize hm : InvFsm.minExpiry r p = m
  generalize he : InvFsm.allExpireAfter r.htlcs m = after
  rcases r with ⟨state, hold, amp, blinded, needsAddr, hasPreimage, value, cltvDelta,
    expiresAt, forceExpiry, setSettle, isPartial, htlcs⟩
  rcases p with ⟨key, set, pamp, blankSetID, addrOk, keysend, cancelSet, amt, total,
    expiry, height, rejectDelta⟩
  repeat' (first | wp_if_destruct | wp_auto | wp_apply wp_refuse |
    (cases addrOk <;> simp only [Bool.not_true, Bool.not_false]) |
    (cases amp <;> simp only [Bool.not_true, Bool.not_false]) |
    (cases hasPreimage <;> simp only [Bool.not_true, Bool.not_false]) |
    (wp_apply wp_setHas sl htlcs (W64 3) $$ [$Hs]
     rw [show InvFsm.setHas htlcs (W64 3) = has from hs]) |
    (wp_apply wp_sameTotal sl htlcs total $$ [$Hs]
     rw [show InvFsm.sameTotal htlcs total = same from ht]
     cases same <;> simp only [Bool.not_true, Bool.not_false]) |
    (wp_apply wp_setAmt sl htlcs $$ [$Hs]; rw [show InvFsm.setAmt htlcs = sum from ha]) |
    (wp_apply wp_allExpireAfter sl htlcs m $$ [$Hs]
     rw [show InvFsm.allExpireAfter htlcs m = after from he]
     cases after <;> simp only [Bool.not_true, Bool.not_false]) |
    (wp_apply wp_minExpiry $$ [$Hr] as %m' %hm'; rw [hm] at hm'; subst m'))
  all_goals ret_rule
  all_goals
    split
    all_goals first
      | exact ⟨rfl, rfl⟩
      | (exfalso; omega)

theorem wp_DecidePay (l : Loc) (r : InvFsm.Row) (p : InvFsm.Payment) :
    {{ isPkgInit (PROP := IProp GF) pkg ∗ ownRow l r }}
      (App (App (Val (@! DecidePay)) (Val #l)) (Val #(payGo p)))
    {{ (v : Decision), RET #v; ⌜v = decisionGo (InvFsm.decidePay r p)⌝ }} := by
  wp_start as #Hr
  open_row
  wp_apply wp_Find l r p.key $$ [$Hr]
  unfold InvFsm.decidePay
  generalize InvFsm.find r.htlcs p.key = found
  rcases p with ⟨key, set, pamp, blankSetID, addrOk, keysend, cancelSet, amt, total,
    expiry, height, rejectDelta⟩
  cases found <;>
  repeat' (first | wp_if_destruct | wp_auto | wp_apply wp_refuse |
    simp only [Bool.not_true, Bool.not_false, Option.isSome_none, Option.isSome_some] |
    (cases set <;> simp only [Bool.not_true, Bool.not_false]) |
    (wp_apply wp_decideSet $$ [$Hr] as %v %hv) |
    (wp_apply wp_decideSingle $$ [$Hr] as %v %hv))
  all_goals ret_rule
end proof
end github_com.lightningnetwork.lnd.invoices.invfsm
end Perennial
