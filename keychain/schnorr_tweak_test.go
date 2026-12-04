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

// TestBtcWalletSignSchnorrMulTweak verifies that the key ring signs under the
// multiplicative tweak of a key, so that the signature verifies against the
// tweaked public key.
func TestBtcWalletSignSchnorrMulTweak(t *testing.T) {
	t.Parallel()

	wallet, err := createTestBtcWallet(t, CoinTypeBitcoin)
	require.NoError(t, err)
	keyRing := NewBtcWalletKeyRing(wallet, CoinTypeBitcoin)

	keyLoc := KeyLocator{Family: KeyFamilyNodeKey}
	desc, err := keyRing.DeriveKey(keyLoc)
	require.NoError(t, err)

	var tweak [32]byte
	tweak[31] = 7
	tweakedPub, err := MulTweakPubKey(desc.PubKey, tweak[:])
	require.NoError(t, err)

	msg := []byte("msg")
	sig, err := keyRing.SignMessageSchnorr(
		keyLoc, msg, false, nil, tweak[:], []byte("tag"),
	)
	require.NoError(t, err)

	digest := chainhash.TaggedHash([]byte("tag"), msg)
	require.True(t, sig.Verify(digest[:], tweakedPub))

	_, err = keyRing.SignMessageSchnorr(
		keyLoc, msg, false, nil, []byte{1}, []byte("tag"),
	)
	require.ErrorIs(t, err, ErrInvalidMulTweak)
}
