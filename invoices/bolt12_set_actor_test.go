package invoices_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/stretchr/testify/require"
)

// TestBolt12SetActorConcurrency sends the parts of a set that never completes,
// fires their MPP timers through the event loop, cancels single HTLCs without
// the registry lock for parts whose call returned, adds an invoice under the
// hash and looks the hash up, all at once. Every caller must return, every
// held part must get its outcome once the timers ran out, and no set actor may
// be left.
func TestBolt12SetActorConcurrency(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()
	ref := invpkg.InvoiceRefByHashAndAddr(hash, pathID)

	// The MPP total is far above what the parts pay, so the set never
	// completes and only the timers, the cancels and a foreign row end
	// it.
	payload := bolt12Payload(pathID, 100*testInvoiceAmount)

	const parts = 40
	hodlChans := make([]chan interface{}, parts)
	held := make([]bool, parts)

	// returned marks the parts whose call returned. A link arms the MPP
	// timer of a part only then, so the cancels below only target them.
	var returned [parts]atomic.Bool
	for n := range hodlChans {
		hodlChans[n] = make(chan interface{}, 1)
	}

	var (
		wg   sync.WaitGroup
		errs = make(chan error, 4*parts)
	)
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f()
		}()
	}

	run(func() {
		for n := range parts {
			res, err := ctx.registry.NotifyExitHopHtlc(
				hash, testInvoiceAmount/2, testHtlcExpiry,
				testCurrentHeight, getCircuitKey(uint64(n)),
				hodlChans[n], nil, payload,
			)
			if err != nil {
				errs <- err
				continue
			}
			held[n] = res == nil
			returned[n].Store(true)
		}
	})
	run(func() {
		for n := range parts {
			if !returned[n/2].Load() {
				continue
			}

			err := ctx.registry.CancelSingleHtlc(
				ref, getCircuitKey(uint64(n/2)),
				invpkg.ResultMppTimeout,
			)
			if err != nil {
				errs <- err
			}
		}
	})
	run(func() {
		for range parts {
			_, err := ctx.registry.LookupInvoice(t.Context(), hash)
			if err != nil &&
				!errors.Is(err, invpkg.ErrInvoiceNotFound) {

				errs <- err
			}
			ctx.registry.HasBolt12Set(hash)
		}
	})
	run(func() {
		for n := range parts {
			ctx.clock.SetTime(testTime.Add(
				time.Duration(n) * 10 * time.Second,
			))
		}
	})
	run(func() {
		time.Sleep(time.Millisecond)

		hold := newInvoice(t, true, false)
		hold.Terms.PaymentPreimage = nil
		hold.Terms.PaymentAddr = [32]byte{0xdd}
		_, err := ctx.registry.AddInvoice(t.Context(), hold, hash)
		if err != nil &&
			!errors.Is(err, invpkg.ErrDuplicateInvoice) {

			errs <- err
		}
	})

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(4 * testTimeout):
		t.Fatal("callers of the set did not return")
	}
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	// Every timer runs out. Each part the registry held gets its
	// outcome, and the set and its actor go.
	ctx.clock.SetTime(testTime.Add(time.Hour))
	for n := range hodlChans {
		if held[n] {
			receiveResolution(t, hodlChans[n])
		}
	}
	require.Eventually(t, func() bool {
		return ctx.registry.Bolt12SetActors() == 0
	}, testTimeout, 10*time.Millisecond)
	require.False(t, ctx.registry.HasBolt12Set(hash))
}
