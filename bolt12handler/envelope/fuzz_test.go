package envelope

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/lightningnetwork/lnd/fn/v2"
)

// FuzzDecode feeds arbitrary bytes to Decode. Decode must never panic. For an
// accepted envelope that Encode also accepts, Encode must be a fixed point
// after one decode: Decode(Encode(d)) equals d, and re-encoding gives the same
// bytes. The decoder ignores unknown records and a zero quantity, so the raw
// input need not equal Encode(d). The path id binds the raw bytes for that
// reason (see bolt12handler.EnvelopeBinding).
func FuzzDecode(f *testing.F) {
	full, err := Encode(&Data{
		OfferHash: fn.Some([32]byte{1, 2, 3}),
		PayerID:   [33]byte{2, 9},
		CreatedAt: 1700000000, Amount: 123456, Quantity: 3,
		PayerNote: []byte("note"),
	})
	if err != nil {
		f.Fatal(err)
	}
	bare, err := Encode(&Data{
		PayerID: [33]byte{3}, CreatedAt: 1, Amount: 2,
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(full)
	f.Add(bare)
	f.Add([]byte{})
	f.Add(append(bytes.Clone(bare), 0x0b, 0x01, 0xff))

	f.Fuzz(func(t *testing.T, in []byte) {
		d, err := Decode(in)
		if err != nil {
			return
		}

		out, err := Encode(d)
		if err != nil {
			t.Fatalf("decoded envelope does not re-encode: %v", err)
		}

		d2, err := Decode(out)
		if err != nil {
			t.Fatalf("re-decode failed: %v", err)
		}
		if !reflect.DeepEqual(d, d2) {
			t.Fatalf("decode(encode(d)) != d:\n%+v\n%+v", d, d2)
		}

		out2, err := Encode(d2)
		if err != nil || !bytes.Equal(out, out2) {
			t.Fatalf("encode not a fixed point: %x vs %x (%v)", out,
				out2, err)
		}

	})
}

// FuzzEncodeDecode builds Data from fuzz parameters (the structured side of
// the round trip, which raw-byte fuzzing reaches only slowly).
func FuzzEncodeDecode(f *testing.F) {
	f.Add(true, []byte{2}, uint64(1), uint64(2), uint64(0), []byte("n"))
	f.Add(
		false, []byte{}, uint64(0), uint64(1<<63), uint64(1<<40),
		[]byte{},
	)

	f.Fuzz(func(t *testing.T, withHash bool, payer []byte, created,
		amount, qty uint64, note []byte) {

		d := &Data{CreatedAt: created, Amount: amount, Quantity: qty}
		copy(d.PayerID[:], payer)
		if withHash {
			d.OfferHash = fn.Some([32]byte{byte(created)})
		}
		if len(note) > 0 {
			d.PayerNote = note
		}

		enc, err := Encode(d)
		if len(note) > MaxPayerNoteLen {
			if err == nil {
				t.Fatal("oversized payer note accepted")
			}

			return
		}
		if err != nil {
			t.Fatalf("encode: %v", err)
		}

		got, err := Decode(enc)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !reflect.DeepEqual(d, got) {
			t.Fatalf("round trip mismatch:\n%+v\n%+v", d, got)
		}
	})
}
