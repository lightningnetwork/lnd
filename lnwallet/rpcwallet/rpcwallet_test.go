package rpcwallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwallet"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// errNotMine mirrors lnwallet.ErrNotMine for the parts of these tests that
// just need *some* "wallet doesn't know this outpoint" sentinel.
var errNotMine = errors.New("not mine")

// leaseOptionsController exposes the optional output lease capability through
// a mock wallet controller.
type leaseOptionsController struct {
	*mock.WalletController
}

// LeaseOutputWithOptions satisfies lnwallet.OutputLeaserWithOptions.
func (l *leaseOptionsController) LeaseOutputWithOptions(_ wtxmgr.LockID,
	_ wire.OutPoint, _ time.Duration, _ lnwallet.LeaseOutputOptions) (
	time.Time, error) {

	return time.Time{}, nil
}

// TestResolveOutputLeaserRPCKeyRing verifies that optional wallet capabilities
// remain available through the production LightningWallet and RPCKeyRing
// adapter stack used by remote-signer nodes.
func TestResolveOutputLeaserRPCKeyRing(t *testing.T) {
	t.Parallel()

	controller := &leaseOptionsController{
		WalletController: &mock.WalletController{},
	}
	remoteWallet := &RPCKeyRing{
		WalletController: controller,
	}
	wallet := &lnwallet.LightningWallet{
		WalletController: remoteWallet,
	}

	leaser, ok := lnwallet.ResolveOutputLeaser(wallet)
	require.True(t, ok)
	require.Same(t, controller, leaser)
}

// makeOutPoint returns a wire.OutPoint with a unique, deterministic hash so
// each test case can build inputs without colliding.
func makeOutPoint(t *testing.T, idx uint32) wire.OutPoint {
	t.Helper()
	var h chainhash.Hash
	h[0] = byte(idx + 1)

	return wire.OutPoint{Hash: h, Index: idx}
}

// makeTxAndPacket builds a wire tx with the given outpoints and the matching
// empty PSBT skeleton ready for WitnessUtxo to be filled in per input.
func makeTxAndPacket(t *testing.T,
	outpoints []wire.OutPoint) (*wire.MsgTx, *psbt.Packet) {

	t.Helper()
	tx := wire.NewMsgTx(2)
	for _, op := range outpoints {
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
	}
	// At least one output is required by psbt.NewFromUnsignedTx.
	tx.AddTxOut(&wire.TxOut{Value: 1000, PkScript: []byte{0x51}})

	packet, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	return tx, packet
}

// TestPopulateNonSignedInputWitnessUtxosFromWallet verifies that an input
// whose outpoint is known to the wallet is annotated with the wallet's
// view of the prev output.
func TestPopulateNonSignedInputWitnessUtxosFromWallet(t *testing.T) {
	t.Parallel()

	walletOp := makeOutPoint(t, 0)
	signingOp := makeOutPoint(t, 1)

	tx, packet := makeTxAndPacket(
		t, []wire.OutPoint{walletOp, signingOp},
	)

	walletPkScript := []byte{0x51, 0x20, 0xaa, 0xbb}
	fetchInfo := func(op *wire.OutPoint) (*lnwallet.Utxo, error) {
		if *op == walletOp {
			return &lnwallet.Utxo{
				Value:    12345,
				PkScript: walletPkScript,
			}, nil
		}

		return nil, errNotMine
	}

	signDesc := &input.SignDescriptor{InputIndex: 1}
	populateNonSignedInputWitnessUtxos(packet, tx, signDesc, fetchInfo)

	require.NotNil(t, packet.Inputs[0].WitnessUtxo)
	require.Equal(t, int64(12345), packet.Inputs[0].WitnessUtxo.Value)
	require.Equal(t, walletPkScript, packet.Inputs[0].WitnessUtxo.PkScript)

	// The signed input must be untouched.
	require.Nil(t, packet.Inputs[1].WitnessUtxo)
}

// TestPopulateNonSignedInputWitnessUtxosFromFetcher verifies that when the
// wallet does not know about an outpoint, the helper falls back to the
// sign descriptor's PrevOutputFetcher.
func TestPopulateNonSignedInputWitnessUtxosFromFetcher(t *testing.T) {
	t.Parallel()

	externalOp := makeOutPoint(t, 0)
	signingOp := makeOutPoint(t, 1)

	tx, packet := makeTxAndPacket(
		t, []wire.OutPoint{externalOp, signingOp},
	)

	externalUtxo := &wire.TxOut{
		Value:    50000,
		PkScript: []byte{0x51, 0x20, 0xcc, 0xdd},
	}
	prevFetcher := txscript.NewMultiPrevOutFetcher(
		map[wire.OutPoint]*wire.TxOut{externalOp: externalUtxo},
	)

	fetchInfo := func(*wire.OutPoint) (*lnwallet.Utxo, error) {
		return nil, errNotMine
	}

	signDesc := &input.SignDescriptor{
		InputIndex:        1,
		PrevOutputFetcher: prevFetcher,
	}
	populateNonSignedInputWitnessUtxos(packet, tx, signDesc, fetchInfo)

	require.NotNil(t, packet.Inputs[0].WitnessUtxo)
	require.Equal(
		t, externalUtxo.Value, packet.Inputs[0].WitnessUtxo.Value,
	)
	require.True(t, bytes.Equal(
		externalUtxo.PkScript, packet.Inputs[0].WitnessUtxo.PkScript,
	))
}

// TestPopulateNonSignedInputWitnessUtxosZeroValueFromFetcher is the
// regression test for the BIP-322 case. The to_spend output is mandated
// by BIP-322 to have value=0 with the message commitment as its pk_script,
// and that output is referenced as input 0 of every BIP-322 to_sign tx.
// The helper must accept that zero-value entry — otherwise the resulting
// PSBT is rejected by walletkit.SignPsbt with "input (index=N) doesn't
// specify any UTXO info".
func TestPopulateNonSignedInputWitnessUtxosZeroValueFromFetcher(t *testing.T) {
	t.Parallel()

	bip322ToSpendOp := makeOutPoint(t, 0)
	signingOp := makeOutPoint(t, 1)

	tx, packet := makeTxAndPacket(
		t, []wire.OutPoint{bip322ToSpendOp, signingOp},
	)

	// The BIP-322 to_spend output: value=0, pk_script is the message
	// commitment script (P2WSH of OP_0 <msg_hash>). For the purposes of
	// this test the exact script bytes don't matter; only that we have
	// a non-empty pk_script with a zero Value.
	msgCommitment := []byte{0x00, 0x20, 0xde, 0xad, 0xbe, 0xef}
	zeroValueUtxo := &wire.TxOut{Value: 0, PkScript: msgCommitment}

	prevFetcher := txscript.NewMultiPrevOutFetcher(
		map[wire.OutPoint]*wire.TxOut{bip322ToSpendOp: zeroValueUtxo},
	)

	fetchInfo := func(*wire.OutPoint) (*lnwallet.Utxo, error) {
		return nil, errNotMine
	}

	signDesc := &input.SignDescriptor{
		InputIndex:        1,
		PrevOutputFetcher: prevFetcher,
	}
	populateNonSignedInputWitnessUtxos(packet, tx, signDesc, fetchInfo)

	require.NotNil(t, packet.Inputs[0].WitnessUtxo,
		"BIP-322 to_spend output must populate WitnessUtxo "+
			"despite its zero Value")
	require.Equal(t, int64(0), packet.Inputs[0].WitnessUtxo.Value)
	require.Equal(
		t, msgCommitment, packet.Inputs[0].WitnessUtxo.PkScript,
	)
}

// TestPopulateNonSignedInputWitnessUtxosNoFallback verifies the helper
// leaves an input bare when neither the wallet nor a fetcher can resolve
// the outpoint. The caller logs a warning; the unsigned PSBT will still
// fail downstream validation, but that failure should be exposed to the
// caller rather than silently masked.
func TestPopulateNonSignedInputWitnessUtxosNoFallback(t *testing.T) {
	t.Parallel()

	unknownOp := makeOutPoint(t, 0)
	signingOp := makeOutPoint(t, 1)

	tx, packet := makeTxAndPacket(
		t, []wire.OutPoint{unknownOp, signingOp},
	)

	fetchInfo := func(*wire.OutPoint) (*lnwallet.Utxo, error) {
		return nil, errNotMine
	}
	// No PrevOutputFetcher on the sign descriptor.
	signDesc := &input.SignDescriptor{InputIndex: 1}

	populateNonSignedInputWitnessUtxos(packet, tx, signDesc, fetchInfo)

	require.Nil(t, packet.Inputs[0].WitnessUtxo)
}

// TestPopulateNonSignedInputWitnessUtxosEmptyPkScript guards the helper
// against fetchers that return a non-nil TxOut with an empty PkScript.
// Such an entry is not a usable WitnessUtxo (a PSBT WitnessUtxo with an
// empty PkScript is malformed at serialization), so the helper should
// treat it as unknown and skip the input.
func TestPopulateNonSignedInputWitnessUtxosEmptyPkScript(t *testing.T) {
	t.Parallel()

	bogusOp := makeOutPoint(t, 0)
	signingOp := makeOutPoint(t, 1)

	tx, packet := makeTxAndPacket(
		t, []wire.OutPoint{bogusOp, signingOp},
	)

	prevFetcher := txscript.NewMultiPrevOutFetcher(
		map[wire.OutPoint]*wire.TxOut{
			bogusOp: {Value: 100, PkScript: nil},
		},
	)

	fetchInfo := func(*wire.OutPoint) (*lnwallet.Utxo, error) {
		return nil, errNotMine
	}
	signDesc := &input.SignDescriptor{
		InputIndex:        1,
		PrevOutputFetcher: prevFetcher,
	}

	populateNonSignedInputWitnessUtxos(packet, tx, signDesc, fetchInfo)

	require.Nil(t, packet.Inputs[0].WitnessUtxo)
}

// TestRPCKeyRingUsesRequestTimeoutForInboundSigner verifies that a zero startup
// timeout for inbound signers does not leak into per-request RPC contexts.
func TestRPCKeyRingUsesRequestTimeoutForInboundSigner(t *testing.T) {
	t.Parallel()

	const requestTimeout = 2 * time.Second

	// Set the inbound connection's startup timeout to 0 to model the
	// supported "wait forever for the signer to connect" configuration.
	// This test then verifies that this value remains scoped to startup
	// waiting and is not used as the per-request RPC timeout.
	conn := NewInboundConnection(requestTimeout, 0)
	stream, runErrChan := setupNewStream(t, conn.SignCoordinator, 2, 2)

	keyRing, err := NewRPCKeyRing(nil, nil, conn, nil)
	require.NoError(t, err)

	// Prove the constructor copied the request timeout, not the startup
	// timeout, into the RPC key ring's per-request timeout field.
	require.Equal(t, requestTimeout, keyRing.rpcTimeout)

	msg := []byte("rpcwallet request timeout check")
	msgDigest := sha256.Sum256(msg)

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	expectedSig := ecdsa.Sign(privKey, msgDigest[:]).Serialize()

	signErrChan := make(chan error, 1)
	go func() {
		_, err := keyRing.SignMessage(
			keychain.KeyLocator{}, msg, false,
		)
		signErrChan <- err
	}()

	// If rpcTimeout were 0 here, the SignMessage call above would create a
	// context that is already expired and would return before any request
	// could be sent over the stream. Receiving a request here therefore
	// proves the call is using a non-zero per-request timeout.
	req, err := getRequest(stream)
	require.NoError(t, err)
	require.NotNil(t, req.GetSignMessageReq())

	sResp := &watchonlyrpc.SignCoordinatorResponse_SignMessageResp{
		SignMessageResp: &signrpc.SignMessageResp{
			Signature: expectedSig,
		},
	}

	// Complete the request successfully. A nil error below proves the
	// signing path did not fail early with context.DeadlineExceeded.
	stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId:     2,
		SignResponseType: sResp,
	})

	require.NoError(t, <-signErrChan)

	stream.Cancel()
	require.Equal(t, ErrStreamCanceled, <-runErrChan)

	conn.Stop()
}

// notMineWalletController is a mock WalletController whose FetchOutpointInfo
// always reports that the outpoint is not owned by the local wallet.
type notMineWalletController struct {
	*mock.WalletController
}

// FetchOutpointInfo always returns errNotMine.
func (n *notMineWalletController) FetchOutpointInfo(
	*wire.OutPoint) (*lnwallet.Utxo, error) {

	return nil, errNotMine
}

// TestRPCKeyRingFinalizePsbtMultisigFallback verifies that RPCKeyRing's
// FinalizePsbt delegates unfinalized non-wallet BIP32 inputs (such as a 2-of-2
// P2WSH multisig input) to the remote signer via SignPsbt before calling
// MaybeFinalizeAll, and surfaces any remote signing error when finalization
// fails.
func TestRPCKeyRingFinalizePsbtMultisigFallback(t *testing.T) {
	t.Parallel()

	netParams := &chaincfg.RegressionNetParams
	key1, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	key2, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	addr1, err := address.NewAddressPubKey(
		key1.PubKey().SerializeCompressed(), netParams,
	)
	require.NoError(t, err)
	addr2, err := address.NewAddressPubKey(
		key2.PubKey().SerializeCompressed(), netParams,
	)
	require.NoError(t, err)

	witnessScript, err := txscript.MultiSigScript(
		[]*address.AddressPubKey{addr1, addr2}, 2,
	)
	require.NoError(t, err)

	wshHash := sha256.Sum256(witnessScript)
	p2wshAddr, err := address.NewAddressWitnessScriptHash(
		wshHash[:], netParams,
	)
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(p2wshAddr)
	require.NoError(t, err)

	buildPacket := func(t *testing.T) (*psbt.Packet, *wire.TxOut,
		*txscript.TxSigHashes) {

		t.Helper()
		const amt int64 = 1_000_000
		fundingTx := wire.NewMsgTx(2)
		fundingTx.AddTxIn(&wire.TxIn{})
		fundingTx.AddTxOut(&wire.TxOut{
			Value:    amt,
			PkScript: pkScript,
		})

		spendTx := wire.NewMsgTx(2)
		spendTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{
				Hash:  fundingTx.TxHash(),
				Index: 0,
			},
		})
		spendTx.AddTxOut(&wire.TxOut{
			Value:    amt - 1000,
			PkScript: pkScript,
		})

		packet, err := psbt.NewFromUnsignedTx(spendTx)
		require.NoError(t, err)

		packet.Inputs[0].WitnessUtxo = fundingTx.TxOut[0]
		packet.Inputs[0].WitnessScript = witnessScript
		packet.Inputs[0].SighashType = txscript.SigHashAll
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey: key1.PubKey().SerializeCompressed(),
			Bip32Path: []uint32{
				0x800003f9, 0x80000001, 0x80000000, 0, 0,
			},
		}}

		prevFetcher := txscript.NewCannedPrevOutputFetcher(
			pkScript, amt,
		)
		sigHashes := txscript.NewTxSigHashes(spendTx, prevFetcher)
		sig2, err := txscript.RawTxInWitnessSignature(
			spendTx, sigHashes, 0, amt, witnessScript,
			txscript.SigHashAll, key2,
		)
		require.NoError(t, err)
		packet.Inputs[0].PartialSigs = []*psbt.PartialSig{{
			PubKey:    key2.PubKey().SerializeCompressed(),
			Signature: sig2,
		}}

		return packet, fundingTx.TxOut[0], sigHashes
	}

	t.Run("remote SignPsbt supplies missing signature", func(t *testing.T) {
		conn := NewInboundConnection(2*time.Second, 0)
		t.Cleanup(conn.Stop)
		stream, runErrChan := setupNewStream(
			t, conn.SignCoordinator, 2, 2,
		)

		ctrl := &notMineWalletController{
			WalletController: &mock.WalletController{},
		}
		keyRing, err := NewRPCKeyRing(nil, ctrl, conn, nil)
		require.NoError(t, err)

		packet, prevOut, sigHashes := buildPacket(t)

		finErrChan := make(chan error, 1)
		go func() {
			finErrChan <- keyRing.FinalizePsbt(
				packet, lnwallet.DefaultAccountName,
			)
		}()

		req, err := getRequest(stream)
		require.NoError(t, err)
		signReq := req.GetSignPsbtRequest()
		require.NotNil(t, signReq)

		// Simulate remote signer adding key1's partial signature.
		remotePacket, err := psbt.NewFromRawBytes(
			bytes.NewReader(signReq.FundedPsbt), false,
		)
		require.NoError(t, err)

		sig1, err := txscript.RawTxInWitnessSignature(
			remotePacket.UnsignedTx, sigHashes, 0, prevOut.Value,
			witnessScript, txscript.SigHashAll, key1,
		)
		require.NoError(t, err)
		remotePacket.Inputs[0].PartialSigs = append(
			remotePacket.Inputs[0].PartialSigs, &psbt.PartialSig{
				PubKey:    key1.PubKey().SerializeCompressed(),
				Signature: sig1,
			},
		)

		var signedBuf bytes.Buffer
		require.NoError(t, remotePacket.Serialize(&signedBuf))

		rType := &watchonlyrpc.SignCoordinatorResponse_SignPsbtResponse{
			SignPsbtResponse: &walletrpc.SignPsbtResponse{
				SignedPsbt:   signedBuf.Bytes(),
				SignedInputs: []uint32{0},
			},
		}
		stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
			RefRequestId:     req.RequestId,
			SignResponseType: rType,
		})

		require.NoError(t, <-finErrChan)
		require.True(t, packet.IsComplete())

		finalTx, err := psbt.Extract(packet)
		require.NoError(t, err)
		vm, err := txscript.NewEngine(
			pkScript, finalTx, 0, txscript.StandardVerifyFlags,
			nil, nil, prevOut.Value,
			txscript.NewCannedPrevOutputFetcher(
				pkScript, prevOut.Value,
			),
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute())

		stream.Cancel()
		require.Equal(t, ErrStreamCanceled, <-runErrChan)
	})

	t.Run("remote SignPsbt error is surfaced", func(t *testing.T) {
		conn := NewInboundConnection(2*time.Second, 0)
		t.Cleanup(conn.Stop)
		stream, runErrChan := setupNewStream(
			t, conn.SignCoordinator, 2, 2,
		)

		ctrl := &notMineWalletController{
			WalletController: &mock.WalletController{},
		}
		keyRing, err := NewRPCKeyRing(nil, ctrl, conn, nil)
		require.NoError(t, err)

		packet, _, _ := buildPacket(t)

		finErrChan := make(chan error, 1)
		go func() {
			finErrChan <- keyRing.FinalizePsbt(
				packet, lnwallet.DefaultAccountName,
			)
		}()

		req, err := getRequest(stream)
		require.NoError(t, err)
		require.NotNil(t, req.GetSignPsbtRequest())

		sErr := &watchonlyrpc.SignCoordinatorResponse_SignerError{
			SignerError: &watchonlyrpc.SignerError{
				Error: "remote signer rejected key",
			},
		}
		stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
			RefRequestId:     req.RequestId,
			SignResponseType: sErr,
		})

		finErr := <-finErrChan
		require.Error(t, finErr)
		require.Contains(
			t, finErr.Error(), "remote signer rejected key",
		)

		stream.Cancel()
		require.Equal(t, ErrStreamCanceled, <-runErrChan)
	})
}

// walletControllerMock mocks WalletController lookups invoked by remoteSign.
type walletControllerMock struct {
	lnwallet.WalletController
	testifymock.Mock
}

// AddressInfo delegates address lookup expectations to mock.Mock.
func (m *walletControllerMock) AddressInfo(
	addr address.Address) (*base.AddressInfo, error) {

	args := m.Called(addr)
	info, _ := args.Get(0).(*base.AddressInfo)

	return info, args.Error(1)
}

// FetchOutpointInfo delegates prevout lookup expectations to mock.Mock.
func (m *walletControllerMock) FetchOutpointInfo(
	prevOut *wire.OutPoint) (*lnwallet.Utxo, error) {

	args := m.Called(prevOut)
	utxo, _ := args.Get(0).(*lnwallet.Utxo)

	return utxo, args.Error(1)
}

// secretKeyRingMock mocks watch-only key derivation invoked by remoteSign.
type secretKeyRingMock struct {
	keychain.SecretKeyRing
	testifymock.Mock
}

// DeriveKey delegates key derivation expectations to mock.Mock.
func (m *secretKeyRingMock) DeriveKey(
	keyLoc keychain.KeyLocator) (keychain.KeyDescriptor, error) {

	args := m.Called(keyLoc)
	desc, _ := args.Get(0).(keychain.KeyDescriptor)

	return desc, args.Error(1)
}

// remoteSignerConnMock mocks remote SignPsbt RPC calls invoked by remoteSign.
type remoteSignerConnMock struct {
	RemoteSignerConnection
	testifymock.Mock
}

// SignPsbt delegates remote PSBT signing expectations to mock.Mock.
func (m *remoteSignerConnMock) SignPsbt(ctx context.Context,
	in *walletrpc.SignPsbtRequest,
	opts ...grpc.CallOption) (*walletrpc.SignPsbtResponse, error) {

	args := m.Called(ctx, in)
	resp, _ := args.Get(0).(*walletrpc.SignPsbtResponse)

	return resp, args.Error(1)
}

// TestRemoteSignUnallocatedMultiSigKeyZeroSuccess verifies that an empty key
// locator whose address is not indexed falls back to multisig key (0, 0) on
// watchOnlyKeyRing when the derived public key matches and completes signing.
func TestRemoteSignUnallocatedMultiSigKeyZeroSuccess(t *testing.T) {
	t.Parallel()

	// Arrange a fresh random keypair representing unallocated multisig key
	// (0, 0), its P2WPKH address, a spending tx with a real SegWit v0
	// witness signature, and wallet/conn mocks where errNotMine routes
	// UTXO assembly through signDesc.Output.
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pubKey := privKey.PubKey()

	netParams := &chaincfg.RegressionNetParams
	pubKeyHash := address.Hash160(pubKey.SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(pubKeyHash, netParams)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	const inputAmt = int64(10_000)
	op := makeOutPoint(t, 0)
	tx, packet := makeTxAndPacket(t, []wire.OutPoint{op})

	prevFetcher := txscript.NewCannedPrevOutputFetcher(pkScript, inputAmt)
	sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)

	rawSig, err := txscript.RawTxInWitnessSignature(
		tx, sigHashes, 0, inputAmt, pkScript, txscript.SigHashAll,
		privKey,
	)
	require.NoError(t, err)

	sigHash, err := txscript.CalcWitnessSigHash(
		pkScript, sigHashes, txscript.SigHashAll, tx, 0, inputAmt,
	)
	require.NoError(t, err)

	packet.Inputs[0].WitnessUtxo = &wire.TxOut{
		Value:    inputAmt,
		PkScript: pkScript,
	}
	packet.Inputs[0].SighashType = txscript.SigHashAll
	packet.Inputs[0].PartialSigs = []*psbt.PartialSig{
		{
			PubKey:    pubKey.SerializeCompressed(),
			Signature: rawSig,
		},
	}

	var signedBuf bytes.Buffer
	require.NoError(t, packet.Serialize(&signedBuf))

	zeroLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyMultiSig,
		Index:  0,
	}

	walletMock := &walletControllerMock{}
	walletMock.On("AddressInfo", addr).Return(
		(*base.AddressInfo)(nil), base.ErrAddressNotFound,
	).Once()
	walletMock.On("FetchOutpointInfo", &op).Return(
		(*lnwallet.Utxo)(nil), errNotMine,
	).Once()

	ringMock := &secretKeyRingMock{}
	ringMock.On("DeriveKey", zeroLoc).Return(
		keychain.KeyDescriptor{
			KeyLocator: zeroLoc,
			PubKey:     pubKey,
		},
		nil,
	).Once()

	expectedPath := []uint32{
		1017 + hdkeychain.HardenedKeyStart,
		netParams.HDCoinType + hdkeychain.HardenedKeyStart,
		uint32(keychain.KeyFamilyMultiSig) +
			hdkeychain.HardenedKeyStart,
		0,
		0,
	}
	matchSignReq := func(req *walletrpc.SignPsbtRequest) bool {
		if req == nil {
			return false
		}

		sentPacket, err := psbt.NewFromRawBytes(
			bytes.NewReader(req.FundedPsbt), false,
		)
		if err != nil || len(sentPacket.Inputs) != 1 {
			return false
		}

		in := sentPacket.Inputs[0]
		if in.WitnessUtxo == nil ||
			in.WitnessUtxo.Value != inputAmt ||
			!bytes.Equal(in.WitnessUtxo.PkScript, pkScript) {

			return false
		}

		if len(in.Bip32Derivation) != 1 {
			return false
		}

		deriv := in.Bip32Derivation[0]
		pubKeyBytes := pubKey.SerializeCompressed()

		return bytes.Equal(deriv.PubKey, pubKeyBytes) &&
			slices.Equal(deriv.Bip32Path, expectedPath)
	}

	connMock := &remoteSignerConnMock{}
	connMock.On(
		"SignPsbt", testifymock.Anything,
		testifymock.MatchedBy(matchSignReq),
	).Return(
		&walletrpc.SignPsbtResponse{
			SignedPsbt: signedBuf.Bytes(),
		},
		nil,
	).Once()

	keyRing := &RPCKeyRing{
		WalletController: walletMock,
		watchOnlyKeyRing: ringMock,
		netParams:        netParams,
		rpcTimeout:       time.Second,
		remoteSignerConn: connMock,
	}

	signDesc := &input.SignDescriptor{
		KeyDesc: keychain.KeyDescriptor{
			PubKey: pubKey,
		},
		Output: &wire.TxOut{
			Value:    inputAmt,
			PkScript: pkScript,
		},
		HashType:   txscript.SigHashAll,
		SignMethod: input.WitnessV0SignMethod,
		InputIndex: 0,
	}

	// Act by invoking SignOutputRaw with an empty KeyLocator and the
	// unallocated multisig key's public key.
	sig, err := keyRing.SignOutputRaw(tx, signDesc)

	// Assert that remote signing succeeded via multisig (0, 0) fallback,
	// returned a valid witness signature for sigHash, and satisfied every
	// mock expectation once.
	require.NoError(t, err)
	require.NotNil(t, sig)
	require.True(t, sig.Verify(sigHash, pubKey))
	walletMock.AssertExpectations(t)
	ringMock.AssertExpectations(t)
	connMock.AssertExpectations(t)
}

// TestRemoteSignUnallocatedMultiSigKeyZeroMismatch verifies that an empty key
// locator whose address is not indexed still fails with ErrAddressNotFound when
// the public key does not match multisig key (0, 0).
func TestRemoteSignUnallocatedMultiSigKeyZeroMismatch(t *testing.T) {
	t.Parallel()

	// Arrange two distinct keys so watchOnlyKeyRing's multisig (0, 0) key
	// does not match the public key requested in signDesc.
	requestedPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	requestedPub := requestedPriv.PubKey()

	zeroPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	netParams := &chaincfg.RegressionNetParams
	pubKeyHash := address.Hash160(requestedPub.SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(pubKeyHash, netParams)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	op := makeOutPoint(t, 0)
	tx, _ := makeTxAndPacket(t, []wire.OutPoint{op})

	zeroLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyMultiSig,
		Index:  0,
	}

	walletMock := &walletControllerMock{}
	walletMock.On("AddressInfo", addr).Return(
		(*base.AddressInfo)(nil), base.ErrAddressNotFound,
	).Once()

	ringMock := &secretKeyRingMock{}
	ringMock.On("DeriveKey", zeroLoc).Return(
		keychain.KeyDescriptor{
			KeyLocator: zeroLoc,
			PubKey:     zeroPriv.PubKey(),
		},
		nil,
	).Once()

	keyRing := &RPCKeyRing{
		WalletController: walletMock,
		watchOnlyKeyRing: ringMock,
		netParams:        netParams,
		rpcTimeout:       time.Second,
	}

	signDesc := &input.SignDescriptor{
		KeyDesc: keychain.KeyDescriptor{
			PubKey: requestedPub,
		},
		Output: &wire.TxOut{
			Value:    10_000,
			PkScript: pkScript,
		},
		HashType:   txscript.SigHashAll,
		SignMethod: input.WitnessV0SignMethod,
		InputIndex: 0,
	}

	// Act by invoking SignOutputRaw with an unknown public key and empty
	// locator so AddressInfo misses and the multisig (0, 0) check fails.
	sig, err := keyRing.SignOutputRaw(tx, signDesc)

	// Assert that signing fails with base.ErrAddressNotFound and satisfies
	// all mock expectations without invoking SignPsbt.
	require.ErrorIs(t, err, base.ErrAddressNotFound)
	require.Nil(t, sig)
	walletMock.AssertExpectations(t)
	ringMock.AssertExpectations(t)
}
