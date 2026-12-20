package invoices

import "github.com/lightningnetwork/lnd/lntypes"

// CancelSingleHtlc runs the cancel of an HTLC timer for the tests.
func (i *InvoiceRegistry) CancelSingleHtlc(ref InvoiceRef, key CircuitKey,
	result FailResolutionResult) error {

	return i.cancelSingleHtlc(ref, key, result)
}

// HasBolt12Set returns whether the registry holds a BOLT 12 memory set for
// the hash, for the tests.
func (i *InvoiceRegistry) HasBolt12Set(hash lntypes.Hash) bool {
	snapshot, err := i.bolt12SetSnapshot(hash)

	return err == nil && snapshot != nil
}

// Bolt12SetCount returns the number of BOLT 12 memory sets for the tests. An
// actor that is retiring holds no set, so it is not counted.
func (i *InvoiceRegistry) Bolt12SetCount() int {
	i.bolt12SetsMtx.Lock()
	hashes := make([]lntypes.Hash, 0, len(i.bolt12Sets))
	for hash := range i.bolt12Sets {
		hashes = append(hashes, hash)
	}
	i.bolt12SetsMtx.Unlock()

	var count int
	for _, hash := range hashes {
		if i.HasBolt12Set(hash) {
			count++
		}
	}

	return count
}

// Bolt12SetActors returns the number of BOLT 12 set actors of the registry.
func (i *InvoiceRegistry) Bolt12SetActors() int {
	i.bolt12SetsMtx.Lock()
	defer i.bolt12SetsMtx.Unlock()

	return len(i.bolt12Sets)
}

// SetBeforeHodlSubscribe sets a hook that runs right before NotifyExitHopHtlc
// subscribes the caller to the resolution of a held HTLC. It must be set
// before the HTLC is sent to the registry.
func (i *InvoiceRegistry) SetBeforeHodlSubscribe(hook func(CircuitKey)) {
	i.beforeHodlSubscribe = hook
}

// NotifyHodlSubscribers sends a resolution to the subscribers of its HTLC, as
// the registry does after an update.
func (i *InvoiceRegistry) NotifyHodlSubscribers(res HtlcResolution) {
	i.notifyHodlSubscribers(res)
}
