package invoices_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/graph/db/models"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// memRow is an invoice in a memStore.
type memRow struct {
	hash    lntypes.Hash
	invoice *invpkg.Invoice
}

// memStore is an invoice store in memory, for simulations that need many short
// runs. It runs the same update logic as the real stores, and TestInvoices
// holds it to the same contract.
type memStore struct {
	mu    sync.Mutex
	clock clock.Clock

	byHash map[lntypes.Hash]*memRow
	byAddr map[[32]byte]*memRow
	bySet  map[invpkg.SetID]*memRow

	// reuse makes the store give out the add index of a deleted invoice
	// again if it was the last one. SQLite does this.
	reuse bool

	// addSeq and settleSeq are the last indexes that were given out.
	addSeq    uint64
	settleSeq uint64
}

var _ invpkg.InvoiceDB = (*memStore)(nil)

// newMemStore returns an empty store.
func newMemStore(clock clock.Clock) *memStore {
	return &memStore{
		clock:  clock,
		byHash: make(map[lntypes.Hash]*memRow),
		byAddr: make(map[[32]byte]*memRow),
		bySet:  make(map[invpkg.SetID]*memRow),
	}
}

// find returns the row of a reference.
func (m *memStore) find(ref invpkg.InvoiceRef) (*memRow, error) {
	if setID := ref.SetID(); setID != nil {
		if row, ok := m.bySet[*setID]; ok {
			return row, nil
		}

		return nil, invpkg.ErrInvoiceNotFound
	}

	var byHash, byAddr *memRow
	if hash := ref.PayHash(); hash != nil {
		byHash = m.byHash[*hash]
	}
	if addr := ref.PayAddr(); addr != nil && *addr != invpkg.BlankPayAddr {
		byAddr = m.byAddr[*addr]
	}

	switch {
	case byHash != nil && byAddr != nil && byHash != byAddr:
		return nil, invpkg.ErrInvRefEquivocation

	case byHash != nil:
		return byHash, nil

	case byAddr != nil && ref.PayHash() == nil:
		return byAddr, nil

	default:
		return nil, invpkg.ErrInvoiceNotFound
	}
}

// view returns a copy of an invoice with the AMP HTLCs of a set, or with all of
// them if the set is nil.
func view(invoice *invpkg.Invoice, setID *invpkg.SetID) *invpkg.Invoice {
	inv, err := invpkg.CopyInvoice(invoice)
	if err != nil {
		panic(err)
	}
	if setID == nil || !inv.IsAMP() {
		return inv
	}

	maps.DeleteFunc(inv.Htlcs, func(_ models.CircuitKey,
		htlc *invpkg.InvoiceHTLC) bool {

		return htlc.AMP == nil || htlc.AMP.Record.SetID() != *setID
	})

	return inv
}

// AddInvoice inserts an invoice.
func (m *memStore) AddInvoice(ctx context.Context, invoice *invpkg.Invoice,
	hash lntypes.Hash) (uint64, error) {

	if err := invpkg.ValidateInvoice(invoice, hash); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.byHash[hash]; ok {
		return 0, invpkg.ErrDuplicateInvoice
	}
	addr := invoice.Terms.PaymentAddr
	if _, ok := m.byAddr[addr]; ok && addr != invpkg.BlankPayAddr {
		return 0, invpkg.ErrDuplicatePayAddr
	}

	if m.reuse {
		m.addSeq = 0
		for _, row := range m.byHash {
			m.addSeq = max(m.addSeq, row.invoice.AddIndex)
		}
	}
	m.addSeq++
	invoice.AddIndex = m.addSeq
	row := &memRow{hash: hash, invoice: view(invoice, nil)}
	m.byHash[hash] = row
	if addr != invpkg.BlankPayAddr {
		m.byAddr[addr] = row
	}

	return m.addSeq, nil
}

// LookupInvoice returns an invoice.
func (m *memStore) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if err := ctx.Err(); err != nil {
		return invpkg.Invoice{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	row, err := m.find(ref)
	if err != nil {
		return invpkg.Invoice{}, err
	}

	var setID *invpkg.SetID
	switch ref.Modifier() {
	case invpkg.HtlcSetOnlyModifier:
		setID = (*invpkg.SetID)(ref.SetID())

	case invpkg.HtlcSetBlankModifier:
		setID = new(invpkg.SetID)
	}

	return *view(row.invoice, setID), nil
}

// fetch returns the invoices that match, by hash.
func (m *memStore) fetch(match func(*invpkg.Invoice) bool) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	rows := make(map[lntypes.Hash]invpkg.Invoice)
	for hash, row := range m.byHash {
		if match(row.invoice) {
			rows[hash] = *view(row.invoice, nil)
		}
	}

	return rows, nil
}

// FetchPendingInvoices returns the open and accepted invoices.
func (m *memStore) FetchPendingInvoices(context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	return m.fetch((*invpkg.Invoice).IsPending)
}

// FetchPendingSettleInvoices returns the invoices with an HTLC that waits for
// its final outcome.
func (m *memStore) FetchPendingSettleInvoices(context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	return m.fetch(func(inv *invpkg.Invoice) bool {
		for _, htlc := range inv.Htlcs {
			if htlc.State == invpkg.HtlcStatePendingSettle {
				return true
			}
		}

		return false
	})
}

// sorted returns the rows in add order.
func (m *memStore) sorted() []*memRow {
	return slices.SortedFunc(
		maps.Values(m.byHash), func(a, b *memRow) int {
			return int(a.invoice.AddIndex) - int(b.invoice.AddIndex)
		},
	)
}

// InvoicesAddedSince returns the invoices after an add index.
func (m *memStore) InvoicesAddedSince(_ context.Context,
	since uint64) ([]invpkg.Invoice, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	var invoices []invpkg.Invoice
	if since == 0 {
		return invoices, nil
	}
	for _, row := range m.sorted() {
		if row.invoice.AddIndex > since {
			invoices = append(invoices, *view(row.invoice, nil))
		}
	}

	return invoices, nil
}

// InvoicesSettledSince returns the invoices and AMP sets after a settle index.
func (m *memStore) InvoicesSettledSince(_ context.Context,
	since uint64) ([]invpkg.Invoice, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	if since == 0 {
		return nil, nil
	}

	settled := make(map[uint64]invpkg.Invoice)
	for _, row := range m.byHash {
		if index := row.invoice.SettleIndex; index > since {
			settled[index] = *view(row.invoice, nil)
		}
		for setID, state := range row.invoice.AMPState {
			if state.SettleIndex > since {
				inv := view(row.invoice, &setID)
				inv.SettleIndex = state.SettleIndex
				inv.SettleDate = state.SettleDate
				settled[state.SettleIndex] = *inv
			}
		}
	}

	var invoices []invpkg.Invoice
	for _, index := range slices.Sorted(maps.Keys(settled)) {
		invoices = append(invoices, settled[index])
	}

	return invoices, nil
}

// QueryInvoices returns the invoices of a page.
func (m *memStore) QueryInvoices(_ context.Context,
	q invpkg.InvoiceQuery) (invpkg.InvoiceSlice, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	resp := invpkg.InvoiceSlice{InvoiceQuery: q}
	rows := m.sorted()
	if q.Reversed {
		slices.Reverse(rows)
	}
	for _, row := range rows {
		inv := row.invoice
		created := inv.CreationDate.Unix()

		skip := !q.Reversed && inv.AddIndex <= q.IndexOffset ||
			q.Reversed && q.IndexOffset != 0 &&
				inv.AddIndex >= q.IndexOffset ||
			q.PendingOnly && !inv.IsPending() ||
			created < q.CreationDateStart ||
			q.CreationDateEnd != 0 && created > q.CreationDateEnd
		if skip {
			continue
		}
		if uint64(len(resp.Invoices)) >= q.NumMaxInvoices {
			break
		}
		resp.Invoices = append(resp.Invoices, *view(inv, nil))
	}
	if q.Reversed {
		slices.Reverse(resp.Invoices)
	}
	if n := len(resp.Invoices); n > 0 {
		resp.FirstIndexOffset = resp.Invoices[0].AddIndex
		resp.LastIndexOffset = resp.Invoices[n-1].AddIndex
	}

	return resp, nil
}

// UpdateInvoice runs an update on an invoice.
func (m *memStore) UpdateInvoice(ctx context.Context, ref invpkg.InvoiceRef,
	setID *invpkg.SetID, callback invpkg.InvoiceUpdateCallback) (
	*invpkg.Invoice, error) {

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	row, err := m.find(ref)
	if err != nil {
		return nil, err
	}

	inv := view(row.invoice, setID)
	u := &memUpdater{store: m, row: row, invoice: inv}
	inv, err = invpkg.UpdateInvoice(
		ref.PayHash(), inv, m.clock.Now(), callback, u,
	)
	if err != nil {
		return inv, err
	}

	// The update saw the HTLCs of one set. The others stay as they were.
	stored := view(inv, nil)
	for key, htlc := range row.invoice.Htlcs {
		if _, ok := stored.Htlcs[key]; !ok {
			stored.Htlcs[key] = htlc
		}
	}
	row.invoice = stored
	for _, setID := range u.sets {
		m.bySet[setID] = row
	}
	m.settleSeq = max(m.settleSeq, u.settleSeq)

	result := view(stored, setID)
	if setID != nil {
		maps.DeleteFunc(result.AMPState, func(id invpkg.SetID,
			_ invpkg.InvoiceStateAMP) bool {

			return id != *setID
		})
	}

	return result, nil
}

// remove deletes a row.
func (m *memStore) remove(row *memRow) {
	delete(m.byHash, row.hash)
	delete(m.byAddr, row.invoice.Terms.PaymentAddr)
	maps.DeleteFunc(m.bySet, func(_ invpkg.SetID, r *memRow) bool {
		return r == row
	})
}

// DeleteInvoice deletes invoices.
func (m *memStore) DeleteInvoice(_ context.Context,
	refs []invpkg.InvoiceDeleteRef) error {

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, ref := range refs {
		row, ok := m.byHash[ref.PayHash]
		if !ok {
			return invpkg.ErrInvoiceNotFound
		}
		if row.invoice.AddIndex != ref.AddIndex ||
			row.invoice.SettleIndex != ref.SettleIndex {

			return fmt.Errorf("unknown invoice in an index")
		}
	}
	for _, ref := range refs {
		row := m.byHash[ref.PayHash]
		m.remove(row)

		// The KV store only forgets an address that it is told.
		addr := row.invoice.Terms.PaymentAddr
		if ref.PayAddr == nil && addr != invpkg.BlankPayAddr {
			m.byAddr[addr] = row
		}
	}

	return nil
}

// DeleteCanceledInvoices deletes the canceled invoices that released nothing.
func (m *memStore) DeleteCanceledInvoices(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, row := range m.sorted() {
		inv := row.invoice
		released := false
		for _, htlc := range inv.Htlcs {
			if !inv.IsAMP() &&
				(htlc.State == invpkg.HtlcStateSettled ||
					htlc.State == invpkg.HtlcStateFailed) {

				released = true
			}
		}
		if inv.State == invpkg.ContractCanceled && !released &&
			invpkg.CheckCanceledDelete(inv) == nil {

			m.remove(row)
		}
	}

	return nil
}

// memUpdater keeps the indexes of a memStore. The update logic changes the
// invoice itself.
type memUpdater struct {
	store   *memStore
	row     *memRow
	invoice *invpkg.Invoice

	// sets are the AMP sets that the update touched, and settled those that
	// it released.
	sets    []invpkg.SetID
	settled []invpkg.SetID

	// settleSeq is the last settle index that the update used.
	settleSeq uint64
}

// AddHtlc does nothing.
func (u *memUpdater) AddHtlc(models.CircuitKey, *invpkg.InvoiceHTLC) error {
	return nil
}

// ResolveHtlc does nothing.
func (u *memUpdater) ResolveHtlc(models.CircuitKey, invpkg.HtlcState,
	time.Time) error {

	return nil
}

// AddAmpHtlcPreimage does nothing.
func (u *memUpdater) AddAmpHtlcPreimage([32]byte, models.CircuitKey,
	lntypes.Preimage) error {

	return nil
}

// UpdateInvoiceState does nothing.
func (u *memUpdater) UpdateInvoiceState(invpkg.ContractState,
	*lntypes.Preimage) error {

	return nil
}

// UpdateInvoiceAmtPaid does nothing.
func (u *memUpdater) UpdateInvoiceAmtPaid(lnwire.MilliSatoshi) error {
	return nil
}

// UpdateAmpState records which set the update touched.
func (u *memUpdater) UpdateAmpState(setID [32]byte,
	state invpkg.InvoiceStateAMP, _ models.CircuitKey) error {

	if !slices.Contains(u.sets, setID) {
		u.sets = append(u.sets, setID)
	}
	if state.State == invpkg.HtlcStateSettled &&
		!slices.Contains(u.settled, setID) {

		u.settled = append(u.settled, setID)
	}

	return nil
}

// Finalize checks the set ids, and gives out the settle indexes.
func (u *memUpdater) Finalize(kind invpkg.UpdateType) error {
	u.settleSeq = u.store.settleSeq
	now := u.store.clock.Now()

	switch kind {
	case invpkg.AddHTLCsUpdate:
		for _, setID := range u.sets {
			row, ok := u.store.bySet[setID]
			if ok && row != u.row {
				return invpkg.ErrDuplicateSetID{SetID: setID}
			}
		}
		for _, setID := range u.settled {
			u.settleSeq++
			state := u.invoice.AMPState[setID]
			state.SettleIndex = u.settleSeq
			state.SettleDate = now
			u.invoice.AMPState[setID] = state
		}

	case invpkg.FinalizeHTLCsUpdate:
		if u.invoice.State == invpkg.ContractSettled &&
			u.invoice.SettleIndex == 0 {

			u.settleSeq++
			u.invoice.SettleIndex = u.settleSeq
			u.invoice.SettleDate = now
		}
	}

	return nil
}
