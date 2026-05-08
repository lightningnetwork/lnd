package contractcourt

import "github.com/btcsuite/btcd/txscript/v2"

// maxValidLockTimeHeight is the exclusive upper bound for an HTLC expiry that
// Bitcoin interprets as a block height.
const maxValidLockTimeHeight = uint32(txscript.LockTimeThreshold)

// isTimestampExpiry reports whether Bitcoin interprets an HTLC expiry as a Unix
// timestamp. New HTLCs cannot enter this state, but persisted HTLCs created by
// older versions still require recovery handling.
func isTimestampExpiry(refundTimeout uint32) bool {
	return refundTimeout >= maxValidLockTimeHeight
}

// effectiveExpiryHeight clamps a historical timestamp expiry to the current
// height for incoming preimage-claim urgency.
func effectiveExpiryHeight(refundTimeout, currentHeight uint32) uint32 {
	if isTimestampExpiry(refundTimeout) {
		return currentHeight
	}

	return refundTimeout
}
