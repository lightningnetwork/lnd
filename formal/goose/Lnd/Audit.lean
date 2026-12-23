/-
The axioms of the headline theorems. The build fails when one of them comes to
depend on another axiom, `sorryAx` included.
-/
import Lnd.Spec.Bolt12FsmTheorems
import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.AwaitingWrite__ProcessEvent
import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.Test
import Lnd.Spec.InvoiceRules
import Lnd.Spec.InvoiceTheorems
import Lnd.Spec.InvoiceWaiters
import Lnd.Spec.InvoiceWorld
import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Rules
import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.invfsm.Write
open Perennial github_com.lightningnetwork.lnd.invoices.bolt12fsm

/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.bolt12fsm.AwaitingWrite.ProcessEvent.wp_proof' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms AwaitingWrite.ProcessEvent.wp_proof
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.bolt12fsm.wp_failCurrent' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms wp_failCurrent
/--
info: 'Bolt12Fsm.step_protocol' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms Bolt12Fsm.step_protocol
/--
info: 'Bolt12Fsm.step_inv' depends on axioms: [propext]
-/
#guard_msgs in
#print axioms Bolt12Fsm.step_inv
/--
info: 'Bolt12Fsm.wellFormed_not_inductive' depends on axioms: [propext]
-/
#guard_msgs in
#print axioms Bolt12Fsm.wellFormed_not_inductive

/-! The invoice core, `invoices/invfsm`. -/

/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_ProcessEvent' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_ProcessEvent
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecidePay' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecidePay
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideSettle' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideSettle
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideCancel' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideCancel
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideTimeout' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideTimeout
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideExpire' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideExpire
/--
info: 'Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideOutcome' depends on axioms: [propext,
 Classical.choice,
 Quot.sound]
-/
#guard_msgs in
#print axioms Perennial.github_com.lightningnetwork.lnd.invoices.invfsm.wp_DecideOutcome
/--
info: 'InvFsm.step_protocol' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.step_protocol
/--
info: 'InvFsm.step_answers' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.step_answers
/--
info: 'InvFsm.step_conserves' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.step_conserves
/--
info: 'InvFsm.step_ok' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.step_ok
/--
info: 'InvFsm.step_true' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.step_true
/--
info: 'InvFsm.no_lost_resolution' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.no_lost_resolution
/--
info: 'InvFsm.no_lost_event' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.no_lost_event
/--
info: 'InvFsm.stale_heals' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.stale_heals
/--
info: 'InvFsm.set_taken' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.set_taken
/--
info: 'InvFsm.single_taken' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.single_taken
/--
info: 'InvFsm.pay_taken' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.pay_taken
/--
info: 'InvFsm.pay_acts' does not depend on any axioms
-/
#guard_msgs in
#print axioms InvFsm.pay_acts
/--
info: 'InvFsm.decided_state' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.decided_state
/--
info: 'InvFsm.invoice_moves' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.invoice_moves
/--
info: 'InvFsm.canceled_state' depends on axioms: [propext, Classical.choice, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.canceled_state
/--
info: 'InvFsm.cancel_resolves' depends on axioms: [propext, Quot.sound]
-/
#guard_msgs in
#print axioms InvFsm.cancel_resolves
