package bolt12handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
)

// routeBlindingHMACKey is the HMAC key that BOLT 4 route blinding uses to turn
// a hop's shared secret into its blinding factor.
const routeBlindingHMACKey = "blinded_node_id"

// blindedKeyRef names the key behind the blinded_node_id that a route-blinding
// path creator assigned to this node for pathKey, the ephemeral key the
// message arrived under.
//
// The creator multiplied our identity key by a factor derived from the shared
// secret with pathKey. Only our identity key reproduces that secret, so only
// this node can derive the matching private key.
func blindedKeyRef(signer Signer, pathKey *btcec.PublicKey) (KeyRef, error) {
	if pathKey == nil {
		return KeyRef{}, fmt.Errorf("nil path key")
	}

	sharedSecret, err := signer.ECDH(pathKey)
	if err != nil {
		return KeyRef{}, fmt.Errorf("path key ECDH: %w", err)
	}

	mac := hmac.New(sha256.New, []byte(routeBlindingHMACKey))
	mac.Write(sharedSecret[:])

	return KeyRef{MulTweak: mac.Sum(nil)}, nil
}
