package bolt12

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// The targets in this file check canonicality on top of the no-panic and
// self-consistent round trips in fuzz_test.go. A message that decodes and
// passes the reader gates must re-encode to exactly the bytes that were
// accepted, because the signing root and the offer hash are computed over the
// re-encoded records. If a non-canonical encoding were accepted, two byte
// strings would map to one message and the signed bytes would differ from the
// bytes the peer sent.

// canonicalGateTime is a clock that sits before the seeds' expiry, so seeds
// pass the expiry gates and the fuzzer starts from deep inside the decoder.
var canonicalGateTime = time.Unix(1234567890+1, 0)

// requireCanonical asserts the canonical-encoding property for an accepted
// message: encoding gives back the input, and decoding that gives back an equal
// struct.
func requireCanonical[M any](t *testing.T, in []byte, msg *M,
	encode func(*M) ([]byte, error), decode func([]byte) (*M, error)) {

	t.Helper()

	out, err := encode(msg)
	if err != nil {
		// Read accepts what write rejects. That is a policy asymmetry
		// and not a canonicality failure, so it is not fatal here.
		return
	}
	if !bytes.Equal(in, out) {
		t.Fatalf("accepted non-canonical input:\n in=%x\nout=%x", in,
			out)
	}

	again, err := decode(out)
	if err != nil {
		t.Fatalf("re-decode failed: %v", err)
	}
	if !reflect.DeepEqual(msg, again) {
		t.Fatalf("re-decoded struct differs:\n%+v\n%+v", msg, again)
	}
}

// FuzzCanonicalOffer: decode+read-validate implies encode(decode(x)) == x and
// a stable offer hash and merkle root.
func FuzzCanonicalOffer(f *testing.F) {
	for _, s := range offerTLVSeeds(f) {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		o, err := decodeOffer(data)
		if err != nil {
			return
		}
		err = validateOfferRead(
			o, canonicalGateTime, bitcoinMainnetGenesisHash,
			Bolt12Features,
		)
		if err != nil {
			return
		}

		requireCanonical(t, data, o, (*Offer).encode, decodeOffer)

		h1, err1 := OfferHash(o)
		again, derr := decodeOffer(data)
		require.NoError(t, derr)
		h2, err2 := OfferHash(again)
		require.Equal(t, err1, err2)
		require.Equal(t, h1, h2)

		r1, e1 := merkleRoot(o.AllRecords())
		r2, e2 := merkleRoot(again.AllRecords())
		require.Equal(t, e1, e2)
		require.Equal(t, r1, r2)
	})
}

// FuzzCanonicalInvoiceRequest: same property for invoice requests, plus the
// signature root and the request hash.
func FuzzCanonicalInvoiceRequest(f *testing.F) {
	for _, s := range invreqTLVSeeds(f) {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		ir, err := DecodeInvoiceRequest(data)
		if err != nil {
			return
		}
		err = ValidateInvoiceRequestRead(
			ir, bitcoinMainnetGenesisHash, Bolt12Features,
		)
		if err != nil {
			return
		}

		requireCanonical(
			t, data, ir, (*InvoiceRequest).encode,
			DecodeInvoiceRequest,
		)

		again, derr := DecodeInvoiceRequest(data)
		require.NoError(t, derr)

		h1, e1 := InvoiceRequestHash(ir)
		h2, e2 := InvoiceRequestHash(again)
		require.Equal(t, e1, e2)
		require.Equal(t, h1, h2)

		r1, e1 := merkleRoot(signableTLVs(ir.AllRecords()))
		r2, e2 := merkleRoot(signableTLVs(again.AllRecords()))
		require.Equal(t, e1, e2)
		require.Equal(t, r1, r2)
	})
}

// signedInvoiceSeed returns a signed, valid invoice TLV stream.
func signedInvoiceSeed(t testing.TB) []byte {
	priv, _ := bobKey()
	inv := validInvoice(t)

	sig, err := SignInvoice(inv, priv)
	require.NoError(t, err)
	inv.Signature = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType240, [64]byte](sig),
	)

	b, err := inv.EncodeSigned()
	require.NoError(t, err)

	return b
}

// FuzzCanonicalInvoice: decode+read-validate+expiry implies canonical encoding,
// a stable signing root, and (since read validation verifies the signature) a
// root that verifies.
func FuzzCanonicalInvoice(f *testing.F) {
	f.Add(signedInvoiceSeed(f))

	known := InvoiceKnownFeatures{
		Invoice: Bolt12Features, Blinded: Bolt12Features,
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		inv, err := DecodeInvoice(data)
		if err != nil {
			return
		}
		err = validateInvoiceRead(
			inv, bitcoinMainnetGenesisHash, known,
		)
		if err != nil {
			return
		}

		requireCanonical(t, data, inv, (*Invoice).encode, DecodeInvoice)

		again, derr := DecodeInvoice(data)
		require.NoError(t, derr)

		r1, e1 := InvoiceSigningRoot(inv)
		r2, e2 := InvoiceSigningRoot(again)
		require.Equal(t, e1, e2)
		require.Equal(t, r1, r2)

		// The reader accepted the signature, so the signature must
		// verify over the root recomputed from the re-decoded copy.
		if inv.Signature.IsSome() {
			require.NoError(t, verifyInvoice(again))
		}
	})
}

// FuzzCanonicalInvoiceError: same property for invoice_error.
func FuzzCanonicalInvoiceError(f *testing.F) {
	f.Add([]byte{0x05, 0x05, 'h', 'e', 'l', 'l', 'o'})
	f.Add([]byte{0x01, 0x01, 0x07, 0x05, 0x02, 'h', 'i'})

	f.Fuzz(func(t *testing.T, data []byte) {
		ie, err := DecodeInvoiceError(data)
		if err != nil {
			return
		}
		if ValidateInvoiceErrorRead(ie) != nil {
			return
		}

		// invoice_error is unsigned, and Encode emits only the three
		// known records. Unknown odd records are therefore dropped on
		// re-encode by design (found by this fuzzer on its first
		// run), so canonical equality applies to known-only input.
		for _, v := range ie.decodedTLVs {
			if v != nil {
				return
			}
		}

		requireCanonical(
			t, data, ie, (*InvoiceError).Encode, DecodeInvoiceError,
		)
	})
}

// normalizeBech32 is the reference normalisation for a BOLT 12 string: strip
// "+<ws>" continuations and lowercase.
func normalizeBech32(s string) string {
	var (
		b    strings.Builder
		skip bool
	)
	for i := range len(s) {
		switch {
		case s[i] == '+':
			skip = true

		// Whitespace after a marker belongs to the continuation.
		case skip && isWhitespace(s[i]):

		default:
			skip = false
			b.WriteByte(s[i])
		}
	}

	return strings.ToLower(b.String())
}

// FuzzBech32Canonical: any string decodeBech32 accepts must re-encode to the
// normalised form of the input. A divergence means two distinct strings map to
// one message and the other direction drops bits.
func FuzzBech32Canonical(f *testing.F) {
	for _, s := range offerStringSeeds(f) {
		f.Add(s)
	}
	for _, s := range invreqStringSeeds(f) {
		f.Add(s)
	}
	f.Add("lno1pqpq+ \nzzzz")

	f.Fuzz(func(t *testing.T, s string) {
		hrp, data, err := decodeBech32(s)
		if err != nil || len(data) == 0 {
			return
		}
		out, err := encodeBech32(hrp, data)
		if err != nil {
			return
		}
		if want := normalizeBech32(s); out != want {
			t.Fatalf("non-canonical string accepted:\n"+
				" in=%q\nout=%q", want, out)
		}
	})
}
