package invoices

import (
	"crypto/sha256"

	"github.com/lightningnetwork/lnd/lntypes"
)

// ampRowKeyTag is the tag of the hash that keys the row of a spontaneous AMP
// invoice.
const ampRowKeyTag = "lnd/invoices/amp-row-key"

// AMPRowKey returns the hash that a spontaneous AMP invoice is stored under:
// SHA256 of a fixed tag followed by the invoice's payment address.
//
// The registry creates a spontaneous AMP invoice when the first HTLC of an AMP
// payment arrives without a matching invoice. The payment hash of that HTLC is
// chosen by the sender and is not verified at that point, so it does not key
// the row; the invoice is found by payment address and set ID instead. The
// input of the hash is longer than 32 bytes, so the key is not the hash of any
// 32 byte preimage, and it does not match the payment hash of any other
// invoice unless SHA256 collides.
func AMPRowKey(payAddr [32]byte) lntypes.Hash {
	h := sha256.New()
	h.Write([]byte(ampRowKeyTag))
	h.Write(payAddr[:])

	var key lntypes.Hash
	copy(key[:], h.Sum(nil))

	return key
}

// isSpontaneousAMP reports whether inv is an invoice that the registry created
// for a spontaneous AMP payment: an AMP invoice with a payment address and no
// payment request. An AMP invoice that was added over RPC always has a payment
// request.
func isSpontaneousAMP(inv *Invoice) bool {
	return inv.IsAMP() && len(inv.PaymentRequest) == 0 &&
		inv.Terms.PaymentAddr != BlankPayAddr
}
