package signrpc

import (
	"context"

	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/macaroons"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

var (
	// ReceiveKeyPermission is the permission that a caller needs, on top
	// of the permissions of the method, to have the signer or wallet kit
	// RPC servers operate on a key of a reserved key family (see
	// keychain.IsReservedKeyFamily). Only the macaroon that a watch-only
	// node uses to reach its remote signer should be baked with it. No
	// default macaroon, the admin macaroon included, carries it.
	ReceiveKeyPermission = bakery.Op{
		Entity: "signer",
		Action: "receivekey",
	}
)

// receiveKeyAccessKey is the context key of the in-process grant of the
// receive key permission.
type receiveKeyAccessKey struct{}

// ContextWithReceiveKeyAccess returns a context in which the RPC servers allow
// the reserved key families without a macaroon. Only in-process callers can
// set it; a remote caller cannot put a value into the server context. The
// outbound remote signer client uses it for the requests of the watch-only
// node that the signer was configured to serve.
func ContextWithReceiveKeyAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, receiveKeyAccessKey{}, true)
}

// hasReceiveKeyAccess reports whether ctx carries the in-process grant.
func hasReceiveKeyAccess(ctx context.Context) bool {
	granted, _ := ctx.Value(receiveKeyAccessKey{}).(bool)

	return granted
}

// CheckKeyFamilyAccess returns a PermissionDenied error if any of the families
// is reserved and the caller may not use it. The caller may use it if the
// context carries the in-process grant, if macaroons are disabled (macService
// is nil, so every caller has every permission), or if the macaroon of the
// request carries ReceiveKeyPermission. A uri:<method> permission does not
// count, so a macaroon scoped to a method does not reach the reserved family.
func CheckKeyFamilyAccess(ctx context.Context, macService *macaroons.Service,
	families ...keychain.KeyFamily) error {

	reserved := false
	var family keychain.KeyFamily
	for _, f := range families {
		if keychain.IsReservedKeyFamily(f) {
			reserved = true
			family = f

			break
		}
	}

	switch {
	case !reserved:
		return nil

	case hasReceiveKeyAccess(ctx):
		return nil

	case macService == nil:
		return nil
	}

	err := macService.CheckContextPermissions(ctx, ReceiveKeyPermission)
	if err != nil {
		return status.Errorf(codes.PermissionDenied, "key family %d "+
			"is reserved for the receive secrets of the node and "+
			"needs the %s:%s permission: %v", family,
			ReceiveKeyPermission.Entity,
			ReceiveKeyPermission.Action, err)
	}

	return nil
}
