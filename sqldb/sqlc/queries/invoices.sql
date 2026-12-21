-- name: InsertInvoice :one
INSERT INTO invoices (
    hash, preimage, memo, amount_msat, cltv_delta, expiry, payment_addr, 
    payment_request, payment_request_hash, state, amount_paid_msat, is_amp,
    is_hodl, is_keysend, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
) RETURNING id;

-- name: InsertMigratedInvoice :one
INSERT INTO invoices (
    hash, preimage, settle_index, settled_at, memo, amount_msat, cltv_delta, 
    expiry, payment_addr, payment_request, payment_request_hash, state, 
    amount_paid_msat, is_amp, is_hodl, is_keysend, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17
) RETURNING id;


-- name: InsertInvoiceFeature :exec
INSERT INTO invoice_features (
    invoice_id, feature
) VALUES (
    $1, $2
);

-- name: GetInvoiceFeatures :many
SELECT *
FROM invoice_features
WHERE invoice_id = $1;

-- name: GetInvoiceByHash :one
SELECT i.*
FROM invoices i
WHERE i.hash = $1;

-- name: GetInvoiceByAddr :one
SELECT i.*
FROM invoices i
WHERE i.payment_addr = $1;

-- name: GetInvoiceBySetID :many
-- TODO(ziggie): This query can only return one invoice if the set_id is 
-- the primary key of amp_sub_invoices table.
SELECT i.*
FROM invoices i
INNER JOIN amp_sub_invoices a 
ON i.id = a.invoice_id AND a.set_id = $1;

-- name: FetchPendingInvoices :many
-- FetchPendingInvoices returns all invoices in a pending state (open,
-- accepted or pending settle). The invoices_state_idx index on the state column
-- makes this a fast index scan rather than a full table scan. id_cursor is an
-- exclusive lower bound on the primary key used for cursor-based pagination;
-- the caller must supply 0 when starting from the beginning.
SELECT
    invoices.*
FROM invoices
WHERE state IN (0, 3, 4) -- 0 = ContractOpen, 3 = ContractAccepted, 4 = ContractPendingSettle
  AND id > @id_cursor
ORDER BY id ASC
LIMIT @num_limit;

-- name: FetchPendingSettleInvoices :many
-- FetchPendingSettleInvoices returns all invoices containing at least one HTLC
-- whose final outcome is still pending, including children of settled parents.
-- The parent-state pending filter cannot recover those duplicate payments.
-- id_cursor is an exclusive lower bound for cursor-based pagination.
SELECT
    invoices.*
FROM invoices
INNER JOIN (
    SELECT DISTINCT invoice_id
    FROM invoice_htlcs
    WHERE state = 3 -- HtlcStatePendingSettle
) pending_settle ON pending_settle.invoice_id = invoices.id
WHERE invoices.id > @id_cursor
ORDER BY invoices.id ASC
LIMIT @num_limit;

-- name: FilterInvoicesBySettleIndex :many
-- FilterInvoicesBySettleIndex returns settled invoices whose settle_index is
-- greater than or equal to the given value, ordered by id. The caller must
-- always supply a concrete lower bound so the invoices_settle_index_idx index
-- can be used. id_cursor is an exclusive lower bound on the primary key used
-- for cursor-based pagination; the caller must supply 0 when starting from
-- the beginning.
SELECT
    invoices.*
FROM invoices
WHERE settle_index >= @settle_index_get
  AND id > @id_cursor
ORDER BY id ASC
LIMIT @num_limit;

-- name: FilterInvoicesByAddIndex :many
-- FilterInvoicesByAddIndex returns invoices whose add_index (primary key id)
-- is greater than or equal to the given value, ordered by id. Because id is
-- the primary key, this is always an efficient range scan on the clustered
-- index. For cursor-based pagination the caller advances add_index_get to
-- last_returned_id + 1 on each subsequent page.
SELECT
    invoices.*
FROM invoices
WHERE id >= @add_index_get
ORDER BY id ASC
LIMIT @num_limit;

-- name: FilterInvoicesForward :many
-- FilterInvoicesForward returns invoices in ascending id order. All parameters
-- are non-nullable so the planner always sees plain range predicates and can
-- use the primary-key index. For cursor-based pagination the caller advances
-- add_index_get to last_returned_id + 1 on each subsequent page. The caller
-- is responsible for supplying Go-side defaults when a filter is not needed:
--   add_index_get  → 1                             (first valid invoice id)
--   created_after  → time.Unix(0, 0).UTC()         (epoch – before any invoice)
--   created_before → time.Date(9999, …)             (far future – no upper cap)
--   pending_only   → false                          (include all states)
SELECT
    invoices.*
FROM invoices
WHERE id >= @add_index_get
  AND (NOT @pending_only OR state IN (0, 3, 4)) -- 0 = ContractOpen, 3 = ContractAccepted, 4 = ContractPendingSettle
  AND created_at >= @created_after
  AND created_at < @created_before
ORDER BY id ASC
LIMIT @num_limit;

-- name: FilterInvoicesReverse :many
-- FilterInvoicesReverse is the descending counterpart of FilterInvoicesForward.
-- It returns invoices in descending id order. For cursor-based pagination the
-- caller advances add_index_let to last_returned_id - 1 on each subsequent
-- page; pass math.MaxInt64 to start from the most recent invoice. See
-- FilterInvoicesForward for the expected Go-side defaults.
SELECT
    invoices.*
FROM invoices
WHERE id <= @add_index_let
  AND (NOT @pending_only OR state IN (0, 3, 4)) -- 0 = ContractOpen, 3 = ContractAccepted, 4 = ContractPendingSettle
  AND created_at >= @created_after
  AND created_at < @created_before
ORDER BY id DESC
LIMIT @num_limit;

-- name: UpdateInvoiceState :execresult
UPDATE invoices
SET state = $2,
    preimage = COALESCE(preimage, $3),
    settle_index = COALESCE(settle_index, $4),
    settled_at = COALESCE(settled_at, $5)
WHERE id = $1;

-- name: UpdateInvoiceAmountPaid :execresult
UPDATE invoices
SET amount_paid_msat = $2
WHERE id = $1;

-- name: FetchSpontaneousAMPInvoiceKeys :many
-- FetchSpontaneousAMPInvoiceKeys returns the id, hash and payment address of
-- the invoices that the invoice registry created for spontaneous AMP payments:
-- AMP invoices with a payment address and no payment request. An AMP invoice
-- added over RPC always has a payment request. id_cursor is an exclusive lower
-- bound on the primary key for cursor-based pagination.
SELECT id, hash, payment_addr
FROM invoices
WHERE is_amp = TRUE
  AND (payment_request IS NULL OR payment_request = '')
  AND payment_addr IS NOT NULL
  AND id > @id_cursor
ORDER BY id ASC
LIMIT @num_limit;

-- name: UpdateInvoiceHash :execrows
UPDATE invoices
SET hash = $2
WHERE id = $1;

-- name: NextInvoiceSettleIndex :one
UPDATE invoice_sequences SET current_value = current_value + 1
WHERE name = 'settle_index'
RETURNING current_value;

-- name: DeleteInvoice :execresult
DELETE 
FROM invoices 
WHERE (
    id = sqlc.narg('add_index') OR 
    sqlc.narg('add_index') IS NULL
) AND (
    hash = sqlc.narg('hash') OR 
    sqlc.narg('hash') IS NULL
) AND (
    settle_index = sqlc.narg('settle_index') OR 
    sqlc.narg('settle_index') IS NULL
) AND (
    payment_addr = sqlc.narg('payment_addr') OR
    sqlc.narg('payment_addr') IS NULL
);

-- name: DeleteCanceledInvoices :execresult
DELETE
FROM invoices
WHERE state = 2
  -- Keep ordinary release history even when every released HTLC failed.
  AND (is_amp OR NOT EXISTS (
    SELECT 1
    FROM invoice_htlcs
    WHERE invoice_id = invoices.id
      AND state IN (2, 4) -- HtlcStateSettled, HtlcStateFailed
  ))
  -- Keep every canceled BOLT 12 invoice, so that no later HTLC can rebuild
  -- it.
  AND NOT EXISTS (
    SELECT 1
    FROM bolt12_invoices
    WHERE invoice_id = invoices.id
  );

-- name: InsertInvoiceHTLC :one
INSERT INTO invoice_htlcs (
    htlc_id, chan_id, amount_msat, total_mpp_msat, accept_height, accept_time,
    expiry_height, state, resolve_time, invoice_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
) RETURNING id;

-- name: GetInvoiceHTLCs :many
SELECT *
FROM invoice_htlcs
WHERE invoice_id = $1;

-- name: UpdateInvoiceHTLC :exec
UPDATE invoice_htlcs 
SET state=$4, resolve_time=$5
WHERE htlc_id = $1 AND chan_id = $2 AND invoice_id = $3;

-- name: UpdateInvoiceHTLCs :exec
UPDATE invoice_htlcs 
SET state=$2, resolve_time=$3
WHERE invoice_id = $1 AND resolve_time IS NULL;

-- name: InsertInvoiceHTLCCustomRecord :exec
INSERT INTO invoice_htlc_custom_records (
    key, value, htlc_id 
) VALUES (
    $1, $2, $3
);

-- name: GetInvoiceHTLCCustomRecords :many
SELECT ihcr.htlc_id, key, value
FROM invoice_htlcs ih JOIN invoice_htlc_custom_records ihcr ON ih.id=ihcr.htlc_id 
WHERE ih.invoice_id = $1;

-- name: InsertKVInvoiceKeyAndAddIndex :exec
INSERT INTO invoice_payment_hashes (
    id, add_index
) VALUES (
    $1, $2
);

-- name: SetKVInvoicePaymentHash :exec
UPDATE invoice_payment_hashes
SET hash = $2
WHERE id = $1;

-- name: GetKVInvoicePaymentHashByAddIndex :one
SELECT hash
FROM invoice_payment_hashes
WHERE add_index = $1;

-- name: ClearKVInvoiceHashIndex :exec
DELETE FROM invoice_payment_hashes;
