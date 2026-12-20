package invoices

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lightningnetwork/lnd/sqldb/sqlc"
)

// AMPRowKeyMigrationQueries holds the queries that MigrateAMPRowKeys runs.
type AMPRowKeyMigrationQueries interface {
	// FetchSpontaneousAMPInvoiceKeys returns the id, hash and payment
	// address of the spontaneous AMP invoices after a cursor.
	FetchSpontaneousAMPInvoiceKeys(ctx context.Context,
		arg sqlc.FetchSpontaneousAMPInvoiceKeysParams) (
		[]sqlc.FetchSpontaneousAMPInvoiceKeysRow, error)

	// GetInvoiceByHash returns the invoice stored under a hash.
	GetInvoiceByHash(ctx context.Context, hash []byte) (sqlc.Invoice,
		error)

	// UpdateInvoiceHash sets the hash of an invoice.
	UpdateInvoiceHash(ctx context.Context,
		arg sqlc.UpdateInvoiceHashParams) (int64, error)
}

// MigrateAMPRowKeys stores each invoice that the invoice registry created for
// a spontaneous AMP payment (an AMP invoice with a payment address and no
// payment request) under AMPRowKey of its payment address. Such an invoice
// was stored under the payment hash of the first HTLC of its payment, which
// the sender chose. The invoice is found by payment address and set ID, so no
// lookup depends on that hash, and the migration frees it for other invoices.
//
// An invoice already under its row key is left as is, so the migration can
// run again. If another invoice already holds the row key, which needs a
// SHA256 collision, the invoice keeps its hash and a warning is logged.
func MigrateAMPRowKeys(ctx context.Context, tx AMPRowKeyMigrationQueries,
	batchSize int32) error {

	if batchSize <= 0 {
		return fmt.Errorf("invalid batch size %d", batchSize)
	}

	var (
		cursor   int64
		migrated int
		skipped  int
	)
	for {
		rows, err := tx.FetchSpontaneousAMPInvoiceKeys(
			ctx, sqlc.FetchSpontaneousAMPInvoiceKeysParams{
				IDCursor: cursor,
				NumLimit: batchSize,
			},
		)
		if err != nil {
			return fmt.Errorf("unable to fetch spontaneous AMP "+
				"invoices: %w", err)
		}

		for _, row := range rows {
			cursor = row.ID

			done, err := migrateAMPRowKey(ctx, tx, row)
			if err != nil {
				return err
			}
			if done {
				migrated++
			} else {
				skipped++
			}
		}

		if len(rows) < int(batchSize) {
			break
		}
	}

	log.Infof("Stored %d spontaneous AMP invoices under their row key, "+
		"left %d as they were", migrated, skipped)

	return nil
}

// migrateAMPRowKey stores the spontaneous AMP invoice of row under its row
// key. It returns false if it leaves the invoice as it is.
func migrateAMPRowKey(ctx context.Context, tx AMPRowKeyMigrationQueries,
	row sqlc.FetchSpontaneousAMPInvoiceKeysRow) (bool, error) {

	if len(row.PaymentAddr) != len(BlankPayAddr) {
		log.Warnf("Spontaneous AMP invoice (id=%d) has a payment "+
			"address of %d bytes, keeping its hash", row.ID,
			len(row.PaymentAddr))

		return false, nil
	}

	var payAddr [32]byte
	copy(payAddr[:], row.PaymentAddr)
	key := AMPRowKey(payAddr)

	// An invoice under its row key was added by a registry that uses the
	// key, or by an earlier run of the migration.
	if bytes.Equal(row.Hash, key[:]) {
		return false, nil
	}

	// The hash column is unique. Check for a holder of the key first, as
	// a failed update would abort the transaction on Postgres.
	holder, err := tx.GetInvoiceByHash(ctx, key[:])
	switch {
	case err == nil:
		log.Warnf("Row key %v of spontaneous AMP invoice (id=%d) is "+
			"held by invoice (id=%d), keeping its hash", key,
			row.ID, holder.ID)

		return false, nil

	case errors.Is(err, sql.ErrNoRows):

	default:
		return false, fmt.Errorf("unable to look up invoice by row "+
			"key %v: %w", key, err)
	}

	n, err := tx.UpdateInvoiceHash(ctx, sqlc.UpdateInvoiceHashParams{
		ID:   row.ID,
		Hash: key[:],
	})
	if err != nil {
		return false, fmt.Errorf("unable to set row key of "+
			"spontaneous AMP invoice (id=%d): %w", row.ID, err)
	}
	if n != 1 {
		return false, fmt.Errorf("setting row key of spontaneous "+
			"AMP invoice (id=%d) updated %d rows", row.ID, n)
	}

	return true, nil
}
