-- key_epoch is the epoch of the path id key that made the offer path ids
-- of the offer. The node verifies a request on an offer path under the key
-- of this epoch. Offers made before the column existed used the path id key
-- derived from the node key, which is epoch 0.
ALTER TABLE offers ADD COLUMN key_epoch BIGINT NOT NULL DEFAULT 0;
