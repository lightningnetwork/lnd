-- name: InsertBolt12Invoice :exec
INSERT INTO bolt12_invoices (
    invoice_id, offer_id, envelope
) VALUES (
    $1, $2, $3
);

-- name: FetchBolt12Invoice :one
SELECT offer_id, envelope
FROM bolt12_invoices
WHERE invoice_id = $1;

-- name: DeleteCanceledNonBolt12Invoices :execresult
-- DeleteCanceledInvoices for a store with BOLT 12 on. It keeps canceled BOLT
-- 12 invoices, so that no later HTLC can rebuild them.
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
  AND NOT EXISTS (
    SELECT 1
    FROM bolt12_invoices
    WHERE invoice_id = invoices.id
  );
