package lnwire

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPeerStorageWireFormat checks the exact bytes of both peer storage
// messages against the BOLT 1 layout: a 2-byte type, a 2-byte blob length and
// the blob itself.
func TestPeerStorageWireFormat(t *testing.T) {
	t.Parallel()

	blob := []byte{0xde, 0xad, 0xbe, 0xef}

	testCases := []struct {
		name    string
		msg     Message
		wireHex string
	}{
		{
			name:    "peer_storage",
			msg:     &PeerStorage{Blob: blob},
			wireHex: "00070004deadbeef",
		},
		{
			name:    "peer_storage_retrieval",
			msg:     &PeerStorageRetrieval{Blob: blob},
			wireHex: "00090004deadbeef",
		},
		{
			name:    "empty peer_storage",
			msg:     &PeerStorage{},
			wireHex: "00070000",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var b bytes.Buffer
			_, err := WriteMessage(&b, tc.msg, 0)
			require.NoError(t, err)
			require.Equal(
				t, tc.wireHex, hex.EncodeToString(b.Bytes()),
			)

			msg, err := ReadMessage(&b, 0)
			require.NoError(t, err)
			require.Equal(t, tc.msg, msg)
		})
	}
}

// TestPeerStorageBlobSizeLimit makes sure a blob that fills the whole message
// body is accepted and a blob one byte larger is rejected on both the encode
// and the decode path.
func TestPeerStorageBlobSizeLimit(t *testing.T) {
	t.Parallel()

	// The spec caps the blob at 65531 bytes.
	require.Equal(t, 65531, MaxPeerStorageBlobSize)

	maxBlob := bytes.Repeat([]byte{0x01}, MaxPeerStorageBlobSize)

	var b bytes.Buffer
	_, err := WriteMessage(&b, &PeerStorage{Blob: maxBlob}, 0)
	require.NoError(t, err)

	msg, err := ReadMessage(&b, 0)
	require.NoError(t, err)
	require.Equal(t, &PeerStorage{Blob: maxBlob}, msg)

	tooLarge := make([]byte, MaxPeerStorageBlobSize+1)

	b.Reset()
	err = (&PeerStorage{Blob: tooLarge}).Encode(&b, 0)
	require.ErrorIs(t, err, ErrPeerStorageBlobTooLarge)

	err = (&PeerStorageRetrieval{Blob: tooLarge}).Encode(&b, 0)
	require.ErrorIs(t, err, ErrPeerStorageBlobTooLarge)

	// A length prefix above the limit is rejected before the blob is read.
	var retrieval PeerStorageRetrieval
	err = retrieval.Decode(bytes.NewReader([]byte{0xff, 0xfc}), 0)
	require.ErrorIs(t, err, ErrPeerStorageBlobTooLarge)
}

// TestPeerStorageTruncated makes sure a message whose length prefix promises
// more bytes than it carries fails to decode.
func TestPeerStorageTruncated(t *testing.T) {
	t.Parallel()

	var msg PeerStorage
	err := msg.Decode(bytes.NewReader([]byte{0x00, 0x04, 0xde, 0xad}), 0)
	require.Error(t, err)
}
