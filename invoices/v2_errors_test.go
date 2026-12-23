package invoices_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// errStoreDown is the error of a store that can't be reached.
var errStoreDown = errors.New("store is down")

// downStore is an invoice store whose named methods fail. A failed call has no
// effect.
type downStore struct {
	*memStore

	down map[string]bool
}

// fail returns the error of a method, if it is down.
func (d *downStore) fail(method string) error {
	if d.down[method] {
		return errStoreDown
	}

	return nil
}

// AddInvoice adds an invoice, unless it is down.
func (d *downStore) AddInvoice(ctx context.Context, invoice *invpkg.Invoice,
	hash lntypes.Hash) (uint64, error) {

	if err := d.fail("add"); err != nil {
		return 0, err
	}

	return d.memStore.AddInvoice(ctx, invoice, hash)
}

// LookupInvoice returns an invoice, unless it is down.
func (d *downStore) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if err := d.fail("lookup"); err != nil {
		return invpkg.Invoice{}, err
	}

	return d.memStore.LookupInvoice(ctx, ref)
}

// UpdateInvoice updates an invoice, unless it is down.
func (d *downStore) UpdateInvoice(ctx context.Context, ref invpkg.InvoiceRef,
	setID *invpkg.SetID, update invpkg.InvoiceUpdateCallback) (
	*invpkg.Invoice, error) {

	if err := d.fail("update"); err != nil {
		return nil, err
	}

	return d.memStore.UpdateInvoice(ctx, ref, setID, update)
}

// FetchPendingInvoices returns the open invoices, unless it is down.
func (d *downStore) FetchPendingInvoices(ctx context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	if err := d.fail("pending"); err != nil {
		return nil, err
	}

	return d.memStore.FetchPendingInvoices(ctx)
}

// FetchPendingSettleInvoices returns the invoices that wait for an outcome,
// unless it is down.
func (d *downStore) FetchPendingSettleInvoices(ctx context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	if err := d.fail("settling"); err != nil {
		return nil, err
	}

	return d.memStore.FetchPendingSettleInvoices(ctx)
}

// DeleteCanceledInvoices deletes the canceled invoices, unless it is down.
func (d *downStore) DeleteCanceledInvoices(ctx context.Context) error {
	if err := d.fail("collect"); err != nil {
		return err
	}

	return d.memStore.DeleteCanceledInvoices(ctx)
}

// newDownStore returns a store that works, and its clock.
func newDownStore() (*downStore, *clock.TestClock) {
	c := clock.NewTestClock(testTime)

	return &downStore{
		memStore: newMemStore(c), down: make(map[string]bool),
	}, c
}

// TestStoreErrorReachesCaller checks that each call returns the error of the
// store. A link tells from it that it has to try again.
func TestStoreErrorReachesCaller(t *testing.T) {
	t.Parallel()

	preimage := lntypes.Preimage{1}
	hash := preimage.Hash()
	key := getCircuitKey(1)

	type call func(ctx *testContext) error
	pay := func(payload *mockPayload) call {
		return func(ctx *testContext) error {
			_, err := ctx.registry.NotifyExitHopHtlc(
				hash, testInvoiceAmount, testHtlcExpiry,
				testCurrentHeight, key,
				make(chan interface{}, 1), nil, payload,
			)

			return err
		}
	}
	keysend := &mockPayload{customRecords: record.CustomSet{
		record.KeySendType: preimage[:],
	}}
	plain := &mockPayload{mpp: record.NewMPP(
		testInvoiceAmount, [32]byte{4},
	)}

	tests := []struct {
		name string
		down string
		add  bool
		call call
	}{
		{"add", "add", false, func(ctx *testContext) error {
			_, err := ctx.registry.AddInvoice(
				t.Context(), newInvoice(t, true, false), hash,
			)

			return err
		}},
		{"settle", "update", true, func(ctx *testContext) error {
			return ctx.registry.SettleHodlInvoice(
				t.Context(), preimage,
			)
		}},
		{"cancel", "update", true, func(ctx *testContext) error {
			return ctx.registry.CancelInvoice(t.Context(), hash)
		}},
		{"expire", "update", true, func(ctx *testContext) error {
			_, _, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
				t.Context(), hash, nil, key,
			)

			return err
		}},
		{"look", "lookup", true, pay(plain)},
		{"pay", "update", true, pay(plain)},
		{"keysend", "add", false, pay(keysend)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			db, c := newDownStore()
			cfg := defaultRegistryConfig()
			cfg.AcceptKeySend = true
			ctx := newRegistryV2Context(t, &cfg, db, c)
			if test.add {
				invoice := newInvoice(t, true, false)
				invoice.Terms.PaymentPreimage = nil
				invoice.Terms.PaymentAddr = [32]byte{4}
				_, err := ctx.registry.AddInvoice(
					t.Context(), invoice, hash,
				)
				require.NoError(t, err)
			}
			if test.name == "expire" {
				require.NoError(t, pay(plain)(ctx))
			}

			db.down[test.down] = true
			require.ErrorIs(t, test.call(ctx), errStoreDown)
		})
	}
}

// newRegistryV2Context returns a test context with the new registry.
func newRegistryV2Context(t *testing.T, cfg *invpkg.RegistryConfig,
	db invpkg.InvoiceDB, c *clock.TestClock) *testContext {

	t.Helper()

	cfg.Clock = c
	cfg.RegistryV2 = true
	cfg.FinalHtlcSource = newMockFinalHtlcSource(t)
	notifier := newMockNotifier()
	registry := invpkg.NewRegistry(db, invpkg.NewInvoiceExpiryWatcher(
		c, 0, uint32(testCurrentHeight), nil, notifier,
	), cfg)
	require.NoError(t, registry.Start())
	t.Cleanup(func() {
		require.NoError(t, registry.Stop())
	})

	return &testContext{
		idb: db, registry: registry, notifier: notifier, clock: c, t: t,
	}
}

// downNotifier refuses to send blocks.
type downNotifier struct {
	chainntnfs.ChainNotifier
}

// RegisterBlockEpochNtfn returns an error.
func (downNotifier) RegisterBlockEpochNtfn(*chainntnfs.BlockEpoch) (
	*chainntnfs.BlockEpochEvent, error) {

	return nil, errStoreDown
}

// TestStartFails checks that a registry that can't read its invoices or watch
// the chain doesn't start. The bubble checks that no goroutine is left then.
func TestStartFails(t *testing.T) {
	t.Parallel()

	start := func(t *testing.T, down string) {
		db, c := newDownStore()
		db.down[down] = true
		cfg := defaultRegistryConfig()
		cfg.Clock = c
		cfg.RegistryV2 = true
		cfg.GcCanceledInvoicesOnStartup = true
		cfg.FinalHtlcSource = &swarmFinalSource{}
		var notifier chainntnfs.ChainNotifier = newMockNotifier()
		if down == "blocks" {
			notifier = downNotifier{}
		}
		watcher := invpkg.NewInvoiceExpiryWatcher(
			c, 0, uint32(testCurrentHeight), nil, notifier,
		)
		registry := invpkg.NewRegistry(db, watcher, &cfg)
		require.ErrorIs(t, registry.Start(), errStoreDown)
	}

	for _, down := range []string{
		"pending", "settling", "collect", "blocks",
	} {
		t.Run(down, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				start(t, down)
			})
		})
	}
}

// TestResolveBeforeStart checks that the registry serves a resolver before it
// starts, and that the start doesn't undo what the resolver did. A node starts
// its contract resolvers before the registry. The bubble checks that no
// goroutine is left if the registry stops without a start.
func TestResolveBeforeStart(t *testing.T) {
	t.Parallel()

	for _, start := range []bool{true, false} {
		t.Run(fmt.Sprintf("start=%v", start), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				testResolveBeforeStart(t, start)
			})
		})
	}
}

func testResolveBeforeStart(t *testing.T, start bool) {
	db, c := newDownStore()
	newRegistry := func() *invpkg.InvoiceRegistry {
		cfg := defaultRegistryConfig()
		cfg.Clock = c
		cfg.RegistryV2 = true
		cfg.FinalHtlcSource = &swarmFinalSource{}

		return invpkg.NewRegistry(db, invpkg.NewInvoiceExpiryWatcher(
			c, 0, uint32(testCurrentHeight), nil, newMockNotifier(),
		), &cfg)
	}

	// The registry holds an HTLC when the node stops.
	key := getCircuitKey(1)
	registry := newRegistry()
	require.NoError(t, registry.Start())
	_, err := registry.AddInvoice(
		t.Context(), newInvoice(t, true, false), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	resolution, err := registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, key, make(chan interface{}, 1), nil,
		testPayload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)
	require.NoError(t, registry.Stop())

	// The HTLC expired on chain in the meantime.
	registry = newRegistry()
	_, found, err := registry.ResolveExitHopHtlcAtExpiry(
		t.Context(), testInvoicePaymentHash, nil, key,
	)
	require.NoError(t, err)
	require.False(t, found)
	if start {
		require.NoError(t, registry.Start())
	}

	invoice, err := registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(
		t, invpkg.HtlcStateCanceled, invoice.Htlcs[key].State,
	)

	// A registry that stopped refuses the call.
	require.NoError(t, registry.Stop())
	_, _, err = registry.ResolveExitHopHtlcAtExpiry(
		t.Context(), testInvoicePaymentHash, nil, key,
	)
	require.ErrorIs(t, err, invpkg.ErrShuttingDown)

	// So does one that never got a call.
	registry = newRegistry()
	require.NoError(t, registry.Stop())
	_, _, err = registry.ResolveExitHopHtlcAtExpiry(
		t.Context(), testInvoicePaymentHash, nil, key,
	)
	require.ErrorIs(t, err, invpkg.ErrShuttingDown)
}

// TestKeysendWithAmpRecord checks that an HTLC with an AMP record isn't taken
// for a keysend payment by a node that doesn't accept AMP.
func TestKeysendWithAmpRecord(t *testing.T) {
	t.Parallel()

	for _, acceptAMP := range []bool{false, true} {
		db, c := newDownStore()
		cfg := defaultRegistryConfig()
		cfg.AcceptKeySend = true
		cfg.AcceptAMP = acceptAMP
		ctx := newRegistryV2Context(t, &cfg, db, c)

		preimage := lntypes.Preimage{1}
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			preimage.Hash(), testInvoiceAmount, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(1),
			make(chan interface{}, 1), nil, &mockPayload{
				amp: record.NewAMP(
					[32]byte{1}, [32]byte{2}, 0,
				),
				customRecords: record.CustomSet{
					record.KeySendType: preimage[:],
				},
			},
		)
		require.NoError(t, err)

		want := invpkg.ResultInvoiceNotFound
		if acceptAMP {
			want = invpkg.ResultAmpError
		}
		checkFailResolution(t, resolution, want)
	}
}

// TestUnsubscribeForgetsEntry checks that the registry has no waiter left after
// a link is gone, also if the HTLC isn't handed in again.
func TestUnsubscribeForgetsEntry(t *testing.T) {
	t.Parallel()

	db, c := newDownStore()
	cfg := defaultRegistryConfig()
	ctx := newRegistryV2Context(t, &cfg, db, c)

	preimage := lntypes.Preimage{1}
	invoice := newInvoice(t, true, false)
	invoice.Terms.PaymentPreimage = nil
	invoice.Terms.PaymentAddr = [32]byte{4}
	_, err := ctx.registry.AddInvoice(
		t.Context(), invoice, preimage.Hash(),
	)
	require.NoError(t, err)

	hodl := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(1), hodl, nil, &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, [32]byte{4}),
		},
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// The call returns once the actor is done with it.
	ctx.registry.HodlUnsubscribeAll(hodl)
	require.NoError(t, ctx.registry.CheckIndexes())

	require.NoError(t, ctx.registry.SettleHodlInvoice(
		t.Context(), preimage,
	))
	require.Empty(t, hodl)
}

// stuckInterceptor never answers for one HTLC.
type stuckInterceptor struct {
	key  invpkg.CircuitKey
	quit chan struct{}
}

// Intercept waits until the test ends for the HTLC, and lets others pass.
func (s *stuckInterceptor) Intercept(req invpkg.HtlcModifyRequest,
	_ func(invpkg.HtlcModifyResponse)) error {

	if req.ExitHtlcCircuitKey == s.key {
		<-s.quit
	}

	return nil
}

// TestLinksThatWait checks that each HTLC of a set gets its resolution if the
// link reads them late from a channel without a buffer, and that a client of
// the interceptor that never answers doesn't hold up the MPP timer.
func TestLinksThatWait(t *testing.T) {
	t.Parallel()

	const parts = 4
	preimage, other := lntypes.Preimage{1}, lntypes.Preimage{2}
	run := func(t *testing.T, settle bool) {
		c := clock.NewDefaultClock()
		db := newMemStore(c)
		stuck := &stuckInterceptor{
			key: getCircuitKey(100), quit: make(chan struct{}),
		}
		cfg := defaultRegistryConfig()
		cfg.Clock = c
		cfg.RegistryV2 = true
		cfg.HtlcHoldDuration = time.Minute
		cfg.HtlcInterceptor = stuck
		cfg.FinalHtlcSource = &swarmFinalSource{}
		watcher := invpkg.NewInvoiceExpiryWatcher(
			c, 0, uint32(testCurrentHeight), nil, newMockNotifier(),
		)
		registry := invpkg.NewRegistry(db, watcher, &cfg)
		require.NoError(t, registry.Start())

		for n, p := range []lntypes.Preimage{preimage, other} {
			invoice := newInvoice(t, false, false)
			invoice.CreationDate = c.Now()
			invoice.Terms.PaymentPreimage = &p
			invoice.Terms.PaymentAddr = [32]byte{byte(n + 1)}
			_, err := registry.AddInvoice(
				t.Context(), invoice, p.Hash(),
			)
			require.NoError(t, err)
		}

		hodl := make(chan interface{})
		pay := func(p lntypes.Preimage, id uint64) (
			invpkg.HtlcResolution, error) {

			addr := [32]byte{p[0]}

			return registry.NotifyExitHopHtlc(
				p.Hash(), testInvoiceAmount/parts,
				testHtlcExpiry, testCurrentHeight,
				getCircuitKey(id), hodl, nil, &mockPayload{
					mpp: record.NewMPP(
						testInvoiceAmount, addr,
					),
				},
			)
		}
		held := uint64(parts - 1)
		for id := range held {
			resolution, err := pay(preimage, id)
			require.NoError(t, err)
			require.Nil(t, resolution)
		}

		last := getCircuitKey(held)
		if !settle {
			last = stuck.key
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			p := preimage
			if !settle {
				p = other
			}
			_, _ = pay(p, last.HtlcID)
		}()

		// The link is busy for a while. For the timer, this is longer
		// than an HTLC may wait.
		time.Sleep(2 * time.Minute)
		for range held {
			select {
			case item := <-hodl:
				_, ok := item.(*invpkg.HtlcSettleResolution)
				require.Equal(t, settle, ok)

			case <-time.After(time.Minute):
				t.Fatal("no resolution")
			}
		}

		close(stuck.quit)
		require.NoError(t, registry.Stop())
		<-done
	}

	for _, settle := range []bool{true, false} {
		t.Run(fmt.Sprintf("settle=%v", settle), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				run(t, settle)
			})
		})
	}
}
