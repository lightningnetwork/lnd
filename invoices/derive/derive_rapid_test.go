package derive

import (
	"bytes"
	"testing"

	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// genKeys draws keys from a non-zero secret.
func genKeys(t *rapid.T, label string) (*Keys, [SecretLen]byte) {
	b := rapid.SliceOfN(rapid.Byte(), SecretLen, SecretLen).Filter(
		func(b []byte) bool {
			return !bytes.Equal(b, make([]byte, SecretLen))
		},
	).Draw(t, label)

	secret := [SecretLen]byte(b)
	k, err := NewKeys(secret)
	require.NoError(t, err)

	return k, secret
}

// genTerms draws terms that fit their fields, with weight on the edges.
func genTerms(t *rapid.T) Terms {
	return Terms{
		MinAmtMsat: rapid.OneOf(
			rapid.Just(uint64(0)),
			rapid.Just(uint64(MaxMinAmtMsat)),
			rapid.Uint64Max(MaxMinAmtMsat),
		).Draw(t, "min_amt"),
		FinalCltvDelta: rapid.Uint16().Draw(t, "cltv"),
		ExpiresAt: rapid.OneOf(
			rapid.Just(uint64(0)), rapid.Just(uint64(MaxExpiresAt)),
			rapid.Uint64Max(MaxExpiresAt),
		).Draw(t, "expires_at"),
	}
}

// invoice is one created invoice and what it was created from.
type invoice struct {
	method   Method
	terms    Terms
	metadata []byte
	hash     lntypes.Hash
	addr     [32]byte
}

// genInvoice draws an invoice of either method under k.
func genInvoice(t *rapid.T, k *Keys) invoice {
	inv := invoice{
		method: rapid.SampledFrom(
			[]Method{MethodDerivedHash, MethodUserHash},
		).Draw(t, "method"),
		terms:    genTerms(t),
		metadata: rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "meta"),
	}

	switch inv.method {
	case MethodDerivedHash:
		iv := rapid.SliceOfN(rapid.Byte(), ivLen, ivLen).Draw(t, "iv")
		d, err := k.Create(
			bytes.NewReader(iv), inv.terms, inv.metadata,
		)
		require.NoError(t, err)
		inv.hash, inv.addr = d.Hash, d.PaymentAddr

	case MethodUserHash:
		h := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "hash")
		inv.hash = lntypes.Hash(h)

		var err error
		inv.addr, err = k.CreateForHash(
			inv.hash, inv.terms, inv.metadata,
		)
		require.NoError(t, err)
	}

	return inv
}

// TestPropertyRoundTrip checks that Verify returns exactly what Create put
// in.
func TestPropertyRoundTrip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		k, _ := genKeys(t, "secret")
		inv := genInvoice(t, k)

		ctx, err := k.Verify(inv.hash, inv.addr, inv.metadata)
		require.NoError(t, err)
		require.Equal(t, inv.method, ctx.Method)
		require.Equal(t, inv.terms, ctx.Terms)

		if inv.method == MethodDerivedHash {
			require.NotNil(t, ctx.Preimage)
			require.Equal(t, inv.hash, ctx.Preimage.Hash())
		} else {
			require.Nil(t, ctx.Preimage)
		}
	})
}

// TestPropertyBitFlip checks that a flip of any one bit of the payment secret
// or the hash fails verification.
func TestPropertyBitFlip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		k, _ := genKeys(t, "secret")
		inv := genInvoice(t, k)

		bit := rapid.IntRange(0, 511).Draw(t, "bit")
		hash, addr := inv.hash, inv.addr
		if bit < 256 {
			addr[bit/8] ^= 1 << (bit % 8)
		} else {
			bit -= 256
			hash[bit/8] ^= 1 << (bit % 8)
		}

		_, err := k.Verify(hash, addr, inv.metadata)
		require.ErrorIs(t, err, ErrNotOurs)
	})
}

// TestPropertyMetadataBound checks that any change of the metadata fails
// verification. Nil and empty metadata count as equal.
func TestPropertyMetadataBound(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		k, _ := genKeys(t, "secret")
		inv := genInvoice(t, k)

		other := rapid.SliceOfN(rapid.Byte(), 0, 65).Filter(
			func(b []byte) bool {
				return !bytes.Equal(b, inv.metadata)
			},
		).Draw(t, "other_meta")

		_, err := k.Verify(inv.hash, inv.addr, other)
		require.ErrorIs(t, err, ErrNotOurs)
	})
}

// TestPropertyOtherKey checks that keys of another secret verify nothing.
func TestPropertyOtherKey(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		k, secret := genKeys(t, "secret")
		other, otherSecret := genKeys(t, "other")
		if otherSecret == secret {
			t.Skip("same secret")
		}
		inv := genInvoice(t, k)

		_, err := other.Verify(inv.hash, inv.addr, inv.metadata)
		require.ErrorIs(t, err, ErrNotOurs)
	})
}

// TestPropertyRandomAddr checks that a random payment secret and hash do not
// verify under random keys.
func TestPropertyRandomAddr(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		k, _ := genKeys(t, "secret")
		addr := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "addr")
		hash := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "hash")

		_, err := k.Verify(lntypes.Hash(hash), [32]byte(addr), nil)
		require.ErrorIs(t, err, ErrNotOurs)
	})
}

// TestPropertyOutOfRange checks that terms which do not fit are refused.
func TestPropertyOutOfRange(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		k, _ := genKeys(t, "secret")
		terms := Terms{
			MinAmtMsat: rapid.Uint64().Draw(t, "amt"),
			ExpiresAt:  rapid.Uint64().Draw(t, "exp"),
		}

		var want error
		switch {
		case terms.MinAmtMsat > MaxMinAmtMsat:
			want = ErrAmountRange

		case terms.ExpiresAt > MaxExpiresAt:
			want = ErrExpiryRange
		}

		_, err := k.CreateForHash(lntypes.Hash{1}, terms, nil)
		if want == nil {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, want)
		}
	})
}
