-- name: InsertOffer :one
INSERT INTO offers (
    hash, encoded, created_at, key_epoch
) VALUES (
    $1, $2, $3, $4
) RETURNING id;

-- name: GetOfferByHash :one
SELECT *
FROM offers
WHERE hash = $1;

-- name: ListOffers :many
-- ListOffers returns the offers whose id is greater than id_cursor, in
-- ascending id order. id_cursor is an exclusive lower bound for cursor-based
-- pagination.
SELECT *
FROM offers
WHERE id > @id_cursor
ORDER BY id ASC
LIMIT @num_limit;

-- name: DisableOffer :execrows
-- DisableOffer marks the offer with the given offer hash as disabled and
-- returns the number of rows that matched it.
UPDATE offers
SET is_disabled = TRUE
WHERE hash = $1;

-- name: EnableOffer :execrows
-- EnableOffer marks the offer with the given offer hash as enabled and
-- returns the number of rows that matched it.
UPDATE offers
SET is_disabled = FALSE
WHERE hash = $1;
