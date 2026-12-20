package derive

import (
	"bytes"
	"testing"

	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// FuzzVerify feeds arbitrary keys, hashes, payment secrets and metadata to
// Verify. Verify must not panic, and an input that verifies must be the one
// canonical encoding of what it carries: creating the invoice again from the
// returned terms gives the same payment secret and hash.
func FuzzVerify(f *testing.F) {
	secret := testSecret()
	k, err := NewKeys(secret)
	require.NoError(f, err)

	terms := Terms{MinAmtMsat: 1000, FinalCltvDelta: 80, ExpiresAt: 1 << 31}
	for _, md := range [][]byte{nil, []byte("lnd")} {
		d, err := k.Create(bytes.NewReader(make([]byte, ivLen)), terms,
			md)
		require.NoError(f, err)
		f.Add(secret[:], d.Hash[:], d.PaymentAddr[:], md)

		hash := lntypes.Hash{0x11}
		addr, err := k.CreateForHash(hash, terms, md)
		require.NoError(f, err)
		f.Add(secret[:], hash[:], addr[:], md)
	}
	f.Add(make([]byte, 32), make([]byte, 32), make([]byte, 32), []byte{})

	f.Fuzz(func(t *testing.T, secretB, hashB, addrB, metadata []byte) {
		if len(secretB) != SecretLen || len(hashB) != 32 ||
			len(addrB) != 32 {

			return
		}

		k, err := NewKeys([SecretLen]byte(secretB))
		if err != nil {
			require.ErrorIs(t, err, ErrZeroSecret)
			return
		}

		hash, addr := lntypes.Hash(hashB), [32]byte(addrB)
		ctx, err := k.Verify(hash, addr, metadata)
		if err != nil {
			require.ErrorIs(t, err, ErrNotOurs)
			require.Equal(t, Context{}, ctx)

			return
		}

		// The policy checks must not panic on any verified terms.
		_ = ctx.CheckPayment(0, 0)
		_ = ctx.CheckHTLC(0, 0)

		require.LessOrEqual(t, ctx.Terms.MinAmtMsat,
			uint64(MaxMinAmtMsat))
		require.LessOrEqual(t, ctx.Terms.ExpiresAt,
			uint64(MaxExpiresAt))

		switch ctx.Method {
		case MethodDerivedHash:
			require.NotNil(t, ctx.Preimage)
			require.Equal(t, hash, ctx.Preimage.Hash())

			d := k.createWithIV(
				[ivLen]byte(addr[:ivLen]), ctx.Terms, metadata,
			)
			require.Equal(t, addr, d.PaymentAddr)
			require.Equal(t, hash, d.Hash)

		case MethodUserHash:
			require.Nil(t, ctx.Preimage)

			again, err := k.CreateForHash(hash, ctx.Terms, metadata)
			require.NoError(t, err)
			require.Equal(t, addr, again)

		default:
			t.Fatalf("unknown method %v verified", ctx.Method)
		}
	})
}
