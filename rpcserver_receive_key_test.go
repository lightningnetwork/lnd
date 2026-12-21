package lnd

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// TestBakeMacaroonReceiveKey verifies that BakeMacaroon bakes the receive key
// permission only with its own entity, and that the default admin
// permissions do not include it.
func TestBakeMacaroonReceiveKey(t *testing.T) {
	t.Parallel()

	db, err := kvdb.Create(
		kvdb.BoltBackendName, filepath.Join(t.TempDir(), "mac.db"),
		true, kvdb.DefaultDBTimeout, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	rootKeyStore, err := macaroons.NewRootKeyStorage(db)
	require.NoError(t, err)
	svc, err := macaroons.NewService(rootKeyStore, "lnd", false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	pw := []byte("password")
	require.NoError(t, svc.CreateUnlock(&pw))

	r := &rpcServer{macService: svc}

	resp, err := r.BakeMacaroon(t.Context(), &lnrpc.BakeMacaroonRequest{
		Permissions: []*lnrpc.MacaroonPermission{{
			Entity: "signer",
			Action: "generate",
		}, {
			Entity: signrpc.ReceiveKeyPermission.Entity,
			Action: signrpc.ReceiveKeyPermission.Action,
		}},
	})
	require.NoError(t, err)

	// The baked macaroon carries the permission.
	ctx := metadata.NewIncomingContext(t.Context(), metadata.New(
		map[string]string{"macaroon": resp.Macaroon},
	))
	require.NoError(t, svc.CheckContextPermissions(
		ctx, signrpc.ReceiveKeyPermission,
	))

	// The action is not valid with another entity.
	_, err = r.BakeMacaroon(t.Context(), &lnrpc.BakeMacaroonRequest{
		Permissions: []*lnrpc.MacaroonPermission{{
			Entity: "onchain",
			Action: signrpc.ReceiveKeyPermission.Action,
		}},
	})
	require.Error(t, err)

	// No default macaroon carries the permission.
	for _, op := range adminPermissions() {
		require.NotEqual(t, signrpc.ReceiveKeyPermission, op)
	}
}

// TestFundingShimReservedKeyFamily verifies that a channel point shim cannot
// name a local key of the receive secret family.
func TestFundingShimReservedKeyFamily(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()

	shim := &lnrpc.ChanPointShim{
		RemoteKey: pub,
		LocalKey: &lnrpc.KeyDescriptor{
			RawKeyBytes: pub,
			KeyLoc: &lnrpc.KeyLocator{
				KeyFamily: int32(
					keychain.KeyFamilyReceiveSecret,
				),
				KeyIndex: 1,
			},
		},
		ChanPoint: &lnrpc.ChannelPoint{
			FundingTxid: &lnrpc.ChannelPoint_FundingTxidBytes{
				FundingTxidBytes: make([]byte, 32),
			},
		},
		PendingChanId: make([]byte, 32),
	}

	_, err = newFundingShimAssembler(shim, true, nil)
	require.ErrorContains(t, err, "reserved")
}
