package rescan

import (
	"bytes"
	"encoding/hex"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/wire/v2"
)

// SpendStartHeight uses the indexed creation height when the indexed output
// pays to the watched script. Otherwise it preserves the effective height hint.
func SpendStartHeight(heightHint, indexedHeight uint32,
	rawTx *btcjson.TxRawResult, outpoint *wire.OutPoint,
	pkScript []byte) uint32 {

	if !outpointPaysToScript(rawTx, outpoint, pkScript) {
		return heightHint
	}

	return indexedHeight
}

// outpointPaysToScript reports whether the transaction index record for the
// outpoint's creating transaction has an output at the outpoint's index paying
// to pkScript. A missing index record, an index the transaction has no output
// for, and an undecodable output script all report false, as none of them
// establish that the outpoint is the one being watched.
func outpointPaysToScript(rawTx *btcjson.TxRawResult, outpoint *wire.OutPoint,
	pkScript []byte) bool {

	// Without a watched script there is nothing to match against, and an
	// empty comparison would match an empty output script.
	if len(pkScript) == 0 {
		return false
	}

	if rawTx == nil {
		return false
	}

	if outpoint.Index >= uint32(len(rawTx.Vout)) {
		return false
	}

	outputScript, err := hex.DecodeString(
		rawTx.Vout[outpoint.Index].ScriptPubKey.Hex,
	)
	if err != nil {
		return false
	}

	return bytes.Equal(outputScript, pkScript)
}
