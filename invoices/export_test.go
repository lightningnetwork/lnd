package invoices

// CancelSingleHtlc runs the cancel of an HTLC timer for the tests.
func (i *InvoiceRegistry) CancelSingleHtlc(ref InvoiceRef, key CircuitKey,
	result FailResolutionResult) error {

	return i.cancelSingleHtlc(ref, key, result)
}
