package lnwire

import (
	"io"

	"github.com/btcsuite/btcd/shrincs"
	"github.com/lightningnetwork/lnd/tlv"
)

const (
	// ShrincsPubKeySize is the size of a SHRINCS public key.
	ShrincsPubKeySize = shrincs.PublicKeySize

	// MinShrincsSigSize is the size of the smallest SHRINCS signature,
	// the stateful one of a leaf at depth one, with its sighash byte.
	MinShrincsSigSize = shrincs.StatefulSignatureSizeMin + 1

	// MaxShrincsSigSize is the size of the largest SHRINCS signature, the
	// stateless one, with its sighash byte.
	MaxShrincsSigSize = shrincs.StatelessSignatureSize + 1
)

type (
	// ShrincsKeyRecordTypeT is the TLV type used to encode the SHRINCS
	// funding public key of a channel party.
	ShrincsKeyRecordTypeT = tlv.TlvType41

	// ShrincsSigRecordTypeT is the TLV type used to encode a SHRINCS
	// signature for a commitment transaction.
	ShrincsSigRecordTypeT = tlv.TlvType43

	// ShrincsPubKey is a SHRINCS public key. In a channel with a SHRINCS
	// funding output, each party has one, and both sign every commitment
	// transaction of the other party with theirs.
	ShrincsPubKey [ShrincsPubKeySize]byte

	// ShrincsPubKeyTLV is a TLV record for a SHRINCS public key.
	ShrincsPubKeyTLV = tlv.RecordT[ShrincsKeyRecordTypeT, ShrincsPubKey]

	// OptShrincsPubKeyTLV is an optional TLV record for a SHRINCS public
	// key.
	OptShrincsPubKeyTLV = tlv.OptionalRecordT[
		ShrincsKeyRecordTypeT, ShrincsPubKey,
	]

	// ShrincsCommitKeyRecordTypeT is the TLV type used to encode the
	// SHRINCS commitment public key of a channel party.
	ShrincsCommitKeyRecordTypeT = tlv.TlvType45

	// ShrincsCommitKeyTLV is a TLV record for a SHRINCS commitment
	// public key.
	ShrincsCommitKeyTLV = tlv.RecordT[
		ShrincsCommitKeyRecordTypeT, ShrincsPubKey,
	]

	// OptShrincsCommitKeyTLV is an optional TLV record for a SHRINCS
	// commitment public key.
	OptShrincsCommitKeyTLV = tlv.OptionalRecordT[
		ShrincsCommitKeyRecordTypeT, ShrincsPubKey,
	]

	// ShrincsRevHashRecordTypeT is the TLV type used to encode the
	// revocation hash of a commitment: the hash of its per commitment
	// secret.
	ShrincsRevHashRecordTypeT = tlv.TlvType47

	// ShrincsRevHashTLV is a TLV record for a revocation hash.
	ShrincsRevHashTLV = tlv.RecordT[ShrincsRevHashRecordTypeT, [32]byte]

	// OptShrincsRevHashTLV is an optional TLV record for a revocation
	// hash.
	OptShrincsRevHashTLV = tlv.OptionalRecordT[
		ShrincsRevHashRecordTypeT, [32]byte,
	]

	// ShrincsSig is a SHRINCS signature, stateful or stateless.
	ShrincsSig []byte

	// ShrincsSigTLV is a TLV record for a SHRINCS signature.
	ShrincsSigTLV = tlv.RecordT[ShrincsSigRecordTypeT, ShrincsSig]

	// OptShrincsSigTLV is an optional TLV record for a SHRINCS
	// signature.
	OptShrincsSigTLV = tlv.OptionalRecordT[
		ShrincsSigRecordTypeT, ShrincsSig,
	]
)

var (
	// shrincsKeyRecordType is the TLV (integer) type of a SHRINCS public
	// key.
	shrincsKeyRecordType tlv.Type = (ShrincsKeyRecordTypeT)(nil).TypeVal()

	// shrincsSigRecordType is the TLV (integer) type of a SHRINCS
	// signature.
	shrincsSigRecordType tlv.Type = (ShrincsSigRecordTypeT)(nil).TypeVal()
)

// Record returns a TLV record that can be used to encode/decode the SHRINCS
// public key from a given TLV stream.
func (k *ShrincsPubKey) Record() tlv.Record {
	return tlv.MakeStaticRecord(
		shrincsKeyRecordType, k, ShrincsPubKeySize,
		shrincsKeyEncoder, shrincsKeyDecoder,
	)
}

func shrincsKeyEncoder(w io.Writer, val interface{}, _ *[8]byte) error {
	if v, ok := val.(*ShrincsPubKey); ok {
		_, err := w.Write(v[:])
		return err
	}

	return tlv.NewTypeForEncodingErr(val, "lnwire.ShrincsPubKey")
}

func shrincsKeyDecoder(r io.Reader, val interface{}, _ *[8]byte,
	l uint64) error {

	if v, ok := val.(*ShrincsPubKey); ok && l == ShrincsPubKeySize {
		_, err := io.ReadFull(r, v[:])
		return err
	}

	return tlv.NewTypeForDecodingErr(
		val, "lnwire.ShrincsPubKey", l, ShrincsPubKeySize,
	)
}

// Record returns a TLV record that can be used to encode/decode the SHRINCS
// signature from a given TLV stream.
func (s *ShrincsSig) Record() tlv.Record {
	sizeFunc := func() uint64 {
		return uint64(len(*s))
	}

	return tlv.MakeDynamicRecord(
		shrincsSigRecordType, s, sizeFunc, shrincsSigEncoder,
		shrincsSigDecoder,
	)
}

func shrincsSigEncoder(w io.Writer, val interface{}, _ *[8]byte) error {
	if v, ok := val.(*ShrincsSig); ok {
		_, err := w.Write(*v)
		return err
	}

	return tlv.NewTypeForEncodingErr(val, "lnwire.ShrincsSig")
}

func shrincsSigDecoder(r io.Reader, val interface{}, _ *[8]byte,
	l uint64) error {

	// A signature is at least the smallest stateful signature, and at
	// most the stateless one.
	if v, ok := val.(*ShrincsSig); ok && l >= MinShrincsSigSize &&
		l <= MaxShrincsSigSize {

		sig := make([]byte, l)
		if _, err := io.ReadFull(r, sig); err != nil {
			return err
		}
		*v = sig

		return nil
	}

	return tlv.NewTypeForDecodingErr(
		val, "lnwire.ShrincsSig", l, MaxShrincsSigSize,
	)
}

// SomeShrincsPubKey wraps a SHRINCS public key in an optional TLV record.
func SomeShrincsPubKey(key ShrincsPubKey) OptShrincsPubKeyTLV {
	return tlv.SomeRecordT(
		tlv.NewRecordT[ShrincsKeyRecordTypeT, ShrincsPubKey](key),
	)
}

// SomeShrincsCommitKey wraps a SHRINCS commitment public key in an optional
// TLV record.
func SomeShrincsCommitKey(key ShrincsPubKey) OptShrincsCommitKeyTLV {
	return tlv.SomeRecordT(
		tlv.NewRecordT[ShrincsCommitKeyRecordTypeT, ShrincsPubKey](key),
	)
}

// ShrincsCommitKey returns the key of an optional TLV record, or nil if the
// record is empty.
func ShrincsCommitKey(key OptShrincsCommitKeyTLV) *ShrincsPubKey {
	var raw *ShrincsPubKey
	key.WhenSomeV(func(k ShrincsPubKey) {
		raw = &k
	})

	return raw
}

// SomeShrincsRevHash wraps a revocation hash in an optional TLV record. A nil
// hash gives an empty record.
func SomeShrincsRevHash(hash *[32]byte) OptShrincsRevHashTLV {
	if hash == nil {
		var none OptShrincsRevHashTLV
		return none
	}

	return tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[ShrincsRevHashRecordTypeT](*hash),
	)
}

// ShrincsRevHash returns the revocation hash of an optional TLV record, or
// nil if the record is empty.
func ShrincsRevHash(hash OptShrincsRevHashTLV) *[32]byte {
	var raw *[32]byte
	hash.WhenSomeV(func(h [32]byte) {
		raw = &h
	})

	return raw
}

// SomeShrincsSig wraps a SHRINCS signature in an optional TLV record. An
// empty signature gives an empty record.
func SomeShrincsSig(sig []byte) OptShrincsSigTLV {
	if len(sig) == 0 {
		var none OptShrincsSigTLV
		return none
	}

	return tlv.SomeRecordT(
		tlv.NewRecordT[ShrincsSigRecordTypeT, ShrincsSig](sig),
	)
}

// ShrincsSigBytes returns the signature of an optional TLV record, or nil if
// the record is empty.
func ShrincsSigBytes(sig OptShrincsSigTLV) []byte {
	var raw []byte
	sig.WhenSomeV(func(s ShrincsSig) {
		raw = s
	})

	return raw
}
