package lnwire

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestShrincsSigRecord checks the bounds of the SHRINCS signature record: a
// signature is between the smallest stateful and the stateless size.
func TestShrincsSigRecord(t *testing.T) {
	t.Parallel()

	encode := func(sig []byte) []byte {
		raw := ShrincsSig(sig)
		record := tlv.NewRecordT[ShrincsSigRecordTypeT](raw)

		var extraData ExtraOpaqueData
		require.NoError(t, extraData.PackRecords(&record))

		return extraData
	}
	decode := func(raw []byte) ([]byte, error) {
		record := tlv.ZeroRecordT[ShrincsSigRecordTypeT, ShrincsSig]()
		extraData := ExtraOpaqueData(raw)
		typeMap, err := extraData.ExtractRecords(&record)
		if err != nil {
			return nil, err
		}
		require.Contains(t, typeMap, record.TlvType())

		return record.Val, nil
	}

	require.Equal(t, shrincs.StatefulSignatureSizeMin+1, MinShrincsSigSize)
	require.Equal(t, shrincs.StatelessSignatureSize+1, MaxShrincsSigSize)

	for _, size := range []int{
		MinShrincsSigSize, 790, MaxShrincsSigSize,
	} {
		sig := bytes.Repeat([]byte{0xab}, size)
		decoded, err := decode(encode(sig))
		require.NoError(t, err)
		require.Equal(t, sig, decoded)
	}

	for _, size := range []int{
		0, 1, MinShrincsSigSize - 1, MaxShrincsSigSize + 1,
	} {
		_, err := decode(encode(bytes.Repeat([]byte{0xab}, size)))
		require.Error(t, err, "size %d", size)
	}

	// An empty signature gives no record at all.
	require.True(t, SomeShrincsSig(nil).IsNone())
	require.Nil(t, ShrincsSigBytes(SomeShrincsSig(nil)))

	sig := bytes.Repeat([]byte{1}, 790)
	require.Equal(t, sig, ShrincsSigBytes(SomeShrincsSig(sig)))
}

// TestShrincsPubKeyRecord checks that a SHRINCS public key record must be
// exactly 48 bytes.
func TestShrincsPubKeyRecord(t *testing.T) {
	t.Parallel()

	var key ShrincsPubKey
	copy(key[:], bytes.Repeat([]byte{7}, ShrincsPubKeySize))

	msg := &OpenChannel{
		ShrincsFundingKey: SomeShrincsPubKey(key),
	}
	var extraData ExtraOpaqueData
	msg.ShrincsFundingKey.WhenSome(func(r ShrincsPubKeyTLV) {
		require.NoError(t, extraData.PackRecords(&r))
	})

	record := tlv.ZeroRecordT[ShrincsKeyRecordTypeT, ShrincsPubKey]()
	_, err := extraData.ExtractRecords(&record)
	require.NoError(t, err)
	require.Equal(t, key, record.Val)

	// The same record with one byte less doesn't decode.
	short := ExtraOpaqueData(bytes.Clone(extraData[:len(extraData)-1]))
	short[1]--
	_, err = short.ExtractRecords(&record)
	require.Error(t, err)
}

// TestShrincsFieldsRoundTrip checks that the SHRINCS fields of the funding,
// commitment and closing messages survive encoding and decoding.
func TestShrincsFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	sig := bytes.Repeat([]byte{3}, 790)

	roundTrip := func(msg Message) Message {
		var b bytes.Buffer
		_, err := WriteMessage(&b, msg, 0)
		require.NoError(t, err)

		parsed, err := ReadMessage(&b, 0)
		require.NoError(t, err)

		return parsed
	}

	// A message without the field decodes without it.
	parsedSig, ok := roundTrip(&CommitSig{}).(*CommitSig)
	require.True(t, ok)
	require.True(t, parsedSig.ShrincsSig.IsNone())

	parsedSig, ok = roundTrip(&CommitSig{
		ShrincsSig: SomeShrincsSig(sig),
	}).(*CommitSig)
	require.True(t, ok)
	require.Equal(t, sig, ShrincsSigBytes(parsedSig.ShrincsSig))

	created, ok := roundTrip(&FundingCreated{
		ShrincsSig: SomeShrincsSig(sig),
	}).(*FundingCreated)
	require.True(t, ok)
	require.Equal(t, sig, ShrincsSigBytes(created.ShrincsSig))

	signed, ok := roundTrip(&FundingSigned{
		ShrincsSig: SomeShrincsSig(sig),
	}).(*FundingSigned)
	require.True(t, ok)
	require.Equal(t, sig, ShrincsSigBytes(signed.ShrincsSig))

	// A closing signature can be a stateless one.
	stateless := bytes.Repeat([]byte{4}, MaxShrincsSigSize)
	closing, ok := roundTrip(&ClosingSigned{
		FeeSatoshis: 1234,
		ShrincsSig:  SomeShrincsSig(stateless),
	}).(*ClosingSigned)
	require.True(t, ok)
	require.EqualValues(t, 1234, closing.FeeSatoshis)
	require.Equal(t, stateless, ShrincsSigBytes(closing.ShrincsSig))
	require.True(t, closing.PartialSig.IsNone())

	closing, ok = roundTrip(&ClosingSigned{}).(*ClosingSigned)
	require.True(t, ok)
	require.True(t, closing.ShrincsSig.IsNone())
}

// TestShrincsCommitFieldsRoundTrip checks that the SHRINCS commitment key and
// the revocation hash survive encoding and decoding in the messages that
// carry them, and that a message without them decodes without them.
func TestShrincsCommitFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pubKey := priv.PubKey()

	var (
		fundingKey ShrincsPubKey
		commitKey  ShrincsPubKey
		revHash    = [32]byte{9, 8, 7}
	)
	copy(fundingKey[:], bytes.Repeat([]byte{1}, ShrincsPubKeySize))
	copy(commitKey[:], bytes.Repeat([]byte{2}, ShrincsPubKeySize))

	roundTrip := func(msg Message) Message {
		var b bytes.Buffer
		_, err := WriteMessage(&b, msg, 0)
		require.NoError(t, err)

		parsed, err := ReadMessage(&b, 0)
		require.NoError(t, err)

		return parsed
	}

	openChannel := func() *OpenChannel {
		return &OpenChannel{
			FundingKey:            pubKey,
			RevocationPoint:       pubKey,
			PaymentPoint:          pubKey,
			DelayedPaymentPoint:   pubKey,
			HtlcPoint:             pubKey,
			FirstCommitmentPoint:  pubKey,
			ShrincsRevocationHash: SomeShrincsRevHash(nil),
		}
	}

	// open_channel carries both keys and the first revocation hash, each
	// in a record of its own.
	open := openChannel()
	open.ShrincsFundingKey = SomeShrincsPubKey(fundingKey)
	open.ShrincsCommitKey = SomeShrincsCommitKey(commitKey)
	open.ShrincsRevocationHash = SomeShrincsRevHash(&revHash)
	parsedOpen, ok := roundTrip(open).(*OpenChannel)
	require.True(t, ok)
	require.Equal(
		t, fundingKey, parsedOpen.ShrincsFundingKey.UnwrapOrFail(t).Val,
	)
	require.Equal(
		t, &commitKey, ShrincsCommitKey(parsedOpen.ShrincsCommitKey),
	)
	require.Equal(
		t, &revHash, ShrincsRevHash(parsedOpen.ShrincsRevocationHash),
	)

	parsedOpen, ok = roundTrip(openChannel()).(*OpenChannel)
	require.True(t, ok)
	require.True(t, parsedOpen.ShrincsFundingKey.IsNone())
	require.Nil(t, ShrincsCommitKey(parsedOpen.ShrincsCommitKey))
	require.Nil(t, ShrincsRevHash(parsedOpen.ShrincsRevocationHash))

	// accept_channel carries the same three fields.
	accept := &AcceptChannel{
		FundingKey:            pubKey,
		RevocationPoint:       pubKey,
		PaymentPoint:          pubKey,
		DelayedPaymentPoint:   pubKey,
		HtlcPoint:             pubKey,
		FirstCommitmentPoint:  pubKey,
		ShrincsFundingKey:     SomeShrincsPubKey(fundingKey),
		ShrincsCommitKey:      SomeShrincsCommitKey(commitKey),
		ShrincsRevocationHash: SomeShrincsRevHash(&revHash),
	}
	parsedAccept, ok := roundTrip(accept).(*AcceptChannel)
	require.True(t, ok)
	require.Equal(
		t, fundingKey,
		parsedAccept.ShrincsFundingKey.UnwrapOrFail(t).Val,
	)
	require.Equal(
		t, &commitKey, ShrincsCommitKey(parsedAccept.ShrincsCommitKey),
	)
	require.Equal(
		t, &revHash,
		ShrincsRevHash(parsedAccept.ShrincsRevocationHash),
	)

	// channel_ready and revoke_and_ack carry the revocation hash of the
	// commitment whose point they send.
	ready := NewChannelReady(ChannelID{1}, pubKey)
	parsedReady, ok := roundTrip(ready).(*ChannelReady)
	require.True(t, ok)
	require.Nil(t, ShrincsRevHash(parsedReady.ShrincsRevocationHash))

	ready.ShrincsRevocationHash = SomeShrincsRevHash(&revHash)
	parsedReady, ok = roundTrip(ready).(*ChannelReady)
	require.True(t, ok)
	require.Equal(
		t, &revHash, ShrincsRevHash(parsedReady.ShrincsRevocationHash),
	)

	revoke := NewRevokeAndAck()
	revoke.NextRevocationKey = pubKey
	parsedRevoke, ok := roundTrip(revoke).(*RevokeAndAck)
	require.True(t, ok)
	require.Nil(t, ShrincsRevHash(parsedRevoke.ShrincsRevocationHash))

	revoke.ShrincsRevocationHash = SomeShrincsRevHash(&revHash)
	parsedRevoke, ok = roundTrip(revoke).(*RevokeAndAck)
	require.True(t, ok)
	require.Equal(
		t, &revHash, ShrincsRevHash(parsedRevoke.ShrincsRevocationHash),
	)
	require.True(t, parsedRevoke.LocalNonce.IsNone())
}
