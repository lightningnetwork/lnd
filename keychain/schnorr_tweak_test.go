package keychain

import (
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestMulTweak verifies for any key and tweak that the private and the public
// multiplicative tweak agree, so a signature with the tweaked private key
// verifies against the tweaked public key.
func TestMulTweak(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		keyBytes := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "key")
		tweak := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "tweak")

		privKey, _ := btcec.PrivKeyFromBytes(keyBytes)

		// A tweak that is zero or not below the curve order is
		// invalid for both.
		tweakedPriv, privErr := MulTweakPrivKey(privKey, tweak)
		tweakedPub, pubErr := MulTweakPubKey(privKey.PubKey(), tweak)
		if privErr != nil || pubErr != nil {
			require.ErrorIs(t, privErr, ErrInvalidMulTweak)
			require.ErrorIs(t, pubErr, ErrInvalidMulTweak)

			return
		}

		require.True(t, tweakedPriv.PubKey().IsEqual(tweakedPub))

		digest := chainhash.TaggedHash([]byte("test"), []byte("msg"))
		sig, err := schnorr.Sign(tweakedPriv, digest[:])
		require.NoError(t, err)
		require.True(t, sig.Verify(digest[:], tweakedPub))
	})
}

// TestMulTweakInvalid verifies that a tweak that is not a non-zero scalar
// is rejected.
func TestMulTweakInvalid(t *testing.T) {
	t.Parallel()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	tests := []struct {
		name  string
		tweak []byte
	}{
		{
			name:  "short",
			tweak: []byte{1},
		},
		{
			name:  "zero",
			tweak: make([]byte, 32),
		},
		{
			name:  "curve order",
			tweak: btcec.S256().N.Bytes(),
		},
		{
			// It would wrap to the valid scalar 1.
			name: "above curve order",
			tweak: new(big.Int).Add(
				btcec.S256().N, big.NewInt(1),
			).Bytes(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := MulTweakPrivKey(privKey, tc.tweak)
			require.ErrorIs(t, err, ErrInvalidMulTweak)

			_, err = MulTweakPubKey(privKey.PubKey(), tc.tweak)
			require.ErrorIs(t, err, ErrInvalidMulTweak)
		})
	}
}

// TestBtcWalletSignSchnorrMulTweak verifies that Schnorr signing uses the
// multiplicatively tweaked key and rejects an invalid tweak.
func TestBtcWalletSignSchnorrMulTweak(t *testing.T) {
	t.Parallel()

	// Arrange: Derive the wallet's node key and independently multiply
	// its public key to determine which key must verify the signature.
	wallet, err := createTestBtcWallet(t)
	require.NoError(t, err)
	keyRing := NewBtcWalletKeyRing(
		wallet, CoinTypeBitcoin,
	)
	keyLoc := KeyLocator{Family: KeyFamilyNodeKey}
	desc, err := keyRing.DeriveKey(keyLoc)
	require.NoError(t, err)

	var tweak [32]byte
	tweak[31] = 7
	tweakedPub, err := MulTweakPubKey(desc.PubKey, tweak[:])
	require.NoError(t, err)

	// Act: Sign a tagged message with the valid scalar, then try the
	// same signing request with a scalar of the wrong byte length.
	msg, tag := []byte("msg"), []byte("tag")
	sig, err := keyRing.SignMessageSchnorr(
		keyLoc, msg, false, nil, tweak[:], tag,
	)
	_, invalidErr := keyRing.SignMessageSchnorr(
		keyLoc, msg, false, nil, []byte{1}, tag,
	)

	// Assert: Verify the tagged digest under the independently
	// multiplied key and check the rejection preserves its sentinel.
	require.NoError(t, err)
	digest := chainhash.TaggedHash(tag, msg)
	require.True(t, sig.Verify(digest[:], tweakedPub))
	require.ErrorIs(t, invalidErr, ErrInvalidMulTweak)
}
