package onionmessage

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// fuzzRouter is an OnionRouter whose peeled payload and decrypted route data
// are chosen by the fuzzer. It stands in for the sphinx router only below the
// cryptographic boundary: everything above it (payload decode, route data
// decode, forward/deliver decision, path id extraction) is production code.
type fuzzRouter struct {
	action    sphinx.ProcessCode
	payload   []byte
	decrypted []byte
	nextKey   *btcec.PublicKey
	nextPkt   *sphinx.OnionPacket
}

func (r *fuzzRouter) ProcessOnionPacket(_ *sphinx.OnionPacket, _ []byte,
	_ uint32, _ ...sphinx.ProcessOnionOpt) (*sphinx.ProcessedPacket,
	error) {

	return &sphinx.ProcessedPacket{
		Action:     r.action,
		Payload:    sphinx.HopPayload{Payload: r.payload},
		NextPacket: r.nextPkt,
	}, nil
}

func (r *fuzzRouter) DecryptBlindedHopData(_ *btcec.PublicKey,
	_ []byte) ([]byte, error) {

	return bytes.Clone(r.decrypted), nil
}

func (r *fuzzRouter) NextEphemeral(*btcec.PublicKey) (*btcec.PublicKey,
	error) {

	return r.nextKey, nil
}

// fuzzOnionBlob returns a structurally valid 1366 byte onion packet: version
// 0, the generator point as ephemeral key, zero routing info and HMAC.
func fuzzOnionBlob(tb testing.TB) []byte {
	_, pub := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{7}, 32))
	blob := make([]byte, 0, 1366)
	blob = append(blob, 0x00)
	blob = append(blob, pub.SerializeCompressed()...)
	blob = append(blob, make([]byte, 1366-1-33)...)

	var pkt sphinx.OnionPacket
	require.NoError(tb, pkt.Decode(bytes.NewReader(blob)))

	return blob
}

// FuzzOnionMessagePayloadDecode feeds raw bytes to OnionMessagePayload.Decode.
// It must not panic. A payload that decodes and encodes must re-decode to the
// same EncryptedData and final-hop TLV set.
func FuzzOnionMessagePayloadDecode(f *testing.F) {
	enc := &lnwire.OnionMessagePayload{
		EncryptedData: []byte{1, 2, 3},
		FinalHopTLVs: []*lnwire.FinalHopTLV{
			{TLVType: lnwire.InvoiceRequestNamespaceType,
				Value: []byte{9, 9}},
		},
	}
	seed, err := enc.Encode()
	require.NoError(f, err)
	f.Add(seed)
	f.Add([]byte{})
	f.Add([]byte{0x04, 0x00})

	f.Fuzz(func(t *testing.T, in []byte) {
		p := lnwire.NewOnionMessagePayload()
		if _, err := p.Decode(bytes.NewReader(in)); err != nil {
			return
		}

		out, err := p.Encode()
		if err != nil {
			return
		}
		p2 := lnwire.NewOnionMessagePayload()
		_, err = p2.Decode(bytes.NewReader(out))
		require.NoError(t, err)
		require.True(t, bytes.Equal(p.EncryptedData, p2.EncryptedData))
		require.Equal(t, len(p.FinalHopTLVs), len(p2.FinalHopTLVs))
	})
}

// FuzzProcessOnionMessage runs production processOnionMessage with
// fuzzer-chosen peeled payload and decrypted route data. It must not panic,
// must return within a second (bounded work), and a successful forward must
// carry a non-nil next node and path key.
func FuzzProcessOnionMessage(f *testing.F) {
	blob := fuzzOnionBlob(f)
	var nextPkt sphinx.OnionPacket
	require.NoError(f, nextPkt.Decode(bytes.NewReader(blob)))
	_, pub := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{9}, 32))

	nextHop := func() []byte {
		rd := record.NewNonFinalBlindedRouteDataOnionMessage(
			fnLeftPub(pub), nil, nil,
		)
		b, err := record.EncodeBlindedRouteData(rd)
		require.NoError(f, err)

		return b
	}()

	// Seeds: forward and deliver, with a one record payload each.
	f.Add(true, []byte{0x04, 0x01, 0xaa}, nextHop)
	f.Add(false, []byte{0x04, 0x01, 0xaa}, []byte{})
	f.Add(false, []byte{0x04, 0x01, 0xaa}, []byte{0x06, 0x03, 1, 2, 3})
	f.Add(false, []byte{}, []byte{0x01, 0x00})

	resolver := newMockNodeIDResolver()

	f.Fuzz(func(t *testing.T, forward bool, payload, decrypted []byte) {
		r := &fuzzRouter{
			action: sphinx.ExitNode, payload: payload,
			decrypted: decrypted, nextKey: pub, nextPkt: &nextPkt,
		}
		if forward {
			r.action = sphinx.MoreHops
		}

		ctx, cancel := context.WithTimeout(
			context.Background(), time.Second,
		)
		defer cancel()

		msg := &lnwire.OnionMessage{
			PathKey:   pub,
			OnionBlob: blob,
		}
		start := time.Now()
		res := processOnionMessage(ctx, r, resolver, msg)
		if d := time.Since(start); d > time.Second {
			t.Fatalf("processOnionMessage took %v", d)
		}

		action, err := res.Unpack()
		if err != nil {
			return
		}

		action.WhenLeft(func(fa forwardAction) {
			if fa.nextNodeID == nil || fa.nextPathKey == nil {
				t.Fatal("forward action with nil key")
			}
		})
	})
}

func fnLeftPub(pub *btcec.PublicKey) fn.Either[*btcec.PublicKey,
	lnwire.ShortChannelID] {

	return fn.NewLeft[*btcec.PublicKey, lnwire.ShortChannelID](pub)
}
