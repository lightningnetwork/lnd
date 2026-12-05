package invoicesrpc

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrBolt12Disabled is returned by the BOLT 12 offer methods that need the
// offer store when the node runs without the BOLT 12 runtime or without an
// offer store. DecodeOffer needs no store, so it returns it only when the
// server has no BOLT 12 backend.
var ErrBolt12Disabled = status.Error(codes.FailedPrecondition, "BOLT 12 "+
	"offers are disabled: start lnd with --protocol.bolt12-offers and "+
	"--db.use-native-sql")
