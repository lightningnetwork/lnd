# Mutation run: BOLT 12 registry and handler guards

One mutant at a time, applied to the production file, reverted with `git checkout` afterwards.
Tests: `go test -count=1 -failfast ./invoices/` for `invoices/bolt12_sets.go` mutants and
`go test ./bolt12handler/` for handler mutants, both with
`-skip 'TestMigrate|TestMigration|TestInvoices$|.*/[Pp]ostgres'` (no docker on the host, so the
Postgres-backed tests and the `TestInvoices` store suite are not part of the verdict).

Kill = first failing test. 46 mutants were run out of 104 defined (the rest were not run for time).

| id | file | mutant | result | first failing tests |
|---|---|---|---|---|
| P01 | path_id.go | isOurs: zero key not refused | KILLED | TestZeroPathIDKey |
| P02 | path_id.go | isOurs: length check dropped | KILLED | TestCheckArrivalPath |
| P03 | path_id.go | isOurs: tag compare inverted | KILLED | TestPathIDContexts, TestPathIDIsOurs, TestPathIDIsOurs/ours |
| P09 | path_id.go | checkPaymentPathID: tag compare inverted | KILLED | TestReconstruct_OfferExpiredLater, TestReconstruct_UnknownOffer, TestReconstruct_HashMismatch |
| P10 | path_id.go | New: tag label n instead of t | KILLED | TestCheckArrivalPath, TestPathIDVectors, TestPathIDContexts |
| P13 | path_id.go | sum: context not in MAC | KILLED | TestPathIDVectors, TestPathIDContexts |
| P16 | path_id.go | paymentInput: binding dropped | KILLED | TestPathIDVectors, TestCheckPaymentPathIDRejects, TestCheckPaymentPathIDRejects/changed_binding |
| R01 | reconstruct.go | Reconstruct: foreign path id check inverted | KILLED | TestReconstruct_Valid, TestReconstruct_OfferExpiredLater, TestReconstruct_UnknownOffer |
| R02 | reconstruct.go | Reconstruct: preimage hash check inverted | KILLED | TestReconstruct_UnknownOffer, TestReconstruct_OfferExpiredLater, TestReconstruct_HashMismatch |
| R03 | reconstruct.go | Reconstruct: expiry boundary > -> >= | KILLED | TestReconstruct_Expired, TestReconstruct_Expired/last_second |
| R06 | reconstruct.go | Reconstruct: disabled offer check inverted | KILLED | TestReconstruct_DisabledOffer, TestReconstruct_OfferExpiredLater, TestReconstruct_Valid |
| R07 | reconstruct.go | Reconstruct: offer decoded at now not created_at | KILLED | TestReconstruct_OfferExpiredLater |
| R11 | reconstruct.go | checkOfferPrice: amount < -> <= | KILLED | TestReconstruct_OfferExpiredLater |
| R13 | reconstruct.go | Reconstruct: PaymentAddr dropped | KILLED | TestReconstruct_Valid |
| R24 | reconstruct.go | Reconstruct: price check skipped | KILLED | TestReconstruct_OfferPrice, TestReconstruct_OfferPrice/amount_below_the_price, TestReconstruct_OfferPrice/over |
| S01 | bolt12_sets.go | isInvoiceNotFound: drop ErrInvRefEquivocation | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts |
| S03 | bolt12_sets.go | isNoInvoiceRow: drop ErrNoInvoicesCreated | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S04 | bolt12_sets.go | isOwnBolt12Row: ignore IsBolt12 | SURVIVED |  |
| S05 | bolt12_sets.go | isOwnBolt12Row: addr == -> != | KILLED | TestBolt12LostWriteAckUsesRow |
| S07 | bolt12_sets.go | heldBolt12Htlcs: state filter inverted | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts |
| S09 | bolt12_sets.go | dropForeignBolt12Set: no delete of set | SURVIVED |  |
| S10 | bolt12_sets.go | dropForeignBolt12Set: held HTLCs not notified | KILLED | TestBolt12ForeignRowDuringSetFailsHeldParts |
| S11 | bolt12_sets.go | dropForeignBolt12Set: early return inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/existing |
| S15 | bolt12_sets.go | lookupInvoice: || -> && | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S17 | bolt12_sets.go | lookupInvoice: memory set miss inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/rejected |
| S20 | bolt12_sets.go | updateInvoice: found inverted | KILLED | TestInvoiceRegistry, TestInvoiceRegistry/ProcessingErrors_KV, TestInvoiceRegistry/ProcessingErrors_KV/ordinary |
| S21 | bolt12_sets.go | updateInvoice: failed HTLCs not notified | SURVIVED |  |
| S24 | bolt12_sets.go | updateBolt12Set: own row test inverted | KILLED | TestBolt12LostWriteAckUsesRow |
| S25 | bolt12_sets.go | updateBolt12Set: own row keeps set | SURVIVED |  |
| S26 | bolt12_sets.go | updateBolt12Set: foreign row returns nil error | SURVIVED |  |
| S27 | bolt12_sets.go | updateBolt12Set: foreign row does not fail held HTLCs | SURVIVED |  |
| S28 | bolt12_sets.go | updateBolt12Set: foreign row keeps set | SURVIVED |  |
| S30 | bolt12_sets.go | updateBolt12Set: canceled set writes no row | KILLED | TestBolt12CancelWritesCanceledRow, TestBolt12CancelWritesCanceledRow/gc=false, TestBolt12CancelWritesCanceledR |
| S31 | bolt12_sets.go | updateBolt12Set: ErrDuplicateInvoice not handled | SURVIVED |  |
| S33 | bolt12_sets.go | updateBolt12Set: duplicate on write keeps set | SURVIVED |  |
| S34 | bolt12_sets.go | updateBolt12Set: set kept after row write | SURVIVED |  |
| S36 | bolt12_sets.go | updateBolt12Set: empty-set drop inverted | KILLED | TestBolt12SendsOpenAtWrite, TestBolt12SettlesWhileOfferActive, TestBolt12WriteFailKeepsPreimage |
| S37 | bolt12_sets.go | updateBolt12Set: updated set not stored | KILLED | TestBolt12SendsOpenAtWrite, TestBolt12HashDuringSet, TestBolt12RestartDuringAccumulation |
| S40 | bolt12_sets.go | updateBolt12Set: non-duplicate AddInvoice error swallowed | KILLED | TestBolt12WriteFailKeepsPreimage, TestBolt12LostWriteAckUsesRow |
| V02 | validate.go | CheckArrivalPath: own-path test inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequest_FullFlow, TestHandleInvoiceRequestUnknownOfferSilent |
| V04 | validate.go | CheckArrivalPath: path id match inverted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent, TestHandleInvoiceRequestNoBlindedOfferPath |
| V07 | validate.go | CheckArrivalPath: found inverted | KILLED | TestCheckArrivalPath, TestCheckArrivalPathECDH, TestHandleInvoiceRequestNoBlindedOfferPath |
| V09 | validate.go | isOwnPath: reply paths not recognised | KILLED | TestCheckArrivalPath |
| V10 | validate.go | validateInvoiceRequestForOffer: disabled inverted | KILLED | TestHandleInvoiceRequestErrorTextOnly, TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/ |
| V11 | validate.go | validateInvoiceRequestForOffer: expiry boundary | KILLED | TestValidateInvoiceRequestForOffer, TestValidateInvoiceRequestForOffer/expiry_second |
| V17 | validate.go | CheckArrivalPath: break -> continue (expected equivalent) | SURVIVED |  |
| V18 | validate.go | CheckArrivalPath: arrival on own blinded path accepted | KILLED | TestCheckArrivalPath, TestHandleInvoiceRequestUnknownOfferSilent |

Killed 36, survived 11, efficacy 77%.

## Surviving mutants (test gaps)

- S09, S25, S28, S33, S34: removal of `delete(i.bolt12Sets, hash)` in the various `updateBolt12Set` / `dropForeignBolt12Set` branches. No test checks that the memory set is gone afterwards.
- S26, S27, S31: the branch of `updateBolt12Set` taken when a row of a different invoice appears under the hash after the set exists (return value, failed-HTLC list, ErrDuplicateInvoice handling) is not asserted by a test.
- S21: the `update.failed` notification loop in `updateInvoice` is not asserted.
- S04: `isOwnBolt12Row` ignoring `IsBolt12` is not distinguished by a test.
- V17: `break` to `continue` in the path scan is behaviour-preserving (equivalent mutant).
