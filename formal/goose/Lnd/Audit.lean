/-
The axioms of the headline theorems. The build fails when one of them comes to
depend on another axiom, `sorryAx` included.
-/
import Lnd.Spec.Bolt12FsmTheorems
import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.AwaitingWrite__ProcessEvent
import Lnd.Proof.github_com.lightningnetwork.lnd.invoices.bolt12fsm.Test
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
