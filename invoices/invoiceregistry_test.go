package invoices_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"testing/quick"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// invoiceDBFaultInjector wraps an InvoiceDB to inject lookup, update, and
// delete failures and count attempted invoice updates.
type invoiceDBFaultInjector struct {
	invpkg.InvoiceDB

	lookupErr error
	updateErr error
	deleteErr error
	updateFn  func(context.Context, invpkg.InvoiceRef, *invpkg.SetID,
		invpkg.InvoiceUpdateCallback) (*invpkg.Invoice, error)
	lookupCalls   int
	updateCalls   int
	retrySnapshot *invpkg.Invoice

	// settledSinceHook, if set, runs before InvoicesSettledSince queries
	// the wrapped database.
	settledSinceHook func()
}

// InvoicesSettledSince runs the configured hook, if any, and then delegates to
// the wrapped invoice database.
func (f *invoiceDBFaultInjector) InvoicesSettledSince(ctx context.Context,
	idx uint64) ([]invpkg.Invoice, error) {

	if f.settledSinceHook != nil {
		f.settledSinceHook()
	}

	return f.InvoiceDB.InvoicesSettledSince(ctx, idx)
}

// LookupInvoice returns the configured lookup error, if any, or delegates to
// the wrapped invoice database.
func (f *invoiceDBFaultInjector) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	f.lookupCalls++

	if f.lookupErr != nil {
		return invpkg.Invoice{}, f.lookupErr
	}

	return f.InvoiceDB.LookupInvoice(ctx, ref)
}

// UpdateInvoice records the update attempt before delegating to the wrapped
// invoice database.
func (f *invoiceDBFaultInjector) UpdateInvoice(ctx context.Context,
	ref invpkg.InvoiceRef, setIDHint *invpkg.SetID,
	callback invpkg.InvoiceUpdateCallback) (*invpkg.Invoice, error) {

	f.updateCalls++
	if f.updateFn != nil {
		return f.updateFn(ctx, ref, setIDHint, callback)
	}
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	if f.retrySnapshot != nil {
		snapshotCopy, err := invpkg.CopyInvoice(f.retrySnapshot)
		if err != nil {
			return nil, err
		}
		_, _ = callback(snapshotCopy)
	}

	return f.InvoiceDB.UpdateInvoice(ctx, ref, setIDHint, callback)
}

// DeleteInvoice returns the configured delete error, if any, or delegates to
// the wrapped invoice database.
func (f *invoiceDBFaultInjector) DeleteInvoice(ctx context.Context,
	invoicesToDelete []invpkg.InvoiceDeleteRef) error {

	if f.deleteErr != nil {
		return f.deleteErr
	}

	return f.InvoiceDB.DeleteInvoice(ctx, invoicesToDelete)
}

// invoiceInterceptorFaultInjector fails a configured interceptor call.
type invoiceInterceptorFaultInjector struct {
	err        error
	failOnCall int
	calls      int
}

// Intercept returns the configured error on the selected call.
func (f *invoiceInterceptorFaultInjector) Intercept(_ invpkg.HtlcModifyRequest,
	_ func(invpkg.HtlcModifyResponse)) error {

	f.calls++
	if f.calls == f.failOnCall {
		return f.err
	}

	return nil
}

// newFaultTestContext creates a registry using a fault-injecting DB wrapper.
func newFaultTestContext(t *testing.T, cfg *invpkg.RegistryConfig,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) (
	*testContext, *invoiceDBFaultInjector) {

	t.Helper()

	var faultDB *invoiceDBFaultInjector
	ctx := newTestContext(
		t, cfg, func(t *testing.T) (invpkg.InvoiceDB,
			*clock.TestClock) {

			db, testClock := makeDB(t)
			faultDB = &invoiceDBFaultInjector{InvoiceDB: db}

			return faultDB, testClock
		},
	)

	return ctx, faultDB
}

// testInvoiceRegistryProcessingErrors verifies that lookup errors remain
// retryable and interceptor errors only fail HTLCs that are known to be new.
func testInvoiceRegistryProcessingErrors(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Run("ordinary payment uses one lookup", func(t *testing.T) {
		ctx, faultDB := newFaultTestContext(t, nil, makeDB)
		invoice := newInvoice(t, false, false)
		_, err := ctx.registry.AddInvoice(
			t.Context(), invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, getCircuitKey(0),
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		checkSettleResolution(t, resolution, testInvoicePreimage)
		require.Equal(t, 1, faultDB.lookupCalls)
	})

	t.Run("lookup error is retryable", func(t *testing.T) {
		lookupErr := errors.New("temporary database failure")
		ctx, faultDB := newFaultTestContext(t, nil, makeDB)
		faultDB.lookupErr = lookupErr

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, getCircuitKey(0),
			nil, nil, testPayload,
		)
		require.ErrorIs(t, err, lookupErr)
		require.Nil(t, resolution)
		require.Zero(t, faultDB.updateCalls)
	})

	t.Run("settled replay survives lookup error", func(t *testing.T) {
		ctx, faultDB := newFaultTestContext(t, nil, makeDB)
		ctxb := t.Context()
		invoice := newInvoice(t, false, false)
		_, err := ctx.registry.AddInvoice(
			ctxb, invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		circuitKey := getCircuitKey(1)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		checkSettleResolution(t, resolution, testInvoicePreimage)

		lookupErr := errors.New("temporary database failure")
		faultDB.lookupErr = lookupErr
		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.ErrorIs(t, err, lookupErr)
		require.Nil(t, resolution)

		faultDB.lookupErr = nil
		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		settleRes := checkSettleResolution(
			t, resolution, testInvoicePreimage,
		)
		require.Equal(
			t, invpkg.ResultReplayToSettled, settleRes.Outcome,
		)
	})

	t.Run("accepted replay survives lookup error", func(t *testing.T) {
		ctx, faultDB := newFaultTestContext(t, nil, makeDB)
		ctxb := t.Context()
		invoice := newInvoice(t, true, false)
		_, err := ctx.registry.AddInvoice(
			ctxb, invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		circuitKey := getCircuitKey(2)
		hodlChan := make(chan interface{}, 1)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			hodlChan, nil, testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)

		lookupErr := errors.New("temporary database failure")
		faultDB.lookupErr = lookupErr
		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			hodlChan, nil, testPayload,
		)
		require.ErrorIs(t, err, lookupErr)
		require.Nil(t, resolution)

		faultDB.lookupErr = nil
		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			hodlChan, nil, testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)

		require.NoError(
			t, ctx.registry.SettleHodlInvoice(
				ctxb, testInvoicePreimage,
			),
		)
		hodlResolution, ok := (<-hodlChan).(invpkg.HtlcResolution)
		require.True(t, ok)
		checkSettleResolution(t, hodlResolution, testInvoicePreimage)
	})

	t.Run("new htlc interceptor error", func(t *testing.T) {
		interceptorErr := errors.New("temporary interceptor failure")
		interceptor := &invoiceInterceptorFaultInjector{
			err: interceptorErr, failOnCall: 2,
		}
		cfg := defaultRegistryConfig()
		cfg.HtlcInterceptor = interceptor
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		ctxb := t.Context()
		invoice := newInvoice(t, false, false)
		_, err := ctx.registry.AddInvoice(
			ctxb, invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		// Accept one shard before the modifier fails on a second shard.
		// The error must leave the accepted shard and invoice intact.
		payload := &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, [32]byte{}),
		}
		hodlChan := make(chan interface{}, 1)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount/2,
			testHtlcExpiry, testCurrentHeight, getCircuitKey(8),
			hodlChan, nil, payload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)
		faultDB.updateCalls = 0

		before, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount/2,
			testHtlcExpiry, testCurrentHeight, getCircuitKey(3),
			nil, nil, payload,
		)
		require.NoError(t, err)
		checkFailResolution(
			t, resolution, invpkg.ResultInvoiceInterceptorError,
		)
		require.Zero(t, faultDB.updateCalls)

		after, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Equal(t, 2, interceptor.calls)

		select {
		case <-hodlChan:
			t.Fatal("interceptor error resolved the accepted shard")

		default:
		}
	})

	assertRejectedKeysendNotPersisted := func(t *testing.T,
		interceptor invpkg.HtlcInterceptor, amt lnwire.MilliSatoshi,
		expected invpkg.FailResolutionResult) {

		t.Helper()

		cfg := defaultRegistryConfig()
		cfg.AcceptKeySend = true
		cfg.HtlcInterceptor = interceptor
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		preimage := lntypes.Preimage{9, 8, 7}
		hash := preimage.Hash()
		payload := &mockPayload{
			customRecords: map[uint64][]byte{
				record.KeySendType: preimage[:],
			},
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			hash, amt, uint32(testCurrentHeight+20),
			testCurrentHeight, getCircuitKey(20), nil, nil,
			payload,
		)
		require.NoError(t, err)
		checkFailResolution(t, resolution, expected)
		require.Zero(t, faultDB.updateCalls)

		_, err = ctx.registry.LookupInvoice(t.Context(), hash)
		require.Error(t, err)
		require.True(t, errors.Is(err, invpkg.ErrInvoiceNotFound) ||
			errors.Is(err, invpkg.ErrNoInvoicesCreated))

		invoices, err := faultDB.QueryInvoices(
			t.Context(), invpkg.InvoiceQuery{
				NumMaxInvoices: math.MaxUint64,
			},
		)
		require.NoError(t, err)
		require.Empty(t, invoices.Invoices)
	}

	t.Run("rejected keysend is not persisted", func(t *testing.T) {
		t.Run("interceptor error", func(t *testing.T) {
			interceptor := &invoiceInterceptorFaultInjector{
				err: errors.New(
					"temporary interceptor failure",
				),
				failOnCall: 1,
			}
			assertRejectedKeysendNotPersisted(
				t, interceptor, 1000,
				invpkg.ResultInvoiceInterceptorError,
			)
		})

		t.Run("cancel set", func(t *testing.T) {
			interceptor := &invpkg.MockHtlcModifier{}
			interceptor.On(
				"Intercept", mock.Anything, mock.Anything,
			).Return(nil, invpkg.HtlcModifyResponse{
				CancelSet: true,
			})
			assertRejectedKeysendNotPersisted(
				t, interceptor, 1000,
				invpkg.ExternalValidationFailed,
			)
		})

		t.Run("modified amount too low", func(t *testing.T) {
			interceptor := &invpkg.MockHtlcModifier{}
			interceptor.On(
				"Intercept", mock.Anything, mock.Anything,
			).Return(nil, invpkg.HtlcModifyResponse{
				AmountPaid: 1,
			})
			assertRejectedKeysendNotPersisted(
				t, interceptor, 1000, invpkg.ResultAmountTooLow,
			)
		})
	})

	t.Run("rejected spontaneous AMP is not persisted", func(t *testing.T) {
		interceptor := &invoiceInterceptorFaultInjector{
			err:        errors.New("temporary interceptor failure"),
			failOnCall: 1,
		}
		cfg := defaultRegistryConfig()
		cfg.AcceptAMP = true
		cfg.HtlcInterceptor = interceptor
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		sharer, err := amp.NewSeedSharer()
		require.NoError(t, err)
		child := sharer.Child(0)
		payload := &mockPayload{
			mpp: record.NewMPP(1000, [32]byte{1}),
			amp: record.NewAMP(child.Share, [32]byte{2}, 0),
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			child.Hash, 1000, uint32(testCurrentHeight+20),
			testCurrentHeight, getCircuitKey(20), nil, nil, payload,
		)
		require.NoError(t, err)
		checkFailResolution(
			t, resolution, invpkg.ResultInvoiceInterceptorError,
		)
		require.Zero(t, faultDB.updateCalls)

		invoices, err := faultDB.QueryInvoices(
			t.Context(), invpkg.InvoiceQuery{
				NumMaxInvoices: math.MaxUint64,
			},
		)
		require.NoError(t, err)
		require.Empty(t, invoices.Invoices)
	})

	const ampCollision = "spontaneous AMP index collisions fail the HTLC"
	t.Run(ampCollision, func(t *testing.T) {
		t.Run("child hash", func(t *testing.T) {
			cfg := defaultRegistryConfig()
			cfg.AcceptAMP = true
			ctx, _ := newFaultTestContext(t, &cfg, makeDB)

			sharer, err := amp.NewSeedSharer()
			require.NoError(t, err)
			child := sharer.Child(0)
			invoice := newInvoice(t, false, false)
			invoice.Terms.PaymentPreimage = &child.Preimage
			_, err = ctx.registry.AddInvoice(
				t.Context(), invoice, child.Hash,
			)
			require.NoError(t, err)

			payload := &mockPayload{
				mpp: record.NewMPP(1000, [32]byte{3}),
				amp: record.NewAMP(child.Share, [32]byte{4}, 0),
			}
			resolution, err := ctx.registry.NotifyExitHopHtlc(
				child.Hash, 1000, uint32(testCurrentHeight+20),
				testCurrentHeight, getCircuitKey(22), nil, nil,
				payload,
			)
			require.NoError(t, err)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)

			stored, err := ctx.registry.LookupInvoice(
				t.Context(), child.Hash,
			)
			require.NoError(t, err)
			require.Empty(t, stored.Htlcs)
		})

		t.Run("set ID", func(t *testing.T) {
			cfg := defaultRegistryConfig()
			cfg.AcceptAMP = true
			ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

			const totalAmt = lnwire.MilliSatoshi(1000)
			payAddr := [32]byte{5}
			setID := [32]byte{6}
			invoice := newInvoice(t, false, true)
			invoice.Terms.PaymentAddr = payAddr
			invoice.Terms.Value = totalAmt
			_, err := ctx.registry.AddInvoice(
				t.Context(), invoice, lntypes.Hash{7},
			)
			require.NoError(t, err)

			firstSharer, err := amp.NewSeedSharer()
			require.NoError(t, err)
			firstChild := firstSharer.Child(0)
			firstPayload := &mockPayload{
				mpp: record.NewMPP(totalAmt, payAddr),
				amp: record.NewAMP(firstChild.Share, setID, 0),
			}
			resolution, err := ctx.registry.NotifyExitHopHtlc(
				firstChild.Hash, totalAmt/2,
				uint32(testCurrentHeight+20), testCurrentHeight,
				getCircuitKey(23), nil, nil, firstPayload,
			)
			require.NoError(t, err)
			require.Nil(t, resolution)
			updateCalls := faultDB.updateCalls

			secondSharer, err := amp.NewSeedSharer()
			require.NoError(t, err)
			secondChild := secondSharer.Child(0)
			secondPayload := &mockPayload{
				mpp: record.NewMPP(totalAmt, [32]byte{8}),
				amp: record.NewAMP(secondChild.Share, setID, 0),
			}
			resolution, err = ctx.registry.NotifyExitHopHtlc(
				secondChild.Hash, totalAmt/2,
				uint32(testCurrentHeight+20), testCurrentHeight,
				getCircuitKey(24), nil, nil, secondPayload,
			)
			require.NoError(t, err)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)
			require.Equal(t, updateCalls, faultDB.updateCalls)

			invoices, err := faultDB.QueryInvoices(
				t.Context(), invpkg.InvoiceQuery{
					NumMaxInvoices: math.MaxUint64,
				},
			)
			require.NoError(t, err)
			require.Len(t, invoices.Invoices, 1)
			require.Len(t, invoices.Invoices[0].Htlcs, 1)
		})
	})

	t.Run(
		"reserved spontaneous identifiers are rejected",
		func(t *testing.T) {
			t.Run("keysend hash", func(t *testing.T) {
				cfg := defaultRegistryConfig()
				cfg.AcceptKeySend = true
				ctx, faultDB := newFaultTestContext(
					t, &cfg, makeDB,
				)
				preimage := invpkg.UnknownPreimage
				payload := &mockPayload{
					customRecords: map[uint64][]byte{
						record.KeySendType: preimage[:],
					},
				}

				resolution,
					err := ctx.registry.NotifyExitHopHtlc(
					preimage.Hash(), 1000,
					uint32(testCurrentHeight+20),
					testCurrentHeight,
					getCircuitKey(25), nil, nil, payload,
				)
				require.NoError(t, err)
				checkFailResolution(
					t, resolution,
					invpkg.ResultKeySendError,
				)

				invoices, err := faultDB.QueryInvoices(
					t.Context(), invpkg.InvoiceQuery{
						NumMaxInvoices: math.MaxUint64,
					},
				)
				require.NoError(t, err)
				require.Empty(t, invoices.Invoices)
			})

			t.Run("AMP payment address", func(t *testing.T) {
				cfg := defaultRegistryConfig()
				cfg.AcceptAMP = true
				ctx, faultDB := newFaultTestContext(
					t, &cfg, makeDB,
				)
				sharer, err := amp.NewSeedSharer()
				require.NoError(t, err)
				child := sharer.Child(0)
				payload := &mockPayload{
					mpp: record.NewMPP(1000,
						invpkg.BlankPayAddr),
					amp: record.NewAMP(child.Share,
						[32]byte{9}, 0),
				}

				resolution,
					err := ctx.registry.NotifyExitHopHtlc(
					child.Hash,
					1000,
					uint32(
						testCurrentHeight+20,
					),
					testCurrentHeight,
					getCircuitKey(26),
					nil,
					nil,
					payload,
				)
				require.NoError(t, err)
				checkFailResolution(
					t, resolution, invpkg.ResultAmpError,
				)

				invoices, err := faultDB.QueryInvoices(
					t.Context(), invpkg.InvoiceQuery{
						NumMaxInvoices: math.MaxUint64,
					},
				)
				require.NoError(t, err)
				require.Empty(t, invoices.Invoices)
			})
		})

	t.Run("spontaneous update error removes invoice", func(t *testing.T) {
		keysendPreimage := lntypes.Preimage{6, 5, 4}
		ampSharer, err := amp.NewSeedSharer()
		require.NoError(t, err)
		ampChild := ampSharer.Child(0)

		keysendRecords := map[uint64][]byte{
			record.KeySendType: keysendPreimage[:],
		}
		tests := []struct {
			name    string
			amp     bool
			payload *mockPayload
			hash    lntypes.Hash
		}{
			{
				name: "keysend",
				payload: &mockPayload{
					customRecords: keysendRecords,
				},
				hash: keysendPreimage.Hash(),
			},
			{
				name: "amp",
				amp:  true,
				payload: &mockPayload{
					mpp: record.NewMPP(1000, [32]byte{1}),
					amp: record.NewAMP(
						ampChild.Share, [32]byte{2}, 0,
					),
				},
				hash: ampChild.Hash,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				cfg := defaultRegistryConfig()
				cfg.AcceptKeySend = !test.amp
				cfg.AcceptAMP = test.amp
				ctx, faultDB := newFaultTestContext(
					t, &cfg, makeDB,
				)
				updateErr := errors.New(
					"temporary update failure",
				)
				faultDB.updateErr = updateErr

				resolution,
					err := ctx.registry.NotifyExitHopHtlc(
					test.hash, 1000,
					uint32(testCurrentHeight+20),
					testCurrentHeight, getCircuitKey(21),
					nil, nil, test.payload,
				)
				require.ErrorIs(t, err, updateErr)
				require.Nil(t, resolution)

				invoices, err := faultDB.QueryInvoices(
					t.Context(), invpkg.InvoiceQuery{
						NumMaxInvoices: math.MaxUint64,
					},
				)
				require.NoError(t, err)
				require.Empty(t, invoices.Invoices)
			})
		}
	})

	t.Run("settled replay bypasses interceptor", func(t *testing.T) {
		interceptor := &invoiceInterceptorFaultInjector{
			err:        errors.New("temporary interceptor failure"),
			failOnCall: 2,
		}
		cfg := defaultRegistryConfig()
		cfg.HtlcInterceptor = interceptor
		ctx, _ := newFaultTestContext(t, &cfg, makeDB)

		ctxb := t.Context()
		invoice := newInvoice(t, false, false)
		_, err := ctx.registry.AddInvoice(
			ctxb, invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		circuitKey := getCircuitKey(4)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		checkSettleResolution(t, resolution, testInvoicePreimage)

		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		settleRes := checkSettleResolution(
			t, resolution, testInvoicePreimage,
		)
		require.Equal(
			t, invpkg.ResultReplayToSettled, settleRes.Outcome,
		)
		require.Equal(t, 1, interceptor.calls)
	})

	t.Run("accepted replay bypasses interceptor", func(t *testing.T) {
		interceptor := &invoiceInterceptorFaultInjector{
			err:        errors.New("temporary interceptor failure"),
			failOnCall: 2,
		}
		cfg := defaultRegistryConfig()
		cfg.HtlcInterceptor = interceptor
		ctx, _ := newFaultTestContext(t, &cfg, makeDB)

		ctxb := t.Context()
		invoice := newInvoice(t, true, false)
		_, err := ctx.registry.AddInvoice(
			ctxb, invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		circuitKey := getCircuitKey(5)
		hodlChan := make(chan interface{}, 1)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			hodlChan, nil, testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)

		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			hodlChan, nil, testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)
		require.Equal(t, 1, interceptor.calls)

		require.NoError(
			t, ctx.registry.SettleHodlInvoice(
				ctxb, testInvoicePreimage,
			),
		)
		hodlResolution, ok := (<-hodlChan).(invpkg.HtlcResolution)
		require.True(t, ok)
		checkSettleResolution(t, hodlResolution, testInvoicePreimage)
	})

	t.Run("canceled replay bypasses interceptor", func(t *testing.T) {
		interceptor := &invoiceInterceptorFaultInjector{
			err:        errors.New("temporary interceptor failure"),
			failOnCall: 2,
		}
		cfg := defaultRegistryConfig()
		cfg.HtlcInterceptor = interceptor
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)
		ctxb := t.Context()
		invoice := newInvoice(t, true, false)
		_, err := ctx.registry.AddInvoice(
			ctxb, invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		circuitKey := getCircuitKey(6)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)
		require.NoError(t, ctx.registry.CancelInvoice(
			ctxb, testInvoicePaymentHash,
		))
		updateCalls := faultDB.updateCalls

		resolution, err = ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight+1, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		failure := checkFailResolution(
			t, resolution, invpkg.ResultReplayToCanceled,
		)
		require.Equal(t, testCurrentHeight, failure.AcceptHeight)
		require.Equal(t, 1, interceptor.calls)
		require.Equal(t, updateCalls, faultDB.updateCalls)
	})

	t.Run("settled AMP replay bypasses interceptor", func(t *testing.T) {
		interceptor := &invoiceInterceptorFaultInjector{
			err:        errors.New("temporary interceptor failure"),
			failOnCall: 2,
		}
		cfg := defaultRegistryConfig()
		cfg.AcceptAMP = true
		cfg.HtlcInterceptor = interceptor
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		const expiry = uint32(testCurrentHeight + 20)
		sharer, err := amp.NewSeedSharer()
		require.NoError(t, err)
		child := sharer.Child(0)
		payload := &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, [32]byte{1}),
			amp: record.NewAMP(child.Share, [32]byte{2}, 0),
		}
		circuitKey := getCircuitKey(7)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			child.Hash, testInvoiceAmount, expiry,
			testCurrentHeight, circuitKey, nil, nil, payload,
		)
		require.NoError(t, err)
		checkSettleResolution(t, resolution, child.Preimage)
		updateCalls := faultDB.updateCalls

		resolution, err = ctx.registry.NotifyExitHopHtlc(
			child.Hash, testInvoiceAmount, expiry,
			testCurrentHeight+1, circuitKey, nil, nil, payload,
		)
		require.NoError(t, err)
		settlement := checkSettleResolution(
			t, resolution, child.Preimage,
		)
		require.Equal(
			t, invpkg.ResultReplayToSettled, settlement.Outcome,
		)
		require.Equal(t, 1, interceptor.calls)
		require.Equal(t, updateCalls, faultDB.updateCalls)
	})

	t.Run("spontaneous update fail resolution removes invoice", func(
		t *testing.T) {

		preimage := lntypes.Preimage{10, 11, 12}
		keysendRecords := map[uint64][]byte{
			record.KeySendType: preimage[:],
		}
		ampSharer, err := amp.NewSeedSharer()
		require.NoError(t, err)
		ampChild := ampSharer.Child(0)

		tests := []struct {
			name     string
			amp      bool
			payload  *mockPayload
			hash     lntypes.Hash
			expected invpkg.FailResolutionResult
		}{
			{
				name: "keysend",
				payload: &mockPayload{
					customRecords: keysendRecords,
				},
				hash:     preimage.Hash(),
				expected: invpkg.ResultInvoiceAlreadyCanceled,
			},
			{
				name: "amp",
				amp:  true,
				payload: &mockPayload{
					mpp: record.NewMPP(1000, [32]byte{11}),
					amp: record.NewAMP(
						ampChild.Share, [32]byte{12}, 0,
					),
				},
				hash:     ampChild.Hash,
				expected: invpkg.ResultInvoiceNotOpen,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				cfg := defaultRegistryConfig()
				cfg.AcceptKeySend = !test.amp
				cfg.AcceptAMP = test.amp
				ctx, faultDB := newFaultTestContext(
					t, &cfg, makeDB,
				)

				sub, err := ctx.registry.SubscribeNotifications(
					t.Context(), 0, 0,
				)
				require.NoError(t, err)
				defer sub.Cancel()

				canceled := invpkg.ContractCanceled
				forceCanceled := func(
					cb invpkg.InvoiceUpdateCallback,
				) invpkg.InvoiceUpdateCallback {

					return func(inv *invpkg.Invoice) (
						*invpkg.InvoiceUpdateDesc,
						error) {

						inv.State = canceled
						return cb(inv)
					}
				}
				faultDB.updateFn = func(cbCtx context.Context,
					ref invpkg.InvoiceRef,
					setIDHint *invpkg.SetID,
					callback invpkg.InvoiceUpdateCallback) (
					*invpkg.Invoice, error) {

					return faultDB.InvoiceDB.UpdateInvoice(
						cbCtx, ref, setIDHint,
						forceCanceled(callback),
					)
				}

				reg := ctx.registry
				resolution, err := reg.NotifyExitHopHtlc(
					test.hash, 1000,
					uint32(testCurrentHeight+20),
					testCurrentHeight, getCircuitKey(27),
					nil, nil, test.payload,
				)
				require.NoError(t, err)
				checkFailResolution(
					t, resolution, test.expected,
				)

				invoices, err := faultDB.QueryInvoices(
					t.Context(), invpkg.InvoiceQuery{
						NumMaxInvoices: math.MaxUint64,
					},
				)
				require.NoError(t, err)
				require.Empty(t, invoices.Invoices)

				select {
				case inv := <-sub.NewInvoices:
					t.Fatalf("unexpected open event: %v",
						inv.AddIndex)
				case <-time.After(100 * time.Millisecond):
				}
			})
		}
	})

	t.Run("spontaneous cleanup error joins with update error", func(
		t *testing.T) {

		cfg := defaultRegistryConfig()
		cfg.AcceptKeySend = true
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		updateErr := errors.New("update failed")
		deleteErr := errors.New("cleanup delete failed")
		faultDB.updateErr = updateErr
		faultDB.deleteErr = deleteErr

		preimage := lntypes.Preimage{13, 14, 15}
		payload := &mockPayload{
			customRecords: map[uint64][]byte{
				record.KeySendType: preimage[:],
			},
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			preimage.Hash(), 1000, uint32(testCurrentHeight+20),
			testCurrentHeight, getCircuitKey(28), nil, nil, payload,
		)
		require.ErrorIs(t, err, updateErr)
		require.ErrorIs(t, err, deleteErr)
		require.Nil(t, resolution)
	})

	t.Run("update callback retry resets subscriber notification", func(
		t *testing.T) {

		cfg := defaultRegistryConfig()
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		singleSub, err := ctx.registry.SubscribeSingleInvoice(
			t.Context(), testInvoicePaymentHash,
		)
		require.NoError(t, err)
		defer singleSub.Cancel()

		invoice := newInvoice(t, false, false)
		_, err = ctx.registry.AddInvoice(
			t.Context(), invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		// Consume the open event emitted by AddInvoice.
		select {
		case inv := <-singleSub.Updates:
			require.Equal(t, invpkg.ContractOpen, inv.State)
		case <-time.After(testTimeout):
			t.Fatal("did not receive initial open invoice event")
		}

		circuitKey := getCircuitKey(29)
		retryCallback := func(
			cb invpkg.InvoiceUpdateCallback,
		) invpkg.InvoiceUpdateCallback {

			return func(inv *invpkg.Invoice) (
				*invpkg.InvoiceUpdateDesc, error) {

				// Simulate an initial transaction attempt that
				// would change invoice state, followed by a
				// retry that observes a replay.
				firstCopy, copyErr := invpkg.CopyInvoice(inv)
				if copyErr != nil {
					return nil, copyErr
				}
				_, cbErr := cb(firstCopy)
				if cbErr != nil {
					return nil, cbErr
				}

				inv.Htlcs[circuitKey] = &invpkg.InvoiceHTLC{
					State: invpkg.HtlcStateCanceled,
				}

				return cb(inv)
			}
		}
		faultDB.updateFn = func(cbCtx context.Context,
			ref invpkg.InvoiceRef, setIDHint *invpkg.SetID,
			callback invpkg.InvoiceUpdateCallback) (
			*invpkg.Invoice, error) {

			return faultDB.InvoiceDB.UpdateInvoice(
				cbCtx, ref, setIDHint, retryCallback(callback),
			)
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, circuitKey,
			nil, nil, testPayload,
		)
		require.NoError(t, err)
		checkFailResolution(
			t, resolution, invpkg.ResultReplayToCanceled,
		)

		select {
		case inv := <-singleSub.Updates:
			t.Fatalf("unexpected subscriber update after retry: %v",
				inv.State)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("existing invoice equivocation fails htlc", func(t *testing.T) {
		interceptor := &invoiceInterceptorFaultInjector{
			err:        errors.New("should not intercept"),
			failOnCall: 1,
		}
		cfg := defaultRegistryConfig()
		cfg.HtlcInterceptor = interceptor
		ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

		inv1 := newInvoice(t, false, false)
		inv1.Terms.PaymentAddr = [32]byte{31}
		preimage1 := lntypes.Preimage{31}
		inv1.Terms.PaymentPreimage = &preimage1
		_, err := ctx.registry.AddInvoice(
			t.Context(), inv1, preimage1.Hash(),
		)
		require.NoError(t, err)

		inv2 := newInvoice(t, false, false)
		inv2.Terms.PaymentAddr = [32]byte{32}
		preimage2 := lntypes.Preimage{32}
		inv2.Terms.PaymentPreimage = &preimage2
		_, err = ctx.registry.AddInvoice(
			t.Context(), inv2, preimage2.Hash(),
		)
		require.NoError(t, err)

		payload := &mockPayload{
			mpp: record.NewMPP(
				testInvoiceAmount, inv2.Terms.PaymentAddr,
			),
		}
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			preimage1.Hash(), testInvoiceAmount, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(30), nil, nil, payload,
		)
		require.NoError(t, err)
		checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
		require.Zero(t, interceptor.calls)
		require.Zero(t, faultDB.updateCalls)
	})
}

// TestInvoiceRegistry is a master test which encompasses all tests using an
// InvoiceDB instance. The purpose of this test is to be able to run all tests
// with a custom DB instance, so that we can test the same logic with different
// DB implementations.
func TestInvoiceRegistry(t *testing.T) {
	testList := []struct {
		name string
		test func(t *testing.T,
			makeDB func(t *testing.T) (
				invpkg.InvoiceDB, *clock.TestClock))
	}{
		{
			name: "SettleInvoice",
			test: testSettleInvoice,
		},
		{
			name: "SubscribeBacklogNoDuplicate",
			test: testSubscribeBacklogNoDuplicate,
		},
		{
			name: "PendingSettleOnChainLoss",
			test: testPendingSettleOnChainLoss,
		},
		{
			name: "PendingSettleMixedRecovery",
			test: testPendingSettleMixedRecovery,
		},
		{
			name: "PendingSettleDuplicateReconcileOnStart",
			test: testPendingSettleDuplicateReconcileOnStart,
		},
		{
			name: "PendingSettleRetryFailedWrite",
			test: testPendingSettleRetryFailedWrite,
		},
		{
			name: "PendingSettleInferOnTick",
			test: testPendingSettleInferOnTick,
		},
		{
			name: "PendingSettleRecordedOutcomeWins",
			test: testPendingSettleRecordedOutcomeWins,
		},
		{
			name: "CancelInvoice",
			test: testCancelInvoice,
		},
		{
			name: "SettleHoldInvoice",
			test: testSettleHoldInvoice,
		},
		{
			name: "CancelHoldInvoice",
			test: testCancelHoldInvoice,
		},
		{
			name: "UnknownInvoice",
			test: testUnknownInvoice,
		},
		{
			name: "KeySend",
			test: testKeySend,
		},
		{
			name: "HoldKeysend",
			test: testHoldKeysend,
		},
		{
			name: "MppPayment",
			test: testMppPayment,
		},
		{
			name: "MppTimerRetriesStoreError",
			test: testMppTimerRetriesStoreError,
		},
		{
			name: "ReplayCanceledBeforeSubscribe",
			test: testReplayCanceledBeforeSubscribe,
		},
		{
			name: "MppPaymentWithOverpayment",
			test: testMppPaymentWithOverpayment,
		},
		{
			name: "InvoiceExpiryWithRegistry",
			test: testInvoiceExpiryWithRegistry,
		},
		{
			name: "OldInvoiceRemovalOnStart",
			test: testOldInvoiceRemovalOnStart,
		},
		{
			name: "HeightExpiryWithRegistry",
			test: testHeightExpiryWithRegistry,
		},
		{
			name: "MultipleSetHeightExpiry",
			test: testMultipleSetHeightExpiry,
		},
		{
			name: "SettleInvoicePaymentAddrRequired",
			test: testSettleInvoicePaymentAddrRequired,
		},
		{
			name: "SettleInvoicePaymentAddrRequiredOptionalGrace",
			test: testSettleInvoicePaymentAddrRequiredOptionalGrace,
		},
		{
			name: "BlindedInvoiceWithoutPathID",
			test: testBlindedInvoiceWithoutPathID,
		},
		{
			name: "AMPWithoutMPPPayload",
			test: testAMPWithoutMPPPayload,
		},
		{
			name: "AMPWithoutMPPExistingInvoice",
			test: testAMPWithoutMPPExistingInvoice,
		},
		{
			name: "SpontaneousAmpPayment",
			test: testSpontaneousAmpPayment,
		},
		{
			name: "FailPartialMPPPaymentExternal",
			test: testFailPartialMPPPaymentExternal,
		},
		{
			name: "FailPartialAMPPayment",
			test: testFailPartialAMPPayment,
		},
		{
			name: "CancelAMPInvoicePendingHTLCs",
			test: testCancelAMPInvoicePendingHTLCs,
		},
		{
			name: "AmpReconstructionFailCancelsSetOnly",
			test: testAmpReconstructionFailCancelsSetOnly,
		},
		{
			name: "ProcessingErrors",
			test: testInvoiceRegistryProcessingErrors,
		},
		{
			name: "LookupAMPHtlcPreimage",
			test: testLookupAMPHtlcPreimage,
		},
		{
			name: "LookupAMPHtlcPreimageSetIsolation",
			test: testLookupAMPHtlcPreimageSetIsolation,
		},
		{
			name: "ResolveExitHopHtlcAtExpiry",
			test: testResolveExitHopHtlcAtExpiry,
		},
		{
			name: "ReplayedAMPHtlcNearExpiry",
			test: testReplayedAMPHtlcNearExpiry,
		},
		{
			name: "ReplayedHoldKeysendNearExpiry",
			test: testReplayedHoldKeysendNearExpiry,
		},
		{
			name: "AMPRowKeySettles",
			test: testAMPRowKeySettles,
		},
		{
			name: "AMPRowKeyHashStaysFree",
			test: testAMPRowKeyHashStaysFree,
		},
		{
			name: "AMPRowKeyExpiry",
			test: testAMPRowKeyExpiry,
		},
	}

	makeKeyValueDB := func(t *testing.T) (invpkg.InvoiceDB,
		*clock.TestClock) {

		testClock := clock.NewTestClock(testTime)
		db, err := channeldb.MakeTestInvoiceDB(
			t, channeldb.OptionClock(testClock),
		)
		require.NoError(t, err, "unable to make test db")

		return db, testClock
	}

	// The shared Postgres fixture is created lazily so that the KV and
	// SQLite subtests can also run on machines without a docker daemon.
	// The fixture is still created at most once and shared by all Postgres
	// subtests.
	var (
		pgFixture     *sqldb.TestPgFixture
		pgFixtureOnce sync.Once
	)
	getPgFixture := func(st *testing.T) *sqldb.TestPgFixture {
		st.Helper()

		pgFixtureOnce.Do(func() {
			// Create the fixture with the calling subtest so a
			// failure is attributed correctly, but register the
			// teardown on the parent test so the shared container
			// outlives any single (parallel) subtest.
			pgFixture = sqldb.NewTestPgFixture(
				st, sqldb.DefaultPostgresFixtureLifetime,
			)
			t.Cleanup(func() {
				pgFixture.TearDown(t)
			})
		})

		require.NotNil(st, pgFixture, "Postgres fixture setup failed")

		return pgFixture
	}

	makeSQLDB := func(t *testing.T, sqlite bool) (invpkg.InvoiceDB,
		*clock.TestClock) {

		var db *sqldb.BaseDB
		if sqlite {
			db = sqldb.NewTestSqliteDB(t).BaseDB
		} else {
			db = sqldb.NewTestPostgresDB(t, getPgFixture(t)).BaseDB
		}

		executor := sqldb.NewTransactionExecutor(
			db, func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
				return db.WithTx(tx)
			},
		)

		testClock := clock.NewTestClock(testTime)

		return invpkg.NewSQLStore(executor, testClock), testClock
	}

	for _, test := range testList {
		t.Run(test.name+"_KV", func(t *testing.T) {
			test.test(t, makeKeyValueDB)
		})

		t.Run(test.name+"_SQLite", func(t *testing.T) {
			test.test(t,
				func(t *testing.T) (
					invpkg.InvoiceDB, *clock.TestClock) {

					return makeSQLDB(t, true)
				})
		})

		t.Run(test.name+"_Postgres", func(t *testing.T) {
			test.test(t,
				func(t *testing.T) (
					invpkg.InvoiceDB, *clock.TestClock) {

					return makeSQLDB(t, false)
				})
		})
	}
}

// testSubscribeBacklogNoDuplicate verifies that an invoice settled while a new
// subscription is reading its backlog is delivered once. The subscription is
// registered for live events before the backlog query runs, so the settle is
// both read from the database and dispatched live.
func testSubscribeBacklogNoDuplicate(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx, faultDB := newFaultTestContext(t, nil, makeDB)
	ctxb := t.Context()

	// payInvoice adds an invoice for the preimage and releases it to the
	// htlc, leaving the invoice pending settlement.
	payInvoice := func(preimage lntypes.Preimage,
		htlcID uint64) invpkg.InvoiceRef {

		inv := newInvoice(t, false, false)
		inv.Terms.PaymentPreimage = &preimage
		hash := preimage.Hash()

		_, err := ctx.registry.AddInvoice(ctxb, inv, hash)
		require.NoError(t, err)

		_, err = ctx.registry.NotifyExitHopHtlc(
			hash, inv.Terms.Value, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(htlcID),
			make(chan interface{}, 1), nil, testPayload,
		)
		require.NoError(t, err)

		return invpkg.InvoiceRefByHash(hash)
	}

	// Settle a first invoice, so that the subscription below starts from a
	// non-zero settle index. The backlog query is a no-op for index zero.
	refA := payInvoice(lntypes.Preimage{1}, 0)
	ctx.finalizeHtlc(refA, getCircuitKey(0), true)

	// Release the preimage for a second invoice, leaving it pending
	// settlement without a settle index.
	refB := payInvoice(lntypes.Preimage{2}, 1)

	// Hold the backlog query of the new subscription.
	entered := make(chan struct{})
	release := make(chan struct{})
	faultDB.settledSinceHook = func() {
		close(entered)
		<-release
	}

	type subResult struct {
		sub *invpkg.InvoiceSubscription
		err error
	}
	subChan := make(chan subResult, 1)
	go func() {
		sub, err := ctx.registry.SubscribeNotifications(ctxb, 2, 1)
		subChan <- subResult{sub, err}
	}()

	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("backlog query not started")
	}

	// Settle the invoice while the backlog query is held. The settle is
	// committed before the query runs and is also dispatched to the
	// already registered subscription.
	ctx.finalizeHtlc(refB, getCircuitKey(1), true)
	close(release)

	var res subResult
	select {
	case res = <-subChan:
	case <-time.After(testTimeout):
		t.Fatal("subscription not created")
	}
	require.NoError(t, res.err)
	defer res.sub.Cancel()

	select {
	case inv := <-res.sub.SettledInvoices:
		require.EqualValues(t, 2, inv.SettleIndex)
	case <-time.After(testTimeout):
		t.Fatal("no settled invoice received")
	}

	select {
	case inv := <-res.sub.SettledInvoices:
		t.Fatalf("duplicate settle delivered, index=%v",
			inv.SettleIndex)
	case <-time.After(500 * time.Millisecond):
	}
}

// testLookupAMPHtlcPreimage asserts that the child preimage of an AMP HTLC
// can be looked up by its set ID and hash once, and only once, the HTLC is
// settled.
func testLookupAMPHtlcPreimage(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = true
	ctx := newTestContext(t, &cfg, makeDB)
	ctxb := t.Context()

	const (
		totalAmt = lnwire.MilliSatoshi(360)
		expiry   = uint32(testCurrentHeight + 20)
	)

	var payAddr, setID, otherSetID [32]byte
	_, err := rand.Read(payAddr[:])
	require.NoError(t, err)
	_, err = rand.Read(setID[:])
	require.NoError(t, err)
	_, err = rand.Read(otherSetID[:])
	require.NoError(t, err)

	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	left, right, err := sharer.Split()
	require.NoError(t, err)
	children := []*amp.Child{left.Child(0), right.Child(1)}

	notify := func(i int) invpkg.HtlcResolution {
		payload := &mockPayload{
			mpp: record.NewMPP(totalAmt, payAddr),
			amp: record.NewAMP(children[i].Share, setID, uint32(i)),
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			children[i].Hash, totalAmt/2, expiry,
			testCurrentHeight, getCircuitKey(uint64(i)),
			make(chan interface{}, 1), nil, payload,
		)
		require.NoError(t, err)

		return resolution
	}

	// Before any HTLC arrived, the set is unknown.
	_, ok, err := ctx.registry.LookupAMPHtlcPreimage(
		ctxb, setID, children[0].Hash,
	)
	require.NoError(t, err)
	require.False(t, ok)

	// The first shard is only accepted, so its preimage must not be
	// exposed yet.
	require.Nil(t, notify(0))
	_, ok, err = ctx.registry.LookupAMPHtlcPreimage(
		ctxb, setID, children[0].Hash,
	)
	require.NoError(t, err)
	require.False(t, ok)

	// The second shard completes and settles the set. Both child
	// preimages are now available.
	checkSettleResolution(t, notify(1), children[1].Preimage)
	for _, child := range children {
		preimage, ok, err := ctx.registry.LookupAMPHtlcPreimage(
			ctxb, setID, child.Hash,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, child.Preimage, preimage)
	}

	// A hash that isn't part of the set, or a set that doesn't exist,
	// yields no preimage.
	_, ok, err = ctx.registry.LookupAMPHtlcPreimage(
		ctxb, setID, lntypes.Hash{1},
	)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = ctx.registry.LookupAMPHtlcPreimage(
		ctxb, otherSetID, children[0].Hash,
	)
	require.NoError(t, err)
	require.False(t, ok)
}

// testResolveExitHopHtlcAtExpiry asserts that expiry resolution and invoice
// settlement have one atomic winner. Settlement returns the released
// preimage, while expiry persistently excludes accepted HTLCs before
// returning.
func testResolveExitHopHtlcAtExpiry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	newAcceptedHoldInvoice := func(t *testing.T) (*testContext,
		invpkg.CircuitKey, chan interface{}) {

		ctx := newTestContext(t, nil, makeDB)
		_, err := ctx.registry.AddInvoice(
			t.Context(), newInvoice(t, true, false),
			testInvoicePaymentHash,
		)
		require.NoError(t, err)

		key := getCircuitKey(0)
		hodlChan := make(chan interface{}, 1)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, key, hodlChan, nil,
			testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)

		return ctx, key, hodlChan
	}

	t.Run("settlement wins", func(t *testing.T) {
		ctx, key, _ := newAcceptedHoldInvoice(t)
		require.NoError(t, ctx.registry.SettleHodlInvoice(
			t.Context(), testInvoicePreimage,
		))

		preimage, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), testInvoicePaymentHash, nil, key,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, testInvoicePreimage, preimage)
	})

	t.Run("expiry wins persistently", func(t *testing.T) {
		ctx, key, hodlChan := newAcceptedHoldInvoice(t)

		_, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), testInvoicePaymentHash, nil, key,
		)
		require.NoError(t, err)
		require.False(t, ok)

		invoice, err := ctx.registry.LookupInvoice(
			t.Context(), testInvoicePaymentHash,
		)
		require.NoError(t, err)
		require.Equal(t, invpkg.ContractCanceled, invoice.State)
		require.Equal(
			t, invpkg.HtlcStateCanceled, invoice.Htlcs[key].State,
		)

		resolution, ok := (<-hodlChan).(invpkg.HtlcResolution)
		require.True(t, ok)
		checkFailResolution(t, resolution, invpkg.ResultExpiryTooSoon)
		require.ErrorIs(
			t, ctx.registry.SettleHodlInvoice(
				t.Context(), testInvoicePreimage,
			),
			invpkg.ErrInvoiceAlreadyCanceled,
		)

		// A duplicate or replaced resolver observes the terminal state
		// without changing it or manufacturing a preimage.
		_, ok, err = ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), testInvoicePaymentHash, nil, key,
		)
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("database error is retryable", func(t *testing.T) {
		ctx, faultDB := newFaultTestContext(t, nil, makeDB)
		_, err := ctx.registry.AddInvoice(
			t.Context(), newInvoice(t, true, false),
			testInvoicePaymentHash,
		)
		require.NoError(t, err)

		key := getCircuitKey(11)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, key,
			make(chan interface{}, 1), nil, testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)

		updateErr := errors.New("temporary expiry update failure")
		faultDB.updateErr = updateErr
		_, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), testInvoicePaymentHash, nil, key,
		)
		require.ErrorIs(t, err, updateErr)
		require.False(t, ok)

		faultDB.updateErr = nil
		require.NoError(t, ctx.registry.SettleHodlInvoice(
			t.Context(), testInvoicePreimage,
		))
	})

	t.Run("unknown invoice", func(t *testing.T) {
		ctx := newTestContext(t, nil, makeDB)
		_, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), lntypes.Hash{9}, nil, getCircuitKey(12),
		)
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("amp set isolation", func(t *testing.T) {
		ctx := newTestContext(t, nil, makeDB)

		var payAddr, setIDA, setIDB [32]byte
		_, err := rand.Read(payAddr[:])
		require.NoError(t, err)
		_, err = rand.Read(setIDA[:])
		require.NoError(t, err)
		_, err = rand.Read(setIDB[:])
		require.NoError(t, err)

		invoice := newInvoice(t, false, true)
		invoice.Terms.PaymentAddr = payAddr
		_, err = ctx.registry.AddInvoice(
			t.Context(), invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		keyA := getCircuitKey(13)
		keyB := getCircuitKey(14)
		hashA := lntypes.Hash{1}
		hashB := lntypes.Hash{2}
		payloadA := &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, payAddr),
			amp: record.NewAMP([32]byte{1}, setIDA, 0),
		}
		payloadB := &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, payAddr),
			amp: record.NewAMP([32]byte{2}, setIDB, 0),
		}

		for _, htlc := range []struct {
			hash    lntypes.Hash
			key     invpkg.CircuitKey
			payload *mockPayload
		}{
			{hash: hashA, key: keyA, payload: payloadA},
			{hash: hashB, key: keyB, payload: payloadB},
		} {
			resolution, err := ctx.registry.NotifyExitHopHtlc(
				htlc.hash, testInvoiceAmount/4,
				testHtlcExpiry, testCurrentHeight, htlc.key,
				make(chan interface{}, 1), nil, htlc.payload,
			)
			require.NoError(t, err)
			require.Nil(t, resolution)
		}

		_, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), hashA, &setIDA, keyA,
		)
		require.NoError(t, err)
		require.False(t, ok)

		stored, err := ctx.registry.LookupInvoice(
			t.Context(), testInvoicePaymentHash,
		)
		require.NoError(t, err)
		require.Equal(
			t, invpkg.HtlcStateCanceled, stored.Htlcs[keyA].State,
		)
		require.Equal(
			t, invpkg.HtlcStateAccepted, stored.Htlcs[keyB].State,
		)
		require.Equal(t, invpkg.ContractOpen, stored.State)
	})

	t.Run("amp settled set", func(t *testing.T) {
		cfg := defaultRegistryConfig()
		cfg.AcceptAMP = true
		ctx := newTestContext(t, &cfg, makeDB)

		var payAddr, setID [32]byte
		_, err := rand.Read(payAddr[:])
		require.NoError(t, err)
		_, err = rand.Read(setID[:])
		require.NoError(t, err)

		sharer, err := amp.NewSeedSharer()
		require.NoError(t, err)
		child := sharer.Child(0)
		payload := &mockPayload{
			mpp: record.NewMPP(100, payAddr),
			amp: record.NewAMP(child.Share, setID, child.Index),
		}

		settledKey := getCircuitKey(15)
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			child.Hash, 100, testHtlcExpiry, testCurrentHeight,
			settledKey, make(chan interface{}, 1), nil, payload,
		)
		require.NoError(t, err)
		checkSettleResolution(t, resolution, child.Preimage)

		preimage, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), child.Hash, &setID, getCircuitKey(16),
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, child.Preimage, preimage)
	})

	t.Run("concurrent settle and expiry", func(t *testing.T) {
		ctx, key, _ := newAcceptedHoldInvoice(t)
		start := make(chan struct{})

		type expiryResult struct {
			preimage lntypes.Preimage
			found    bool
			err      error
		}
		expiryResultChan := make(chan expiryResult, 1)
		go func() {
			<-start
			preimage, found, err :=
				ctx.registry.ResolveExitHopHtlcAtExpiry(
					t.Context(), testInvoicePaymentHash,
					nil, key,
				)
			expiryResultChan <- expiryResult{
				preimage: preimage,
				found:    found,
				err:      err,
			}
		}()

		settleResultChan := make(chan error, 1)
		go func() {
			<-start
			settleResultChan <- ctx.registry.SettleHodlInvoice(
				t.Context(), testInvoicePreimage,
			)
		}()

		close(start)
		expiryRes := <-expiryResultChan
		settleErr := <-settleResultChan
		require.NoError(t, expiryRes.err)

		switch {
		case settleErr == nil:
			require.True(t, expiryRes.found)
			require.Equal(
				t, testInvoicePreimage, expiryRes.preimage,
			)

		case errors.Is(settleErr, invpkg.ErrInvoiceAlreadyCanceled):
			require.False(t, expiryRes.found)

		default:
			require.NoError(t, settleErr)
		}
	})

	t.Run("tx retry resets closure state", func(t *testing.T) {
		var faultDB *invoiceDBFaultInjector
		wrapDB := func(t *testing.T) (invpkg.InvoiceDB,
			*clock.TestClock) {

			idb, testClock := makeDB(t)
			faultDB = &invoiceDBFaultInjector{InvoiceDB: idb}

			return faultDB, testClock
		}

		ctx := newTestContext(t, nil, wrapDB)
		_, err := ctx.registry.AddInvoice(
			t.Context(), newInvoice(t, true, false),
			testInvoicePaymentHash,
		)
		require.NoError(t, err)

		key := getCircuitKey(21)
		hodlChan := make(chan interface{}, 2)
		res, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, key, hodlChan, nil,
			testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, res)

		// Capture the accepted hold invoice snapshot before canceling,
		// then simulate a rolled-back first attempt seeing the accepted
		// state followed by a retry seeing the canceled invoice.
		acceptedSnapshot, err := ctx.registry.LookupInvoice(
			t.Context(), testInvoicePaymentHash,
		)
		require.NoError(t, err)

		singleSub, err := ctx.registry.SubscribeSingleInvoice(
			t.Context(), testInvoicePaymentHash,
		)
		require.NoError(t, err)
		defer singleSub.Cancel()
		<-singleSub.Updates

		require.NoError(t, ctx.registry.CancelInvoice(
			t.Context(), testInvoicePaymentHash,
		))
		<-hodlChan

		// Drain updates until the cancel notification is observed. A
		// delayed async ContractAccepted event from NotifyExitHopHtlc
		// may arrive after SubscribeSingleInvoice registers, so a
		// single receive could leave the cancel update queued.
		deadline := time.After(5 * time.Second)
		for canceled := false; !canceled; {
			select {
			case update := <-singleSub.Updates:
				require.NotNil(t, update)
				canceled = update.State ==
					invpkg.ContractCanceled

			case <-deadline:
				t.Fatal("timed out waiting for cancel update")
			}
		}

		faultDB.retrySnapshot = &acceptedSnapshot
		_, ok, err := ctx.registry.ResolveExitHopHtlcAtExpiry(
			t.Context(), testInvoicePaymentHash, nil, key,
		)
		require.NoError(t, err)
		require.False(t, ok)

		// Neither a duplicate hodl notification nor a duplicate client
		// cancel update should fire from the rolled-back first attempt.
		select {
		case extra := <-hodlChan:
			t.Fatalf("unexpected hodl notification: %v", extra)
		default:
		}
		select {
		case extra := <-singleSub.Updates:
			t.Fatalf("unexpected invoice update: %v", extra)
		case <-time.After(50 * time.Millisecond):
		}
	})
}

// testLookupAMPHtlcPreimageSetIsolation asserts that settled AMP preimages and
// replay outcomes remain scoped to their set on a reusable AMP invoice.
func testLookupAMPHtlcPreimageSetIsolation(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	const expiry = uint32(testCurrentHeight + 20)

	var payAddr [32]byte
	_, err := rand.Read(payAddr[:])
	require.NoError(t, err)

	invoice := newInvoice(t, false, true)
	invoice.Terms.PaymentAddr = payAddr
	_, err = ctx.registry.AddInvoice(
		ctxb, invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	type ampSet struct {
		id       [32]byte
		children [2]*amp.Child
	}

	newSet := func() ampSet {
		var setID [32]byte
		_, err := rand.Read(setID[:])
		require.NoError(t, err)

		sharer, err := amp.NewSeedSharer()
		require.NoError(t, err)
		left, right, err := sharer.Split()
		require.NoError(t, err)

		return ampSet{
			id: setID,
			children: [2]*amp.Child{
				left.Child(0), right.Child(1),
			},
		}
	}

	settledSet := newSet()
	acceptedSet := newSet()
	canceledSet := newSet()

	type sentHtlc struct {
		set        ampSet
		childIndex int
		circuitID  uint64
		hodlChan   chan interface{}
	}

	send := func(htlc sentHtlc, hash lntypes.Hash) invpkg.HtlcResolution {
		child := htlc.set.children[htlc.childIndex]
		childIndex := uint32(htlc.childIndex)
		payload := &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, payAddr),
			amp: record.NewAMP(
				child.Share, htlc.set.id, childIndex,
			),
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			hash, testInvoiceAmount/2, expiry,
			testCurrentHeight, getCircuitKey(htlc.circuitID),
			htlc.hodlChan, nil, payload,
		)
		require.NoError(t, err)

		return resolution
	}

	// Settle one complete set.
	settledA := sentHtlc{
		set: settledSet, childIndex: 0, circuitID: 1,
		hodlChan: make(chan interface{}, 1),
	}
	settledB := sentHtlc{
		set: settledSet, childIndex: 1, circuitID: 2,
		hodlChan: make(chan interface{}, 1),
	}
	require.Nil(t, send(settledA, settledSet.children[0].Hash))
	checkSettleResolution(
		t, send(settledB, settledSet.children[1].Hash),
		settledSet.children[1].Preimage,
	)

	// Leave a second set accepted and incomplete.
	accepted := sentHtlc{
		set: acceptedSet, childIndex: 0, circuitID: 3,
		hodlChan: make(chan interface{}, 1),
	}
	require.Nil(t, send(accepted, acceptedSet.children[0].Hash))

	// Start a third set, then fail reconstruction when its second shard
	// supplies a hash that doesn't match its derived child. The accepted
	// first shard is canceled as part of that set only.
	canceledA := sentHtlc{
		set: canceledSet, childIndex: 0, circuitID: 4,
		hodlChan: make(chan interface{}, 1),
	}
	canceledB := sentHtlc{
		set: canceledSet, childIndex: 1, circuitID: 5,
		hodlChan: make(chan interface{}, 1),
	}
	require.Nil(t, send(canceledA, canceledSet.children[0].Hash))
	checkFailResolution(
		t, send(canceledB, lntypes.Hash{9}),
		invpkg.ResultAmpReconstruction,
	)

	// Only the settled set exposes preimages. A hash from that set cannot
	// be used to read through another set ID.
	for _, child := range settledSet.children {
		preimage, ok, err := ctx.registry.LookupAMPHtlcPreimage(
			ctxb, settledSet.id, child.Hash,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, child.Preimage, preimage)
	}
	_, ok, err := ctx.registry.LookupAMPHtlcPreimage(
		ctxb, acceptedSet.id, acceptedSet.children[0].Hash,
	)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = ctx.registry.LookupAMPHtlcPreimage(
		ctxb, canceledSet.id, canceledSet.children[0].Hash,
	)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = ctx.registry.LookupAMPHtlcPreimage(
		ctxb, acceptedSet.id, settledSet.children[0].Hash,
	)
	require.NoError(t, err)
	require.False(t, ok)

	// Replays resolve according to the state recorded within their own set.
	settledReplay := send(settledA, settledSet.children[0].Hash)
	settleResolution := checkSettleResolution(
		t, settledReplay, settledSet.children[0].Preimage,
	)
	require.Equal(
		t, invpkg.ResultReplayToSettled, settleResolution.Outcome,
	)

	require.Nil(t, send(accepted, acceptedSet.children[0].Hash))
	canceledReplay := send(canceledA, canceledSet.children[0].Hash)
	checkFailResolution(
		t, canceledReplay, invpkg.ResultReplayToCanceled,
	)
}

// testReplayedAMPHtlcNearExpiry asserts that a held AMP HTLC replayed by the
// on-chain resolver remains accepted, but cannot be used to settle its set once
// its expiry is too close at the set's completion height.
func testReplayedAMPHtlcNearExpiry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = true
	ctx := newTestContext(t, &cfg, makeDB)

	const totalAmt = lnwire.MilliSatoshi(360)

	var payAddr, setID [32]byte
	_, err := rand.Read(payAddr[:])
	require.NoError(t, err)
	_, err = rand.Read(setID[:])
	require.NoError(t, err)

	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	left, right, err := sharer.Split()
	require.NoError(t, err)
	shardA, shardB := left.Child(0), right.Child(1)

	payload := func(child *amp.Child, index uint32) *mockPayload {
		return &mockPayload{
			mpp: record.NewMPP(totalAmt, payAddr),
			amp: record.NewAMP(child.Share, setID, index),
		}
	}

	// Shard A arrives with the minimum accepted expiry and is held until
	// the set completes.
	minExpiry := uint32(testCurrentHeight + testFinalCltvRejectDelta)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		shardA.Hash, 300, minExpiry, testCurrentHeight,
		getCircuitKey(1), make(chan interface{}, 1), nil,
		payload(shardA, 0),
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// The channel goes on-chain and the resolver replays shard A one block
	// later. It must still be accepted rather than failed by the expiry
	// check for new HTLCs.
	resolverChan := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		shardA.Hash, 300, minExpiry, testCurrentHeight+1,
		getCircuitKey(1), resolverChan, nil, payload(shardA, 0),
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// Shard B would complete the set, but shard A no longer has a
	// sufficient CLTV delta at the current height.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		shardB.Hash, 60, uint32(testCurrentHeight+40),
		testCurrentHeight+1, getCircuitKey(2),
		make(chan interface{}, 1), nil, payload(shardB, 1),
	)
	require.NoError(t, err)
	checkFailResolution(
		t, resolution, invpkg.ResultHtlcSetExpiryTooSoon,
	)

	// The failed completion attempt must cancel shard A, leave the invoice
	// open and not record shard B.
	invoice, err := ctx.registry.LookupInvoiceByRef(
		t.Context(), invpkg.InvoiceRefBySetID(setID),
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, invoice.State)
	htlcA, ok := invoice.Htlcs[getCircuitKey(1)]
	require.True(t, ok)
	require.Equal(t, invpkg.HtlcStateCanceled, htlcA.State)
	_, ok = invoice.Htlcs[getCircuitKey(2)]
	require.False(t, ok)

	select {
	case resolution := <-resolverChan:
		htlcResolution, ok := resolution.(invpkg.HtlcResolution)
		require.True(t, ok)
		checkFailResolution(
			t, htlcResolution, invpkg.ResultHtlcSetExpiryTooSoon,
		)

	case <-time.After(testTimeout):
		t.Fatal("resolver not notified of stale set cancellation")
	}
}

// testReplayedHoldKeysendNearExpiry asserts that a held keysend HTLC that is
// replayed close to its expiry is still treated as accepted, instead of being
// failed by the expiry check for new keysend payments.
func testReplayedHoldKeysendNearExpiry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptKeySend = true
	cfg.KeysendHoldTime = time.Minute
	ctx := newTestContext(t, &cfg, makeDB)

	preimage := lntypes.Preimage{1, 2, 3}
	keysendPayload := &mockPayload{
		customRecords: map[uint64][]byte{
			record.KeySendType: preimage[:],
		},
	}
	minExpiry := uint32(testCurrentHeight + testFinalCltvRejectDelta)

	for _, height := range []int32{
		testCurrentHeight, testCurrentHeight + 1,
	} {
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			preimage.Hash(), 1000, minExpiry, height,
			getCircuitKey(10), make(chan interface{}, 1), nil,
			keysendPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution, "expected hold resolution at "+
			"height %v", height)
	}
}

// testSettleInvoice tests settling of an invoice and related notifications.
func testSettleInvoice(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Arrange: Prepare both notification forms and an open invoice so
	// release and final settlement can be observed independently.

	interceptor := &invoiceInterceptorFaultInjector{
		err:        errors.New("interceptor called for expired htlc"),
		failOnCall: 1,
	}
	cfg := defaultRegistryConfig()
	cfg.HtlcInterceptor = interceptor
	ctx := newTestContext(t, &cfg, makeDB)

	ctxb := t.Context()
	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.Nil(t, err)
	defer allSubscriptions.Cancel()

	// Subscribe to the not yet existing invoice.
	subscription, err := ctx.registry.SubscribeSingleInvoice(
		ctxb, testInvoicePaymentHash,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Cancel()

	require.Equal(t, subscription.PayHash(), &testInvoicePaymentHash)

	// Add the invoice.
	testInvoice := newInvoice(t, false, false)
	addIdx, err := ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	if err != nil {
		t.Fatal(err)
	}

	if addIdx != 1 {
		t.Fatalf("expected addIndex to start with 1, but got %v",
			addIdx)
	}

	// We expect the open state to be sent to the single invoice subscriber.
	select {
	case update := <-subscription.Updates:
		if update.State != invpkg.ContractOpen {
			t.Fatalf("expected state ContractOpen, but got %v",
				update.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We expect a new invoice notification to be sent out.
	select {
	case newInvoice := <-allSubscriptions.NewInvoices:
		if newInvoice.State != invpkg.ContractOpen {
			t.Fatalf("expected state ContractOpen, but got %v",
				newInvoice.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	hodlChan := make(chan interface{}, 1)

	// An already expired, unseen HTLC must fail before the external
	// interceptor can block resolver shutdown.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value,
		uint32(testCurrentHeight), testCurrentHeight,
		getCircuitKey(11), hodlChan, nil, testPayload,
	)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultExpiryTooSoon)
	require.Zero(t, interceptor.calls)

	// Let later, unexpired HTLCs exercise the interceptor normally.
	interceptor.failOnCall = 0

	// Try to settle invoice with an htlc that expires too soon. Act: Try an
	// unseen expired child before releasing a valid payment; final outcomes
	// are delivered separately below.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value,
		uint32(testCurrentHeight)+testInvoiceCltvDelta-1,
		testCurrentHeight, getCircuitKey(10), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatal(err)
	}
	require.NotNil(t, resolution)
	failResolution := checkFailResolution(
		t, resolution, invpkg.ResultExpiryTooSoon,
	)
	require.Equal(t, testCurrentHeight, failResolution.AcceptHeight)

	// Rejecting an unseen expired HTLC must not create a stored child or
	// release the invoice. Keep this assertion beside the existing expiry
	// case instead of duplicating its setup in a separate height test.
	unpaid, err := ctx.registry.LookupInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, unpaid.State)
	require.Empty(t, unpaid.Htlcs)

	// Settle invoice with a slightly higher amount.
	amtPaid := lnwire.MilliSatoshi(100500)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatal(err)
	}
	require.NotNil(t, resolution)
	// Assert expiry leaves the invoice open and unrecorded, release reports
	// pending, and final events establish the settled amount and index.
	settleResolution := checkSettleResolution(
		t, resolution, testInvoicePreimage,
	)
	require.Equal(t, invpkg.ResultSettled, settleResolution.Outcome)

	// We released the preimage, but the htlc isn't irrevocably settled
	// yet. We expect the pending settle state to be sent to the single
	// invoice subscriber.
	select {
	case update := <-subscription.Updates:
		require.Equal(t, invpkg.ContractPendingSettle, update.State)
		require.Equal(t, amtPaid, update.AmtPaid)
		require.Zero(t, update.SettleIndex)
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// Subscribers to all invoices must not see the invoice as settled
	// yet.
	select {
	case settledInvoice := <-allSubscriptions.SettledInvoices:
		t.Fatalf("unexpected settled invoice: %v", settledInvoice)
	case <-time.After(100 * time.Millisecond):
	}

	// Try to settle again with the same htlc id. We need this idempotent
	// behaviour after a restart, also while the settlement is pending.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	require.NoError(t, err, "unexpected NotifyExitHopHtlc error")
	require.NotNil(t, resolution)
	settleResolution = checkSettleResolution(
		t, resolution, testInvoicePreimage,
	)
	require.Equal(t, invpkg.ResultReplayToSettled, settleResolution.Outcome)

	// The preimage is out, so the invoice can no longer be canceled.
	err = ctx.registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.ErrorIs(t, err, invpkg.ErrInvoiceAlreadySettled)

	// The link reports that the settle is locked in.
	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	ctx.finalizeHtlc(ref, getCircuitKey(0), true)

	// We expect the settled state to be sent to the single invoice
	// subscriber.
	select {
	case update := <-subscription.Updates:
		require.Equal(t, invpkg.ContractSettled, update.State)
		require.Equal(t, amtPaid, update.AmtPaid)
		require.Equal(
			t, invpkg.HtlcStateSettled,
			update.Htlcs[getCircuitKey(0)].State,
		)
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We expect a settled notification to be sent out.
	select {
	case settledInvoice := <-allSubscriptions.SettledInvoices:
		require.Equal(t, invpkg.ContractSettled, settledInvoice.State)
		require.EqualValues(t, 1, settledInvoice.SettleIndex)
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// Try to settle again with a new higher-valued htlc. This payment
	// should also be accepted, to prevent any change in behaviour for a
	// paid invoice that may open up a probe vector.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid+600, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(1), hodlChan,
		nil, testPayload,
	)
	require.NoError(t, err, "unexpected NotifyExitHopHtlc error")
	require.NotNil(t, resolution)
	settleResolution = checkSettleResolution(
		t, resolution, testInvoicePreimage,
	)
	require.Equal(
		t, invpkg.ResultDuplicateToSettled, settleResolution.Outcome,
	)

	// Try to settle again with a lower amount. This should fail just as it
	// would have failed if it were the first payment.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid-600, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), hodlChan,
		nil, testPayload,
	)
	require.NoError(t, err, "unexpected NotifyExitHopHtlc error")
	require.NotNil(t, resolution)
	checkFailResolution(t, resolution, invpkg.ResultAmountTooLow)

	// Check that settled amount is equal to the sum of values of the htlcs
	// 0 and 1.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	if err != nil {
		t.Fatal(err)
	}
	if inv.AmtPaid != amtPaid+amtPaid+600 {
		t.Fatalf("amount incorrect: expected %v got %v",
			amtPaid+amtPaid+600, inv.AmtPaid)
	}

	// The duplicate htlc is pending settlement, while the invoice remains
	// settled.
	require.Equal(t, invpkg.ContractSettled, inv.State)
	require.Equal(
		t, invpkg.HtlcStatePendingSettle,
		inv.Htlcs[getCircuitKey(1)].State,
	)

	// Try to cancel.
	err = ctx.registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.ErrorIs(t, err, invpkg.ErrInvoiceAlreadySettled)

	// As this is a direct settle, we expect nothing on the hodl chan.
	select {
	case <-hodlChan:
		t.Fatal("unexpected resolution")
	default:
	}
}

func testCancelInvoiceImpl(t *testing.T, gc bool,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	cfg := defaultRegistryConfig()

	// If set to true, then also delete the invoice from the DB after
	// cancellation.
	cfg.GcCanceledInvoicesOnTheFly = gc
	ctx := newTestContext(t, &cfg, makeDB)

	ctxb := t.Context()
	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.Nil(t, err)
	defer allSubscriptions.Cancel()

	// Try to cancel the not yet existing invoice. This should fail.
	err = ctx.registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	// Subscribe to the not yet existing invoice.
	subscription, err := ctx.registry.SubscribeSingleInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	defer subscription.Cancel()

	require.Equal(t, subscription.PayHash(), &testInvoicePaymentHash)

	// Add the invoice.
	testInvoice := newInvoice(t, false, false)
	_, err = ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// We expect the open state to be sent to the single invoice subscriber.
	select {
	case update := <-subscription.Updates:
		if update.State != invpkg.ContractOpen {
			t.Fatalf(
				"expected state ContractOpen, but got %v",
				update.State,
			)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We expect a new invoice notification to be sent out.
	select {
	case newInvoice := <-allSubscriptions.NewInvoices:
		if newInvoice.State != invpkg.ContractOpen {
			t.Fatalf(
				"expected state ContractOpen, but got %v",
				newInvoice.State,
			)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// Cancel invoice.
	err = ctx.registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)

	// We expect the canceled state to be sent to the single invoice
	// subscriber.
	select {
	case update := <-subscription.Updates:
		if update.State != invpkg.ContractCanceled {
			t.Fatalf(
				"expected state ContractCanceled, but got %v",
				update.State,
			)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	if gc {
		// Check that the invoice has been deleted from the db.
		_, err = ctx.idb.LookupInvoice(
			ctxb, invpkg.InvoiceRefByHash(testInvoicePaymentHash),
		)
		require.Error(t, err)
	}

	// We expect no cancel notification to be sent to all invoice
	// subscribers (backwards compatibility).

	// Try to cancel again. Expect that we report ErrInvoiceNotFound if the
	// invoice has been garbage collected (since the invoice has been
	// deleted when it was canceled), and no error otherwise.
	err = ctx.registry.CancelInvoice(ctxb, testInvoicePaymentHash)

	if gc {
		require.Error(t, err, invpkg.ErrInvoiceNotFound)
	} else {
		require.NoError(t, err)
	}

	// Notify arrival of a new htlc paying to this invoice. This should
	// result in a cancel resolution.
	hodlChan := make(chan interface{})
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatal("expected settlement of a canceled invoice to succeed")
	}
	require.NotNil(t, resolution)

	// If the invoice has been deleted (or not present) then we expect the
	// outcome to be ResultInvoiceNotFound instead of when the invoice is
	// in our database in which case we expect ResultInvoiceAlreadyCanceled.
	var failResolution *invpkg.HtlcFailResolution
	if gc {
		failResolution = checkFailResolution(
			t, resolution, invpkg.ResultInvoiceNotFound,
		)
	} else {
		failResolution = checkFailResolution(
			t, resolution, invpkg.ResultInvoiceAlreadyCanceled,
		)
	}

	require.Equal(t, testCurrentHeight, failResolution.AcceptHeight)
}

// testCancelInvoice tests cancellation of an invoice and related notifications.
func testCancelInvoice(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Test cancellation both with garbage collection (meaning that canceled
	// invoice will be deleted) and without (meaning it'll be kept).
	t.Run("garbage collect", func(t *testing.T) {
		testCancelInvoiceImpl(t, true, makeDB)
	})

	t.Run("no garbage collect", func(t *testing.T) {
		testCancelInvoiceImpl(t, false, makeDB)
	})
}

// testSettleHoldInvoice tests settling of a hold invoice and related
// notifications.
func testSettleHoldInvoice(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	idb, clock := makeDB(t)

	// Instantiate and start the invoice ctx.registry.
	finalHtlcs := newMockFinalHtlcSource(t)
	cfg := invpkg.RegistryConfig{
		FinalCltvRejectDelta: testFinalCltvRejectDelta,
		Clock:                clock,
		HtlcInterceptor:      &invpkg.MockHtlcModifier{},
		FinalHtlcSource:      finalHtlcs,
	}

	expiryWatcher := invpkg.NewInvoiceExpiryWatcher(
		cfg.Clock, 0, uint32(testCurrentHeight), nil, newMockNotifier(),
	)
	cfg.RegistryV2 = testRegistryV2
	registry := invpkg.NewRegistry(idb, expiryWatcher, &cfg)

	err := registry.Start()
	require.NoError(t, err)
	// Stop the registry before database cleanup and surface any failure
	// to finish the finality subscription's shutdown.
	defer func() {
		require.NoError(t, registry.Stop())
	}()

	ctxb := t.Context()
	allSubscriptions, err := registry.SubscribeNotifications(ctxb, 0, 0)
	require.Nil(t, err)
	defer allSubscriptions.Cancel()

	// Subscribe to the not yet existing invoice.
	subscription, err := registry.SubscribeSingleInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	defer subscription.Cancel()

	require.Equal(t, subscription.PayHash(), &testInvoicePaymentHash)

	// Add the invoice.
	invoice := newInvoice(t, true, false)
	_, err = registry.AddInvoice(ctxb, invoice, testInvoicePaymentHash)
	require.NoError(t, err)

	// We expect the open state to be sent to the single invoice subscriber.
	update := <-subscription.Updates
	if update.State != invpkg.ContractOpen {
		t.Fatalf("expected state ContractOpen, but got %v",
			update.State)
	}

	// We expect a new invoice notification to be sent out.
	newInvoice := <-allSubscriptions.NewInvoices
	if newInvoice.State != invpkg.ContractOpen {
		t.Fatalf("expected state ContractOpen, but got %v",
			newInvoice.State)
	}

	// Use slightly higher amount for accept/settle.
	amtPaid := lnwire.MilliSatoshi(100500)

	hodlChan := make(chan interface{}, 1)

	// NotifyExitHopHtlc without a preimage present in the invoice registry
	// should be possible.
	resolution, err := registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatalf("expected settle to succeed but got %v", err)
	}
	if resolution != nil {
		t.Fatalf("expected htlc to be held")
	}

	// Test idempotency.
	resolution, err = registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatalf("expected settle to succeed but got %v", err)
	}
	if resolution != nil {
		t.Fatalf("expected htlc to be held")
	}

	// Test replay at a higher height. We expect the same result because it
	// is a replay.
	resolution, err = registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight+10, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatalf("expected settle to succeed but got %v", err)
	}
	if resolution != nil {
		t.Fatalf("expected htlc to be held")
	}

	// Test a new htlc coming in that doesn't meet the final cltv delta
	// requirement. It should be rejected.
	resolution, err = registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, 1, testCurrentHeight,
		getCircuitKey(1), hodlChan, nil, testPayload,
	)
	if err != nil {
		t.Fatalf("expected settle to succeed but got %v", err)
	}
	require.NotNil(t, resolution)
	checkFailResolution(t, resolution, invpkg.ResultExpiryTooSoon)

	// We expect the accepted state to be sent to the single invoice
	// subscriber. For all invoice subscribers, we don't expect an update.
	// Those only get notified on settle.
	update = <-subscription.Updates
	if update.State != invpkg.ContractAccepted {
		t.Fatalf("expected state ContractAccepted, but got %v",
			update.State)
	}
	if update.AmtPaid != amtPaid {
		t.Fatal("invoice AmtPaid incorrect")
	}

	// Settling with preimage should succeed.
	err = registry.SettleHodlInvoice(ctxb, testInvoicePreimage)
	require.NoError(t, err, "expected set preimage to succeed")

	htlcResolution, _ := (<-hodlChan).(invpkg.HtlcResolution)
	require.NotNil(t, htlcResolution)
	// Assert explicit hold release reports pending; the final outcome then
	// establishes settlement and its first index.
	settleResolution := checkSettleResolution(
		t, htlcResolution, testInvoicePreimage,
	)
	require.Equal(t, testCurrentHeight, settleResolution.AcceptHeight)
	require.Equal(t, invpkg.ResultSettled, settleResolution.Outcome)

	// The single invoice subscriber learns that the settlement is pending.
	update = <-subscription.Updates
	require.Equal(t, invpkg.ContractPendingSettle, update.State)
	require.Equal(
		t, invpkg.HtlcStatePendingSettle,
		update.Htlcs[getCircuitKey(0)].State,
	)

	// Settling again is idempotent while pending, and canceling fails.
	err = registry.SettleHodlInvoice(ctxb, testInvoicePreimage)
	require.ErrorIs(t, err, invpkg.ErrInvoiceAlreadySettled)

	err = registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.ErrorIs(t, err, invpkg.ErrInvoiceAlreadySettled)

	// The settle is locked in.
	finalHtlcs.outcomes <- invpkg.FinalHtlcOutcome{
		Key:      getCircuitKey(0),
		Settled:  true,
		Offchain: true,
	}

	// We expect a settled notification to be sent out for both all and
	// single invoice subscribers.
	settledInvoice := <-allSubscriptions.SettledInvoices
	if settledInvoice.State != invpkg.ContractSettled {
		t.Fatalf("expected state ContractSettled, but got %v",
			settledInvoice.State)
	}
	if settledInvoice.AmtPaid != amtPaid {
		t.Fatalf("expected amount to be %v, but got %v",
			amtPaid, settledInvoice.AmtPaid)
	}

	update = <-subscription.Updates
	if update.State != invpkg.ContractSettled {
		t.Fatalf("expected state ContractSettled, but got %v",
			update.State)
	}

	// Idempotency.
	err = registry.SettleHodlInvoice(ctxb, testInvoicePreimage)
	require.ErrorIs(t, err, invpkg.ErrInvoiceAlreadySettled)

	// Try to cancel.
	err = registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.Error(
		t, err, "expected cancellation of a settled invoice to fail",
	)
}

// testCancelHoldInvoice tests canceling of a hold invoice and related
// notifications.
func testCancelHoldInvoice(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	idb, testClock := makeDB(t)

	// Instantiate and start the invoice ctx.registry.
	cfg := invpkg.RegistryConfig{
		FinalCltvRejectDelta: testFinalCltvRejectDelta,
		Clock:                testClock,
		HtlcInterceptor:      &invpkg.MockHtlcModifier{},
	}
	expiryWatcher := invpkg.NewInvoiceExpiryWatcher(
		cfg.Clock, 0, uint32(testCurrentHeight), nil, newMockNotifier(),
	)
	cfg.RegistryV2 = testRegistryV2
	registry := invpkg.NewRegistry(idb, expiryWatcher, &cfg)

	err := registry.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		require.NoError(t, registry.Stop())
	})

	ctxb := t.Context()

	// Add the invoice.
	invoice := newInvoice(t, true, false)
	_, err = registry.AddInvoice(ctxb, invoice, testInvoicePaymentHash)
	require.NoError(t, err)

	amtPaid := lnwire.MilliSatoshi(100000)
	hodlChan := make(chan interface{}, 1)

	// NotifyExitHopHtlc without a preimage present in the invoice registry
	// should be possible.
	resolution, err := registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatalf("expected settle to succeed but got %v", err)
	}
	if resolution != nil {
		t.Fatalf("expected htlc to be held")
	}

	// Cancel invoice.
	err = registry.CancelInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err, "cancel invoice failed")

	htlcResolution, _ := (<-hodlChan).(invpkg.HtlcResolution)
	require.NotNil(t, htlcResolution)
	checkFailResolution(t, htlcResolution, invpkg.ResultCanceled)

	// Offering the same htlc again at a higher height should still result
	// in a rejection. The accept height is expected to be the original
	// accept height.
	resolution, err = registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amtPaid, testHtlcExpiry,
		testCurrentHeight+1, getCircuitKey(0), hodlChan,
		nil, testPayload,
	)
	if err != nil {
		t.Fatalf("expected settle to succeed but got %v", err)
	}
	require.NotNil(t, resolution)
	failResolution := checkFailResolution(
		t, resolution, invpkg.ResultReplayToCanceled,
	)
	require.Equal(t, testCurrentHeight, failResolution.AcceptHeight)
}

// testUnknownInvoice tests that invoice registry returns an error when the
// invoice is unknown. This is to guard against returning a cancel htlc
// resolution for forwarded htlcs. In the link, NotifyExitHopHtlc is only called
// if we are the exit hop, but in htlcIncomingContestResolver it is called with
// forwarded htlc hashes as well.
func testUnknownInvoice(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	ctx := newTestContext(t, nil, makeDB)

	// Notify arrival of a new htlc paying to this invoice. This should
	// succeed.
	hodlChan := make(chan interface{})
	amt := lnwire.MilliSatoshi(100000)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, amt, testHtlcExpiry, testCurrentHeight,
		getCircuitKey(0), hodlChan, nil, testPayload,
	)
	if err != nil {
		t.Fatal("unexpected error")
	}
	require.NotNil(t, resolution)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
}

// testKeySend tests receiving a spontaneous payment with and without keysend
// enabled.
func testKeySend(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	t.Run("enabled", func(t *testing.T) {
		testKeySendImpl(t, true, makeDB)
	})
	t.Run("disabled", func(t *testing.T) {
		testKeySendImpl(t, false, makeDB)
	})
}

// testKeySendImpl is the inner test function that tests keysend for a
// particular enabled state on the receiver end.
func testKeySendImpl(t *testing.T, keySendEnabled bool,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptKeySend = keySendEnabled
	// Arrange: Configure keysend support and its preimage record so
	// spontaneous invoice creation follows the normal registry path.

	ctx := newTestContext(t, &cfg, makeDB)

	allSubscriptions, err := ctx.registry.SubscribeNotifications(
		t.Context(), 0, 0,
	)
	require.NoError(t, err)
	defer allSubscriptions.Cancel()

	hodlChan := make(chan interface{}, 1)

	amt := lnwire.MilliSatoshi(1000)
	expiry := uint32(testCurrentHeight + 20)

	// Create key for keysend.
	preimage := lntypes.Preimage{1, 2, 3}
	hash := preimage.Hash()

	// Try to settle invoice with an invalid keysend htlc.
	invalidKeySendPayload := &mockPayload{
		customRecords: map[uint64][]byte{
			record.KeySendType: {1, 2, 3},
		},
	}

	// Act: Notify the registry of the keysend child before delivering any
	// final channel result.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		hash, amt, expiry,
		testCurrentHeight, getCircuitKey(10), hodlChan,
		nil, invalidKeySendPayload,
	)
	if err != nil {
		t.Fatal(err)
	}
	require.NotNil(t, resolution)

	if !keySendEnabled {
		checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
	} else {
		checkFailResolution(t, resolution, invpkg.ResultKeySendError)
	}

	// Try to settle invoice with a valid keysend htlc.
	keySendPayload := &mockPayload{
		customRecords: map[uint64][]byte{
			record.KeySendType: preimage[:],
		},
	}

	resolution, err = ctx.registry.NotifyExitHopHtlc(
		hash, amt, expiry, testCurrentHeight, getCircuitKey(10),
		hodlChan, nil, keySendPayload,
	)
	if err != nil {
		t.Fatal(err)
	}

	// Expect a cancel resolution if keysend is disabled.
	if !keySendEnabled {
		checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
		return
	}

	checkSubscription := func(hash lntypes.Hash, key invpkg.CircuitKey) {
		// We expect a new invoice notification to be sent out.
		newInvoice := <-allSubscriptions.NewInvoices
		require.Equal(t, newInvoice.State, invpkg.ContractOpen)

		// The invoice is settled once the htlc is final.
		ctx.finalizeHtlc(invpkg.InvoiceRefByHash(hash), key, true)

		// We expect a settled notification to be sent out.
		settledInvoice := <-allSubscriptions.SettledInvoices
		require.Equal(t, settledInvoice.State, invpkg.ContractSettled)
	}

	// Assert enabled keysend releases a preimage before final settlement,
	// while disabled or invalid keysend follows its existing rejection
	// path.
	checkSettleResolution(t, resolution, preimage)
	checkSubscription(hash, getCircuitKey(10))

	// Replay the same keysend payment. We expect an identical resolution,
	// but no event should be generated.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		hash, amt, expiry, testCurrentHeight, getCircuitKey(10),
		hodlChan, nil, keySendPayload,
	)
	require.Nil(t, err)
	checkSettleResolution(t, resolution, preimage)

	select {
	case <-allSubscriptions.NewInvoices:
		t.Fatalf("replayed keysend should not generate event")
	case <-time.After(time.Second):
	}

	// Finally, test that we can properly fulfill a second keysend payment
	// with a unique preimage.
	preimage2 := lntypes.Preimage{1, 2, 3, 4}
	hash2 := preimage2.Hash()

	keySendPayload2 := &mockPayload{
		customRecords: map[uint64][]byte{
			record.KeySendType: preimage2[:],
		},
	}

	resolution, err = ctx.registry.NotifyExitHopHtlc(
		hash2, amt, expiry, testCurrentHeight, getCircuitKey(20),
		hodlChan, nil, keySendPayload2,
	)
	require.Nil(t, err)

	checkSettleResolution(t, resolution, preimage2)
	checkSubscription(hash2, getCircuitKey(20))
}

// testHoldKeysend tests receiving a spontaneous payment that is held.
func testHoldKeysend(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	t.Run("settle", func(t *testing.T) {
		testHoldKeysendImpl(t, false, makeDB)
	})
	t.Run("timeout", func(t *testing.T) {
		testHoldKeysendImpl(t, true, makeDB)
	})
}

// testHoldKeysendImpl is the inner test function that tests hold-keysend.
func testHoldKeysendImpl(t *testing.T, timeoutKeysend bool,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	const holdDuration = time.Minute

	cfg := defaultRegistryConfig()
	cfg.AcceptKeySend = true
	cfg.KeysendHoldTime = holdDuration
	// Arrange: Configure the existing hold timer and keysend payload so
	// timeout and explicit release share the same registry lifecycle.

	ctx := newTestContext(t, &cfg, makeDB)

	ctxb := t.Context()
	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.NoError(t, err)
	defer allSubscriptions.Cancel()

	hodlChan := make(chan interface{}, 1)

	amt := lnwire.MilliSatoshi(1000)
	expiry := uint32(testCurrentHeight + 20)

	// Create key for keysend.
	preimage := lntypes.Preimage{1, 2, 3}
	hash := preimage.Hash()

	// Try to settle invoice with a valid keysend htlc.
	keysendPayload := &mockPayload{
		customRecords: map[uint64][]byte{
			record.KeySendType: preimage[:],
		},
	}

	// Act: Submit the held keysend payment and allow the selected release
	// path to run before finalization.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		hash, amt, expiry, testCurrentHeight, getCircuitKey(10),
		hodlChan, nil, keysendPayload,
	)
	if err != nil {
		t.Fatal(err)
	}

	// No immediate resolution is expected.
	require.Nil(t, resolution, "expected hold resolution")

	// We expect a new invoice notification to be sent out.
	newInvoice := <-allSubscriptions.NewInvoices
	if newInvoice.State != invpkg.ContractOpen {
		t.Fatalf("expected state ContractOpen, but got %v",
			newInvoice.State)
	}

	// We expect no further invoice notifications yet (on the all invoices
	// subscription).
	select {
	case <-allSubscriptions.NewInvoices:
		t.Fatalf("no invoice update expected")
	case <-time.After(100 * time.Millisecond):
	}

	if timeoutKeysend {
		// Advance the clock to just past the hold duration.
		ctx.clock.SetTime(ctx.clock.Now().Add(
			holdDuration + time.Millisecond),
		)

		// Expect the keysend payment to be failed.
		res := <-hodlChan
		failResolution, ok := res.(*invpkg.HtlcFailResolution)
		require.Truef(
			t, ok, "expected fail resolution, got: %T",
			resolution,
		)
		require.Equal(
			t, invpkg.ResultCanceled, failResolution.Outcome,
			"expected keysend payment to be failed",
		)

		return
	}

	// Settle keysend payment manually.
	require.NoError(t, ctx.registry.SettleHodlInvoice(
		ctxb, *newInvoice.Terms.PaymentPreimage,
	))

	// The invoice is settled once the htlc is final.
	payHash := newInvoice.Terms.PaymentPreimage.Hash()
	ctx.finalizeHtlc(
		invpkg.InvoiceRefByHash(payHash), getCircuitKey(10), true,
	)

	// We expect a settled notification to be sent out.
	settledInvoice := <-allSubscriptions.SettledInvoices
	require.Equal(t, settledInvoice.State, invpkg.ContractSettled)
}

// testMppPayment tests settling of an invoice with multiple partial payments.
// It covers the case where there is a mpp timeout before the whole invoice is
// paid and the case where the invoice is settled in time.
func testMppPayment(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	// Arrange: Create an ordinary invoice and MPP payload so neither
	// partial shard can release a preimage by itself.

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	// Add the invoice.
	testInvoice := newInvoice(t, false, false)
	_, err := ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	mppPayload := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, [32]byte{}),
	}

	// Send htlc 1.
	hodlChan1 := make(chan interface{}, 1)
	// Act: Deliver the two shards through NotifyExitHopHtlc, then supply
	// their final results independently.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(10),
		hodlChan1, nil, mppPayload,
	)
	if err != nil {
		t.Fatal(err)
	}
	if resolution != nil {
		t.Fatal("expected no direct resolution")
	}

	// Simulate mpp timeout releasing htlc 1.
	ctx.clock.SetTime(testTime.Add(30 * time.Second))

	htlcResolution, _ := (<-hodlChan1).(invpkg.HtlcResolution)
	failResolution, ok := htlcResolution.(*invpkg.HtlcFailResolution)
	if !ok {
		t.Fatalf("expected fail resolution, got: %T",
			resolution)
	}
	if failResolution.Outcome != invpkg.ResultMppTimeout {
		t.Fatalf("expected mpp timeout, got: %v",
			failResolution.Outcome)
	}

	// Send htlc 2.
	hodlChan2 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(11),
		hodlChan2, nil, mppPayload,
	)
	if err != nil {
		t.Fatal(err)
	}
	if resolution != nil {
		t.Fatal("expected no direct resolution")
	}

	// Send htlc 3.
	hodlChan3 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(12),
		hodlChan3, nil, mppPayload,
	)
	if err != nil {
		t.Fatal(err)
	}
	settleResolution, ok := resolution.(*invpkg.HtlcSettleResolution)
	if !ok {
		t.Fatalf("expected settle resolution, got: %T",
			htlcResolution)
	}
	if settleResolution.Outcome != invpkg.ResultSettled {
		t.Fatalf("expected result settled, got: %v",
			settleResolution.Outcome)
	}

	// The invoice waits for both htlcs to be final.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractPendingSettle, inv.State)

	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	ctx.finalizeHtlc(ref, getCircuitKey(11), true)

	inv, err = ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractPendingSettle, inv.State)

	ctx.finalizeHtlc(ref, getCircuitKey(12), true)

	// Check that settled amount is equal to the sum of values of the htlcs
	// 2 and 3.
	inv, err = ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	if inv.State != invpkg.ContractSettled {
		t.Fatal("expected invoice to be settled")
	}
	if inv.AmtPaid != testInvoice.Terms.Value {
		t.Fatalf("amount incorrect, expected %v but got %v",
			testInvoice.Terms.Value, inv.AmtPaid)
	}
}

// testMppPaymentWithOverpayment tests settling of an invoice with multiple
// partial payments. It covers the case where the mpp overpays what is in the
// invoice.
func testMppPaymentWithOverpayment(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Reuse one registry and DB across quick.Check iterations so cleanup
	// does not keep 100 DB pools and registries open concurrently until the
	// subtest exits.
	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	var iter uint64
	f := func(overpaymentRand uint64) bool {
		iter++

		// Arrange a fresh invoice, payment address, and circuit keys
		// for each generated overpayment so samples cannot share
		// payment state.
		var (
			preimage lntypes.Preimage
			payAddr  [32]byte
		)
		binary.BigEndian.PutUint64(preimage[:], iter)
		binary.BigEndian.PutUint64(payAddr[:], iter)
		payHash := preimage.Hash()

		testInvoice := newInvoice(t, false, false)
		testInvoice.Terms.PaymentPreimage = &preimage
		testInvoice.Terms.PaymentAddr = payAddr
		_, err := ctx.registry.AddInvoice(ctxb, testInvoice, payHash)
		require.NoError(t, err)

		mppPayload := &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, payAddr),
		}

		// We constrain overpayment amount to be [1,1000].
		overpayment := lnwire.MilliSatoshi((overpaymentRand % 999) + 1)

		key1 := getCircuitKey(2 * iter)
		key2 := getCircuitKey(2*iter + 1)

		// Send htlc 1.
		hodlChan1 := make(chan interface{}, 1)
		// Act: Complete the set through the registry and provide final
		// outcomes after the preimages are released.
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			payHash, testInvoice.Terms.Value/2,
			testHtlcExpiry, testCurrentHeight, key1,
			hodlChan1, nil, mppPayload,
		)
		if err != nil {
			t.Fatal(err)
		}
		if resolution != nil {
			t.Fatal("expected no direct resolution")
		}

		// Send htlc 2.
		hodlChan2 := make(chan interface{}, 1)
		resolution, err = ctx.registry.NotifyExitHopHtlc(
			payHash,
			testInvoice.Terms.Value/2+overpayment, testHtlcExpiry,
			testCurrentHeight, key2, hodlChan2,
			nil, mppPayload,
		)
		if err != nil {
			t.Fatal(err)
		}
		settleResolution, ok :=
			resolution.(*invpkg.HtlcSettleResolution)
		if !ok {
			t.Fatalf("expected settle resolution, got: %T",
				resolution)
		}
		if settleResolution.Outcome != invpkg.ResultSettled {
			t.Fatalf("expected result settled, got: %v",
				settleResolution.Outcome)
		}

		// Both htlcs count towards the amount paid while the invoice
		// waits for them to be final.
		inv, err := ctx.registry.LookupInvoice(ctxb, payHash)
		require.NoError(t, err)
		require.Equal(t, invpkg.ContractPendingSettle, inv.State)
		require.Equal(
			t, testInvoice.Terms.Value+overpayment, inv.AmtPaid,
		)

		// Finalize both shards to preserve the overpayment property
		// without multiplying the separately tested failed-shard path.
		ref := invpkg.InvoiceRefByHash(payHash)
		ctx.finalizeHtlc(ref, key1, true)
		ctx.finalizeHtlc(ref, key2, true)

		// Assert the complete overpayment survives finalization of both
		// shards, independently of their initially provisional credit.
		inv, err = ctx.registry.LookupInvoice(ctxb, payHash)
		require.NoError(t, err)
		if inv.State != invpkg.ContractSettled {
			t.Fatal("expected invoice to be settled")
		}

		expectedAmt := testInvoice.Terms.Value + overpayment

		return inv.AmtPaid == expectedAmt
	}
	if err := quick.Check(f, nil); err != nil {
		t.Fatalf("amount incorrect: %v", err)
	}
}

// testInvoiceExpiryWithRegistry tests that invoices are canceled after
// expiration.
func testInvoiceExpiryWithRegistry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	idb, testClock := makeDB(t)

	cfg := invpkg.RegistryConfig{
		FinalCltvRejectDelta: testFinalCltvRejectDelta,
		Clock:                testClock,
		HtlcInterceptor:      &invpkg.MockHtlcModifier{},
	}

	expiryWatcher := invpkg.NewInvoiceExpiryWatcher(
		cfg.Clock, 0, uint32(testCurrentHeight), nil, newMockNotifier(),
	)
	cfg.RegistryV2 = testRegistryV2
	registry := invpkg.NewRegistry(idb, expiryWatcher, &cfg)

	// First prefill the Channel DB with some pre-existing invoices,
	// half of them still pending, half of them expired.
	const numExpired = 5
	const numPending = 5
	existingInvoices := generateInvoiceExpiryTestData(
		t, testTime, 0, numExpired, numPending,
	)

	ctxb := t.Context()

	var expectedCancellations []lntypes.Hash
	expiredInvoices := existingInvoices.expiredInvoices
	for paymentHash, expiredInvoice := range expiredInvoices {
		_, err := idb.AddInvoice(ctxb, expiredInvoice, paymentHash)
		require.NoError(t, err)
		expectedCancellations = append(
			expectedCancellations, paymentHash,
		)
	}

	pendingInvoices := existingInvoices.pendingInvoices
	for paymentHash, pendingInvoice := range pendingInvoices {
		_, err := idb.AddInvoice(ctxb, pendingInvoice, paymentHash)
		require.NoError(t, err)
	}

	require.NoError(t, registry.Start(), "cannot start registry")

	// Now generate pending and invoices and add them to the registry while
	// it is up and running. We'll manipulate the clock to let them expire.
	newInvoices := generateInvoiceExpiryTestData(
		t, testTime, numExpired+numPending, 0, numPending,
	)

	var invoicesThatWillCancel []lntypes.Hash
	for paymentHash, pendingInvoice := range newInvoices.pendingInvoices {
		_, err := registry.AddInvoice(ctxb, pendingInvoice, paymentHash)
		require.NoError(t, err)
		invoicesThatWillCancel = append(
			invoicesThatWillCancel, paymentHash,
		)
	}

	// Check that they are really not canceled until before the clock is
	// advanced.
	for i := range invoicesThatWillCancel {
		invoice, err := registry.LookupInvoice(
			ctxb, invoicesThatWillCancel[i],
		)
		require.NoError(t, err, "cannot find invoice")
		require.NotEqual(t, invpkg.ContractCanceled, invoice.State,
			"expected pending invoice, got canceled")
	}

	// Fwd time 1 day.
	testClock.SetTime(testTime.Add(24 * time.Hour))

	// Create the expected cancellation set before the final check.
	expectedCancellations = append(
		expectedCancellations, invoicesThatWillCancel...,
	)

	// canceled returns a bool to indicate whether all the invoices are
	// canceled.
	canceled := func() error {
		for i := range expectedCancellations {
			invoice, err := registry.LookupInvoice(
				ctxb, expectedCancellations[i],
			)
			if err != nil {
				return err
			}

			if invoice.State != invpkg.ContractCanceled {
				return fmt.Errorf("expected state %v, got %v",
					invpkg.ContractCanceled, invoice.State)
			}
		}

		return nil
	}

	// Retrospectively check that all invoices that were expected to be
	// canceled are indeed canceled.
	err := wait.NoError(canceled, testTimeout)
	require.NoError(t, err, "timeout checking invoice state")

	// Finally stop the registry.
	require.NoError(t, registry.Stop(), "failed to stop invoice registry")
}

// testOldInvoiceRemovalOnStart checks that startup cleanup preserves released
// payment records, including failed collection, and removes unreleased cancels.
func testOldInvoiceRemovalOnStart(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Arrange expired invoices with settled, unreleased canceled, mixed and
	// all-failed outcomes so cleanup must preserve release history, even
	// when the released payment collected no value.
	idb, testClock := makeDB(t)

	cfg := invpkg.RegistryConfig{
		FinalCltvRejectDelta:        testFinalCltvRejectDelta,
		Clock:                       testClock,
		GcCanceledInvoicesOnStartup: true,
		HtlcInterceptor:             &invpkg.MockHtlcModifier{},
	}

	expiryWatcher := invpkg.NewInvoiceExpiryWatcher(
		cfg.Clock, 0, uint32(testCurrentHeight), nil, newMockNotifier(),
	)
	cfg.RegistryV2 = testRegistryV2
	registry := invpkg.NewRegistry(idb, expiryWatcher, &cfg)

	// First prefill the Channel DB with some pre-existing expired invoices.
	const numExpired = 6
	const numPending = 0
	existingInvoices := generateInvoiceExpiryTestData(
		t, testTime, 0, numExpired, numPending,
	)

	ctxb := t.Context()

	var unpaidAddIndex uint64
	i := 0
	for paymentHash, invoice := range existingInvoices.expiredInvoices {
		partialPayment := i == 1
		failedPayment := i == 3

		// Leave the mixed and all-failed fixtures open to release their
		// actual HTLCs; other fixtures retain the cleanup controls.
		switch {
		case partialPayment || failedPayment:
			invoice.State = invpkg.ContractOpen

		case i%2 == 0:
			invoice.State = invpkg.ContractSettled

		default:
			invoice.State = invpkg.ContractCanceled
		}

		addIndex, err := idb.AddInvoice(ctxb, invoice, paymentHash)
		require.NoError(t, err)
		if i == numExpired-1 {
			unpaidAddIndex = addIndex
		}

		i++
		if !partialPayment && !failedPayment {
			continue
		}

		// Persist released outcomes through the database update API.
		// Unique keys prevent the two payment fixtures from sharing an
		// HTLC identity, including in the SQL backend's global index.
		ref := invpkg.InvoiceRefByHash(paymentHash)
		keys := []invpkg.CircuitKey{
			getCircuitKey(uint64(2 * i)),
			getCircuitKey(uint64(2*i + 1)),
		}
		release := func(inv *invpkg.Invoice) (
			*invpkg.InvoiceUpdateDesc, error) {

			htlcs := make(
				map[invpkg.CircuitKey]*invpkg.HtlcAcceptDesc,
			)
			amount := inv.Terms.Value / 2
			for _, key := range keys {
				htlcs[key] = &invpkg.HtlcAcceptDesc{
					Amt:           amount,
					CustomRecords: record.CustomSet{},
				}
			}

			state := &invpkg.InvoiceStateUpdateDesc{
				NewState: invpkg.ContractPendingSettle,
				Preimage: inv.Terms.PaymentPreimage,
			}

			return &invpkg.InvoiceUpdateDesc{
				UpdateType: invpkg.AddHTLCsUpdate,
				AddHtlcs:   htlcs,
				State:      state,
			}, nil
		}
		_, err = idb.UpdateInvoice(
			ctxb, ref, nil, release,
		)
		require.NoError(t, err)
		_, err = idb.UpdateInvoice(
			ctxb, ref, nil, getFinalizeHtlcs(
				!failedPayment, keys[0],
			),
		)
		require.NoError(t, err)
		final, err := idb.UpdateInvoice(
			ctxb, ref, nil,
			getFinalizeHtlcs(false, keys[1]),
		)
		require.NoError(t, err)
		require.Equal(t, invpkg.ContractCanceled, final.State)
		expectedPaid := invoice.Terms.Value / 2
		if failedPayment {
			expectedPaid = 0
		}
		require.Equal(t, expectedPaid, final.AmtPaid)
	}
	require.NotZero(t, unpaidAddIndex)

	// Collect retained payment records for our expectation set.
	var expected []invpkg.Invoice

	// Perform a scan query to collect all invoices.
	query := invpkg.InvoiceQuery{
		IndexOffset:    0,
		NumMaxInvoices: math.MaxUint64,
	}

	response, err := idb.QueryInvoices(ctxb, query)
	require.NoError(t, err)

	// Only the unreleased canceled fixture may disappear. Select it by
	// its known add index instead of duplicating the retention predicate;
	// full snapshots preserve credit, preimages and final HTLC states.
	for _, invoice := range response.Invoices {
		if invoice.AddIndex != unpaidAddIndex {
			expected = append(expected, invoice)
		}
	}

	// Act by starting the registry with automatic cleanup enabled, using
	// the same persisted invoices and each backend's real deletion path.
	err = registry.Start()
	require.NoError(t, err, "cannot start the registry")
	t.Cleanup(func() {
		require.NoError(t, registry.Stop())
	})

	// Perform a scan query to collect all invoices.
	response, err = idb.QueryInvoices(ctxb, query)
	require.NoError(t, err)

	// Assert the unreleased cancellation disappears while all released
	// history, including the zero-credit failed payment, stays unchanged.
	require.Equal(t, expected, response.Invoices)
}

// testHeightExpiryWithRegistry tests our height-based invoice expiry for
// invoices paid with single and multiple htlcs, testing the case where the
// invoice is settled before expiry (and thus not canceled), and the case
// where the invoice is expired.
func testHeightExpiryWithRegistry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	t.Run("single shot settled before expiry", func(t *testing.T) {
		testHeightExpiryWithRegistryImpl(t, 1, true, makeDB)
	})

	t.Run("single shot expires", func(t *testing.T) {
		testHeightExpiryWithRegistryImpl(t, 1, false, makeDB)
	})

	t.Run("mpp settled before expiry", func(t *testing.T) {
		testHeightExpiryWithRegistryImpl(t, 2, true, makeDB)
	})

	t.Run("mpp expires", func(t *testing.T) {
		testHeightExpiryWithRegistryImpl(t, 2, false, makeDB)
	})
}

func testHeightExpiryWithRegistryImpl(t *testing.T, numParts int, settle bool,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	// Arrange: Prepare the existing expiry watcher and selected invoice
	// shape to compare held expiry with an already-released payment.

	ctx := newTestContext(t, nil, makeDB)

	require.Greater(t, numParts, 0, "test requires at least one part")

	// Add a hold invoice, we set a non-nil payment request so that this
	// invoice is not considered a keysend by the expiry watcher.
	testInvoice := newInvoice(t, false, false)
	testInvoice.HodlInvoice = true
	testInvoice.PaymentRequest = []byte{1, 2, 3}

	ctxb := t.Context()
	_, err := ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	payLoad := testPayload
	if numParts > 1 {
		payLoad = &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, [32]byte{}),
		}
	}

	htlcAmt := testInvoice.Terms.Value / lnwire.MilliSatoshi(numParts)
	hodlChan := make(chan interface{}, numParts)
	for i := range numParts {
		// We bump our expiry height for each htlc so that we can test
		// that the lowest expiry height is used.
		expiry := testHtlcExpiry + uint32(i)

		// Act: Submit the payment parts through the registry before
		// advancing height or finalizing the released children.
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, htlcAmt, expiry,
			testCurrentHeight, getCircuitKey(uint64(i)), hodlChan,
			nil, payLoad,
		)
		require.NoError(t, err)
		require.Nil(t, resolution, "did not expect direct resolution")
	}

	require.Eventually(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return inv.State == invpkg.ContractAccepted
	}, time.Second, time.Millisecond*100)

	// Now that we've added our htlc(s), we tick our test clock to our
	// invoice expiry time. We don't expect the invoice to be canceled
	// based on its expiry time now that we have active htlcs.
	ctx.clock.SetTime(
		testInvoice.CreationDate.Add(testInvoice.Terms.Expiry + 1),
	)

	// The expiry watcher loop takes some time to process the new clock
	// time. We mine the block before our expiry height, our mock will block
	// until the expiry watcher consumes this height, so we can be sure
	// that the expiry loop has run at least once after this block is
	// consumed.
	ctx.notifier.blockChan <- &chainntnfs.BlockEpoch{
		Height: int32(testHtlcExpiry - 1),
	}

	// If we want to settle our invoice in this test, we do so now.
	if settle {
		err = ctx.registry.SettleHodlInvoice(ctxb, testInvoicePreimage)
		require.NoError(t, err)

		for range numParts {
			resolution, _ := (<-hodlChan).(invpkg.HtlcResolution)
			require.NotNil(t, resolution)
			// Assert an unreleased payment expires, while released
			// preimages cannot be canceled and their outcomes
			// establish final settlement.
			settleResolution := checkSettleResolution(
				t, resolution, testInvoicePreimage,
			)
			outcome := settleResolution.Outcome
			require.Equal(t, invpkg.ResultSettled, outcome)
		}
	}

	// Now we mine our htlc's expiry height.
	ctx.notifier.blockChan <- &chainntnfs.BlockEpoch{
		Height: int32(testHtlcExpiry),
	}

	// If we did not settle the invoice before its expiry, we now expect
	// a cancellation. Otherwise the invoice must not be canceled while its
	// settlement is pending.
	expectedState := invpkg.ContractPendingSettle
	if !settle {
		expectedState = invpkg.ContractCanceled

		htlcResolution, _ := (<-hodlChan).(invpkg.HtlcResolution)
		require.NotNil(t, htlcResolution)
		checkFailResolution(
			t, htlcResolution, invpkg.ResultCanceled,
		)
	}

	// Finally, lookup the invoice and assert that we have the state we
	// expect.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, expectedState, inv.State, "expected "+
		"hold invoice: %v, got: %v", expectedState, inv.State)

	if !settle {
		return
	}

	// Once all htlcs are final, the invoice is settled.
	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	for i := range numParts {
		ctx.finalizeHtlc(ref, getCircuitKey(uint64(i)), true)
	}

	inv, err = ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractSettled, inv.State)
	require.Equal(t, testInvoice.Terms.Value, inv.AmtPaid)
}

// testMultipleSetHeightExpiry pays a hold invoice with two mpp sets, testing
// that the invoice expiry watcher only uses the expiry height of the second,
// successful set to cancel the invoice, and does not cancel early using the
// expiry height of the first set that was canceled back due to mpp timeout.
func testMultipleSetHeightExpiry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	ctx := newTestContext(t, nil, makeDB)

	// Add a hold invoice.
	testInvoice := newInvoice(t, true, false)

	ctxb := t.Context()
	_, err := ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	mppPayload := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, [32]byte{}),
	}

	// Send htlc 1.
	hodlChan1 := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(10),
		hodlChan1, nil, mppPayload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	// Simulate mpp timeout releasing htlc 1.
	ctx.clock.SetTime(testTime.Add(30 * time.Second))

	htlcResolution, _ := (<-hodlChan1).(invpkg.HtlcResolution)
	failResolution, ok := htlcResolution.(*invpkg.HtlcFailResolution)
	require.True(t, ok, "expected fail resolution, got: %T", resolution)
	require.Equal(t, invpkg.ResultMppTimeout, failResolution.Outcome,
		"expected MPP Timeout, got: %v", failResolution.Outcome)

	// Notify the expiry height for our first htlc. We don't expect the
	// invoice to be expired based on block height because the htlc set
	// was never completed.
	ctx.notifier.blockChan <- &chainntnfs.BlockEpoch{
		Height: int32(testHtlcExpiry),
	}

	// Now we will send a full set of htlcs for the invoice with a higher
	// expiry height. We expect the invoice to move into the accepted state.
	expiry := testHtlcExpiry + 5

	// Send htlc 2.
	hodlChan2 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2, expiry,
		testCurrentHeight, getCircuitKey(11), hodlChan2,
		nil, mppPayload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	// Send htlc 3.
	hodlChan3 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2, expiry,
		testCurrentHeight, getCircuitKey(12), hodlChan3,
		nil, mppPayload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	// Assert that we've reached an accepted state because the invoice has
	// been paid with a complete set.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractAccepted, inv.State, "expected "+
		"hold invoice accepted")

	// Now we will notify the expiry height for the new set of htlcs. We
	// expect the invoice to be canceled by the expiry watcher.
	ctx.notifier.blockChan <- &chainntnfs.BlockEpoch{
		Height: int32(expiry),
	}

	require.Eventuallyf(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return inv.State == invpkg.ContractCanceled
	}, testTimeout, time.Millisecond*100, "invoice not canceled")
}

// testSettleInvoicePaymentAddrRequired tests that if an incoming payment has
// an invoice that requires the payment addr bit to be set, and the incoming
// payment doesn't include an mpp payload, then the payment is rejected.
func testSettleInvoicePaymentAddrRequired(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.NoError(t, err)
	defer allSubscriptions.Cancel()

	// Subscribe to the not yet existing invoice.
	subscription, err := ctx.registry.SubscribeSingleInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	defer subscription.Cancel()

	require.Equal(t, subscription.PayHash(), &testInvoicePaymentHash)

	invoice := &invpkg.Invoice{
		Terms: invpkg.ContractTerm{
			PaymentPreimage: &testInvoicePreimage,
			Value:           testInvoiceAmount,
			Expiry:          time.Hour,
			Features: lnwire.NewFeatureVector(
				lnwire.NewRawFeatureVector(
					lnwire.TLVOnionPayloadRequired,
					lnwire.PaymentAddrRequired,
				),
				lnwire.Features,
			),
		},
		CreationDate: testInvoiceCreationDate,
	}
	// Add the invoice, which requires the MPP payload to always be
	// included due to its set of feature bits.
	addIdx, err := ctx.registry.AddInvoice(
		ctxb, invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, int(addIdx), 1)

	// We expect the open state to be sent to the single invoice subscriber.
	select {
	case update := <-subscription.Updates:
		if update.State != invpkg.ContractOpen {
			t.Fatalf("expected state ContractOpen, but got %v",
				update.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We expect a new invoice notification to be sent out.
	select {
	case newInvoice := <-allSubscriptions.NewInvoices:
		if newInvoice.State != invpkg.ContractOpen {
			t.Fatalf("expected state ContractOpen, but got %v",
				newInvoice.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	hodlChan := make(chan interface{}, 1)

	// Now try to settle the invoice, the testPayload doesn't have any mpp
	// information, so it should be forced to the updateLegacy path then
	// fail as a required feature bit exists.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, invoice.Terms.Value,
		uint32(testCurrentHeight)+testInvoiceCltvDelta-1,
		testCurrentHeight, getCircuitKey(10), hodlChan,
		nil, testPayload,
	)
	require.NoError(t, err)

	failResolution, ok := resolution.(*invpkg.HtlcFailResolution)
	if !ok {
		t.Fatalf("expected fail resolution, got: %T",
			resolution)
	}
	require.Equal(t, failResolution.AcceptHeight, testCurrentHeight)
	require.Equal(t, failResolution.Outcome, invpkg.ResultAddressMismatch)
}

// testSettleInvoicePaymentAddrRequiredOptionalGrace tests that if an invoice
// in the database has an optional payment addr required bit set, then we'll
// still allow it to be paid by an incoming HTLC that doesn't include the MPP
// payload. This ensures we don't break payment for any invoices in the wild.
func testSettleInvoicePaymentAddrRequiredOptionalGrace(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Arrange: Prepare the payment-address feature variants and grace-
	// period input using the existing invoice fixture.

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.NoError(t, err)
	defer allSubscriptions.Cancel()

	// Subscribe to the not yet existing invoice.
	subscription, err := ctx.registry.SubscribeSingleInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	defer subscription.Cancel()

	require.Equal(t, subscription.PayHash(), &testInvoicePaymentHash)

	invoice := &invpkg.Invoice{
		Terms: invpkg.ContractTerm{
			PaymentPreimage: &testInvoicePreimage,
			Value:           testInvoiceAmount,
			Expiry:          time.Hour,
			Features: lnwire.NewFeatureVector(
				lnwire.NewRawFeatureVector(
					lnwire.TLVOnionPayloadRequired,
					lnwire.PaymentAddrOptional,
				),
				lnwire.Features,
			),
		},
		CreationDate: testInvoiceCreationDate,
	}

	// Add the invoice, which does not require the MPP payload to always be
	// included due to its set of feature bits.
	addIdx, err := ctx.registry.AddInvoice(
		ctxb, invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, int(addIdx), 1)

	// We expect the open state to be sent to the single invoice
	// subscriber.
	select {
	case update := <-subscription.Updates:
		if update.State != invpkg.ContractOpen {
			t.Fatalf("expected state ContractOpen, but got %v",
				update.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We expect a new invoice notification to be sent out.
	select {
	case newInvoice := <-allSubscriptions.NewInvoices:
		if newInvoice.State != invpkg.ContractOpen {
			t.Fatalf("expected state ContractOpen, but got %v",
				newInvoice.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We'll now attempt to settle the invoice as normal, this should work
	// no problem as we should allow these existing invoices to be settled.
	hodlChan := make(chan interface{}, 1)
	// Act: Submit the payment during the configured grace period before
	// delivering its final channel result.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(10), hodlChan,
		nil, testPayload,
	)
	require.NoError(t, err)

	settleResolution, ok := resolution.(*invpkg.HtlcSettleResolution)
	if !ok {
		t.Fatalf("expected settle resolution, got: %T",
			resolution)
	}
	require.Equal(t, settleResolution.Outcome, invpkg.ResultSettled)

	// We expect the pending settle state to be sent to the single invoice
	// subscriber.
	select {
	case update := <-subscription.Updates:
		require.Equal(t, invpkg.ContractPendingSettle, update.State)
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	ctx.finalizeHtlc(
		invpkg.InvoiceRefByHash(testInvoicePaymentHash),
		getCircuitKey(10), true,
	)

	// We expect the settled state to be sent to the single invoice
	// subscriber.
	select {
	case update := <-subscription.Updates:
		if update.State != invpkg.ContractSettled {
			t.Fatalf("expected state ContractSettled, but got %v",
				update.State)
		}
		if update.AmtPaid != invoice.Terms.Value {
			t.Fatal("invoice AmtPaid incorrect")
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}

	// We expect a settled notification to be sent out.
	select {
	case settledInvoice := <-allSubscriptions.SettledInvoices:
		if settledInvoice.State != invpkg.ContractSettled {
			t.Fatalf("expected state ContractOpen, but got %v",
				settledInvoice.State)
		}
	case <-time.After(testTimeout):
		t.Fatal("no update received")
	}
}

// testBlindedInvoiceWithoutPathID asserts that an HTLC that carries neither an
// MPP record nor a path ID cannot settle a blinded invoice. Such an invoice
// only advertises an optional payment address, so a plain HTLC that knows the
// payment hash would otherwise be settled, handing the preimage to a party that
// never used the blinded path.
func testBlindedInvoiceWithoutPathID(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	// The invoice carries a payment address that the HTLC will not
	// present, so only the blinded invoice type check can reject it. It
	// advertises the payment address as optional, exactly as the RPC server
	// does for a blinded invoice.
	paymentAddr := [32]byte{9}
	invoice := newInvoice(t, false, false)
	invoice.Terms.Features = lnwire.NewFeatureVector(
		lnwire.NewRawFeatureVector(
			lnwire.TLVOnionPayloadOptional,
			lnwire.PaymentAddrOptional,
			lnwire.RouteBlindingOptional,
			lnwire.Bolt11BlindedPathsRequired,
		),
		lnwire.Features,
	)
	invoice.Terms.PaymentAddr = paymentAddr
	require.True(t, invoice.IsBlinded())

	_, err := ctx.registry.AddInvoice(
		ctxb, invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// The payload has no MPP record and no path ID, which routes the HTLC
	// to the legacy update path.
	payload := &mockPayload{}
	require.Nil(t, payload.MultiPath())
	require.Nil(t, payload.PathID())

	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, invoice.Terms.Value, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(10), hodlChan, nil, payload,
	)
	require.NoError(t, err)
	checkFailResolution(
		t, resolution, invpkg.ResultHtlcInvoiceTypeMismatch,
	)

	// The invoice must remain open and untouched, so the preimage is not
	// released and a well-formed blinded payment can still settle it.
	storedInvoice, err := ctx.registry.LookupInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, storedInvoice.State)
	require.Empty(t, storedInvoice.Htlcs)

	// A payment that does carry the path ID settles the invoice through
	// the MPP update path, which is what the guard must not break.
	pathID := chainhash.Hash(paymentAddr)
	settlePayload := &mockPayload{
		pathID:       &pathID,
		totalAmtMsat: invoice.Terms.Value,
	}
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, invoice.Terms.Value, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(11), hodlChan, nil,
		settlePayload,
	)
	require.NoError(t, err)
	settleResolution := checkSettleResolution(
		t, resolution, testInvoicePreimage,
	)
	require.Equal(t, invpkg.ResultSettled, settleResolution.Outcome)
}

// testAMPWithoutMPPPayload asserts that we correctly reject an AMP HTLC that
// does not include an MPP record.
func testAMPWithoutMPPPayload(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = true
	ctx := newTestContext(t, &cfg, makeDB)

	const (
		shardAmt = lnwire.MilliSatoshi(10)
		expiry   = uint32(testCurrentHeight + 20)
	)

	// Create payload with missing MPP field.
	payload := &mockPayload{
		amp: record.NewAMP([32]byte{}, [32]byte{}, 0),
	}

	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{}, shardAmt, expiry, testCurrentHeight,
		getCircuitKey(uint64(10)), hodlChan, nil,
		payload,
	)
	require.NoError(t, err)

	// We should receive the ResultAmpError failure.
	require.NotNil(t, resolution)
	checkFailResolution(t, resolution, invpkg.ResultAmpError)
}

// testAMPWithoutMPPExistingInvoice checks AMP handling for an existing invoice
// when spontaneous AMP payments are disabled.
func testAMPWithoutMPPExistingInvoice(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = false
	ctx := newTestContext(t, &cfg, makeDB)
	ctxb := t.Context()

	invoice := newInvoice(t, false, true)
	_, err := ctx.registry.AddInvoice(
		ctxb, invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	payload := &mockPayload{
		amp: record.NewAMP([32]byte{}, [32]byte{}, 0),
	}

	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, invoice.Terms.Value, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(10), hodlChan, nil, payload,
	)
	require.NoError(t, err)
	require.NotNil(t, resolution)
	checkFailResolution(t, resolution, invpkg.ResultAmpError)

	storedInvoice, err := ctx.registry.LookupInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, storedInvoice.State)
	require.Empty(t, storedInvoice.Htlcs)
}

// testSpontaneousAmpPayment tests receiving a spontaneous AMP payment with both
// valid and invalid reconstructions.
func testSpontaneousAmpPayment(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	tests := []struct {
		name               string
		ampEnabled         bool
		failReconstruction bool
		numShards          int
	}{
		{
			name:               "enabled valid one shard",
			ampEnabled:         true,
			failReconstruction: false,
			numShards:          1,
		},
		{
			name:               "enabled valid multiple shards",
			ampEnabled:         true,
			failReconstruction: false,
			numShards:          3,
		},
		{
			name:               "enabled invalid one shard",
			ampEnabled:         true,
			failReconstruction: true,
			numShards:          1,
		},
		{
			name:               "enabled invalid multiple shards",
			ampEnabled:         true,
			failReconstruction: true,
			numShards:          3,
		},
		{
			name:               "disabled valid multiple shards",
			ampEnabled:         false,
			failReconstruction: false,
			numShards:          3,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testSpontaneousAmpPaymentImpl(
				t, test.ampEnabled, test.failReconstruction,
				test.numShards, makeDB,
			)
		})
	}
}

// testSpontaneousAmpPayment runs a specific spontaneous AMP test case.
func testSpontaneousAmpPaymentImpl(
	t *testing.T, ampEnabled, failReconstruction bool, numShards int,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = ampEnabled
	ctx := newTestContext(t, &cfg, makeDB)
	ctxb := t.Context()

	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.Nil(t, err)
	defer allSubscriptions.Cancel()

	const (
		totalAmt = lnwire.MilliSatoshi(360)
		expiry   = uint32(testCurrentHeight + 20)
	)

	var (
		shardAmt = totalAmt / lnwire.MilliSatoshi(numShards)
		payAddr  [32]byte
		setID    [32]byte
	)
	_, err = rand.Read(payAddr[:])
	require.NoError(t, err)
	_, err = rand.Read(setID[:])
	require.NoError(t, err)

	var sharer amp.Sharer
	sharer, err = amp.NewSeedSharer()
	require.NoError(t, err)

	// Asserts that a new invoice is published on the NewInvoices channel.
	checkOpenSubscription := func() {
		t.Helper()
		newInvoice := <-allSubscriptions.NewInvoices
		require.Equal(t, newInvoice.State, invpkg.ContractOpen)
	}

	// Asserts that a settled invoice is published on the SettledInvoices
	// channel.
	checkSettleSubscription := func() {
		t.Helper()
		settledInvoice := <-allSubscriptions.SettledInvoices

		// Since this is an AMP invoice, the invoice state never
		// changes, but the AMP state should show that the setID has
		// been settled.
		htlcState := settledInvoice.AMPState[setID].State
		require.Equal(t, htlcState, invpkg.HtlcStateSettled)
	}

	// Asserts that no invoice is published on the SettledInvoices channel
	// w/in two seconds.
	checkNoSettleSubscription := func() {
		t.Helper()
		select {
		case <-allSubscriptions.SettledInvoices:
			t.Fatal("no settle ntfn expected")
		case <-time.After(2 * time.Second):
		}
	}

	// Record the hodl channels of all HTLCs but the last one, which
	// received its resolution directly from NotifyExitHopHtlc.
	hodlChans := make(map[lntypes.Preimage]chan interface{})
	for i := range numShards {
		isFinalShard := i == numShards-1

		hodlChan := make(chan interface{}, 1)

		var child *amp.Child
		if !isFinalShard {
			var left amp.Sharer
			left, sharer, err = sharer.Split()
			require.NoError(t, err)

			child = left.Child(uint32(i))

			// Only store the first numShards-1 hodlChans.
			hodlChans[child.Preimage] = hodlChan
		} else {
			child = sharer.Child(uint32(i))
		}

		// Send a blank share when the set should fail reconstruction,
		// otherwise send the derived share.
		var share [32]byte
		if !failReconstruction {
			share = child.Share
		}

		payload := &mockPayload{
			mpp: record.NewMPP(totalAmt, payAddr),
			amp: record.NewAMP(share, setID, uint32(i)),
		}

		resolution, err := ctx.registry.NotifyExitHopHtlc(
			child.Hash, shardAmt, expiry, testCurrentHeight,
			getCircuitKey(uint64(i)), hodlChan, nil,
			payload,
		)
		require.NoError(t, err)

		// When keysend is disabled all HTLC should fail with invoice
		// not found, since one is not inserted before executing
		// UpdateInvoice.
		if !ampEnabled {
			require.NotNil(t, resolution)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)

			continue
		}

		// Check that resolutions are properly formed.
		if !isFinalShard {
			// Non-final shares should always return a nil
			// resolution, theirs will be delivered via the
			// hodlChan.
			require.Nil(t, resolution)
		} else {
			// The final share should receive a non-nil resolution.
			// Also assert that it is the proper type based on the
			// test case.
			require.NotNil(t, resolution)
			if failReconstruction {
				checkFailResolution(
					t, resolution,
					invpkg.ResultAmpReconstruction,
				)
			} else {
				checkSettleResolution(
					t, resolution, child.Preimage,
				)
			}
		}

		// Assert the behavior of the Open and Settle notifications. A
		// rejected first shard must not create an invoice. Other
		// enabled cases publish an open invoice, followed by a settle
		// event for a
		// valid complete set.
		//
		// NOTE: The cases are split in separate if conditions, rather
		// than else-if, to properly handle the case when there is only
		// one shard.
		rejectedFirstShard := failReconstruction && numShards == 1
		if i == 0 && !rejectedFirstShard {
			checkOpenSubscription()
		}
		if rejectedFirstShard {
			// The invoice would be stored under the AMP row key
			// of its payment address and found by that address.
			// Neither finds one, and neither does the HTLC hash.
			refs := []invpkg.InvoiceRef{
				invpkg.InvoiceRefByHash(child.Hash),
				invpkg.InvoiceRefByHash(
					invpkg.AMPRowKey(payAddr),
				),
				invpkg.InvoiceRefByAddr(payAddr),
			}
			for _, ref := range refs {
				_, err := ctx.registry.LookupInvoiceByRef(
					ctxb, ref,
				)
				notFound := errors.Is(
					err, invpkg.ErrInvoiceNotFound,
				)
				noInvoices := errors.Is(
					err, invpkg.ErrNoInvoicesCreated,
				)
				require.True(t, notFound || noInvoices, err)
			}

			select {
			case <-allSubscriptions.NewInvoices:
				t.Fatal("rejected AMP shard created an invoice")
			case <-time.After(100 * time.Millisecond):
			}
		}
		if isFinalShard {
			if failReconstruction {
				checkNoSettleSubscription()
			} else {
				checkSettleSubscription()
			}
		}
	}

	// No need to check the hodl chans when keysend is not enabled.
	if !ampEnabled {
		return
	}

	// For the non-final hodl chans, assert that they receive the expected
	// failure or preimage.
	for preimage, hodlChan := range hodlChans {
		resolution, ok := (<-hodlChan).(invpkg.HtlcResolution)
		require.True(t, ok)
		require.NotNil(t, resolution)
		if failReconstruction {
			checkFailResolution(
				t, resolution, invpkg.ResultAmpReconstruction,
			)
		} else {
			checkSettleResolution(t, resolution, preimage)
		}
	}
}

// testFailPartialMPPPaymentExternal tests that the HTLC set is cancelled back
// as soon as the HTLC interceptor denies one of the HTLCs.
func testFailPartialMPPPaymentExternal(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	mockHtlcInterceptor := &invpkg.MockHtlcModifier{}
	cfg := defaultRegistryConfig()
	cfg.HtlcInterceptor = mockHtlcInterceptor
	ctx := newTestContext(t, &cfg, makeDB)

	// Add an invoice which we are going to pay via a MPP set.
	testInvoice := newInvoice(t, false, false)

	ctxb := t.Context()
	_, err := ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	mppPayload := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, [32]byte{}),
	}

	// Send first HTLC which pays part of the invoice but keeps the invoice
	// in an open state because the amount is less than the invoice amount.
	hodlChan1 := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/3,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(1),
		hodlChan1, nil, mppPayload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	// Register the expected response from the interceptor so that the
	// whole HTLC set is cancelled.
	expectedResponse := invpkg.HtlcModifyResponse{
		CancelSet: true,
	}
	mockHtlcInterceptor.On("Intercept", mock.Anything, mock.Anything).
		Return(nil, expectedResponse)

	// Send htlc 2. We expect the HTLC to be cancelled because the
	// interceptor will deny it.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoice.Terms.Value/2,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(2), nil,
		nil, mppPayload,
	)
	require.NoError(t, err)
	failResolution, ok := resolution.(*invpkg.HtlcFailResolution)
	require.True(t, ok, "expected fail resolution, got: %T", resolution)

	// Make sure the resolution includes the custom error msg.
	require.Equal(t, invpkg.ExternalValidationFailed,
		failResolution.Outcome, "expected ExternalValidationFailed, "+
			"got: %v", failResolution.Outcome)

	// Expect HLTC 1 also to be cancelled because it is part of the cancel
	// set and the interceptor cancelled the whole set after receiving the
	// second HTLC.
	select {
	case resolution := <-hodlChan1:
		htlcResolution, _ := resolution.(invpkg.HtlcResolution)
		failResolution, ok = htlcResolution.(*invpkg.HtlcFailResolution)
		require.True(
			t, ok, "expected fail resolution, got: %T",
			htlcResolution,
		)
		require.Equal(
			t, invpkg.ExternalValidationFailed,
			failResolution.Outcome, "expected "+
				"ExternalValidationFailed, got: %v",
			failResolution.Outcome,
		)

	case <-time.After(testTimeout):
		t.Fatal("timeout waiting for HTLC resolution")
	}

	// Assert that the invoice is still open.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, inv.State, "expected "+
		"OPEN invoice")

	// Now let the invoice expire.
	currentTime := ctx.clock.Now()
	ctx.clock.SetTime(currentTime.Add(61 * time.Minute))

	// Make sure the invoices changes to the canceled state.
	require.Eventuallyf(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return inv.State == invpkg.ContractCanceled
	}, testTimeout, time.Millisecond*100, "invoice not canceled")

	// Fetch the invoice again and compare the number of cancelled HTLCs.
	inv, err = ctx.registry.LookupInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// Make sure all HTLCs are in the canceled state which in our case is
	// only the first one because the second HTLC was never added to the
	// invoice registry in the first place.
	require.Len(t, inv.Htlcs, 1)
	require.Equal(
		t, invpkg.HtlcStateCanceled, inv.Htlcs[getCircuitKey(1)].State,
	)
}

// testFailPartialAMPPayment tests the MPP timeout logic for AMP invoices. It
// makes sure that all HTLCs are cancelled if the full invoice amount is not
// received. Moreover it points out some TODOs to make AMP invoices more robust.
func testFailPartialAMPPayment(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	const (
		expiry    = uint32(testCurrentHeight + 20)
		numShards = 4
	)

	var (
		shardAmt = testInvoiceAmount / lnwire.MilliSatoshi(numShards)
		setID    [32]byte
		payAddr  [32]byte
	)
	_, err := rand.Read(payAddr[:])
	require.NoError(t, err)

	// Create an AMP invoice we are going to pay via a multi-part payment.
	ampInvoice := newInvoice(t, false, true)

	// An AMP invoice is referenced by the payment address.
	ampInvoice.Terms.PaymentAddr = payAddr

	_, err = ctx.registry.AddInvoice(
		ctxb, ampInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// Generate a random setID for the HTLCs.
	_, err = rand.Read(setID[:])
	require.NoError(t, err)

	htlcPayload1 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		// We are not interested in settling the AMP HTLC so we don't
		// use valid shares.
		amp: record.NewAMP([32]byte{1}, setID, 1),
	}

	// Send first HTLC which pays part of the invoice.
	hodlChan1 := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{1}, shardAmt, expiry, testCurrentHeight,
		getCircuitKey(1), hodlChan1, nil, htlcPayload1,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	htlcPayload2 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		// We are not interested in settling the AMP HTLC so we don't
		// use valid shares.
		amp: record.NewAMP([32]byte{2}, setID, 2),
	}

	// Send htlc 2 which should be added to the invoice as expected.
	hodlChan2 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{2}, shardAmt, expiry, testCurrentHeight,
		getCircuitKey(2), hodlChan2, nil, htlcPayload2,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	// Now time-out the HTLCs. The HoldDuration is 30 seconds after the
	// HTLC will be cancelled.
	currentTime := ctx.clock.Now()
	ctx.clock.SetTime(currentTime.Add(35 * time.Second))

	// Expect HLTC 1 to be canceled via the MPPTimeout fail resolution.
	select {
	case resolution := <-hodlChan1:
		htlcResolution, _ := resolution.(invpkg.HtlcResolution)
		failRes, ok := htlcResolution.(*invpkg.HtlcFailResolution)
		require.True(
			t, ok, "expected fail resolution, got: %T", resolution,
		)
		require.Equal(
			t, invpkg.ResultMppTimeout, failRes.Outcome,
			"expected MPPTimeout, got: %v", failRes.Outcome,
		)

	case <-time.After(testTimeoutLong):
		t.Fatal("timeout waiting for HTLC resolution")
	}

	// Expect HLTC 2 to be canceled via the MPPTimeout fail resolution.
	select {
	case resolution := <-hodlChan2:
		htlcResolution, _ := resolution.(invpkg.HtlcResolution)
		failRes, ok := htlcResolution.(*invpkg.HtlcFailResolution)
		require.True(
			t, ok, "expected fail resolution, got: %T", resolution,
		)
		require.Equal(
			t, invpkg.ResultMppTimeout, failRes.Outcome,
			"expected MPPTimeout, got: %v", failRes.Outcome,
		)

	case <-time.After(testTimeoutLong):
		t.Fatal("timeout waiting for HTLC resolution")
	}

	// The AMP invoice should still be open.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, inv.State, "expected "+
		"OPEN invoice")

	// Because one HTLC of the set was cancelled we expect the AMPState to
	// be set to canceled.
	ampState, ok := inv.AMPState[setID]
	require.True(t, ok, "expected AMPState to be set")
	require.Equal(t, invpkg.HtlcStateCanceled, ampState.State, "expected "+
		"AMPState CANCELED")

	// The following is a bug and should not be allowed because the sub
	// AMP invoice is already marked as canceled. However LND will accept
	// other HTLCs to the AMP sub-invoice.
	//
	// TODO(ziggie): Fix this bug.
	htlcPayload3 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		// We are not interested in settling the AMP HTLC so we don't
		// use valid shares.
		amp: record.NewAMP([32]byte{3}, setID, 3),
	}

	// Send htlc 3 which should be added to the invoice as expected.
	hodlChan3 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{3}, shardAmt, expiry, testCurrentHeight,
		getCircuitKey(3), hodlChan3, nil, htlcPayload3,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	// TODO(ziggie): This is a race condition between the invoice being
	// cancelled and the htlc being added to the invoice. If we do not wait
	// here until the HTLC is added to the invoice, the test might fail
	// because the HTLC will not be resolved.
	require.Eventuallyf(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return len(inv.Htlcs) == 3
	}, testTimeout, time.Millisecond*100, "HTLC 3 not added to invoice")

	// Now also let the invoice expire the invoice expiry is 1 hour.
	currentTime = ctx.clock.Now()
	ctx.clock.SetTime(currentTime.Add(1 * time.Minute))

	// Expect HLTC 3 to be canceled either via the cancelation of the
	// invoice or because the MPP timeout kicks in.
	select {
	case resolution := <-hodlChan3:
		htlcResolution, _ := resolution.(invpkg.HtlcResolution)
		failRes, ok := htlcResolution.(*invpkg.HtlcFailResolution)
		require.True(
			t, ok, "expected fail resolution, got: %T", resolution,
		)
		require.Equal(
			t, invpkg.ResultMppTimeout, failRes.Outcome,
			"expected MPPTimeout, got: %v", failRes.Outcome,
		)

	case <-time.After(testTimeoutLong):
		t.Fatal("timeout waiting for HTLC resolution")
	}

	// expire the invoice here.
	currentTime = ctx.clock.Now()
	ctx.clock.SetTime(currentTime.Add(61 * time.Minute))

	require.Eventuallyf(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return inv.State == invpkg.ContractCanceled
	}, testTimeout, time.Millisecond*100, "invoice not canceled")

	// Fetch the invoice again and compare the number of cancelled HTLCs.
	inv, err = ctx.registry.LookupInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// Make sure all HTLCs are in the cancelled state.
	require.Len(t, inv.Htlcs, 3)
	for _, htlc := range inv.Htlcs {
		require.Equal(t, invpkg.HtlcStateCanceled, htlc.State,
			"expected HTLC to be canceled")
	}
}

// testCancelAMPInvoicePendingHTLCs tests the case where an AMP invoice is
// canceled and the remaining HTLCs are also canceled so that no HTLCs are left
// in the accepted state.
func testCancelAMPInvoicePendingHTLCs(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	const (
		expiry    = uint32(testCurrentHeight + 20)
		numShards = 4
	)

	var (
		shardAmt = testInvoiceAmount / lnwire.MilliSatoshi(numShards)
		payAddr  [32]byte
	)
	_, err := rand.Read(payAddr[:])
	require.NoError(t, err)

	// Create an AMP invoice we are going to pay via a multi-part payment.
	ampInvoice := newInvoice(t, false, true)

	// An AMP invoice is referenced by the payment address.
	ampInvoice.Terms.PaymentAddr = payAddr

	_, err = ctx.registry.AddInvoice(
		ctxb, ampInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	htlcPayloadSet1 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		// We are not interested in settling the AMP HTLC so we don't
		// use valid shares.
		amp: record.NewAMP([32]byte{1}, [32]byte{1}, 1),
	}

	// Send first HTLC which pays part of the invoice.
	hodlChan1 := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{1}, shardAmt, expiry, testCurrentHeight,
		getCircuitKey(1), hodlChan1, nil, htlcPayloadSet1,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	htlcPayloadSet2 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		// We are not interested in settling the AMP HTLC so we don't
		// use valid shares.
		amp: record.NewAMP([32]byte{2}, [32]byte{2}, 1),
	}

	// Send htlc 2 which should be added to the invoice as expected.
	hodlChan2 := make(chan interface{}, 1)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{2}, shardAmt, expiry, testCurrentHeight,
		getCircuitKey(2), hodlChan2, nil, htlcPayloadSet2,
	)
	require.NoError(t, err)
	require.Nil(t, resolution, "did not expect direct resolution")

	require.Eventuallyf(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return len(inv.Htlcs) == 2
	}, testTimeout, time.Millisecond*100, "HTLCs not added to invoice")

	// expire the invoice here.
	ctx.clock.SetTime(testTime.Add(65 * time.Minute))

	// Expect HLTC 1 to be canceled via the MPPTimeout fail resolution.
	select {
	case resolution := <-hodlChan1:
		htlcResolution, _ := resolution.(invpkg.HtlcResolution)
		_, ok := htlcResolution.(*invpkg.HtlcFailResolution)
		require.True(
			t, ok, "expected fail resolution, got: %T", resolution,
		)

	case <-time.After(testTimeout):
		t.Fatal("timeout waiting for HTLC resolution")
	}

	// Expect HLTC 2 to be canceled via the MPPTimeout fail resolution.
	select {
	case resolution := <-hodlChan2:
		htlcResolution, _ := resolution.(invpkg.HtlcResolution)
		_, ok := htlcResolution.(*invpkg.HtlcFailResolution)
		require.True(
			t, ok, "expected fail resolution, got: %T", resolution,
		)

	case <-time.After(testTimeout):
		t.Fatal("timeout waiting for HTLC resolution")
	}

	require.Eventuallyf(t, func() bool {
		inv, err := ctx.registry.LookupInvoice(
			ctxb, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		return inv.State == invpkg.ContractCanceled
	}, testTimeout, time.Millisecond*100, "invoice not canceled")

	// Fetch the invoice again and compare the number of cancelled HTLCs.
	inv, err := ctx.registry.LookupInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// Make sure all HTLCs are in the cancelled state.
	require.Len(t, inv.Htlcs, 2)
	for _, htlc := range inv.Htlcs {
		require.Equal(t, invpkg.HtlcStateCanceled, htlc.State,
			"expected HTLC to be canceled")
	}
}

// testAmpReconstructionFailCancelsSetOnly tests that an AMP set which fails
// reconstruction only cancels that set: the invoice stays open and
// concurrently accepted sets from other payers remain intact and settleable.
func testAmpReconstructionFailCancelsSetOnly(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	const expiry = uint32(testCurrentHeight + 20)

	var payAddr [32]byte
	_, err := rand.Read(payAddr[:])
	require.NoError(t, err)

	// Create a reusable static AMP invoice.
	ampInvoice := newInvoice(t, false, true)
	ampInvoice.Terms.PaymentAddr = payAddr

	_, err = ctx.registry.AddInvoice(
		ctxb, ampInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// Payer A starts a two-shard payment under setID A with valid AMP
	// shares.
	var sharer amp.Sharer
	sharer, err = amp.NewSeedSharer()
	require.NoError(t, err)

	left, sharer, err := sharer.Split()
	require.NoError(t, err)

	var setIDA [32]byte
	_, err = rand.Read(setIDA[:])
	require.NoError(t, err)

	childA0 := left.Child(0)
	childA1 := sharer.Child(1)

	hodlChanA0 := make(chan interface{}, 1)
	payloadA0 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		amp: record.NewAMP(childA0.Share, setIDA, 0),
	}

	// The first shard is incomplete, so it is accepted and hodl'd without
	// any reconstruction attempt.
	res, err := ctx.registry.NotifyExitHopHtlc(
		childA0.Hash, testInvoiceAmount/2, expiry, testCurrentHeight,
		getCircuitKey(1), hodlChanA0, nil, payloadA0,
	)
	require.NoError(t, err)
	require.Nil(t, res, "payer A partial HTLC should be hodl'd")

	// Payer B sends a complete-value set under a different setID with a
	// blank root share, which fails reconstruction. This must only fail
	// that set, not cancel the invoice.
	var setIDB [32]byte
	_, err = rand.Read(setIDB[:])
	require.NoError(t, err)

	payloadB := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		amp: record.NewAMP([32]byte{}, setIDB, 0),
	}

	res, err = ctx.registry.NotifyExitHopHtlc(
		lntypes.Hash{2}, testInvoiceAmount, expiry, testCurrentHeight,
		getCircuitKey(2), nil, nil, payloadB,
	)
	require.NoError(t, err)
	require.NotNil(t, res, "invalid HTLC should fail directly")
	checkFailResolution(t, res, invpkg.ResultAmpReconstruction)

	// The invoice must remain open, and payer A's accepted HTLC must be
	// untouched.
	inv, err := ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, inv.State,
		"invoice must stay open on set-local reconstruction failure")

	htlcA0, ok := inv.Htlcs[getCircuitKey(1)]
	require.True(t, ok)
	require.Equal(t, invpkg.HtlcStateAccepted, htlcA0.State,
		"concurrent set's HTLC must remain accepted")

	// Payer A's set can still complete and settle.
	payloadA1 := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		amp: record.NewAMP(childA1.Share, setIDA, 1),
	}

	res, err = ctx.registry.NotifyExitHopHtlc(
		childA1.Hash, testInvoiceAmount/2, expiry, testCurrentHeight,
		getCircuitKey(3), nil, nil, payloadA1,
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	checkSettleResolution(t, res, childA1.Preimage)

	// The first shard of payer A's set is settled as well.
	resolution, ok := (<-hodlChanA0).(invpkg.HtlcResolution)
	require.True(t, ok)
	require.NotNil(t, resolution)
	checkSettleResolution(t, resolution, childA0.Preimage)

	inv, err = ctx.registry.LookupInvoice(ctxb, testInvoicePaymentHash)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractOpen, inv.State,
		"AMP invoice remains open after settling a set")
	require.Equal(
		t, invpkg.HtlcStateSettled, inv.AMPState[setIDA].State,
	)
}

// testPendingSettleOnChainLoss asserts that an invoice whose only htlc the
// payer reclaims on chain after we released the preimage is canceled rather
// than reported as paid.
func testPendingSettleOnChainLoss(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	// Arrange an ordinary invoice and both subscription forms so a lost
	// released HTLC cannot leak a successful settlement notification.
	ctx := newTestContext(t, nil, makeDB)
	ctxb := t.Context()

	allSubscriptions, err := ctx.registry.SubscribeNotifications(ctxb, 0, 0)
	require.NoError(t, err)
	defer allSubscriptions.Cancel()

	testInvoice := newInvoice(t, false, false)
	_, err = ctx.registry.AddInvoice(
		ctxb, testInvoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	<-allSubscriptions.NewInvoices

	subscription, err := ctx.registry.SubscribeSingleInvoice(
		ctxb, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	defer subscription.Cancel()

	update := <-subscription.Updates
	require.Equal(t, invpkg.ContractOpen, update.State)

	// Act by releasing its preimage, then deliver the payer's final reclaim
	// below through the same outcome channel used by the link and resolver.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), nil, nil, testPayload,
	)
	require.NoError(t, err)
	checkSettleResolution(t, resolution, testInvoicePreimage)

	// The subscription was registered after the invoice was added, so it
	// can receive the add event in addition to its backlog. Skip any
	// further open updates.
	update = <-subscription.Updates
	for update.State == invpkg.ContractOpen {
		update = <-subscription.Updates
	}
	require.Equal(t, invpkg.ContractPendingSettle, update.State)

	// The payer reclaims the htlc on chain.
	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	ctx.finalizeHtlc(ref, getCircuitKey(0), false)

	// Assert cancellation removes provisional credit and allocates no
	// index, keeping failed releases out of paid notifications.
	update = <-subscription.Updates
	require.Equal(t, invpkg.ContractCanceled, update.State)
	require.Zero(t, update.AmtPaid)
	require.Zero(t, update.SettleIndex)
	require.Equal(
		t, invpkg.HtlcStateFailed,
		update.Htlcs[getCircuitKey(0)].State,
	)

	// Subscribers to all invoices never see the invoice as settled.
	select {
	case inv := <-allSubscriptions.SettledInvoices:
		t.Fatalf("unexpected settled invoice: %v", inv)
	case <-time.After(100 * time.Millisecond):
	}
}

// testPendingSettleDuplicateReconcileOnStart checks that recovery discovers
// pending duplicates beneath a settled parent without allocating another index.
func testPendingSettleDuplicateReconcileOnStart(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Arrange an already-paid invoice with a later released duplicate.
	// Only the duplicate's failure becomes known while the registry is off.
	db, testClock := makeDB(t)
	invoice := newInvoice(t, false, false)
	_, err := db.AddInvoice(t.Context(), invoice, testInvoicePaymentHash)
	require.NoError(t, err)
	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	_, err = settleInvoice(db, ref, 0, testInvoiceAmount)
	require.NoError(t, err)
	key := invpkg.CircuitKey{HtlcID: 1}
	htlcs := map[invpkg.CircuitKey]*invpkg.HtlcAcceptDesc{
		key: {
			Amt:           testInvoiceAmount,
			CustomRecords: make(record.CustomSet),
		},
	}
	_, err = db.UpdateInvoice(t.Context(), ref, nil,
		func(*invpkg.Invoice) (*invpkg.InvoiceUpdateDesc, error) {
			return &invpkg.InvoiceUpdateDesc{
				UpdateType: invpkg.AddHTLCsUpdate,
				AddHtlcs:   htlcs,
			}, nil
		},
	)
	require.NoError(t, err)
	// The ordinary pending query excludes a paid parent, while recovery
	// must still discover its later child awaiting a final outcome.
	pending, err := db.FetchPendingInvoices(t.Context())
	require.NoError(t, err)
	require.NotContains(t, pending, testInvoicePaymentHash)
	released, err := db.FetchPendingSettleInvoices(t.Context())
	require.NoError(t, err)
	require.Contains(t, released, testInvoicePaymentHash)

	source := newMockFinalHtlcSource(t)
	source.On("LookupFinalHtlcs", mock.Anything).Unset()
	source.On("LookupFinalHtlcs", []invpkg.CircuitKey{key}).Return(
		map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome{
			key: {
				Key:     key,
				Settled: false,
			},
		}, nil,
	).Once()
	cfg := defaultRegistryConfig()
	cfg.FinalHtlcSource = source

	// Act by starting the registry, which must discover pending children
	// even though the ordinary pending-invoice query excludes their parent.
	ctx := newTestContext(t, &cfg,
		func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return db, testClock
		},
	)

	// Assert that only the duplicate loses credit; the original payment
	// and its first settlement index survive the recovery unchanged.
	stored, err := ctx.registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractSettled, stored.State)
	require.Equal(t, testInvoiceAmount, stored.AmtPaid)
	require.EqualValues(t, 1, stored.SettleIndex)
	require.Equal(t, invpkg.HtlcStateFailed, stored.Htlcs[key].State)
}

// failingFinalizeDB arranges transient write failures while delegating all
// successful operations to the actual backend under test.
type failingFinalizeDB struct {
	invpkg.InvoiceDB
	mock.Mock
}

// UpdateInvoice returns the arranged error before touching storage, or runs
// the actual invoice transaction so the test exercises real finalization.
func (f *failingFinalizeDB) UpdateInvoice(ctx context.Context,
	ref invpkg.InvoiceRef, setID *invpkg.SetID,
	callback invpkg.InvoiceUpdateCallback) (*invpkg.Invoice, error) {

	args := f.Called(ctx, ref, setID, callback)
	if err := args.Error(0); err != nil {
		return nil, err
	}

	return f.InvoiceDB.UpdateInvoice(ctx, ref, setID, callback)
}

// Embedding the backend keeps failure injection local to invoice writes.
var _ invpkg.InvoiceDB = (*failingFinalizeDB)(nil)

// testPendingSettleRetryFailedWrite checks that a single delivered outcome
// survives transient invoice-write failures without waiting for a channel scan.
func testPendingSettleRetryFailedWrite(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// Arrange a successful release, one failed finalization write, and
	// one successful retry on the real backend. A long reconciliation
	// interval ensures that the live-event retry provides the recovery.
	cfg := defaultRegistryConfig()
	cfg.SettleReconcileInterval = time.Hour
	ctx := newTestContext(t, &cfg,
		func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			db, testClock := makeDB(t)
			faultDB := &failingFinalizeDB{
				InvoiceDB: db,
			}
			ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
			args := []interface{}{
				mock.Anything, ref, (*invpkg.SetID)(nil),
				mock.Anything,
			}
			faultDB.On("UpdateInvoice", args...).Return(nil).Once()
			faultDB.On("UpdateInvoice", args...).Return(
				errors.New("invoice write unavailable"),
			).Once()
			faultDB.On("UpdateInvoice", args...).Return(nil).Once()
			t.Cleanup(func() {
				faultDB.AssertExpectations(t)
			})

			return faultDB, testClock
		},
	)
	invoice := newInvoice(t, false, false)
	_, err := ctx.registry.AddInvoice(
		t.Context(), invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), nil, nil, testPayload,
	)
	require.NoError(t, err)
	checkSettleResolution(t, resolution, testInvoicePreimage)

	// Act by delivering the outcome exactly once. The fixture waits for
	// the actual stored child to become final rather than counting calls.
	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	ctx.finalizeHtlc(ref, getCircuitKey(0), true)

	// Assert that retries produce final credit with only one index.
	stored, err := ctx.registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractSettled, stored.State)
	require.Equal(t, testInvoiceAmount, stored.AmtPaid)
	require.EqualValues(t, 1, stored.SettleIndex)
}

// testPendingSettleInferOnTick checks that channel-only completion is picked
// up while running, without requiring a second registry restart.
func testPendingSettleInferOnTick(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	tests := []struct {
		name       string
		startupErr error
	}{
		{
			name: "empty startup evidence",
		},
		{
			name:       "failed startup evidence",
			startupErr: errors.New("channel source unavailable"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange either empty or failed startup evidence. Gate
			// next scan to observe pending state before supplying
			// channel completion without a live outcome event.
			db, testClock := makeDB(t)
			invoice := newInvoice(t, false, false)
			_, err := db.AddInvoice(
				t.Context(), invoice, testInvoicePaymentHash,
			)
			require.NoError(t, err)
			ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
			_, err = db.UpdateInvoice(t.Context(), ref, nil,
				getUpdateInvoice(0, testInvoiceAmount))
			require.NoError(t, err)
			key := invpkg.CircuitKey{HtlcID: 0}
			source := newMockFinalHtlcSource(t)
			source.On("InferFinalHtlcs", mock.Anything).Unset()
			source.On("InferFinalHtlcs", []invpkg.CircuitKey{key}).
				Return(nil, test.startupErr).Once()
			entered := make(chan struct{})
			release := make(chan struct{})
			source.On(
				"InferFinalHtlcs", []invpkg.CircuitKey{key},
			).Run(
				func(mock.Arguments) {
					close(entered)
					<-release
				},
			).Return(map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome{
				key: {
					Key:     key,
					Settled: true,
				},
			}, nil).Once()
			cfg := defaultRegistryConfig()
			cfg.FinalHtlcSource = source
			cfg.SettleReconcileInterval = 10 * time.Millisecond
			ctx := newTestContext(t, &cfg,
				func(*testing.T) (invpkg.InvoiceDB,
					*clock.TestClock) {

					return db, testClock
				},
			)
			t.Cleanup(func() {
				close(release)
			})

			// Act by waiting for the existing periodic scan. Before
			// it finishes, confirm unresolved evidence has not
			// credited the invoice.
			select {
			case <-entered:
			case <-time.After(testTimeout):
				t.Fatal("periodic channel scan did not run")
			}
			stored, err := ctx.registry.LookupInvoice(
				t.Context(), testInvoicePaymentHash,
			)
			require.NoError(t, err)
			require.Equal(
				t, invpkg.ContractPendingSettle, stored.State,
			)
			require.Zero(t, stored.SettleIndex)
			release <- struct{}{}
			ctx.waitHtlcFinal(ref, key)

			// Assert completion on this registry using only channel
			// evidence and the timer/subscription lifecycle.
			stored, err = ctx.registry.LookupInvoice(
				t.Context(), testInvoicePaymentHash,
			)
			require.NoError(t, err)
			require.Equal(t, invpkg.ContractSettled, stored.State)
			require.Equal(t, testInvoiceAmount, stored.AmtPaid)
			require.EqualValues(t, 1, stored.SettleIndex)
		})
	}
}

// testPendingSettleRecordedOutcomeWins checks immediate startup inference,
// concurrent durable failures and read errors without false payment credit.
func testPendingSettleRecordedOutcomeWins(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	tests := []struct {
		name          string
		recheckErr    error
		recordFailure bool
		wantIndex     uint64
		wantHtlcState invpkg.HtlcState
		wantState     invpkg.ContractState
		wantAmount    lnwire.MilliSatoshi
	}{
		{
			name:          "failure recorded during scan",
			recordFailure: true,
			wantHtlcState: invpkg.HtlcStateFailed,
			wantState:     invpkg.ContractCanceled,
		},
		{
			name:          "record recheck fails",
			recordFailure: true,
			wantHtlcState: invpkg.HtlcStatePendingSettle,
			recheckErr:    errors.New("outcome store unavailable"),
			wantState:     invpkg.ContractPendingSettle,
			wantAmount:    testInvoiceAmount,
		},
		{
			name:          "no recorded outcome",
			wantState:     invpkg.ContractSettled,
			wantAmount:    testInvoiceAmount,
			wantIndex:     1,
			wantHtlcState: invpkg.HtlcStateSettled,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a released HTLC with no initial record. The
			// channel scan then infers success; the following read
			// reveals a concurrent failure, fails, or confirms that
			// no recorded result overrides inferred success.
			db, testClock := makeDB(t)
			invoice := newInvoice(t, false, false)
			_, err := db.AddInvoice(
				t.Context(), invoice, testInvoicePaymentHash,
			)
			require.NoError(t, err)
			ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
			_, err = db.UpdateInvoice(t.Context(), ref, nil,
				getUpdateInvoice(0, testInvoiceAmount))
			require.NoError(t, err)
			key := invpkg.CircuitKey{HtlcID: 0}
			keys := []invpkg.CircuitKey{key}
			source := newMockFinalHtlcSource(t)
			source.On("LookupFinalHtlcs", mock.Anything).Unset()
			source.On("InferFinalHtlcs", mock.Anything).Unset()
			source.On("LookupFinalHtlcs", keys).
				Return(nil, nil).Once()
			source.On("InferFinalHtlcs", keys).Return(
				map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome{
					key: {
						Key:     key,
						Settled: true,
					},
				}, nil,
			).Once()
			// Negative rows acquire a durable failure during
			// inference. The positive row keeps immediate startup
			// success when the second lookup still has no record.
			recorded := make(
				map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome,
			)
			if test.recordFailure {
				recorded[key] = invpkg.FinalHtlcOutcome{
					Key:     key,
					Settled: false,
				}
			}
			source.On("LookupFinalHtlcs", keys).
				Return(recorded, test.recheckErr).Once()
			cfg := defaultRegistryConfig()
			cfg.FinalHtlcSource = source
			cfg.SettleReconcileInterval = time.Hour

			// Act through startup, which executes the controlled
			// record/scan/recheck sequence before accepting
			// traffic.
			ctx := newTestContext(t, &cfg,
				func(*testing.T) (invpkg.InvoiceDB,
					*clock.TestClock) {

					return db, testClock
				},
			)

			// Assert failure removes credit and a read error leaves
			// work pending. Only the no-record row receives
			// credit and its first settlement index.
			stored, err := ctx.registry.LookupInvoice(
				t.Context(), testInvoicePaymentHash,
			)
			require.NoError(t, err)
			require.Equal(t, test.wantState, stored.State)
			require.Equal(t, test.wantAmount, stored.AmtPaid)
			require.Equal(t, test.wantIndex, stored.SettleIndex)
			require.Equal(
				t, test.wantHtlcState, stored.Htlcs[key].State,
			)
		})
	}
}
