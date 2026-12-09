package lnwallet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"io"
	prand "math/rand"
	"net"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/shachain"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	// For simplicity a single priv key controls all of our test outputs.
	testWalletPrivKey = []byte{
		0x2b, 0xd8, 0x06, 0xc9, 0x7f, 0x0e, 0x00, 0xaf,
		0x1a, 0x1f, 0xc3, 0x32, 0x8f, 0xa7, 0x63, 0xa9,
		0x26, 0x97, 0x23, 0xc8, 0xdb, 0x8f, 0xac, 0x4f,
		0x93, 0xaf, 0x71, 0xdb, 0x18, 0x6d, 0x6e, 0x90,
	}

	// We're alice :)
	bobsPrivKey = []byte{
		0x81, 0xb6, 0x37, 0xd8, 0xfc, 0xd2, 0xc6, 0xda,
		0x63, 0x59, 0xe6, 0x96, 0x31, 0x13, 0xa1, 0x17,
		0xd, 0xe7, 0x95, 0xe4, 0xb7, 0x25, 0xb8, 0x4d,
		0x1e, 0xb, 0x4c, 0xfd, 0x9e, 0xc5, 0x8c, 0xe9,
	}

	// Use a hard-coded HD seed.
	testHdSeed = chainhash.Hash{
		0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
		0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
		0x4f, 0x2f, 0x6f, 0x25, 0x88, 0xa3, 0xef, 0xb9,
		0x6a, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
	}

	// A serializable txn for testing funding txn.
	testTx = &wire.MsgTx{
		Version: 1,
		TxIn: []*wire.TxIn{
			{
				PreviousOutPoint: wire.OutPoint{
					Hash:  chainhash.Hash{},
					Index: 0xffffffff,
				},
				SignatureScript: []byte{0x04, 0x31, 0xdc, 0x00, 0x1b, 0x01, 0x62},
				Sequence:        0xffffffff,
			},
		},
		TxOut: []*wire.TxOut{
			{
				Value: 5000000000,
				PkScript: []byte{
					0x41, // OP_DATA_65
					0x04, 0xd6, 0x4b, 0xdf, 0xd0, 0x9e, 0xb1, 0xc5,
					0xfe, 0x29, 0x5a, 0xbd, 0xeb, 0x1d, 0xca, 0x42,
					0x81, 0xbe, 0x98, 0x8e, 0x2d, 0xa0, 0xb6, 0xc1,
					0xc6, 0xa5, 0x9d, 0xc2, 0x26, 0xc2, 0x86, 0x24,
					0xe1, 0x81, 0x75, 0xe8, 0x51, 0xc9, 0x6b, 0x97,
					0x3d, 0x81, 0xb0, 0x1c, 0xc3, 0x1f, 0x04, 0x78,
					0x34, 0xbc, 0x06, 0xd6, 0xd6, 0xed, 0xf6, 0x20,
					0xd1, 0x84, 0x24, 0x1a, 0x6a, 0xed, 0x8b, 0x63,
					0xa6, // 65-byte signature
					0xac, // OP_CHECKSIG
				},
			},
		},
		LockTime: 5,
	}

	// A valid, DER-encoded signature (taken from btcec unit tests).
	testSigBytes = []byte{
		0x30, 0x44, 0x02, 0x20, 0x4e, 0x45, 0xe1, 0x69,
		0x32, 0xb8, 0xaf, 0x51, 0x49, 0x61, 0xa1, 0xd3,
		0xa1, 0xa2, 0x5f, 0xdf, 0x3f, 0x4f, 0x77, 0x32,
		0xe9, 0xd6, 0x24, 0xc6, 0xc6, 0x15, 0x48, 0xab,
		0x5f, 0xb8, 0xcd, 0x41, 0x02, 0x20, 0x18, 0x15,
		0x22, 0xec, 0x8e, 0xca, 0x07, 0xde, 0x48, 0x60,
		0xa4, 0xac, 0xdd, 0x12, 0x90, 0x9d, 0x83, 0x1c,
		0xc5, 0x6c, 0xbb, 0xac, 0x46, 0x22, 0x08, 0x22,
		0x21, 0xa8, 0x76, 0x8d, 0x1d, 0x09,
	}

	aliceDustLimit = btcutil.Amount(200)
	bobDustLimit   = btcutil.Amount(1300)

	testChannelCapacity float64 = 10

	// ctxb is a context that will never be cancelled, that is used in
	// place of a real quit context.
	ctxb = context.Background()
)

// CreateTestChannels creates to fully populated channels to be used within
// testing fixtures. The channels will be returned as if the funding process
// has just completed.  The channel itself is funded with 10 BTC, with 5 BTC
// allocated to each side. Within the channel, Alice is the initiator. If
// tweaklessCommits is true, then the commits within the channels will use the
// new format, otherwise the legacy format.
func CreateTestChannels(t *testing.T, chanType channeldb.ChannelType,
	dbModifiers ...channeldb.OptionModifier) (*LightningChannel,
	*LightningChannel, error) {

	channelCapacity, err := btcutil.NewAmount(testChannelCapacity)
	if err != nil {
		return nil, nil, err
	}

	return createTestChannels(
		t, chanType, channelCapacity, channelCapacity/2, 6000,
		dbModifiers...,
	)
}

// createTestChannels creates a pair of test channels with a configurable
// capacity, initiator balance before fees and commitment fee rate.
func createTestChannels(t *testing.T, chanType channeldb.ChannelType,
	channelCapacity, aliceBalanceBeforeFees btcutil.Amount,
	feePerKw chainfee.SatPerKWeight,
	dbModifiers ...channeldb.OptionModifier) (*LightningChannel,
	*LightningChannel, error) {

	bobBalance := channelCapacity - aliceBalanceBeforeFees
	csvTimeoutAlice := uint32(5)
	csvTimeoutBob := uint32(4)
	isAliceInitiator := true

	prevOut := &wire.OutPoint{
		Hash:  chainhash.Hash(testHdSeed),
		Index: prand.Uint32(),
	}
	fundingTxIn := wire.NewTxIn(prevOut, nil, nil)

	// For each party, we'll create a distinct set of keys in order to
	// emulate the typical set up with live channels.
	var (
		aliceKeys []*btcec.PrivateKey
		bobKeys   []*btcec.PrivateKey
	)
	for i := 0; i < 5; i++ {
		key := make([]byte, len(testWalletPrivKey))
		copy(key[:], testWalletPrivKey[:])
		key[0] ^= byte(i + 1)

		aliceKey, _ := btcec.PrivKeyFromBytes(key)
		aliceKeys = append(aliceKeys, aliceKey)

		key = make([]byte, len(bobsPrivKey))
		copy(key[:], bobsPrivKey)
		key[0] ^= byte(i + 1)

		bobKey, _ := btcec.PrivKeyFromBytes(key)
		bobKeys = append(bobKeys, bobKey)
	}

	aliceCfg := channeldb.ChannelConfig{
		ChannelStateBounds: channeldb.ChannelStateBounds{
			MaxPendingAmount: lnwire.NewMSatFromSatoshis(channelCapacity),
			ChanReserve:      channelCapacity / 100,
			MinHTLC:          0,
			MaxAcceptedHtlcs: input.MaxHTLCNumber / 2,
		},
		CommitmentParams: channeldb.CommitmentParams{
			DustLimit: aliceDustLimit,
			CsvDelay:  uint16(csvTimeoutAlice),
		},
		MultiSigKey: keychain.KeyDescriptor{
			PubKey: aliceKeys[0].PubKey(),
		},
		RevocationBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeys[1].PubKey(),
		},
		PaymentBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeys[2].PubKey(),
		},
		DelayBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeys[3].PubKey(),
		},
		HtlcBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeys[4].PubKey(),
		},
	}
	bobCfg := channeldb.ChannelConfig{
		ChannelStateBounds: channeldb.ChannelStateBounds{
			MaxPendingAmount: lnwire.NewMSatFromSatoshis(channelCapacity),
			ChanReserve:      channelCapacity / 100,
			MinHTLC:          0,
			MaxAcceptedHtlcs: input.MaxHTLCNumber / 2,
		},
		CommitmentParams: channeldb.CommitmentParams{
			DustLimit: bobDustLimit,
			CsvDelay:  uint16(csvTimeoutBob),
		},
		MultiSigKey: keychain.KeyDescriptor{
			PubKey: bobKeys[0].PubKey(),
		},
		RevocationBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeys[1].PubKey(),
		},
		PaymentBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeys[2].PubKey(),
		},
		DelayBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeys[3].PubKey(),
		},
		HtlcBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeys[4].PubKey(),
		},
	}

	bobRoot, err := chainhash.NewHash(bobKeys[0].Serialize())
	if err != nil {
		return nil, nil, err
	}
	bobPreimageProducer := shachain.NewRevocationProducer(*bobRoot)
	bobFirstRevoke, err := bobPreimageProducer.AtIndex(0)
	if err != nil {
		return nil, nil, err
	}
	bobCommitPoint := input.ComputeCommitmentPoint(bobFirstRevoke[:])

	aliceRoot, err := chainhash.NewHash(aliceKeys[0].Serialize())
	if err != nil {
		return nil, nil, err
	}
	alicePreimageProducer := shachain.NewRevocationProducer(*aliceRoot)
	aliceFirstRevoke, err := alicePreimageProducer.AtIndex(0)
	if err != nil {
		return nil, nil, err
	}
	aliceCommitPoint := input.ComputeCommitmentPoint(aliceFirstRevoke[:])

	aliceSigner := input.NewMockSigner(aliceKeys, nil)
	bobSigner := input.NewMockSigner(bobKeys, nil)

	// A channel with SHRINCS funding keys needs the SHRINCS keys of both
	// parties, which fix the funding output and, with the revocation
	// hashes of the first commitments, the outputs of those commitments.
	var (
		aliceShrincs, bobShrincs *chanstate.ShrincsFunding
		commitOpts               []CreateCommitOpt
	)
	if chanType.HasShrincsFunding() {
		aliceShrincs, bobShrincs, err = newTestShrincsFunding(
			aliceSigner, bobSigner, aliceFirstRevoke[:],
			bobFirstRevoke[:],
		)
		if err != nil {
			return nil, nil, err
		}

		aliceCommitKeys, err := NewShrincsCommitKeys(
			aliceShrincs, lntypes.Local, bobShrincs.RemoteRevHash,
		)
		if err != nil {
			return nil, nil, err
		}
		bobCommitKeys, err := NewShrincsCommitKeys(
			aliceShrincs, lntypes.Remote,
			aliceShrincs.RemoteRevHash,
		)
		if err != nil {
			return nil, nil, err
		}
		commitOpts = append(commitOpts, WithShrincsCommitKeys(
			aliceCommitKeys, bobCommitKeys,
		))
	}

	aliceCommitTx, bobCommitTx, err := CreateCommitmentTxns(
		aliceBalanceBeforeFees, bobBalance, &aliceCfg, &bobCfg,
		aliceCommitPoint, bobCommitPoint, *fundingTxIn, chanType,
		isAliceInitiator, 0, commitOpts...,
	)
	if err != nil {
		return nil, nil, err
	}

	dbAlice := channeldb.OpenForTesting(t, t.TempDir(), dbModifiers...)
	dbBob := channeldb.OpenForTesting(t, t.TempDir(), dbModifiers...)

	commitFee := feePerKw.FeeForWeight(CommitWeight(chanType))
	var anchorAmt btcutil.Amount
	if chanType.HasAnchors() {
		anchorAmt += 2 * AnchorSize
	}

	aliceBalance := lnwire.NewMSatFromSatoshis(
		aliceBalanceBeforeFees - commitFee - anchorAmt,
	)
	bobBalanceMSat := lnwire.NewMSatFromSatoshis(bobBalance)

	aliceLocalCommit := channeldb.ChannelCommitment{
		CommitHeight:  0,
		LocalBalance:  aliceBalance,
		RemoteBalance: bobBalanceMSat,
		CommitFee:     commitFee,
		FeePerKw:      btcutil.Amount(feePerKw),
		CommitTx:      aliceCommitTx,
		CommitSig:     testSigBytes,
	}
	aliceRemoteCommit := channeldb.ChannelCommitment{
		CommitHeight:  0,
		LocalBalance:  aliceBalance,
		RemoteBalance: bobBalanceMSat,
		CommitFee:     commitFee,
		FeePerKw:      btcutil.Amount(feePerKw),
		CommitTx:      bobCommitTx,
		CommitSig:     testSigBytes,
	}
	bobLocalCommit := channeldb.ChannelCommitment{
		CommitHeight:  0,
		LocalBalance:  bobBalanceMSat,
		RemoteBalance: aliceBalance,
		CommitFee:     commitFee,
		FeePerKw:      btcutil.Amount(feePerKw),
		CommitTx:      bobCommitTx,
		CommitSig:     testSigBytes,
	}
	bobRemoteCommit := channeldb.ChannelCommitment{
		CommitHeight:  0,
		LocalBalance:  bobBalanceMSat,
		RemoteBalance: aliceBalance,
		CommitFee:     commitFee,
		FeePerKw:      btcutil.Amount(feePerKw),
		CommitTx:      aliceCommitTx,
		CommitSig:     testSigBytes,
	}

	var chanIDBytes [8]byte
	if _, err := io.ReadFull(rand.Reader, chanIDBytes[:]); err != nil {
		return nil, nil, err
	}

	shortChanID := lnwire.NewShortChanIDFromInt(
		binary.BigEndian.Uint64(chanIDBytes[:]),
	)

	aliceChannelState := &chanstate.OpenChannel{
		LocalChanCfg:            aliceCfg,
		RemoteChanCfg:           bobCfg,
		IdentityPub:             aliceKeys[0].PubKey(),
		FundingOutpoint:         *prevOut,
		ShortChannelID:          shortChanID,
		ChanType:                chanType,
		IsInitiator:             isAliceInitiator,
		Capacity:                channelCapacity,
		RemoteCurrentRevocation: bobCommitPoint,
		RevocationProducer:      alicePreimageProducer,
		RevocationStore:         shachain.NewRevocationStore(),
		LocalCommitment:         aliceLocalCommit,
		RemoteCommitment:        aliceRemoteCommit,
		Db:                      dbAlice.ChannelStateDB(),
		FundingTxn:              testTx,
	}
	bobChannelState := &chanstate.OpenChannel{
		LocalChanCfg:            bobCfg,
		RemoteChanCfg:           aliceCfg,
		IdentityPub:             bobKeys[0].PubKey(),
		FundingOutpoint:         *prevOut,
		ShortChannelID:          shortChanID,
		ChanType:                chanType,
		IsInitiator:             !isAliceInitiator,
		Capacity:                channelCapacity,
		RemoteCurrentRevocation: aliceCommitPoint,
		RevocationProducer:      bobPreimageProducer,
		RevocationStore:         shachain.NewRevocationStore(),
		LocalCommitment:         bobLocalCommit,
		RemoteCommitment:        bobRemoteCommit,
		Db:                      dbBob.ChannelStateDB(),
	}

	// If the channel type has a tapscript root, then we'll also specify
	// one here to apply to both the channels.
	if chanType.HasTapscriptRoot() {
		var tapscriptRoot chainhash.Hash
		_, err := io.ReadFull(rand.Reader, tapscriptRoot[:])
		if err != nil {
			return nil, nil, err
		}

		someRoot := fn.Some(tapscriptRoot)

		aliceChannelState.TapscriptRoot = someRoot
		bobChannelState.TapscriptRoot = someRoot
	}

	aliceChannelState.ShrincsFunding = aliceShrincs
	bobChannelState.ShrincsFunding = bobShrincs

	// TODO(roasbeef): make mock version of pre-image store

	auxSigner := NewDefaultAuxSignerMock(t)

	alicePool := NewSigPool(1, aliceSigner)
	channelAlice, err := NewLightningChannel(
		aliceSigner, aliceChannelState, alicePool,
		WithLeafStore(&MockAuxLeafStore{}),
		WithAuxSigner(auxSigner),
	)
	if err != nil {
		return nil, nil, err
	}
	alicePool.Start()
	t.Cleanup(func() {
		require.NoError(t, alicePool.Stop())
	})

	obfuscator := createStateHintObfuscator(aliceChannelState)

	bobPool := NewSigPool(1, bobSigner)
	channelBob, err := NewLightningChannel(
		bobSigner, bobChannelState, bobPool,
		WithLeafStore(&MockAuxLeafStore{}),
		WithAuxSigner(auxSigner),
	)
	if err != nil {
		return nil, nil, err
	}
	bobPool.Start()
	t.Cleanup(func() {
		require.NoError(t, bobPool.Stop())
	})

	err = SetStateNumHint(
		aliceCommitTx, 0, obfuscator,
	)
	if err != nil {
		return nil, nil, err
	}
	err = SetStateNumHint(
		bobCommitTx, 0, obfuscator,
	)
	if err != nil {
		return nil, nil, err
	}

	// The first commitments are final now, so each side of a channel
	// with SHRINCS funding keys can sign the one of the other.
	if chanType.HasShrincsFunding() {
		err := signTestShrincsCommits(
			channelAlice, channelBob, aliceSigner, bobSigner,
		)
		if err != nil {
			return nil, nil, err
		}
	}

	addr := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 18556,
	}
	if err := channelAlice.channelState.SyncPending(addr, 101); err != nil {
		return nil, nil, err
	}

	addr = &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 18555,
	}

	if err := channelBob.channelState.SyncPending(addr, 101); err != nil {
		return nil, nil, err
	}

	// Now that the channel are open, simulate the start of a session by
	// having Alice and Bob extend their revocation windows to each other.
	err = initRevocationWindows(channelAlice, channelBob)
	if err != nil {
		return nil, nil, err
	}

	return channelAlice, channelBob, nil
}

// initMusigNonce is used to manually setup musig2 nonces for a new channel,
// outside the normal chan-reest flow.
func initMusigNonce(chanA, chanB *LightningChannel) error {
	chanANonces, err := chanA.GenMusigNonces()
	if err != nil {
		return err
	}
	chanBNonces, err := chanB.GenMusigNonces()
	if err != nil {
		return err
	}

	if err := chanA.InitRemoteMusigNonces(chanBNonces); err != nil {
		return err
	}
	if err := chanB.InitRemoteMusigNonces(chanANonces); err != nil {
		return err
	}

	return nil
}

// initRevocationWindows simulates a new channel being opened within the p2p
// network by populating the initial revocation windows of the passed
// commitment state machines.
func initRevocationWindows(chanA, chanB *LightningChannel) error {
	// If these are taproot chanenls, then we need to also simulate sending
	// either FundingLocked or ChannelReestablish by calling
	// InitRemoteMusigNonces for both sides.
	if chanA.channelState.ChanType.IsTaproot() {
		if err := initMusigNonce(chanA, chanB); err != nil {
			return err
		}
	}

	if err := initNextRevocation(chanA, chanB); err != nil {
		return err
	}

	return initNextRevocation(chanB, chanA)
}

// initNextRevocation hands the next commitment point of the sender to the
// receiver, as channel_ready does. For a channel with SHRINCS funding keys
// the point comes with the revocation hash of the same commitment.
func initNextRevocation(sender, receiver *LightningChannel) error {
	nextRevoke, err := sender.NextRevocationKey()
	if err != nil {
		return err
	}
	nextRevHash, err := sender.NextRevocationHash()
	if err != nil {
		return err
	}
	if nextRevHash == nil {
		return receiver.InitNextRevocation(*nextRevoke)
	}

	receiver.Lock()
	defer receiver.Unlock()

	return receiver.channelState.InsertNextShrincsRevocation(
		*nextRevoke, *nextRevHash,
	)
}

// pubkeyFromHex parses a Bitcoin public key from a hex encoded string.
func pubkeyFromHex(keyHex string) (*btcec.PublicKey, error) {
	bytes, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, err
	}
	return btcec.ParsePubKey(bytes)
}

// privkeyFromHex parses a Bitcoin private key from a hex encoded string.
func privkeyFromHex(keyHex string) (*btcec.PrivateKey, error) {
	bytes, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, err
	}
	key, _ := btcec.PrivKeyFromBytes(bytes)
	return key, nil

}

// blockFromHex parses a full Bitcoin block from a hex encoded string.
func blockFromHex(blockHex string) (*btcutil.Block, error) {
	bytes, err := hex.DecodeString(blockHex)
	if err != nil {
		return nil, err
	}
	return btcutil.NewBlockFromBytes(bytes)
}

// txFromHex parses a full Bitcoin transaction from a hex encoded string.
func txFromHex(txHex string) (*btcutil.Tx, error) {
	bytes, err := hex.DecodeString(txHex)
	if err != nil {
		return nil, err
	}
	return btcutil.NewTxFromBytes(bytes)
}

// calcStaticFee calculates appropriate fees for commitment transactions.  This
// function provides a simple way to allow test balance assertions to take fee
// calculations into account.
//
// TODO(bvu): Refactor when dynamic fee estimation is added.
func calcStaticFee(chanType channeldb.ChannelType, numHTLCs int) btcutil.Amount {
	const (
		htlcWeight = 172
		feePerKw   = btcutil.Amount(24/4) * 1000
	)
	htlcsWeight := htlcWeight * int64(numHTLCs)
	totalWeight := CommitWeight(chanType) + lntypes.WeightUnit(htlcsWeight)

	return feePerKw * (btcutil.Amount(totalWeight)) / 1000
}

// ForceStateTransition executes the necessary interaction between the two
// commitment state machines to transition to a new state locking in any
// pending updates. This method is useful when testing interactions between two
// live state machines.
func ForceStateTransition(chanA, chanB *LightningChannel) error {
	aliceNewCommit, err := chanA.SignNextCommitment(ctxb)
	if err != nil {
		return err
	}
	err = chanB.ReceiveNewCommitment(aliceNewCommit.CommitSigs)
	if err != nil {
		return err
	}

	bobRevocation, _, _, err := chanB.RevokeCurrentCommitment()
	if err != nil {
		return err
	}
	bobNewCommit, err := chanB.SignNextCommitment(ctxb)
	if err != nil {
		return err
	}

	_, _, err = chanA.ReceiveRevocation(bobRevocation)
	if err != nil {
		return err
	}
	err = chanA.ReceiveNewCommitment(bobNewCommit.CommitSigs)
	if err != nil {
		return err
	}

	aliceRevocation, _, _, err := chanA.RevokeCurrentCommitment()
	if err != nil {
		return err
	}
	_, _, err = chanB.ReceiveRevocation(aliceRevocation)
	if err != nil {
		return err
	}

	return nil
}

func NewDefaultAuxSignerMock(t *testing.T) *MockAuxSigner {
	auxSigner := NewAuxSignerMock(EmptyMockJobHandler)

	type testSigBlob struct {
		BlobInt tlv.RecordT[tlv.TlvType65634, uint16]
	}

	var sigBlobBuf bytes.Buffer
	sigBlob := testSigBlob{
		BlobInt: tlv.NewPrimitiveRecord[tlv.TlvType65634, uint16](5),
	}
	tlvStream, err := tlv.NewStream(sigBlob.BlobInt.Record())
	require.NoError(t, err, "unable to create tlv stream")
	require.NoError(t, tlvStream.Encode(&sigBlobBuf))

	auxSigner.On(
		"SubmitSecondLevelSigBatch", mock.Anything, mock.Anything,
		mock.Anything,
	).Return(nil)
	// A real aux signer emits exactly one slot per HTLC and recovers the
	// same number of slots when unpacking. Code that pairs the unpacked
	// slots with HTLCs by index relies on that, so the default mock has to
	// honour it rather than always reporting a single slot regardless of
	// how many HTLCs there are.
	//
	// The packed blob has to stay a canonical TLV stream, since it is
	// parsed into custom records on the way out, so the slot count is
	// carried in the dummy record's value rather than by repeating it.
	packSlotCount := func(numSlots uint16) fn.Result[fn.Option[tlv.Blob]] {
		rec := tlv.NewPrimitiveRecord[tlv.TlvType65634](numSlots)
		stream, err := tlv.NewStream(rec.Record())
		if err != nil {
			return fn.Err[fn.Option[tlv.Blob]](err)
		}

		var buf bytes.Buffer
		if err := stream.Encode(&buf); err != nil {
			return fn.Err[fn.Option[tlv.Blob]](err)
		}

		return fn.Ok(fn.Some(buf.Bytes()))
	}

	auxSigner.On("PackSigs", mock.Anything).Return(
		PackSigsFunc(func(
			sigs []fn.Option[tlv.Blob],
		) fn.Result[fn.Option[tlv.Blob]] {

			return packSlotCount(uint16(len(sigs)))
		}),
	)
	auxSigner.On("UnpackSigs", mock.Anything).Return(
		UnpackSigsFunc(func(
			packed fn.Option[tlv.Blob],
		) fn.Result[[]fn.Option[tlv.Blob]] {

			blob := packed.UnwrapOr(nil)
			if len(blob) == 0 {
				return fn.Ok[[]fn.Option[tlv.Blob]](nil)
			}

			rec := tlv.ZeroRecordT[tlv.TlvType65634, uint16]()
			stream, err := tlv.NewStream(rec.Record())
			if err != nil {
				return fn.Err[[]fn.Option[tlv.Blob]](err)
			}
			if err := stream.Decode(
				bytes.NewReader(blob),
			); err != nil {
				return fn.Err[[]fn.Option[tlv.Blob]](err)
			}

			slots := make([]fn.Option[tlv.Blob], rec.Val)
			for idx := range slots {
				slots[idx] = fn.Some(sigBlobBuf.Bytes())
			}

			return fn.Ok(slots)
		}),
	)
	auxSigner.On(
		"VerifySecondLevelSigs", mock.Anything, mock.Anything,
		mock.Anything,
	).Return(nil)

	return auxSigner
}

// testShrincsTreeDepth is the depth of the stateful trees of the SHRINCS
// funding keys of test channels. A key of depth 6 signs 64 commitments.
var testShrincsTreeDepth uint8 = 6

// newTestShrincsFunding gives both sides of a test channel their SHRINCS
// funding and commitment keys, and the revocation hash of the first
// commitment of the other side, as the funding flow does.
func newTestShrincsFunding(aliceSigner, bobSigner *input.MockSigner,
	aliceFirstSecret, bobFirstSecret []byte) (*chanstate.ShrincsFunding,
	*chanstate.ShrincsFunding, error) {

	fundingKeyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsFunding,
	}
	commitKeyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsCommit,
	}

	type keys struct {
		funding, commit input.ShrincsPubKey
	}
	derive := func(signer *input.MockSigner) (keys, error) {
		funding, err := signer.ShrincsPubKey(
			fundingKeyLoc, testShrincsTreeDepth,
		)
		if err != nil {
			return keys{}, err
		}
		commit, err := signer.ShrincsPubKey(
			commitKeyLoc, input.ShrincsCommitTreeDepth,
		)

		return keys{funding: funding, commit: commit}, err
	}

	aliceKeys, err := derive(aliceSigner)
	if err != nil {
		return nil, nil, err
	}
	bobKeys, err := derive(bobSigner)
	if err != nil {
		return nil, nil, err
	}

	newFunding := func(local, remote keys,
		remoteFirstSecret []byte) *chanstate.ShrincsFunding {

		return &chanstate.ShrincsFunding{
			LocalKeyLoc:       fundingKeyLoc,
			LocalKey:          local.funding,
			RemoteKey:         remote.funding,
			TreeDepth:         testShrincsTreeDepth,
			LocalCommitKeyLoc: commitKeyLoc,
			LocalCommitKey:    local.commit,
			RemoteCommitKey:   remote.commit,
			RemoteRevHash: input.ShrincsRevocationHash(
				remoteFirstSecret,
			),
		}
	}

	return newFunding(aliceKeys, bobKeys, bobFirstSecret),
		newFunding(bobKeys, aliceKeys, aliceFirstSecret), nil
}

// signTestShrincsCommits makes each side of a test channel sign the first
// commitment of the other with the first state counter of its SHRINCS
// funding key, as the funding flow does.
func signTestShrincsCommits(alice, bob *LightningChannel,
	aliceSigner, bobSigner *input.MockSigner) error {

	sign := func(signer *input.MockSigner, signerChan,
		otherChan *LightningChannel) error {

		signerState := signerChan.channelState
		otherState := otherChan.channelState

		sig, err := signShrincsFunding(
			signer, signerState.ShrincsFunding, 0,
			otherState.LocalCommitment.CommitTx,
			signerChan.signDesc.Output,
		)
		if err != nil {
			return err
		}
		otherState.LocalCommitment.CommitSig = sig
		signerState.ShrincsFunding.NextCounter = 1

		return nil
	}
	if err := sign(aliceSigner, alice, bob); err != nil {
		return err
	}

	return sign(bobSigner, bob, alice)
}
