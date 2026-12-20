import Bolt12

-- One #print axioms per exported theorem. check.sh compares the output with
-- axioms.txt; only propext, Quot.sound and Classical.choice are allowed.
#print axioms Bolt12.expectedOfferAmount_ok
#print axioms Bolt12.expectedOfferAmount_overflow
#print axioms Bolt12.computeInvoiceAmount_offer
#print axioms Bolt12.checkOfferPrice_sound
#print axioms Bolt12.checkInvreqAmountMeetsOffer_sound
#print axioms Bolt12.checkInvoiceAmountMeetsOffer_sound
#print axioms Bolt12.checkInvreqQuantity_divergence
#print axioms Bolt12.issuePrice_parts
#print axioms Bolt12.readerPrice_parts
#print axioms Bolt12.offerSide_ok
#print axioms Bolt12.issuePrice_sound
#print axioms Bolt12.issuePrice_qty
#print axioms Bolt12.issuePrice_roundtrip
#print axioms Bolt12.flags_overflow
#print axioms Bolt12.baseFeeStep_eq
#print axioms Bolt12.feeRateStep_eq
#print axioms Bolt12.baseFeeStep_ok
#print axioms Bolt12.feeRateStep_ok
#print axioms Bolt12.feeRateStep_terms_fit
#print axioms Bolt12.baseFeeStep_total_term_live
#print axioms Bolt12.baseFeeStep_mono
#print axioms Bolt12.feeRateStep_mono
#print axioms Bolt12.foldRelays_cons
#print axioms Bolt12.foldRelays_cltv
#print axioms Bolt12.foldRelays_ok
#print axioms Bolt12.cltvSum_append
#print axioms Bolt12.cltvSum_reverse
#print axioms Bolt12.foldChecked_cons
#print axioms Bolt12.foldChecked_ok
#print axioms Bolt12.foldChecked_of_fold
#print axioms Bolt12.foldChecked_overflow
#print axioms Bolt12.pathPolicies_ok
#print axioms Bolt12.pathPolicies_cltv
#print axioms Bolt12.foldRelays_mono
#print axioms Bolt12.foldRelays_cons_mono
#print axioms Bolt12.pathPolicies_wrap_agrees
#print axioms Bolt12.pathPolicies_wrap_diff
#print axioms Bolt12.cltv_wrap_example
#print axioms Bolt12.minFinal_wrap_example
#print axioms Bolt12.cltv_before_later_fee_example
#print axioms Bolt12.quantity_zero_example
#print axioms Bolt12.quantity_unbounded_example
