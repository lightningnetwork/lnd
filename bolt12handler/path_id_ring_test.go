package bolt12handler

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestDerivePathIDKeyRing verifies that the ring derives the current key from
// the receive key family and the legacy key from the node key, and that the
// two keys differ.
func TestDerivePathIDKeyRing(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	keyRing := &privKeyECDHRing{priv: nodeKey}

	ring, err := DerivePathIDKeyRing(
		keyRing, &keychain.PrivKeyECDH{PrivKey: nodeKey},
	)
	require.NoError(t, err)

	// The current key comes from the receive secret family at the index
	// of its epoch, and from nothing else.
	require.Equal(
		t, []keychain.KeyLocator{{
			Family: keychain.KeyFamilyReceiveSecret,
			Index:  CurrentPathIDEpoch,
		}}, keyRing.locators,
	)
	require.Equal(t, CurrentPathIDEpoch, ring.CurrentEpoch())

	legacy, ok := ring.keyForEpoch(LegacyPathIDEpoch)
	require.True(t, ok)
	require.Equal(t, testLegacyPathIDKey(nodeKey), legacy)

	current, ok := ring.keyForEpoch(CurrentPathIDEpoch)
	require.True(t, ok)
	require.NotEqual(t, legacy, current)

	// The ring is deterministic. Pin one offer path id under the current
	// key, so a change of the derivation shows: offers outlive upgrades.
	require.Equal(t, ring, testPathIDKey(nodeKey))
	offerID := current.New(PathIDOffer, [32]byte{1})
	require.Equal(t,
		"8eb8729b9af0998851d7206553c4a42b"+
			"5e75ff1bcb67ef3e8a5a602eeddb3c0a",
		hex.EncodeToString(offerID[:]),
	)
}

// TestPathIDKeyRingPayment verifies the payment path ids across the upgrade:
// a path id made under the legacy key still verifies and gives the legacy
// preimage, a new path id is made under the current key, and a path id under
// neither key fails.
func TestPathIDKeyRingPayment(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	ring := testPathIDKey(nodeKey)
	legacy := testLegacyPathIDKey(nodeKey)
	current := testCurrentPathIDKey(nodeKey)
	binding := [32]byte{7}

	// An invoice that the node made before the upgrade.
	oldID, err := legacy.newPaymentPathID(binding)
	require.NoError(t, err)
	oldPreimage, ok := legacy.checkPaymentPathID(oldID[:], binding)
	require.True(t, ok)

	preimage, epoch, ok := ring.checkPaymentPathID(oldID[:], binding)
	require.True(t, ok)
	require.Equal(t, LegacyPathIDEpoch, epoch)
	require.Equal(t, oldPreimage, preimage)

	// A new invoice uses the current key, and only the current key gives
	// its preimage.
	newID, err := ring.newPaymentPathID(binding)
	require.NoError(t, err)
	_, ok = legacy.checkPaymentPathID(newID[:], binding)
	require.False(t, ok)
	wantPreimage, ok := current.checkPaymentPathID(newID[:], binding)
	require.True(t, ok)

	preimage, epoch, ok = ring.checkPaymentPathID(newID[:], binding)
	require.True(t, ok)
	require.Equal(t, CurrentPathIDEpoch, epoch)
	require.Equal(t, wantPreimage, preimage)

	// The same path id under the two keys gives two preimages, so the
	// preimage depends on the key that verified the path id.
	require.NotEqual(t, oldPreimage, wantPreimage)

	// A path id that another node made fails under both keys, and so
	// does a path id for another envelope.
	other, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	foreignID, err := testPathIDKey(other).newPaymentPathID(binding)
	require.NoError(t, err)
	_, _, ok = ring.checkPaymentPathID(foreignID[:], binding)
	require.False(t, ok)

	_, _, ok = ring.checkPaymentPathID(newID[:], [32]byte{8})
	require.False(t, ok)
	_, _, ok = ring.checkPaymentPathID(oldID[:], [32]byte{8})
	require.False(t, ok)
}

// TestPathIDKeyRingOfferAndReply verifies the offer and reply path ids across
// the upgrade: both epochs are ours, a check finds the epoch that made a path
// id, and a check under another epoch fails.
func TestPathIDKeyRingOfferAndReply(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	ring := testPathIDKey(nodeKey)
	legacy := testLegacyPathIDKey(nodeKey)
	binding := [32]byte{3}

	for _, ctx := range []PathIDContext{PathIDOffer, PathIDReply} {
		oldID := legacy.New(ctx, binding)
		newID := ring.New(ctx, binding)
		require.NotEqual(t, oldID, newID)

		require.True(t, ring.isOurs(ctx, oldID[:]))
		require.True(t, ring.isOurs(ctx, newID[:]))

		epoch, ok := ring.matchingEpoch(ctx, oldID[:], binding)
		require.True(t, ok)
		require.Equal(t, LegacyPathIDEpoch, epoch)

		epoch, ok = ring.matchingEpoch(ctx, newID[:], binding)
		require.True(t, ok)
		require.Equal(t, CurrentPathIDEpoch, epoch)

		// The stored epoch decides.
		require.True(t, ring.matchesEpoch(
			ctx, oldID[:], binding, LegacyPathIDEpoch,
		))
		require.False(t, ring.matchesEpoch(
			ctx, oldID[:], binding, CurrentPathIDEpoch,
		))
		require.True(t, ring.matchesEpoch(
			ctx, newID[:], binding, CurrentPathIDEpoch,
		))
		require.False(t, ring.matchesEpoch(
			ctx, newID[:], binding, LegacyPathIDEpoch,
		))

		// An epoch that the ring does not hold matches nothing.
		require.False(t, ring.matchesEpoch(ctx, newID[:], binding, 7))

		// Another node's path ids are not ours.
		other, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		foreign := testPathIDKey(other).New(ctx, binding)
		require.False(t, ring.isOurs(ctx, foreign[:]))
		_, ok = ring.matchingEpoch(ctx, foreign[:], binding)
		require.False(t, ok)
	}
}

// TestNewPathIDKeyRing verifies the checks of the ring constructor: two keys
// at most, no zero key, and the previous epoch below the current one.
func TestNewPathIDKeyRing(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	current := EpochPathIDKey{
		Epoch: 1, Key: testCurrentPathIDKey(nodeKey),
	}
	legacy := EpochPathIDKey{
		Epoch: 0, Key: testLegacyPathIDKey(nodeKey),
	}

	ring, err := NewPathIDKeyRing(current)
	require.NoError(t, err)
	require.Len(t, ring.keys(), 1)

	ring, err = NewPathIDKeyRing(current, legacy)
	require.NoError(t, err)
	require.Len(t, ring.keys(), 2)
	require.Equal(t, current, ring.keys()[0])

	_, err = NewPathIDKeyRing(EpochPathIDKey{Epoch: 1})
	require.Error(t, err)

	_, err = NewPathIDKeyRing(current, EpochPathIDKey{})
	require.Error(t, err)

	_, err = NewPathIDKeyRing(current, legacy, legacy)
	require.Error(t, err)

	_, err = NewPathIDKeyRing(legacy, current)
	require.Error(t, err)

	require.True(t, PathIDKeyRing{}.IsZero())
	require.Empty(t, PathIDKeyRing{}.keys())
	_, err = PathIDKeyRing{}.newPaymentPathID([32]byte{1})
	require.Error(t, err)
}

// TestReconstructLegacyEnvelope verifies that an invoice that the node made
// under the legacy key before the upgrade still reconstructs, with its own
// preimage.
func TestReconstructLegacyEnvelope(t *testing.T) {
	t.Parallel()

	r, nodeKey, offer := newTestReconstructor(t)
	payerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	envBytes, err := envelope.Encode(&envelope.Data{
		OfferHash: fn.Some(offer.Hash),
		PayerID: [33]byte(
			payerKey.PubKey().SerializeCompressed(),
		),
		CreatedAt: uint64(time.Now().Unix()),
		Amount:    testOfferPrice,
	})
	require.NoError(t, err)

	legacy := testLegacyPathIDKey(nodeKey)
	binding := EnvelopeBinding(envBytes)
	pathID, err := legacy.newPaymentPathID(binding)
	require.NoError(t, err)
	preimage, ok := legacy.checkPaymentPathID(pathID[:], binding)
	require.True(t, ok)

	inv, err := r.ReconstructInvoice(
		t.Context(), envBytes, chainhash.Hash(pathID), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, preimage, *inv.Terms.PaymentPreimage)

	// A ring without the legacy key refuses it.
	current, err := NewPathIDKeyRing(EpochPathIDKey{
		Epoch: CurrentPathIDEpoch,
		Key:   testCurrentPathIDKey(nodeKey),
	})
	require.NoError(t, err)
	r.pathIDKeys = current
	_, err = r.ReconstructInvoice(
		t.Context(), envBytes, chainhash.Hash(pathID), preimage.Hash(),
	)
	require.ErrorIs(t, err, errForeignPathID)
}
