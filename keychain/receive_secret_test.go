package keychain

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/stretchr/testify/require"
)

// newTestReceiveKeyRing returns a key ring on a fresh wallet from testHDSeed
// with the receive key family account in place, as lnd creates the accounts
// of families 0..255 at startup.
func newTestReceiveKeyRing(t *testing.T) SecretKeyRing {
	t.Helper()

	baseWallet, err := createTestBtcWallet(t)
	require.NoError(t, err)

	keyRing := NewBtcWalletKeyRing(baseWallet, CoinTypeBitcoin)
	_, err = keyRing.DeriveKey(ReceiveKeyLocator(ReceiveRootFirstEpoch))
	require.NoError(t, err)

	return keyRing
}

// TestReceiveRootFromSeed verifies that the receive root depends only on the
// seed and the epoch: two wallets from the same seed give the same root, the
// root is the HKDF of the ECDH of the family key with ReceiveSecretPoint, and
// it matches a pinned vector.
func TestReceiveRootFromSeed(t *testing.T) {
	t.Parallel()

	ringA := newTestReceiveKeyRing(t)
	ringB := newTestReceiveKeyRing(t)

	rootA, err := DeriveReceiveRoot(ringA, ReceiveRootFirstEpoch)
	require.NoError(t, err)
	rootB, err := DeriveReceiveRoot(ringB, ReceiveRootFirstEpoch)
	require.NoError(t, err)

	require.Equal(t, rootA, rootB)
	require.Equal(t, ReceiveRootFirstEpoch, rootA.Epoch())
	require.False(t, rootA.IsZero())

	// Recompute from the private key of the family key.
	priv, err := ringA.DerivePrivKey(KeyDescriptor{
		KeyLocator: ReceiveKeyLocator(ReceiveRootFirstEpoch),
	})
	require.NoError(t, err)
	shared, err := (&PrivKeyECDH{PrivKey: priv}).ECDH(ReceiveSecretPoint)
	require.NoError(t, err)
	want, err := receiveRootFromShared(ReceiveRootFirstEpoch, shared)
	require.NoError(t, err)
	require.Equal(t, want, rootA)

	// Pin the root of the test seed, so a change of the derivation shows.
	require.Equal(t,
		"5546e39e21423079d312c0e237a38d134c75feed7a247e3b03fc813f"+
			"d5829106",
		hex.EncodeToString(rootA.root[:]),
	)

	// Another epoch gives another root.
	_, err = ringA.DeriveKey(ReceiveKeyLocator(2))
	require.NoError(t, err)
	root2, err := DeriveReceiveRoot(ringA, 2)
	require.NoError(t, err)
	require.NotEqual(t, rootA.root, root2.root)
}

// TestReceiveRootEpochZero verifies that epoch 0, the legacy node key secret,
// has no receive root.
func TestReceiveRootEpochZero(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	_, err = DeriveReceiveRoot(&privKeyECDHRing{priv}, 0)
	require.Error(t, err)
}

// TestReceiveRootKeys verifies that two purposes give two keys, and that the
// zero root gives none.
func TestReceiveRootKeys(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	root, err := DeriveReceiveRoot(&privKeyECDHRing{priv}, 1)
	require.NoError(t, err)

	a, err := root.Key("a")
	require.NoError(t, err)
	b, err := root.Key("b")
	require.NoError(t, err)
	require.NotEqual(t, a, b)

	again, err := root.Key("a")
	require.NoError(t, err)
	require.Equal(t, a, again)

	_, err = ReceiveRoot{}.Key("a")
	require.Error(t, err)
}

// TestReceiveSecretPoint verifies that the receive secret point is the point
// that its documented hash selects, and that it differs from the generator.
func TestReceiveSecretPoint(t *testing.T) {
	t.Parallel()

	require.True(t, deriveReceiveSecretPoint().IsEqual(ReceiveSecretPoint))

	_, gen := btcec.PrivKeyFromBytes([]byte{1})
	require.False(t, gen.IsEqual(ReceiveSecretPoint))

	// The point is fixed, so pin it. The hash of counter 3 is the first
	// that is an x coordinate on the curve.
	require.Equal(t,
		"02bc86f580a1115d6a45f6be049414597b7a7d512154b73405e4a1c59c"+
			"80227aef",
		hex.EncodeToString(ReceiveSecretPoint.SerializeCompressed()),
	)
}

// TestIsReservedKeyFamily verifies that only the receive secret family is
// reserved.
func TestIsReservedKeyFamily(t *testing.T) {
	t.Parallel()

	require.True(t, IsReservedKeyFamily(KeyFamilyReceiveSecret))
	for _, fam := range VersionZeroKeyFamilies {
		if fam == KeyFamilyReceiveSecret {
			continue
		}
		require.False(t, IsReservedKeyFamily(fam))
	}
	require.False(t, IsReservedKeyFamily(KeyFamily(300)))
}

// privKeyECDHRing is an ECDHRing over a single private key, whatever the
// locator.
type privKeyECDHRing struct {
	priv *btcec.PrivateKey
}

// ECDH returns the ECDH of the private key with pub.
func (r *privKeyECDHRing) ECDH(_ KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	return (&PrivKeyECDH{PrivKey: r.priv}).ECDH(pub)
}
