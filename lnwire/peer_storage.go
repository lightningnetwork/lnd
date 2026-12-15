package lnwire

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// MaxPeerStorageBlobSize is the largest blob that may be carried by a
// peer_storage or peer_storage_retrieval message. A blob of this size, along
// with its 2-byte length prefix, fills the entire message body.
const MaxPeerStorageBlobSize = MaxMsgBody - 2

// ErrPeerStorageBlobTooLarge is returned when a peer storage blob is larger
// than MaxPeerStorageBlobSize.
var ErrPeerStorageBlobTooLarge = fmt.Errorf("peer storage blob exceeds %d "+
	"bytes", MaxPeerStorageBlobSize)

// PeerStorage is sent by a node to ask a peer that advertises
// option_provide_storage to keep an opaque blob on its behalf. The receiver
// replaces any blob it already holds for the sender, and sends the latest one
// back in a PeerStorageRetrieval message after every reconnection.
//
// The blob is never interpreted by the storing peer, so the sender is
// responsible for encrypting it and for checking its integrity when it comes
// back.
type PeerStorage struct {
	// Blob is the data the sender wants the receiver to store.
	Blob []byte

	// ExtraData is the set of data that was appended to this message to
	// fill out the full maximum transport message size. These fields can
	// be used to specify optional data such as custom TLV fields.
	ExtraData ExtraOpaqueData
}

// A compile time check to ensure PeerStorage implements the lnwire.Message
// interface.
var _ Message = (*PeerStorage)(nil)

// A compile time check to ensure PeerStorage implements the
// lnwire.SizeableMessage interface.
var _ SizeableMessage = (*PeerStorage)(nil)

// Encode serializes the target PeerStorage into the passed io.Writer observing
// the protocol version specified.
//
// This is part of the lnwire.Message interface.
func (p *PeerStorage) Encode(w *bytes.Buffer, _ uint32) error {
	return encodePeerStorageBlob(w, p.Blob, p.ExtraData)
}

// Decode deserializes a serialized PeerStorage message stored in the passed
// io.Reader observing the specified protocol version.
//
// This is part of the lnwire.Message interface.
func (p *PeerStorage) Decode(r io.Reader, _ uint32) error {
	var err error
	p.Blob, p.ExtraData, err = decodePeerStorageBlob(r)

	return err
}

// MsgType returns the integer uniquely identifying this message type on the
// wire.
//
// This is part of the lnwire.Message interface.
func (p *PeerStorage) MsgType() MessageType {
	return MsgPeerStorage
}

// SerializedSize returns the serialized size of the message in bytes.
//
// This is part of the lnwire.SizeableMessage interface.
func (p *PeerStorage) SerializedSize() (uint32, error) {
	return MessageSerializedSize(p)
}

// PeerStorageRetrieval is sent by a node that stores a blob for a peer. It
// carries the last blob received from that peer and is sent after the init
// messages are exchanged on every reconnection.
type PeerStorageRetrieval struct {
	// Blob is the last blob the sender stored for the receiver.
	Blob []byte

	// ExtraData is the set of data that was appended to this message to
	// fill out the full maximum transport message size. These fields can
	// be used to specify optional data such as custom TLV fields.
	ExtraData ExtraOpaqueData
}

// A compile time check to ensure PeerStorageRetrieval implements the
// lnwire.Message interface.
var _ Message = (*PeerStorageRetrieval)(nil)

// A compile time check to ensure PeerStorageRetrieval implements the
// lnwire.SizeableMessage interface.
var _ SizeableMessage = (*PeerStorageRetrieval)(nil)

// Encode serializes the target PeerStorageRetrieval into the passed io.Writer
// observing the protocol version specified.
//
// This is part of the lnwire.Message interface.
func (p *PeerStorageRetrieval) Encode(w *bytes.Buffer, _ uint32) error {
	return encodePeerStorageBlob(w, p.Blob, p.ExtraData)
}

// Decode deserializes a serialized PeerStorageRetrieval message stored in the
// passed io.Reader observing the specified protocol version.
//
// This is part of the lnwire.Message interface.
func (p *PeerStorageRetrieval) Decode(r io.Reader, _ uint32) error {
	var err error
	p.Blob, p.ExtraData, err = decodePeerStorageBlob(r)

	return err
}

// MsgType returns the integer uniquely identifying this message type on the
// wire.
//
// This is part of the lnwire.Message interface.
func (p *PeerStorageRetrieval) MsgType() MessageType {
	return MsgPeerStorageRetrieval
}

// SerializedSize returns the serialized size of the message in bytes.
//
// This is part of the lnwire.SizeableMessage interface.
func (p *PeerStorageRetrieval) SerializedSize() (uint32, error) {
	return MessageSerializedSize(p)
}

// encodePeerStorageBlob writes the length-prefixed blob followed by any extra
// data. Both peer storage messages share this layout.
func encodePeerStorageBlob(w *bytes.Buffer, blob []byte,
	extraData ExtraOpaqueData) error {

	if len(blob) > MaxPeerStorageBlobSize {
		return fmt.Errorf("%w: got %d bytes",
			ErrPeerStorageBlobTooLarge, len(blob))
	}

	if err := writeDataWithLength(w, blob); err != nil {
		return err
	}

	return WriteBytes(w, extraData)
}

// decodePeerStorageBlob reads the length-prefixed blob followed by any extra
// data. An empty blob or empty extra data is returned as nil so that a message
// survives an encode and decode round trip unchanged.
func decodePeerStorageBlob(r io.Reader) ([]byte, ExtraOpaqueData, error) {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, nil, err
	}

	blobLen := int(binary.BigEndian.Uint16(l[:]))
	if blobLen > MaxPeerStorageBlobSize {
		return nil, nil, fmt.Errorf("%w: got %d bytes",
			ErrPeerStorageBlobTooLarge, blobLen)
	}

	var blob []byte
	if blobLen > 0 {
		blob = make([]byte, blobLen)
		if _, err := io.ReadFull(r, blob); err != nil {
			return nil, nil, err
		}
	}

	var extraData ExtraOpaqueData
	if err := ReadElements(r, &extraData); err != nil {
		return nil, nil, err
	}

	if len(extraData) == 0 {
		extraData = nil
	}

	return blob, extraData, nil
}
