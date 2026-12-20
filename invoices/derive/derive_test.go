package derive

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// testSecret returns the secret 0x01, 0x02, ..., 0x20.
func testSecret() [SecretLen]byte {
	var secret [SecretLen]byte
	for i := range secret {
		secret[i] = byte(i + 1)
	}

	return secret
}

// testKeys returns the keys of testSecret.
func testKeys(t testing.TB) *Keys {
	t.Helper()

	k, err := NewKeys(testSecret())
	require.NoError(t, err)

	return k
}

// mustHex decodes a hex string of 32 bytes.
func mustHex(t *testing.T, s string) [32]byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	require.Len(t, b, 32)

	return [32]byte(b)
}

// TestKnownAnswer pins the derivation. The vectors were checked against a
// separate implementation of HKDF, HMAC and XChaCha20, so a change here is a
// change of the format, and invoices that are out stop verifying.
func TestKnownAnswer(t *testing.T) {
	t.Parallel()

	k := testKeys(t)

	var iv [ivLen]byte
	for i := range iv {
		iv[i] = byte(i)
	}
	terms := Terms{
		MinAmtMsat:     1000,
		FinalCltvDelta: 80,
		ExpiresAt:      1700000000,
	}
	metadata := []byte("lnd")

	d := k.createWithIV(iv, terms, metadata)
	require.Equal(t, mustHex(t, "6c54c322959d2766ebc152016a83f617d93cffb7"+
		"e81d1f4f1c734e3899e8598f"), [32]byte(d.Preimage))
	require.Equal(t, mustHex(t, "38db194579b53e957cacd1db3f891dacfe06c567"+
		"cb7d6731af4d504d0b371a59"), [32]byte(d.Hash))
	require.Equal(t, mustHex(t, "000102030405060708090a0b0c0d0e0f75aa06cf"+
		"1d95152dc1dfd9ddf86d30d2"), d.PaymentAddr)

	addr, err := k.CreateForHash(d.Hash, terms, metadata)
	require.NoError(t, err)
	require.Equal(t, mustHex(t, "dac63b191995c820200617660fbd49f1f9deb999"+
		"c51e4187a1e9e575b024b42a"), addr)

	// The layout of the info: method, amount, delta, expiry, reserved.
	require.Equal(t, "20000000000003e80050006553f10000",
		hex.EncodeToString(func() []byte {
			info := encodeInfo(MethodUserHash, terms)
			return info[:]
		}()))
}

// TestNewKeys checks the zero secret and that the three keys differ.
func TestNewKeys(t *testing.T) {
	t.Parallel()

	_, err := NewKeys([SecretLen]byte{})
	require.ErrorIs(t, err, ErrZeroSecret)

	k := testKeys(t)
	require.NotEqual(t, k.infoKey, k.preimageKey)
	require.NotEqual(t, k.infoKey, k.userHashKey)
	require.NotEqual(t, k.preimageKey, k.userHashKey)

	// No format verb prints key material.
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(verb, k)
		for _, key := range [][32]byte{
			k.infoKey, k.preimageKey, k.userHashKey,
		} {
			require.NotContains(t, out, hex.EncodeToString(key[:]))
			require.NotContains(t, out, fmt.Sprint(key[:4]))
		}
		require.Equal(t, "derive.Keys{...}", out)
	}
}

// TestRoundTripTable creates and verifies invoices at the edges of every term
// for both methods.
func TestRoundTripTable(t *testing.T) {
	t.Parallel()

	k := testKeys(t)
	userHash := lntypes.Hash{0x42}
	long := bytes.Repeat([]byte{0xab}, 1024)

	terms := []Terms{
		{},
		{MinAmtMsat: 1},
		{MinAmtMsat: MaxMinAmtMsat},
		{FinalCltvDelta: 1},
		{FinalCltvDelta: 0xffff},
		{ExpiresAt: 1},
		{ExpiresAt: MaxExpiresAt},
		{
			MinAmtMsat:     MaxMinAmtMsat,
			FinalCltvDelta: 0xffff,
			ExpiresAt:      MaxExpiresAt,
		},
		{
			MinAmtMsat:     21_000_000 * 100_000_000 * 1000,
			FinalCltvDelta: 80,
			ExpiresAt:      1 << 32,
		},
	}
	metadatas := [][]byte{nil, {0x00}, []byte("lnd"), long}

	for _, method := range []Method{MethodDerivedHash, MethodUserHash} {
		for ti, tm := range terms {
			for mi, md := range metadatas {
				name := fmt.Sprintf("%v/terms%d/meta%d", method,
					ti, mi)
				t.Run(name, func(t *testing.T) {
					checkRoundTrip(t, k, method, tm, md,
						userHash)
				})
			}
		}
	}
}

// checkRoundTrip creates one invoice and checks that it verifies to its
// terms and nothing else.
func checkRoundTrip(t *testing.T, k *Keys, method Method, terms Terms,
	metadata []byte, userHash lntypes.Hash) {

	t.Helper()

	var (
		hash lntypes.Hash
		addr [32]byte
	)
	switch method {
	case MethodDerivedHash:
		d, err := k.Create(rand.Reader, terms, metadata)
		require.NoError(t, err)
		require.Equal(t, d.Hash, d.Preimage.Hash())
		hash, addr = d.Hash, d.PaymentAddr

	case MethodUserHash:
		var err error
		addr, err = k.CreateForHash(userHash, terms, metadata)
		require.NoError(t, err)
		hash = userHash
	}

	ctx, err := k.Verify(hash, addr, metadata)
	require.NoError(t, err)
	require.Equal(t, method, ctx.Method)
	require.Equal(t, terms, ctx.Terms)

	if method == MethodDerivedHash {
		require.NotNil(t, ctx.Preimage)
		require.Equal(t, hash, ctx.Preimage.Hash())
	} else {
		require.Nil(t, ctx.Preimage)
	}

	// Other metadata fails. Nil and empty metadata are the same.
	_, err = k.Verify(hash, addr, append(bytes.Clone(metadata), 0))
	require.ErrorIs(t, err, ErrNotOurs)
	if len(metadata) > 0 {
		_, err = k.Verify(hash, addr, nil)
		require.ErrorIs(t, err, ErrNotOurs)
	}

	// Other keys fail.
	other := testSecret()
	other[0] ^= 1
	ok, err := NewKeys(other)
	require.NoError(t, err)
	_, err = ok.Verify(hash, addr, metadata)
	require.ErrorIs(t, err, ErrNotOurs)
}

// TestCreateErrors checks the terms that do not fit and a failing random
// source.
func TestCreateErrors(t *testing.T) {
	t.Parallel()

	k := testKeys(t)
	tests := []struct {
		terms Terms
		err   error
	}{
		{Terms{MinAmtMsat: MaxMinAmtMsat + 1}, ErrAmountRange},
		{Terms{MinAmtMsat: ^uint64(0)}, ErrAmountRange},
		{Terms{ExpiresAt: MaxExpiresAt + 1}, ErrExpiryRange},
		{Terms{ExpiresAt: ^uint64(0)}, ErrExpiryRange},
	}
	for _, tc := range tests {
		_, err := k.Create(rand.Reader, tc.terms, nil)
		require.ErrorIs(t, err, tc.err)

		_, err = k.CreateForHash(lntypes.Hash{1}, tc.terms, nil)
		require.ErrorIs(t, err, tc.err)
	}

	readErr := errors.New("no entropy")
	_, err := k.Create(iotest.ErrReader(readErr), Terms{}, nil)
	require.ErrorIs(t, err, readErr)

	_, err = k.Create(bytes.NewReader(make([]byte, ivLen-1)), Terms{}, nil)
	require.Error(t, err)
}

// TestMethodReservedExhaustive builds, with the keys, a payment secret for
// every method value and reserved byte, authenticated in each of the two
// ways. Only a known method with the matching authentication and a zero
// reserved byte verifies.
func TestMethodReservedExhaustive(t *testing.T) {
	t.Parallel()

	k := testKeys(t)
	terms := Terms{MinAmtMsat: 5, FinalCltvDelta: 40, ExpiresAt: 99}
	metadata := []byte("m")

	for m := range 8 {
		for _, reserved := range []byte{0, 1, 0x80, 0xff} {
			info := encodeInfo(Method(m), terms)
			info[reservedByte] = reserved

			// Authenticated the derived way: the hash is the hash
			// of the preimage of this IV and info.
			var iv [ivLen]byte
			iv[0] = byte(m)
			iv[1] = reserved
			preimage := k.preimage(iv, info, metadata)
			derivedHash := preimage.Hash()
			_, err := k.Verify(
				derivedHash, k.seal(iv, info), metadata,
			)
			wantOK := m == int(MethodDerivedHash) && reserved == 0
			require.Equal(t, wantOK, err == nil,
				"derived m=%d reserved=%d", m, reserved)

			// Authenticated the user way: the IV is the MAC of the
			// info and hash.
			userHash := lntypes.Hash{byte(m), reserved, 7}
			uiv := k.userIV(info, userHash, metadata)
			_, err = k.Verify(userHash, k.seal(uiv, info), metadata)
			wantOK = m == int(MethodUserHash) && reserved == 0
			require.Equal(t, wantOK, err == nil,
				"user m=%d reserved=%d", m, reserved)
		}
	}
}

// TestBitFlipsExhaustive flips each bit of the payment secret and of the hash
// of a valid invoice, for both methods. No flip verifies.
func TestBitFlipsExhaustive(t *testing.T) {
	t.Parallel()

	k := testKeys(t)
	terms := Terms{MinAmtMsat: 1000, FinalCltvDelta: 80, ExpiresAt: 1 << 31}
	metadata := []byte("meta")

	d, err := k.Create(rand.Reader, terms, metadata)
	require.NoError(t, err)

	userHash := lntypes.Hash{0x99}
	userAddr, err := k.CreateForHash(userHash, terms, metadata)
	require.NoError(t, err)

	for _, inv := range []struct {
		hash lntypes.Hash
		addr [32]byte
	}{
		{d.Hash, d.PaymentAddr},
		{userHash, userAddr},
	} {
		_, err := k.Verify(inv.hash, inv.addr, metadata)
		require.NoError(t, err)

		for bit := range 256 {
			addr := inv.addr
			addr[bit/8] ^= 1 << (bit % 8)
			ctx, err := k.Verify(inv.hash, addr, metadata)
			require.ErrorIs(t, err, ErrNotOurs, "addr bit %d", bit)
			require.Equal(t, Context{}, ctx)

			hash := inv.hash
			hash[bit/8] ^= 1 << (bit % 8)
			_, err = k.Verify(hash, inv.addr, metadata)
			require.ErrorIs(t, err, ErrNotOurs, "hash bit %d", bit)
		}
	}
}

// TestCheckPayment checks the amount and expiry boundaries.
func TestCheckPayment(t *testing.T) {
	t.Parallel()

	ctx := Context{Terms: Terms{MinAmtMsat: 1000, ExpiresAt: 500}}
	tests := []struct {
		total, now uint64
		err        error
	}{
		{1000, 500, nil},
		{1001, 0, nil},
		{999, 500, ErrAmountTooLow},
		{0, 0, ErrAmountTooLow},
		{1000, 501, ErrExpired},
		{^uint64(0), ^uint64(0), ErrExpired},
	}
	for _, tc := range tests {
		err := ctx.CheckPayment(tc.total, tc.now)
		if tc.err == nil {
			require.NoError(t, err, "%+v", tc)
		} else {
			require.ErrorIs(t, err, tc.err, "%+v", tc)
		}
	}

	// A zero minimum takes any amount.
	require.NoError(t, Context{}.CheckPayment(0, 0))
}

// TestCheckHTLC checks the final CLTV boundary, including heights where a
// 32 bit sum would wrap.
func TestCheckHTLC(t *testing.T) {
	t.Parallel()

	ctx := Context{Terms: Terms{FinalCltvDelta: 80}}
	tests := []struct {
		expiry, height uint32
		err            error
	}{
		{180, 100, nil},
		{181, 100, nil},
		{179, 100, ErrExpiryTooSoon},
		{0xffffffff, 0xffffffff - 80, nil},
		{0xffffffff, 0xffffffff - 79, ErrExpiryTooSoon},
		{10, 0xffffffff, ErrExpiryTooSoon},
	}
	for _, tc := range tests {
		err := ctx.CheckHTLC(tc.expiry, tc.height)
		if tc.err == nil {
			require.NoError(t, err, "%+v", tc)
		} else {
			require.ErrorIs(t, err, tc.err, "%+v", tc)
		}
	}
}

// TestKeyRing checks that a ring creates with its current keys and verifies
// with every key, and reports which one.
func TestKeyRing(t *testing.T) {
	t.Parallel()

	keys := make([]*Keys, 3)
	for i := range keys {
		secret := testSecret()
		secret[31] = byte(0xa0 + i)
		var err error
		keys[i], err = NewKeys(secret)
		require.NoError(t, err)
	}

	terms := Terms{MinAmtMsat: 1, ExpiresAt: 10}
	old, err := keys[1].Create(rand.Reader, terms, nil)
	require.NoError(t, err)

	ring := NewKeyRing(keys[0], keys[1])
	require.Same(t, keys[0], ring.Current())

	ctx, idx, err := ring.Verify(old.Hash, old.PaymentAddr, nil)
	require.NoError(t, err)
	require.Equal(t, 1, idx)
	require.Equal(t, terms, ctx.Terms)

	cur, err := ring.Current().Create(rand.Reader, terms, nil)
	require.NoError(t, err)
	_, idx, err = ring.Verify(cur.Hash, cur.PaymentAddr, nil)
	require.NoError(t, err)
	require.Equal(t, 0, idx)

	// A key that left the ring no longer verifies.
	gone, err := keys[2].Create(rand.Reader, terms, nil)
	require.NoError(t, err)
	_, idx, err = ring.Verify(gone.Hash, gone.PaymentAddr, nil)
	require.ErrorIs(t, err, ErrNotOurs)
	require.Equal(t, -1, idx)
}

// TestMethodString covers the method names.
func TestMethodString(t *testing.T) {
	t.Parallel()

	require.Equal(t, "derived-hash", MethodDerivedHash.String())
	require.Equal(t, "user-hash", MethodUserHash.String())
	require.True(t, strings.HasPrefix(Method(5).String(), "unknown"))
}
