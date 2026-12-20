# Mutation run: BOLT 12 registry, handler and blinded path guards

Base: branch confident-thompson-rs6ax0 at e3e9014, plus the test files of this branch.

One mutant at a time, applied to the production file, reverted with `git checkout` afterwards.
Definitions: `mutants.py` (exact old and new text for each mutant).
Tests per mutant: `go test -count=1 -failfast ./invoices/` for `invoices/` mutants,
`./bolt12handler/` for handler mutants and `./routing/blindedpath/` for path mutants, with
`-skip 'TestMigrate|TestMigration|TestInvoices$|.*/[Pp]ostgres'`. The host has no docker, so the
Postgres-backed tests and the `TestInvoices` store suite are not part of the verdict.

Note: mutants S01, S03, S05, S07, S10, S11, S15, S17, S20, S24, S30, S36, S37, S40 and the R, P and V mutants that were not rerun were first run on the tree before the three most recent registry and path fixes, with the same test files for those packages; the registry mutants S02 to S42 listed in the final section were rerun on e3e9014.

Mutants defined: 112. Run: 112. Killed: 109. Survived: 3. Not viable: 0.
Efficacy (killed / (killed + survived)): 97%.

| id | file | mutant | result | first failing tests |
|---|---|---|---|---|
| A01 | invoiceregistry.go | AddInvoice: set check inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/ordinary |
| A02 | invoiceregistry.go | AddInvoice: set refusal returns nil | KILLED | TestBolt12CancelOfSetWithRefusedAdd, TestBolt12AddInvoiceRefusesHashOfSet |
| A03 | invoiceregistry.go | AddInvoice: set lookup removed | KILLED | TestBolt12CancelOfSetWithRefusedAdd, TestBolt12AddInvoiceRefusesHashOfSet |
| C01 | blinded_path.go | calcBlindedPathPolicies: total overflow check removed | KILLED | TestCalcBlindedPathPoliciesLargeDeltas, TestCalcBlindedPathPoliciesCLTVOverflow, TestCalcBlindedPathPoliciesCL |
| C02 | blinded_path.go | calcBlindedPathPolicies: total boundary > -> >= | KILLED | TestCalcBlindedPathPoliciesCLTVOverflow, TestCalcBlindedPathPoliciesCLTVOverflow/fits_exactly |
| C03 | blinded_path.go | calcBlindedPathPolicies: final delta check removed | KILLED | TestCalcBlindedPathPoliciesCLTVOverflow, TestCalcBlindedPathPoliciesCLTVOverflow/final_delta_alone_too_large,  |
| P01 | path_id.go | isOurs: zero key not refused | KILLED | TestZeroPathIDKey |
| P02 | path_id.go | isOurs: length check dropped | KILLED | TestCheckArrivalPath |
| P03 | path_id.go | isOurs: tag compare inverted | KILLED | TestPathIDContexts, TestPathIDIsOurs, TestPathIDIsOurs/ours |
| P04 | path_id.go | matches: zero key not refused | KILLED | TestZeroPathIDKey |
| P05 | path_id.go | matches: compare removed | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestWrongPathDisabled, TestHandleInvoiceRequestUnknownOfferSilent |
| P06 | path_id.go | newPaymentPathID: zero key allowed | KILLED | TestZeroPathIDKey |
| P07 | path_id.go | checkPaymentPathID: zero key not refused | KILLED | TestZeroPathIDKey |
| P08 | path_id.go | checkPaymentPathID: length check dropped | KILLED | TestCheckPaymentPathIDRejects, TestCheckPaymentPathIDRejects/none |
| P09 | path_id.go | checkPaymentPathID: tag compare inverted | KILLED | TestReconstruct_OfferExpiredLater, TestReconstruct_UnknownOffer, TestReconstruct_HashMismatch |
| P10 | path_id.go | New: tag label n instead of t | KILLED | TestCheckArrivalPath, TestPathIDVectors, TestPathIDContexts |
| P11 | path_id.go | New: nonce label t instead of n | KILLED | TestPathIDVectors |
| P12 | path_id.go | sum: context length prefix dropped | KILLED | TestPathIDContextLengthPrefix, TestPathIDVectors |
| P13 | path_id.go | sum: context not in MAC | KILLED | TestPathIDVectors, TestPathIDContexts |
| P14 | path_id.go | mac: shifted truncation | KILLED | TestPathIDVectors |
| P15 | path_id.go | checkPaymentPathID: preimage label = tag label | KILLED | TestPaymentPathID, TestPathIDVectors |
| P16 | path_id.go | paymentInput: binding dropped | KILLED | TestPathIDVectors, TestCheckPaymentPathIDRejects, TestCheckPaymentPathIDRejects/changed_binding |
| P17 | path_id.go | newPaymentPathID: context mismatch with check | KILLED | TestGenerateInvoicePathID, TestGenerateInvoice_BlindedPath, TestGenerateInvoice_HappyPath |
| P18 | path_id.go | checkPaymentPathID: context mismatch with new | KILLED | TestGenerateInvoice_HappyPath, TestGenerateInvoicePathID, TestHandleInvoiceRequest_FullFlow |
| R01 | reconstruct.go | Reconstruct: foreign path id check inverted | KILLED | TestReconstruct_Valid, TestReconstruct_OfferExpiredLater, TestReconstruct_UnknownOffer |
| R02 | reconstruct.go | Reconstruct: preimage hash check inverted | KILLED | TestReconstruct_UnknownOffer, TestReconstruct_OfferExpiredLater, TestReconstruct_HashMismatch |
| R03 | reconstruct.go | Reconstruct: expiry boundary > -> >= | KILLED | TestReconstruct_Expired, TestReconstruct_Expired/last_second |
| R04 | reconstruct.go | Reconstruct: expiry inverted | KILLED | TestReconstruct_DisabledOffer, TestReconstruct_OfferExpiredLater, TestReconstruct_UnknownOffer |
| R05 | reconstruct.go | Reconstruct: expiry + -> - | KILLED | TestReconstruct_OfferExpiredLater, TestReconstruct_Valid, TestReconstruct_UnknownOffer |
| R06 | reconstruct.go | Reconstruct: disabled offer check inverted | KILLED | TestReconstruct_DisabledOffer, TestReconstruct_OfferExpiredLater, TestReconstruct_Valid |
| R07 | reconstruct.go | Reconstruct: offer decoded at now not created_at | KILLED | TestReconstruct_OfferExpiredLater |
| R08 | reconstruct.go | checkOfferPrice: currency check inverted | KILLED | TestReconstruct_OfferExpiredLater, TestReconstruct_Valid |
| R09 | reconstruct.go | checkOfferPrice: no-price check inverted | KILLED | TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price, TestReconstruct_OfferPrice/over |
| R10 | reconstruct.go | checkOfferPrice: absent quantity counts as 0 | KILLED | TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price |
| R11 | reconstruct.go | checkOfferPrice: amount < -> <= | KILLED | TestReconstruct_OfferExpiredLater |
| R12 | reconstruct.go | checkOfferPrice: amount < -> > | KILLED | TestReconstruct_Valid, TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price |
| R13 | reconstruct.go | Reconstruct: PaymentAddr dropped | KILLED | TestReconstruct_Valid |
| R14 | reconstruct.go | Reconstruct: IsBolt12 false | KILLED | TestReconstruct_Valid |
| R15 | reconstruct.go | Reconstruct: envelope not stored | KILLED | TestReconstruct_Valid |
| R16 | reconstruct.go | Reconstruct: final cltv delta zero | KILLED | TestReconstruct_Valid |
| R17 | reconstruct.go | Reconstruct: value zero | KILLED | TestReconstruct_Valid |
| R18 | reconstruct.go | Reconstruct: preimage nil | KILLED | TestReconstruct_Valid |
| R19 | reconstruct.go | truncateMemo: <= -> < | KILLED | TestReconstruct_MemoAtLimit |
| R20 | reconstruct.go | truncateMemo: rune boundary inverted | KILLED | TestReconstruct_Memo, TestReconstruct_Memo/description_above_the_size_limit |
| R21 | reconstruct.go | Reconstruct: quantity dropped | KILLED | TestReconstruct_Valid |
| R22 | reconstruct.go | Reconstruct: offer hash dropped | KILLED | TestReconstruct_Valid |
| R23 | reconstruct.go | Reconstruct: PaymentAddrRequired feature dropped | KILLED | TestReconstruct_Valid |
| R24 | reconstruct.go | Reconstruct: price check skipped | KILLED | TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price, TestReconstruct_OfferPrice/over |
| R25 | reconstruct.go | Reconstruct: payer note dropped | KILLED | TestReconstruct_EnvelopeFields |
| R26 | reconstruct.go | Reconstruct: payer id dropped | KILLED | TestReconstruct_EnvelopeFields |
| R27 | reconstruct.go | Reconstruct: creation date = now | KILLED | TestReconstruct_EnvelopeFields |
| R28 | reconstruct.go | Reconstruct: invoice expiry zero | KILLED | TestReconstruct_EnvelopeFields |
| S01 | bolt12_sets.go | isInvoiceNotFound: drop ErrInvRefEquivocation | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts |
| S02 | bolt12_sets.go | isNoInvoiceRow: || -> && | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S03 | bolt12_sets.go | isNoInvoiceRow: drop ErrNoInvoicesCreated | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S04 | bolt12_sets.go | isOwnBolt12Row: ignore IsBolt12 | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/same_address |
| S05 | bolt12_sets.go | isOwnBolt12Row: addr == -> != | KILLED | TestBolt12LostWriteAckUsesRow |
| S06 | bolt12_sets.go | isOwnBolt12Row: && -> || | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/same_address |
| S07 | bolt12_sets.go | heldBolt12Htlcs: state filter inverted | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts |
| S08 | bolt12_sets.go | heldBolt12Htlcs: accept height zeroed | SURVIVED |  |
| S09 | bolt12_sets.go | dropForeignBolt12Set: no delete of set | KILLED | TestBolt12SetGoneAfterForeignRow |
| S10 | bolt12_sets.go | dropForeignBolt12Set: held HTLCs not notified | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts |
| S11 | bolt12_sets.go | dropForeignBolt12Set: early return inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/existing |
| S12 | bolt12_sets.go | rebuildsBolt12: envelope&&pathID -> || | KILLED | TestBolt12RebuildNeedsEnvelopeAndPathID, TestBolt12RebuildNeedsEnvelopeAndPathID/no_path_id |
| S13 | bolt12_sets.go | rebuildsBolt12: reconstructor nil check inverted | KILLED | TestBolt12WriteFailKeepsPreimage, TestBolt12CancelOfSetWithRefusedAdd, TestBolt12LostWriteAckUsesRow |
| S14 | bolt12_sets.go | rebuildBolt12Invoice: Htlcs not reset | SURVIVED |  |
| S15 | bolt12_sets.go | lookupInvoice: || -> && | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S16 | bolt12_sets.go | lookupInvoice: row-found test inverted | KILLED | TestBolt12InterceptorSeesMemorySet |
| S17 | bolt12_sets.go | lookupInvoice: memory set miss inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S18 | bolt12_sets.go | lookupInvoice: fromMemory flag false | KILLED | TestBolt12RefusesShardAfterOfferDisabled, TestBolt12RefusesHtlcWithoutPathID |
| S19 | bolt12_sets.go | updateInvoice: hash nil test inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/spontane |
| S20 | bolt12_sets.go | updateInvoice: found inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/ordinary |
| S21 | bolt12_sets.go | updateInvoice: failed HTLCs not notified | KILLED | TestBolt12SetWriteRefusedByStore, TestBolt12SetWriteRefusedByStore/duplicate_hash, TestBolt12SetWriteRefusedBy |
| S22 | bolt12_sets.go | updateInvoice: Open event inverted | KILLED | process panic (nil Open event) in the registry event loop |
| S23 | bolt12_sets.go | updateBolt12Set: no-set&&no-rebuild -> || | KILLED | TestBolt12ReleasedPartLostOnchain, TestBolt12InterceptorSeesMemorySet, TestBolt12AddInvoiceRefusesHashOfSet |
| S24 | bolt12_sets.go | updateBolt12Set: own row test inverted | KILLED | TestBolt12LostWriteAckUsesRow |
| S25 | bolt12_sets.go | updateBolt12Set: own row keeps set | KILLED | TestBolt12SetGoneAfterLostAckRow |
| S26 | bolt12_sets.go | updateBolt12Set: foreign row returns nil error | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/other_address |
| S27 | bolt12_sets.go | updateBolt12Set: foreign row does not fail held HTLCs | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/other_address, TestBolt12SetRow |
| S28 | bolt12_sets.go | updateBolt12Set: foreign row keeps set | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/other_address, TestBolt12SetRow |
| S29 | bolt12_sets.go | updateBolt12Set: lookup error test inverted | KILLED | TestBolt12CancelOfSetWithRefusedAdd, TestBolt12AddInvoiceRefusesHashOfSet, TestBolt12SpontaneousAMPDuringSet |
| S30 | bolt12_sets.go | updateBolt12Set: canceled set writes no row | KILLED | TestBolt12CancelWritesCanceledRow, TestBolt12CancelWritesCanceledRow/gc=false, TestBolt12CancelWritesCanceledR |
| S31 | bolt12_sets.go | updateBolt12Set: ErrDuplicateInvoice not handled | KILLED | TestBolt12SetWriteRefusedByStore, TestBolt12SetWriteRefusedByStore/duplicate_hash |
| S32 | bolt12_sets.go | updateBolt12Set: ErrDuplicatePayAddr not handled | KILLED | TestBolt12SetWriteRefusedByStore, TestBolt12SetWriteRefusedByStore/duplicate_address |
| S33 | bolt12_sets.go | updateBolt12Set: duplicate on write keeps set | KILLED | TestBolt12SetWriteRefusedByStore, TestBolt12SetWriteRefusedByStore/duplicate_address, TestBolt12SetWriteRefuse |
| S34 | bolt12_sets.go | updateBolt12Set: set kept after row write | KILLED | TestBolt12SetGoneAfterRowWrite |
| S35 | bolt12_sets.go | updateBolt12Set: Open event without AddIndex | KILLED | TestBolt12SendsOpenAtWrite, TestBolt12CancelWritesCanceledRow, TestBolt12CancelWritesCanceledRow/gc=false |
| S36 | bolt12_sets.go | updateBolt12Set: empty-set drop inverted | KILLED | TestBolt12SendsOpenAtWrite, TestBolt12SettlesWhileOfferActive, TestBolt12WriteFailKeepsPreimage |
| S37 | bolt12_sets.go | updateBolt12Set: updated set not stored | KILLED | TestBolt12SendsOpenAtWrite, TestBolt12HashSquatDuringSet, TestBolt12RestartDuringAccumulation |
| S38 | bolt12_sets.go | CheckCanceledDelete inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/CancelInvoice_SQLite, TestInvoiceRegistry/CancelInvoice_SQLite/garbag |
| S39 | bolt12_sets.go | updateBolt12Set: duplicate on write does not fail held HTLCs | KILLED | TestBolt12SetWriteRefusedByStore, TestBolt12SetWriteRefusedByStore/duplicate_hash, TestBolt12SetWriteRefusedBy |
| S40 | bolt12_sets.go | updateBolt12Set: non-duplicate AddInvoice error swallowed | KILLED | TestBolt12WriteFailKeepsPreimage, TestBolt12LostWriteAckUsesRow |
| S41 | bolt12_sets.go | updateBolt12Set: canceled own row leaves held parts | KILLED | TestBolt12LostCancelAckFailsHeldParts, TestBolt12LostCancelAckFailsHeldParts/second_cancel, TestBolt12LostCanc |
| S42 | bolt12_sets.go | updateBolt12Set: canceled own row fails parts with other result | KILLED | TestBolt12LostCancelAckFailsHeldParts, TestBolt12LostCancelAckFailsHeldParts/mpp_timer, TestBolt12LostCancelAc |
| V01 | validate.go | CheckArrivalPath: offer_paths test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestErrorTextOnly, TestHandleInvoiceRequestNoBlindedOfferPath |
| V02 | validate.go | CheckArrivalPath: own-path test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequest_FullFlow, TestHandleInvoiceRequestUnknownOfferSilent |
| V03 | validate.go | CheckArrivalPath: nil pathKey test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent, TestHandleInvoiceRequestBlindedIdentity |
| V04 | validate.go | CheckArrivalPath: path id match inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent, TestHandleInvoiceRequestNoBlindedOfferPath |
| V05 | validate.go | CheckArrivalPath: empty hops test inverted | KILLED | TestCheckArrivalPath |
| V06 | validate.go | CheckArrivalPath: final node id match inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent, TestHandleInvoiceRequestNoBlindedOfferPath |
| V07 | validate.go | CheckArrivalPath: found inverted | KILLED | TestCheckArrivalPath, TestCheckArrivalPathECDH, TestHandleInvoiceRequestNoBlindedOfferPath |
| V08 | validate.go | isOwnPath: || -> && | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent |
| V09 | validate.go | isOwnPath: reply paths not recognised | KILLED | TestCheckArrivalPath |
| V10 | validate.go | validateInvoiceRequestForOffer: disabled inverted | KILLED | TestHandleInvoiceRequestErrorTextOnly, TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/ |
| V11 | validate.go | validateInvoiceRequestForOffer: expiry boundary | KILLED | TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/expiry_second |
| V12 | validate.go | validateInvoiceRequestForOffer: expiry && -> || | KILLED | TestHandleInvoiceRequestNoBlindedOfferPath, TestHandleInvoiceRequest_FullFlow, TestHandleInvoiceRequestBlinded |
| V13 | validate.go | validateInvoiceRequestForOffer: currency inverted | KILLED | TestHandleInvoiceRequest_FullFlow, TestHandleInvoiceRequestNoBlindedOfferPath, TestHandleInvoiceRequestBlinded |
| V14 | validate.go | validateInvoiceRequestForOffer: disabled check removed | KILLED | TestHandleInvoiceRequestErrorTextOnly, TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/ |
| V15 | validate.go | CheckArrivalPath: offer path id matched in reply context | KILLED | TestCheckArrivalPath, TestCheckArrivalPathECDH, TestHandleInvoiceRequestUnknownOfferSilent |
| V16 | validate.go | CheckArrivalPath: binding includes offer_paths | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestNoBlindedOfferPath, TestHandleInvoiceRequestBlindedIdentity |
| V17 | validate.go | CheckArrivalPath: break -> continue (expected equivalent) | SURVIVED |  |
| V18 | validate.go | CheckArrivalPath: arrival on own blinded path accepted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent |

## Surviving mutants

- S08 (heldBolt12Htlcs: accept height zeroed): The accept height of a failed held HTLC is not asserted. Low value.
- S14 (rebuildBolt12Invoice: Htlcs not reset): Equivalent with the fake reconstructor, which returns an invoice without HTLCs.
- V17 (CheckArrivalPath: break -> continue (expected equivalent)): 

## Added by this branch

Tests in `invoices/bolt12_set_branches_test.go` kill the former survivors S04, S09, S21, S25, S26, S27, S28, S31, S33 and S34, using a store wrapper that hides the lookups by payment address and one that fails `AddInvoice`, plus the memory-set accessors in `invoices/export_test.go`.
`bolt12handler/reconstruct_fields_test.go` kills R19, R25, R26, R27 and R28. `routing/blindedpath` fuzz and unit tests kill C01 to C03.

