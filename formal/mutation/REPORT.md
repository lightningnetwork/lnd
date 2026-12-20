# Mutation run: BOLT 12 registry, handler and blinded path guards

Base: #11857 (`1fa6033ad`), the parent of the first commit of this series:
the BOLT 12 registry fixes (#11848), their tests (#11853), the timer and
hodl subscription fixes of #11870, the receive key
(#11854), the set state machine in `invoices/bolt12fsm` and its actor
(#11855) and the AMP row key (#11857). The Go replays of the P table
(`invoices/pmodel_bolt12sets_test.go`) and of the Lean vectors are added by
this series and run with every mutant of their packages.

`mutants.py` defines each mutant as an exact text replacement in one
production file. `run.py` applies one mutant at a time, runs
`go test -count=1 -failfast` on the mutated file's package with
`-skip 'TestMigrate|TestMigration|TestInvoices$|.*/[Pp]ostgres'`, and writes
the file back. A mutant of `invoices/bolt12fsm` also runs the tests of
`invoices/bolt12fsm/fsmworld` and `invoices`, which drive the states through
the simulation world and the registry. The skipped tests need a docker
daemon (Postgres) and are not part of the verdict.

Mutants: 117. Killed: 115. Survived: 2. Not viable: 0. Not found: 0.

The mutants of `invoices/invoiceregistry.go` and `invoices/bolt12_sets.go`
ran on this base. The others ran on the base before its last change, to
the hodl subscription of a replayed HTLC in those two files, which they
do not mutate; the verdicts of the 22 mutants that ran on both are the
same.

| id | file | mutant | result | first failing tests |
|---|---|---|---|---|
| A01 | invoiceregistry.go | AddInvoice: set check inverted | KILLED | TestBolt12RegistrySwarm, TestBolt12CancelOfSetWithRefusedAdd, TestBolt12MppTimeoutFreesSet |
| A02 | invoiceregistry.go | AddInvoice: set refusal returns nil | KILLED | TestBolt12CancelOfSetWithRefusedAdd, TestBolt12AddInvoiceRefusesHashOfSet, TestPModelBolt12SetsRegistryTable |
| A03 | invoiceregistry.go | AddInvoice: set lookup removed | KILLED | TestBolt12RegistrySwarm, TestBolt12CancelOfSetWithRefusedAdd, TestBolt12AddInvoiceRefusesHashOfSet |
| A04 | states.go | AddInvoice state: a held set does not refuse the add | KILLED | TestStatesTable, TestStatesTable/add_under_the_hash_of_a_memory_set_is_refused, TestCoreVolume |
| C01 | blinded_path.go | calcBlindedPathPolicies: total overflow check removed | KILLED | TestCalcBlindedPathPoliciesCLTVOverflow, TestCalcBlindedPathPoliciesCLTVOverflow/final_delta_pushes_over, TestCalcBlindedPathPoliciesCLTVOverflow/relay_deltas_wrap |
| C02 | blinded_path.go | calcBlindedPathPolicies: total boundary > -> >= | KILLED | TestCalcBlindedPathPoliciesCLTVOverflow, TestCalcBlindedPathPoliciesCLTVOverflow/fits_exactly, TestBlindedPathLeanVectors |
| C03 | blinded_path.go | calcBlindedPathPolicies: final delta check removed | KILLED | TestCalcBlindedPathPoliciesCLTVOverflow, TestCalcBlindedPathPoliciesCLTVOverflow/final_delta_far_too_large, TestCalcBlindedPathPoliciesCLTVOverflow/final_delta_alone_too_large |
| H01 | invoiceregistry.go | hasSpontaneousAMPCollision: memory set check removed | KILLED | TestBolt12SpontaneousAMPDuringSet, TestBolt12CoreDifferential |
| H02 | states.go | SpontaneousInvoice state: a held set does not refuse the AMP HTLC | KILLED | TestStatesTable, TestStatesTable/spontaneous_under_a_memory_set_fails, TestCoreVolume |
| H03 | invoiceregistry.go | hasSpontaneousAMPCollision: hash row check removed | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/spontaneous_AMP_index_collisions_fail_the_HTLC |
| H04 | update.go | invoiceHash: spontaneous AMP invoice stored under the HTLC hash | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/AMPRowKeyExpiry_SQLite, TestInvoiceRegistry/AMPRowKeyExpiry_KV |
| P01 | path_id.go | isOurs: zero key not refused | KILLED | TestZeroPathIDKey |
| P02 | path_id.go | isOurs: length check dropped | KILLED | TestCheckArrivalPath |
| P03 | path_id.go | isOurs: tag compare inverted | KILLED | TestPathIDKeyRingOfferAndReply, TestPathIDContexts, TestPathIDIsOurs |
| P04 | path_id.go | matches: zero key not refused | KILLED | TestZeroPathIDKey |
| P05 | path_id.go | matches: compare removed | KILLED | TestCheckArrivalPath, TestCheckArrivalPathECDH, TestPathIDContexts |
| P06 | path_id.go | newPaymentPathID: zero key allowed | KILLED | TestZeroPathIDKey, TestNewPathIDKeyRing |
| P07 | path_id.go | checkPaymentPathID: zero key not refused | KILLED | TestZeroPathIDKey |
| P08 | path_id.go | checkPaymentPathID: length check dropped | KILLED | TestCheckPaymentPathIDRejects, TestCheckPaymentPathIDRejects/none |
| P09 | path_id.go | checkPaymentPathID: tag compare inverted | KILLED | TestReconstruct_HeightBinding, TestPaymentPathIDUnique, TestPaymentPathID |
| P10 | path_id.go | New: tag label n instead of t | KILLED | TestCheckArrivalPath, TestPathIDKeyRingOfferAndReply, TestPathIDContexts |
| P11 | path_id.go | New: nonce label t instead of n | KILLED | TestPathIDVectors, TestDerivePathIDKeyRing |
| P12 | path_id.go | sum: context length prefix dropped | KILLED | TestPathIDContextLengthPrefix, TestPathIDVectors, TestDerivePathIDKeyRing |
| P13 | path_id.go | sum: context not in MAC | KILLED | TestPathIDVectors, TestPathIDContexts, TestDerivePathIDKeyRing |
| P14 | path_id.go | mac: shifted truncation | KILLED | TestPathIDVectors, TestDerivePathIDKeyRing |
| P15 | path_id.go | checkPaymentPathID: preimage label = tag label | KILLED | TestPaymentPathID, TestPathIDVectors |
| P16 | path_id.go | paymentInput: binding dropped | KILLED | TestPathIDVectors, TestReconstruct_HeightBinding, TestPathIDKeyRingPayment |
| P17 | path_id.go | newPaymentPathID: context mismatch with check | KILLED | TestReconstruct_HashMismatch, TestReconstruct_NoOffer, TestReconstruct_UnknownOffer |
| P18 | path_id.go | checkPaymentPathID: context mismatch with new | KILLED | TestPaymentPathIDUnique, TestReconstruct_HeightBinding, TestReconstruct_HeightUnknown |
| R01 | reconstruct.go | Reconstruct: foreign path id check inverted | KILLED | TestReconstruct_HeightBinding, TestReconstruct_HeightAndClock, TestReconstruct_OfferExpiredLater |
| R02 | reconstruct.go | Reconstruct: preimage hash check inverted | KILLED | TestReconstruct_HeightUnknown, TestReconstruct_HeightAndClock, TestReconstruct_Valid |
| R03 | reconstruct.go | Reconstruct: expiry boundary > -> >= | KILLED | TestReconstruct_Expired, TestReconstruct_Expired/last_second |
| R04 | reconstruct.go | Reconstruct: expiry inverted | KILLED | TestReconstruct_HeightUnknown, TestReconstruct_HeightAndClock, TestReconstruct_OfferExpiredLater |
| R05 | reconstruct.go | Reconstruct: expiry + -> - | KILLED | TestReconstruct_HeightUnknown, TestReconstruct_OfferExpiredLater, TestReconstruct_MemoAtLimit |
| R06 | reconstruct.go | Reconstruct: disabled offer check inverted | KILLED | TestReconstruct_OfferExpiredLater, TestReconstruct_HeightUnknown, TestReconstruct_Valid |
| R07 | reconstruct.go | Reconstruct: offer decoded at now not created_at | KILLED | TestReconstruct_OfferExpiredLater |
| R08 | reconstruct.go | checkOfferPrice: currency check inverted | KILLED | TestBolt12HandlerLeanVectors, TestReconstruct_OfferExpiredLater, TestReconstructLegacyEnvelope |
| R09 | reconstruct.go | checkOfferPrice: no-price check inverted | KILLED | TestBolt12HandlerLeanVectors, TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price |
| R10 | reconstruct.go | checkOfferPrice: absent quantity counts as 0 | KILLED | TestBolt12HandlerLeanVectors |
| R11 | reconstruct.go | checkOfferPrice: amount < -> <= | KILLED | TestReconstruct_MemoAtLimit, TestReconstruct_HeightUnknown, TestReconstruct_OfferExpiredLater |
| R12 | reconstruct.go | checkOfferPrice: amount < -> > | KILLED | TestReconstruct_Valid, TestBolt12HandlerLeanVectors, TestReconstruct_OfferPrice |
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
| R24 | reconstruct.go | Reconstruct: price check skipped | KILLED | TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price, TestReconstruct_OfferPrice/overflowing_quantity |
| R25 | reconstruct.go | Reconstruct: payer note dropped | KILLED | TestReconstruct_EnvelopeFields |
| R26 | reconstruct.go | Reconstruct: payer id dropped | KILLED | TestReconstruct_EnvelopeFields |
| R27 | reconstruct.go | Reconstruct: creation date = now | KILLED | TestReconstruct_EnvelopeFields |
| R28 | reconstruct.go | Reconstruct: invoice expiry zero | KILLED | TestReconstruct_EnvelopeFields |
| S01 | bolt12_sets.go | isInvoiceNotFound: drop ErrInvRefEquivocation | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts, TestBolt12CoreDifferential, TestPModelBolt12SetsRegistryTable |
| S02 | bolt12_sets.go | isNoInvoiceRow: \|\| -> && | KILLED | TestBolt12RegistrySwarm, TestBolt12CancelOfSetWithRefusedAdd, TestBolt12MppTimeoutFreesSet |
| S03 | bolt12_sets.go | isNoInvoiceRow: drop ErrNoInvoicesCreated | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected_keysend_is_not_persisted |
| S04 | bolt12_sets.go | isOwnBolt12Row: ignore IsBolt12 | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/same_address |
| S05 | bolt12_sets.go | isOwnBolt12Row: addr == -> != | KILLED | TestBolt12RegistrySwarm, TestBolt12LostWriteAckUsesRow, TestBolt12CoreDifferential |
| S06 | bolt12_sets.go | isOwnBolt12Row: && -> \|\| | KILLED | TestBolt12SetRowOfOtherInvoiceInUpdate, TestBolt12SetRowOfOtherInvoiceInUpdate/same_address |
| S07 | states.go | failHeld (was heldBolt12Htlcs): state filter inverted | KILLED | TestStatesTable, TestStatesTable/duplicate_cancel_write_reports_the_foreign_row, TestStatesTable/duplicate_write_drops_the_set |
| S08 | bolt12_set_actor.go | notifyBolt12Fails (was heldBolt12Htlcs): accept height zeroed | KILLED | TestBolt12SetHeldFailsCarryAcceptHeight, TestBolt12SetHeldFailsCarryAcceptHeight/write_refused, TestBolt12SetHeldFailsCarryAcceptHeight/row_of_other_invoice_in_update |
| S09 | states.go | foreignOnArrival (was dropForeignBolt12Set): set kept | KILLED | TestStatesTable, TestStatesTable/arrival_under_a_foreign_row_drops_the_set, TestCoreVolume |
| S10 | bolt12_set_actor.go | dropForeignBolt12Set: held HTLCs not notified | KILLED | TestBolt12CoreDifferential, TestBolt12ForeignRowDuringSetFailsHeldParts, TestBolt12SetHeldFailsCarryAcceptHeight |
| S11 | bolt12_set_actor.go | dropForeignBolt12Set: early return inverted | KILLED | TestBolt12CoreDifferential, TestBolt12ForeignRowDuringSetFailsHeldParts, TestBolt12SetHeldFailsCarryAcceptHeight |
| S12 | bolt12_sets.go | rebuildsBolt12: envelope&&pathID -> \|\| | KILLED | TestBolt12RebuildNeedsEnvelopeAndPathID, TestBolt12RebuildNeedsEnvelopeAndPathID/no_envelope, TestBolt12RebuildNeedsEnvelopeAndPathID/no_path_id |
| S13 | bolt12_sets.go | rebuildsBolt12: reconstructor nil check inverted | KILLED | TestBolt12InterceptorSeesMemorySet, TestBolt12WriteFailKeepsPreimage, TestBolt12ReleasedPartLostOnchain |
| S14 | bolt12_sets.go | rebuildBolt12Invoice: Htlcs not reset | SURVIVED |  |
| S15 | bolt12_sets.go | lookupInvoice: \|\| -> && | KILLED | TestBolt12RegistrySwarm, TestBolt12SpontaneousAMPSingleHtlc |
| S16 | bolt12_sets.go | lookupInvoice: row-found test inverted | KILLED | TestBolt12InterceptorSeesMemorySet, TestBolt12CoreDifferential, TestBolt12ReplayCanceledBeforeSubscribe |
| S17 | bolt12_sets.go | lookupInvoice: memory set miss inverted | KILLED | TestBolt12RegistrySwarm |
| S18 | bolt12_sets.go | lookupInvoice: fromMemory flag false | KILLED | TestBolt12RefusesHtlcWithoutPathID, TestBolt12RefusesShardAfterOfferDisabled, TestBolt12CoreDifferential |
| S19 | bolt12_sets.go | updateInvoice: hash nil test inverted | KILLED | panic |
| S20 | bolt12_sets.go | updateInvoice: useRow (was found) inverted | KILLED | TestBolt12RegistrySwarm, TestBolt12FailedFirstShardLeavesNoRow, TestBolt12MppTimeoutFreesSet |
| S21 | bolt12_set_actor.go | notifyBolt12Fails (was updateInvoice): failed HTLCs not notified | KILLED | TestBolt12CoreDifferential, TestPModelBolt12SetsRegistryTable, TestPModelBolt12SetsRegistryTable/140_B12b_CancelLostAck_B12a |
| S22 | bolt12_sets.go | updateInvoice: Open event inverted | KILLED | panic |
| S23 | states.go | startUpdate (was updateBolt12Set): no-set&&no-rebuild -> \|\| | KILLED | TestStatesTable, TestStatesTable/cancel_of_a_memory_set_looks_up_its_row, TestStatesTable/timer_of_a_memory_set_looks_up_the_row_by_hash |
| S24 | bolt12_set_actor.go | lookupByHash (was updateBolt12Set): own row test inverted | KILLED | TestBolt12RegistrySwarm, TestBolt12LostWriteAckUsesRow, TestBolt12CoreDifferential |
| S25 | states.go | AwaitingRow (was updateBolt12Set): own row keeps set | KILLED | TestStatesTable, TestStatesTable/own_row_replaces_the_memory_set, TestStatesTable/own_released_row_leaves_the_held_HTLCs_to_replays |
| S26 | states.go | foreignOutcome (was updateBolt12Set): foreign row returns nil error | KILLED | TestStatesTable, TestStatesTable/duplicate_cancel_write_reports_the_foreign_row, TestStatesTable/foreign_row_drops_the_set_for_a_cancel |
| S27 | states.go | AwaitingRow (was updateBolt12Set): foreign row does not fail held HTLCs | KILLED | TestStatesTable, TestStatesTable/foreign_row_drops_the_set_for_a_cancel, TestStatesTable/foreign_row_drops_the_set_for_a_timer |
| S28 | states.go | AwaitingRow (was updateBolt12Set): foreign row keeps set | KILLED | TestStatesTable, TestStatesTable/foreign_row_drops_the_set_for_a_cancel, TestStatesTable/foreign_row_drops_the_set_for_a_timer |
| S29 | bolt12_set_actor.go | lookupByHash (was updateBolt12Set): lookup error test inverted | KILLED | TestBolt12RegistrySwarm, TestBolt12CancelSetFreesSet, TestBolt12CoreDifferentialCatches |
| S30 | states.go | AwaitingEvaluation (was updateBolt12Set): canceled set writes no row | KILLED | TestCanceledHandoverFailsHeld, TestCoreVolume |
| S31 | bolt12_set_actor.go | writeRow (was updateBolt12Set): ErrDuplicateInvoice not handled | KILLED | TestBolt12SetHeldFailsCarryAcceptHeight, TestBolt12SetHeldFailsCarryAcceptHeight/write_refused, TestBolt12CoreDifferential |
| S32 | bolt12_set_actor.go | writeRow (was updateBolt12Set): ErrDuplicatePayAddr not handled | KILLED | TestBolt12SetWriteRefusedByStore, TestBolt12SetWriteRefusedByStore/duplicate_address |
| S33 | states.go | AwaitingWrite (was updateBolt12Set): duplicate on write keeps set | KILLED | TestStatesTable, TestStatesTable/duplicate_cancel_write_reports_the_foreign_row, TestStatesTable/duplicate_write_drops_the_set |
| S34 | states.go | AwaitingWrite (was updateBolt12Set): set kept after row write | KILLED | TestStatesTable, TestStatesTable/written_canceled_row_fails_the_set, TestStatesTable/written_row_settles_the_whole_set |
| S35 | bolt12_set_actor.go | notifyOpen (was updateBolt12Set): Open event without AddIndex | KILLED | TestBolt12SendsOpenAtWrite, TestBolt12CancelWritesCanceledRow, TestBolt12CancelWritesCanceledRow/gc=false |
| S36 | states.go | AwaitingEvaluation (was updateBolt12Set): empty-set drop inverted | KILLED | TestRequestsEndIdle, TestStatesTotal, TestStatesTable |
| S37 | bolt12_set_actor.go | KeepSet executor (was updateBolt12Set): updated set not stored | KILLED | TestBolt12RegistrySwarm, TestBolt12CancelOfSetWithRefusedAdd, TestBolt12AddInvoiceRefusesHashOfSet |
| S38 | bolt12_sets.go | CheckCanceledDelete inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/CancelInvoice_KV, TestInvoiceRegistry/CancelInvoice_KV/garbage_collect |
| S39 | states.go | AwaitingWrite (was updateBolt12Set): duplicate on write does not fail held HTLCs | KILLED | TestStatesTable, TestStatesTable/duplicate_cancel_write_reports_the_foreign_row, TestStatesTable/duplicate_write_drops_the_set |
| S40 | bolt12_set_actor.go | writeRow (was updateBolt12Set): non-duplicate AddInvoice error swallowed | KILLED | TestBolt12RegistrySwarm, TestBolt12SetGoneAfterLostAckRow, TestBolt12SetWriteOtherErrorKeepsSet |
| S41 | states.go | AwaitingRow (was updateBolt12Set): canceled own row leaves held parts | KILLED | TestStatesTable, TestStatesTable/own_canceled_row_fails_the_held_HTLCs, TestCanceledHandoverFailsHeld |
| S42 | states.go | AwaitingRow (was updateBolt12Set): canceled own row fails parts with other result | KILLED | TestStatesTable, TestStatesTable/own_canceled_row_fails_the_held_HTLCs, TestCanceledHandoverFailsHeld |
| V01 | validate.go | CheckArrivalPath: offer_paths test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestKnownHeight, TestHandleInvoiceRequestHeightTimeout |
| V02 | validate.go | CheckArrivalPath: own-path test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestHeightTimeout, TestHandleInvoiceRequestKnownHeight |
| V03 | validate.go | CheckArrivalPath: nil pathKey test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestLegacyOffer, TestHandleInvoiceRequestNewOfferEpoch |
| V04 | validate.go | CheckArrivalPath: path id match inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestNewOfferEpoch, TestHandleInvoiceRequestNoBlindedOfferPath |
| V05 | validate.go | CheckArrivalPath: empty hops test inverted | KILLED | TestCheckArrivalPath |
| V06 | validate.go | CheckArrivalPath: final node id match inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestNewOfferEpoch, TestHandleInvoiceRequestLegacyOffer |
| V07 | validate.go | CheckArrivalPath: found inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestNewOfferEpoch, TestHandleInvoiceRequestLegacyOffer |
| V08 | validate.go | isOwnPath: \|\| -> && | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent |
| V09 | validate.go | isOwnPath: reply paths not recognised | KILLED | TestCheckArrivalPath |
| V10 | validate.go | validateInvoiceRequestForOffer: disabled inverted | KILLED | TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/valid, TestValidateInvoiceRequestForOffer/currency |
| V11 | validate.go | validateInvoiceRequestForOffer: expiry boundary | KILLED | TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/expiry_second |
| V12 | validate.go | validateInvoiceRequestForOffer: expiry && -> \|\| | KILLED | TestHandleInvoiceRequestLegacyOffer, TestHandleInvoiceRequestKnownHeight, TestHandleInvoiceRequestHeightTimeout |
| V13 | validate.go | validateInvoiceRequestForOffer: currency inverted | KILLED | TestHandleInvoiceRequestHeightTimeout, TestHandleInvoiceRequestNewOfferEpoch, TestHandleInvoiceRequestKnownHeight |
| V14 | validate.go | validateInvoiceRequestForOffer: disabled check removed | KILLED | TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/disabled, TestHandleInvoiceRequestErrorTextOnly |
| V15 | validate.go | CheckArrivalPath: offer path id matched in reply context | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestNewOfferEpoch, TestHandleInvoiceRequestLegacyOffer |
| V16 | validate.go | CheckArrivalPath: binding includes offer_paths | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestNewOfferEpoch, TestHandleInvoiceRequestLegacyOffer |
| V17 | validate.go | CheckArrivalPath: break -> continue (expected equivalent) | SURVIVED |  |
| V18 | validate.go | CheckArrivalPath: arrival on own blinded path accepted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent |

## Changes since the run at `2fe5dbe`

The previous run was against #11848 (`2fe5dbe`) and had 112 mutants, of
which 92 were killed; 17 more were killed only with four test files that
were sent separately and are now in the base (#11853). #11855 moved the set
logic of `bolt12_sets.go` into the states of `invoices/bolt12fsm` and the
set actor, so the mutants of that logic now target the place where each
rule lives; the description names the function that held it before as
"was ...":

- to `invoices/bolt12fsm/states.go`: S07, S09, S23, S25 to S28, S30, S33,
  S34, S36, S39, S41, S42;
- to `invoices/bolt12_set_actor.go`: S08, S10, S11, S21, S24, S29, S31,
  S32, S35, S37, S40;
- within `bolt12_sets.go`, to the new shape of `lookupInvoice` and
  `updateInvoice`: S17, S19, S20.

A01 and A03 target the registry's `AddInvoice` call of
`bolt12SetRefusesAdd`; A04 removes the refusal in the `AddInvoice` request
of the states. H01 to H04 are new: the memory set and hash row checks of
`hasSpontaneousAMPCollision`, the refusal in the `SpontaneousInvoice`
request of the states, and the `AMPRowKey` of a spontaneous AMP invoice
(#11857). V02 to V04, V07 to V09, V15 and V18 follow the new signature of
`CheckArrivalPath` (#11854). No mutant was dropped.

S08 survived the previous run of this list: no test asserted the accept
height of a failed held HTLC. `TestBolt12SetHeldFailsCarryAcceptHeight`
(#11853) does now and kills it.

## Surviving mutants

- S14 (`rebuildBolt12Invoice`: Htlcs not reset): equivalent with the test
  reconstructors, which return an invoice without HTLCs.
- V17 (`CheckArrivalPath`: break -> continue): expected equivalent; the loop
  only sets `found`.

S19 and S22 are killed by a panic in the `invoices` tests, not by an
assertion.
