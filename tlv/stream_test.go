package tlv_test

import (
	"bytes"
	"io"
	"reflect"
	"testing"

	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

type parsedTypeTest struct {
	name           string
	encode         []tlv.Type
	decode         []tlv.Type
	expParsedTypes tlv.TypeMap
}

// TestParsedTypes asserts that a Stream will properly return the set of types
// that it encounters when the type is known-and-decoded or unknown-and-ignored.
func TestParsedTypes(t *testing.T) {
	const (
		knownType       = 1
		unknownType     = 3
		secondKnownType = 4
	)

	tests := []parsedTypeTest{
		{
			name:   "known and unknown",
			encode: []tlv.Type{knownType, unknownType},
			decode: []tlv.Type{knownType},
			expParsedTypes: tlv.TypeMap{
				unknownType: []byte{0, 0, 0, 0, 0, 0, 0, 0},
				knownType:   nil,
			},
		},
		{
			name:   "known and missing known",
			encode: []tlv.Type{knownType},
			decode: []tlv.Type{knownType, secondKnownType},
			expParsedTypes: tlv.TypeMap{
				knownType: nil,
			},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			testParsedTypes(t, test)
		})
	}
}

// TestUnknownRecordDeclaredLength verifies unknown record handling for lengths
// outside the available input and decoder range.
func TestUnknownRecordDeclaredLength(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		encoded  []byte
		expected error
	}{
		{
			name:     "large length with missing value",
			encoded:  []byte("0\xff00000000"),
			expected: io.ErrUnexpectedEOF,
		},
		{
			// A length of 1 TB must be rejected as the bytes run
			// out, without attempting to reserve the declared
			// length up front.
			name: "very large length with missing value",
			encoded: []byte{
				0x30, 0xff, 0x00, 0x00, 0x01, 0x00, 0x00,
				0x00, 0x00, 0x00, 0x00, 0x00,
			},
			expected: io.ErrUnexpectedEOF,
		},
		{
			name: "length exceeds max int64",
			encoded: []byte{
				0x01, 0xff, 0xff, 0xff, 0xff, 0xff,
				0xff, 0xff, 0xff, 0xff,
			},
			expected: tlv.ErrRecordTooLarge,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stream := tlv.MustNewStream()
			parsedTypes, err := stream.DecodeWithParsedTypes(
				bytes.NewReader(test.encoded),
			)
			require.ErrorIs(t, err, test.expected)
			require.Nil(t, parsedTypes)
		})
	}
}

func testParsedTypes(t *testing.T, test parsedTypeTest) {
	encRecords := make([]tlv.Record, 0, len(test.encode))
	for _, typ := range test.encode {
		encRecords = append(
			encRecords, tlv.MakePrimitiveRecord(typ, new(uint64)),
		)
	}

	decRecords := make([]tlv.Record, 0, len(test.decode))
	for _, typ := range test.decode {
		decRecords = append(
			decRecords, tlv.MakePrimitiveRecord(typ, new(uint64)),
		)
	}

	// Construct a stream that will encode the test's set of types.
	encStream := tlv.MustNewStream(encRecords...)

	var b bytes.Buffer
	if err := encStream.Encode(&b); err != nil {
		t.Fatalf("unable to encode stream: %v", err)
	}

	// Create a stream that will parse a subset of the test's types.
	decStream := tlv.MustNewStream(decRecords...)

	parsedTypes, err := decStream.DecodeWithParsedTypes(
		bytes.NewReader(b.Bytes()),
	)
	require.NoError(t, err, "error decoding")
	if !reflect.DeepEqual(parsedTypes, test.expParsedTypes) {
		t.Fatalf("error mismatch on parsed types")
	}
}

var (
	smallValue      = 1
	smallValueBytes = []byte{
		// uint32 tlv, value uses 1 byte.
		0xa, 0x1, 0x1,
		// uint64 tlv, value uses 1 byte.
		0xb, 0x1, 0x1,
	}

	medianValue      = 255
	medianValueBytes = []byte{
		// uint32 tlv, value uses 3 byte.
		0xa, 0x3, 0xfd, 0x0, 0xff,
		// uint64 tlv, value uses 3 byte.
		0xb, 0x3, 0xfd, 0x0, 0xff,
	}

	largeValue      = 65536
	largeValueBytes = []byte{
		// uint32 tlv, value uses 5 byte.
		0xa, 0x5, 0xfe, 0x0, 0x1, 0x0, 0x0,
		// uint64 tlv, value uses 5 byte.
		0xb, 0x5, 0xfe, 0x0, 0x1, 0x0, 0x0,
	}
)

// TestEncodeBigSizeFormatTlvStream tests that the bigsize encoder works as
// expected.
func TestEncodeBigSizeFormatTlvStream(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		value         int
		expectedBytes []byte
	}{
		{
			// Test encode 1, which saves us space.
			name:          "encode small value",
			value:         smallValue,
			expectedBytes: smallValueBytes,
		},
		{
			// Test encode 255, which still saves us space.
			name:          "encode median value",
			value:         medianValue,
			expectedBytes: medianValueBytes,
		},
		{
			// Test encode 65536, which takes more space to encode
			// an uint32.
			name:          "encode large value",
			value:         largeValue,
			expectedBytes: largeValueBytes,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			testUint32 := uint32(tc.value)
			testUint64 := uint64(tc.value)
			ts := makeBigSizeFormatTlvStream(
				t, &testUint32, &testUint64,
			)

			// Encode the tlv stream.
			buf := bytes.NewBuffer([]byte{})
			require.NoError(t, ts.Encode(buf))

			// Check the bytes are written as expected.
			require.Equal(t, tc.expectedBytes, buf.Bytes())
		})
	}
}

// TestDecodeBigSizeFormatTlvStream tests that the bigsize decoder works as
// expected.
func TestDecodeBigSizeFormatTlvStream(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		bytes         []byte
		expectedValue int
	}{
		{
			// Test decode 1.
			name: "decode small value",
			bytes: []byte{
				// uint32 tlv, value uses 1 byte.
				0xa, 0x1, 0x1,
				// uint64 tlv, value uses 1 byte.
				0xb, 0x1, 0x1,
			},
			expectedValue: smallValue,
		},
		{
			// Test decode 255.
			name: "decode median value",
			bytes: []byte{
				// uint32 tlv, value uses 3 byte.
				0xa, 0x3, 0xfd, 0x0, 0xff,
				// uint64 tlv, value uses 3 byte.
				0xb, 0x3, 0xfd, 0x0, 0xff,
			},
			expectedValue: medianValue,
		},
		{
			// Test decode 65536.
			name: "decode value 65536",
			bytes: []byte{
				// uint32 tlv, value uses 5 byte.
				0xa, 0x5, 0xfe, 0x0, 0x1, 0x0, 0x0,
				// uint64 tlv, value uses 5 byte.
				0xb, 0x5, 0xfe, 0x0, 0x1, 0x0, 0x0,
			},
			expectedValue: largeValue,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var (
				testUint32 uint32
				testUint64 uint64
			)
			ts := makeBigSizeFormatTlvStream(
				t, &testUint32, &testUint64,
			)

			// Decode the tlv stream.
			buf := bytes.NewBuffer(tc.bytes)
			require.NoError(t, ts.Decode(buf))

			// Check the values are written as expected.
			require.EqualValues(t, tc.expectedValue, testUint32)
			require.EqualValues(t, tc.expectedValue, testUint64)
		})
	}
}

func makeBigSizeFormatTlvStream(t *testing.T, vUint32 *uint32,
	vUint64 *uint64) *tlv.Stream {

	const (
		typeUint32 tlv.Type = 10
		typeUint64 tlv.Type = 11
	)

	// Create a dummy tlv stream for testing.
	ts, err := tlv.NewStream(
		tlv.MakeBigSizeRecord(typeUint32, vUint32),
		tlv.MakeBigSizeRecord(typeUint64, vUint64),
	)
	require.NoError(t, err)

	return ts
}

// TestDecodeP2P tests that the p2p variants of the stream decode functions
// work with small records and fail with large records.
func TestDecodeP2P(t *testing.T) {
	t.Parallel()

	const (
		smallType tlv.Type = 8
		largeType tlv.Type = 10
	)

	var (
		smallBytes = []byte{
			0x08, // tlv type = 8
			0x10, // length = 16
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01,
		}

		largeBytes = []byte{
			0x0a,                         // tlv type = 10
			0xfe, 0x00, 0x01, 0x00, 0x00, // length = 65536
		}
	)

	// Verify the expected behavior for the large type.
	s, err := tlv.NewStream(tlv.MakePrimitiveRecord(largeType, &[]byte{}))
	require.NoError(t, err)

	// Decoding with either of the p2p stream decoders should fail with the
	// record too large error.
	buf := bytes.NewBuffer(largeBytes)
	require.Equal(t, s.DecodeP2P(buf), tlv.ErrRecordTooLarge)

	buf2 := bytes.NewBuffer(largeBytes)
	_, err = s.DecodeWithParsedTypesP2P(buf2)
	require.Equal(t, err, tlv.ErrRecordTooLarge)

	// Extend largeBytes with a payload of 65536 bytes so that the non-p2p
	// decoders can successfully decode it.
	largeSlice := make([]byte, 65542)
	copy(largeSlice[:6], largeBytes)
	buf3 := bytes.NewBuffer(largeSlice)
	require.NoError(t, s.Decode(buf3))

	buf4 := bytes.NewBuffer(largeSlice)
	_, err = s.DecodeWithParsedTypes(buf4)
	require.NoError(t, err)

	// Now create a new stream and assert that the p2p-variants can decode
	// small types.
	s2, err := tlv.NewStream(tlv.MakePrimitiveRecord(smallType, &[]byte{}))
	require.NoError(t, err)

	buf5 := bytes.NewBuffer(smallBytes)
	require.NoError(t, s2.DecodeP2P(buf5))

	buf6 := bytes.NewBuffer(smallBytes)
	_, err = s2.DecodeWithParsedTypesP2P(buf6)
	require.NoError(t, err)
}

// TestUnknownRecordZeroLengthValue asserts that an unknown record with a
// zero-length value is reported as a non-nil empty slice. Callers rely on a
// nil check to tell an unknown record apart from a known one, which is
// stored as a nil entry.
func TestUnknownRecordZeroLengthValue(t *testing.T) {
	t.Parallel()

	// Decode a stream holding a single unknown record of type 65537 with
	// a zero-length value.
	stream := tlv.MustNewStream()
	parsedTypes, err := stream.DecodeWithParsedTypes(
		bytes.NewReader([]byte{0xfe, 0x00, 0x01, 0x00, 0x01, 0x00}),
	)
	require.NoError(t, err)

	value, ok := parsedTypes[tlv.Type(65537)]
	require.True(t, ok)
	require.NotNil(t, value)
	require.Empty(t, value)
	require.Zero(t, cap(value))
}

// TestUnknownRecordChunkedValue asserts that an unknown record whose value
// exceeds the internal read chunk size is decoded fully and exactly.
func TestUnknownRecordChunkedValue(t *testing.T) {
	t.Parallel()

	const valueSize = 100_000

	// Encode a single unknown record with a value larger than the 32 KB
	// read chunk, forcing the value to be read in several chunks.
	value := bytes.Repeat([]byte{0xa5}, valueSize)
	encStream := tlv.MustNewStream(
		tlv.MakePrimitiveRecord(tlv.Type(65537), &value),
	)

	var encoded bytes.Buffer
	require.NoError(t, encStream.Encode(&encoded))
	require.Greater(t, encoded.Len(), valueSize)

	// The p2p variant rejects records this large, so decode with the
	// plain variant.
	stream := tlv.MustNewStream()
	parsedTypes, err := stream.DecodeWithParsedTypes(
		bytes.NewReader(encoded.Bytes()),
	)
	require.NoError(t, err)

	decoded := parsedTypes[tlv.Type(65537)]
	require.Equal(t, value, decoded)
	require.Len(t, decoded, valueSize)
}

// TestUnknownRecordRetention asserts that decoding a stream of unknown
// records retains an amount of memory that is proportional to the stream's
// encoded size, rather than to the growth quantum of a per-record buffer.
func TestUnknownRecordRetention(t *testing.T) {
	tests := []struct {
		name       string
		numRecords int
		valueSize  int
	}{
		{
			name:       "empty values",
			numRecords: 10_000,
			valueSize:  0,
		},
		{
			name:       "one byte values",
			numRecords: 9_000,
			valueSize:  1,
		},
		{
			name:       "kilobyte values",
			numRecords: 60,
			valueSize:  1000,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testUnknownRecordRetention(
				t, test.numRecords, test.valueSize,
			)
		})
	}
}

// testUnknownRecordRetention encodes a stream of numRecords unknown records
// carrying values of valueSize bytes, decodes it, and asserts that the
// capacity retained by the decoded values is bounded by the stream's
// encoded size.
func testUnknownRecordRetention(t *testing.T, numRecords, valueSize int) {
	const firstType = 65537

	// Encode a stream of unknown records with strictly increasing odd
	// types, mirroring the shape of the custom records a wire message
	// may carry.
	values := make([][]byte, numRecords)
	records := make([]tlv.Record, numRecords)
	for i := range records {
		values[i] = make([]byte, valueSize)
		records[i] = tlv.MakePrimitiveRecord(
			tlv.Type(firstType+2*i), &values[i],
		)
	}

	encStream := tlv.MustNewStream(records...)

	var encoded bytes.Buffer
	require.NoError(t, encStream.Encode(&encoded))

	wireSize := encoded.Len()

	// Decode the stream and sum the capacity retained by the parsed
	// values.
	decode := func(t *testing.T, p2p bool) {
		stream := tlv.MustNewStream()

		var (
			parsedTypes tlv.TypeMap
			err         error
		)
		if p2p {
			parsedTypes, err = stream.DecodeWithParsedTypesP2P(
				bytes.NewReader(encoded.Bytes()),
			)
		} else {
			parsedTypes, err = stream.DecodeWithParsedTypes(
				bytes.NewReader(encoded.Bytes()),
			)
		}
		require.NoError(t, err)
		require.Len(t, parsedTypes, numRecords)

		var totalCap int
		for typ, value := range parsedTypes {
			// A zero-length value must remain a non-nil empty
			// slice, as callers use a nil check to distinguish
			// unknown records from known ones.
			require.NotNil(t, value, "type %d", typ)
			require.Len(t, value, valueSize)

			totalCap += cap(value)
		}

		// The capacity retained by all decoded values must be
		// bounded by the size of the stream on the wire.
		require.LessOrEqual(
			t, totalCap, wireSize,
			"retained capacity exceeds the wire size",
		)
	}

	// The bound must hold both for wire messages and for records read
	// back from disk.
	t.Run("p2p", func(t *testing.T) { decode(t, true) })
	t.Run("plain", func(t *testing.T) { decode(t, false) })
}

// TestUnknownRecordAllocations asserts that unknown records no longer incur
// one backing-buffer allocation per record. Map growth still allocates, so the
// threshold deliberately allows sublinear bookkeeping allocations.
func TestUnknownRecordAllocations(t *testing.T) {
	const numRecords = 10_000

	encoded := encodeUnknownRecords(t, numRecords, 1)
	allocs := testing.AllocsPerRun(5, func() {
		stream := tlv.MustNewStream()
		parsedTypes, err := stream.DecodeWithParsedTypesP2P(
			bytes.NewReader(encoded),
		)
		require.NoError(t, err)
		require.Len(t, parsedTypes, numRecords)
	})

	require.Less(t, allocs, float64(numRecords/10))
}

// TestUnknownRecordAppendIsolation asserts that extending one decoded value
// cannot overwrite a neighboring value in the shared backing storage.
func TestUnknownRecordAppendIsolation(t *testing.T) {
	values := [][]byte{{1}, {2}}
	records := []tlv.Record{
		tlv.MakePrimitiveRecord(tlv.Type(65537), &values[0]),
		tlv.MakePrimitiveRecord(tlv.Type(65539), &values[1]),
	}
	stream := tlv.MustNewStream(records...)

	var encoded bytes.Buffer
	require.NoError(t, stream.Encode(&encoded))

	parsedTypes, err := tlv.MustNewStream().DecodeWithParsedTypesP2P(
		bytes.NewReader(encoded.Bytes()),
	)
	require.NoError(t, err)

	first := parsedTypes[tlv.Type(65537)]
	second := parsedTypes[tlv.Type(65539)]
	first = append(first, 3)
	require.Equal(t, []byte{1, 3}, first)
	require.Equal(t, []byte{2}, second)
}

// BenchmarkUnknownRecordDecode reports the allocation and byte cost of the
// maximum-record-count attack shape fixed by this change.
func BenchmarkUnknownRecordDecode(b *testing.B) {
	const numRecords = 10_000

	encoded := encodeUnknownRecords(b, numRecords, 1)
	b.ReportAllocs()
	b.SetBytes(int64(len(encoded)))
	b.ResetTimer()

	for range b.N {
		stream := tlv.MustNewStream()
		parsedTypes, err := stream.DecodeWithParsedTypesP2P(
			bytes.NewReader(encoded),
		)
		if err != nil {
			b.Fatal(err)
		}
		if len(parsedTypes) != numRecords {
			b.Fatalf("decoded %d records", len(parsedTypes))
		}
	}
}

// encodeUnknownRecords encodes a monotonically ordered stream of unknown
// records for allocation tests and benchmarks.
func encodeUnknownRecords(tb testing.TB, numRecords, valueSize int) []byte {
	tb.Helper()

	values := make([][]byte, numRecords)
	records := make([]tlv.Record, numRecords)
	for i := range records {
		values[i] = make([]byte, valueSize)
		records[i] = tlv.MakePrimitiveRecord(
			tlv.Type(65537+2*i), &values[i],
		)
	}

	stream := tlv.MustNewStream(records...)
	var encoded bytes.Buffer
	require.NoError(tb, stream.Encode(&encoded))

	return encoded.Bytes()
}
