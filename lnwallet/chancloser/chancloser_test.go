package chancloser

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	wallettypes "github.com/lightningnetwork/lnd/lnwallet/types"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestMaybeMatchScript tests that the maybeMatchScript errors appropriately
// when an upfront shutdown script is set and the script provided does not
// match, and does not error in any other case.
func TestMaybeMatchScript(t *testing.T) {
	t.Parallel()

	pubHash := bytes.Repeat([]byte{0x0}, 20)
	scriptHash := bytes.Repeat([]byte{0x0}, 32)

	p2wkh, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).
		AddData(pubHash).Script()
	require.NoError(t, err)

	p2wsh, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).
		AddData(scriptHash).Script()
	require.NoError(t, err)

	p2tr, err := txscript.NewScriptBuilder().AddOp(txscript.OP_1).
		AddData(scriptHash).Script()
	require.NoError(t, err)

	p2OtherV1, err := txscript.NewScriptBuilder().AddOp(txscript.OP_1).
		AddData(pubHash).Script()
	require.NoError(t, err)

	invalidFork, err := txscript.NewScriptBuilder().AddOp(txscript.OP_NOP).
		AddData(scriptHash).Script()
	require.NoError(t, err)

	type testCase struct {
		name           string
		shutdownScript lnwire.DeliveryAddress
		upfrontScript  lnwire.DeliveryAddress
		expectedErr    error
	}
	tests := []testCase{
		{
			name:           "no upfront shutdown set, script ok",
			shutdownScript: p2wkh,
			upfrontScript:  []byte{},
			expectedErr:    nil,
		},
		{
			name:           "upfront shutdown set, script ok",
			shutdownScript: p2wkh,
			upfrontScript:  p2wkh,
			expectedErr:    nil,
		},
		{
			name:           "upfront shutdown set, script not ok",
			shutdownScript: p2wkh,
			upfrontScript:  p2wsh,
			expectedErr:    ErrUpfrontShutdownScriptMismatch,
		},
		{
			name:           "nil shutdown and empty upfront",
			shutdownScript: nil,
			upfrontScript:  []byte{},
			expectedErr:    nil,
		},
		{
			name:           "p2tr is ok",
			shutdownScript: p2tr,
		},
		{
			name:           "segwit v1 is ok",
			shutdownScript: p2OtherV1,
		},
		{
			name:           "invalid script not allowed",
			shutdownScript: invalidFork,
			expectedErr:    ErrInvalidShutdownScript,
		},
	}

	// All future segwit softforks should also be ok.
	futureForks := []byte{
		txscript.OP_1, txscript.OP_2, txscript.OP_3, txscript.OP_4,
		txscript.OP_5, txscript.OP_6, txscript.OP_7, txscript.OP_8,
		txscript.OP_9, txscript.OP_10, txscript.OP_11, txscript.OP_12,
		txscript.OP_13, txscript.OP_14, txscript.OP_15, txscript.OP_16,
	}
	for _, witnessVersion := range futureForks {
		p2FutureFork, err := txscript.NewScriptBuilder().AddOp(witnessVersion).
			AddData(scriptHash).Script()
		require.NoError(t, err)

		opString, err := txscript.DisasmString([]byte{witnessVersion})
		require.NoError(t, err)

		tests = append(tests, testCase{
			name:           fmt.Sprintf("witness_version=%v", opString),
			shutdownScript: p2FutureFork,
		})
	}

	for _, test := range tests {

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := validateShutdownScript(
				test.upfrontScript, test.shutdownScript,
				&chaincfg.SimNetParams,
			)

			if err != test.expectedErr {
				t.Fatalf("Error: %v, expected error: %v", err, test.expectedErr)
			}
		})
	}
}

type mockChannel struct {
	chanPoint wire.OutPoint
	initiator bool
	scid      lnwire.ShortChannelID
	chanType  channeldb.ChannelType
	localKey  keychain.KeyDescriptor
	remoteKey keychain.KeyDescriptor

	coopBroadcastTxns []*wire.MsgTx
}

func (m *mockChannel) ChannelPoint() wire.OutPoint {
	return m.chanPoint
}

func (m *mockChannel) LocalCommitmentBlob() fn.Option[tlv.Blob] {
	return fn.None[tlv.Blob]()
}

func (m *mockChannel) FundingBlob() fn.Option[tlv.Blob] {
	return fn.None[tlv.Blob]()
}

func (m *mockChannel) MarkCoopBroadcasted(tx *wire.MsgTx,
	_ lntypes.ChannelParty) error {

	m.coopBroadcastTxns = append(m.coopBroadcastTxns, tx)

	return nil
}

func (m *mockChannel) MarkShutdownSent(*channeldb.ShutdownInfo) error {
	return nil
}

func (m *mockChannel) IsInitiator() bool {
	return m.initiator
}

func (m *mockChannel) ShortChanID() lnwire.ShortChannelID {
	return m.scid
}

func (m *mockChannel) AbsoluteThawHeight() (uint32, error) {
	return 0, nil
}

func (m *mockChannel) RemoteUpfrontShutdownScript() lnwire.DeliveryAddress {
	return lnwire.DeliveryAddress{}
}

func (m *mockChannel) CreateCloseProposal(fee btcutil.Amount,
	localScript, remoteScript []byte,
	_ ...lnwallet.ChanCloseOpt) (input.Signature, *wire.MsgTx,
	btcutil.Amount, error) {

	if m.chanType.IsTaproot() {
		return lnwallet.NewMusigPartialSig(
			&musig2.PartialSignature{
				S: new(btcec.ModNScalar),
				R: new(btcec.PublicKey),
			},
			lnwire.Musig2Nonce{}, lnwire.Musig2Nonce{}, nil,
			fn.None[chainhash.Hash](),
		), nil, 0, nil
	}

	return nil, nil, 0, nil
}

func (m *mockChannel) CompleteCooperativeClose(localSig,
	remoteSig input.Signature, localScript, remoteScript []byte,
	proposedFee btcutil.Amount,
	_ ...lnwallet.ChanCloseOpt) (*wire.MsgTx, btcutil.Amount, error) {

	return &wire.MsgTx{}, 0, nil
}

func (m *mockChannel) LocalBalanceDust() (bool, btcutil.Amount) {
	return false, 0
}

func (m *mockChannel) RemoteBalanceDust() (bool, btcutil.Amount) {
	return false, 0
}

func (m *mockChannel) CommitBalances() (btcutil.Amount, btcutil.Amount) {
	return 0, 0
}

func (m *mockChannel) CommitFee() btcutil.Amount {
	return 0
}

func (m *mockChannel) ChanType() channeldb.ChannelType {
	return m.chanType
}

func (m *mockChannel) FundingTxOut() *wire.TxOut {
	return nil
}

func (m *mockChannel) MultiSigKeys() (
	keychain.KeyDescriptor, keychain.KeyDescriptor) {

	return m.localKey, m.remoteKey
}

func newMockTaprootChan(t *testing.T, initiator bool) *mockChannel {
	taprootBits := channeldb.SimpleTaprootFeatureBit |
		channeldb.AnchorOutputsBit |
		channeldb.ZeroHtlcTxFeeBit |
		channeldb.SingleFunderTweaklessBit

	localKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	remoteKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return &mockChannel{
		chanPoint: wire.OutPoint{
			Hash:  chainhash.Hash{},
			Index: 0,
		},
		initiator: initiator,
		chanType:  taprootBits,
		localKey: keychain.KeyDescriptor{
			PubKey: localKey.PubKey(),
		},
		remoteKey: keychain.KeyDescriptor{
			PubKey: remoteKey.PubKey(),
		},
	}
}

type mockMusigSession struct {
	remoteNonceInited bool
	remoteNonce       musig2.Nonces
}

func newMockMusigSession() *mockMusigSession {
	return &mockMusigSession{}
}

func (m *mockMusigSession) ProposalClosingOpts() ([]lnwallet.ChanCloseOpt,
	error) {

	return nil, nil
}

func (m *mockMusigSession) CombineClosingOpts(localSig,
	remoteSig lnwire.PartialSig,
) (input.Signature, input.Signature, []lnwallet.ChanCloseOpt, error) {

	return &lnwallet.MusigPartialSig{}, &lnwallet.MusigPartialSig{}, nil,
		nil
}

func (m *mockMusigSession) InitRemoteNonce(nonce *musig2.Nonces) {
	m.remoteNonceInited = true
	m.remoteNonce = *nonce
}

func (m *mockMusigSession) InvalidateNonce() error { return nil }

func (m *mockMusigSession) ClosingNonce() (*musig2.Nonces, error) {
	return &musig2.Nonces{
		PubNonce: [66]byte{1, 2, 3},
	}, nil
}

type mockAuxChanCloser struct {
	extraScript []byte
}

func (m *mockAuxChanCloser) ShutdownBlob(
	req wallettypes.AuxShutdownReq,
) (fn.Option[lnwire.CustomRecords], error) {

	return fn.None[lnwire.CustomRecords](), nil
}

func (m *mockAuxChanCloser) AuxCloseShape(
	desc wallettypes.AuxCloseShapeDesc) (fn.Option[AuxCloseShape], error) {

	return fn.Some(AuxCloseShape{
		Outputs: []AuxCloseOutputShape{{
			IsLocal:      true,
			PkScriptSize: len(m.extraScript),
		}},
	}), nil
}

func (m *mockAuxChanCloser) AuxCloseOutputs(
	desc wallettypes.AuxCloseDesc) (fn.Option[AuxCloseOutputs], error) {

	closeOutputs := []lnwallet.CloseOutput{{
		TxOut: wire.TxOut{
			PkScript: m.extraScript,
			Value:    0,
		},
		IsLocal: true,
	}}

	return fn.Some(AuxCloseOutputs{
		ExtraCloseOutputs: closeOutputs,
	}), nil
}

func (m *mockAuxChanCloser) AuxCloseTemplate(
	desc wallettypes.AuxCloseTemplateDesc) (fn.Option[AuxCloseOutputs],
	error) {

	return fn.None[AuxCloseOutputs](), nil
}

func (m *mockAuxChanCloser) FinalizeClose(desc wallettypes.AuxCloseDesc,
	closeTx *wire.MsgTx) error {

	return nil
}

func (m *mockAuxChanCloser) SupportsRbfClose(lnwire.ChannelID,
	route.Vertex) bool {

	return false
}

type mockCoopFeeEstimator struct {
	targetFee btcutil.Amount
}

func (m *mockCoopFeeEstimator) EstimateFee(chanType channeldb.ChannelType,
	localTxOut, remoteTxOut *wire.TxOut, extraTxOuts []*wire.TxOut,
	idealFeeRate chainfee.SatPerKWeight) btcutil.Amount {

	return m.targetFee
}

// TestMaxFeeClamp tests that if a max fee is specified, then it's used instead
// of the default max fee multiplier.
func TestMaxFeeClamp(t *testing.T) {
	t.Parallel()

	const (
		absoluteFeeOneSatByte = 126
		absoluteFeeTenSatByte = 1265
	)

	tests := []struct {
		name string

		idealFee    chainfee.SatPerKWeight
		inputMaxFee chainfee.SatPerKWeight

		maxFee btcutil.Amount
	}{
		{
			// No max fee specified, we should see 3x the ideal fee.
			name: "no max fee",

			idealFee: chainfee.SatPerKWeight(253),
			maxFee:   absoluteFeeOneSatByte * defaultMaxFeeMultiplier,
		},
		{
			// Max fee specified, this should be used in place.
			name: "max fee clamp",

			idealFee:    chainfee.SatPerKWeight(253),
			inputMaxFee: chainfee.SatPerKWeight(2530),

			// We should get the resulting absolute fee based on a
			// factor of 10 sat/byte (our new max fee).
			maxFee: absoluteFeeTenSatByte,
		},
	}
	for _, test := range tests {

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			channel := mockChannel{}

			chanCloser := NewChanCloser(
				ChanCloseCfg{
					Channel:      &channel,
					MaxFee:       test.inputMaxFee,
					FeeEstimator: &SimpleCoopFeeEstimator{},
				}, DeliveryAddrWithKey{}, test.idealFee, 0, nil,
				lntypes.Remote,
			)

			// We'll call initFeeBaseline early here since we need
			// the populate these internal variables.
			require.NoError(t, chanCloser.initFeeBaseline())

			require.Equal(t, test.maxFee, chanCloser.maxFee)
		})
	}
}

// TestInitFeeBaselineShrincs tests that the fee baseline of a channel with
// SHRINCS funding keys pays for the witness of its closing transaction, which
// holds two SHRINCS signatures, and that the baseline of every other channel
// type is the one of a segwit v0 channel, as before.
func TestInitFeeBaselineShrincs(t *testing.T) {
	t.Parallel()

	const feeRate = chainfee.SatPerKWeight(253)

	baseline := func(chanType channeldb.ChannelType) (btcutil.Amount,
		btcutil.Amount) {

		channel := mockChannel{chanType: chanType}
		chanCloser := NewChanCloser(
			ChanCloseCfg{
				Channel:      &channel,
				FeeEstimator: &SimpleCoopFeeEstimator{},
			}, DeliveryAddrWithKey{}, feeRate, 0, nil,
			lntypes.Remote,
		)
		require.NoError(t, chanCloser.initFeeBaseline())

		return chanCloser.idealFeeSat, chanCloser.maxFee
	}

	const anchors = channeldb.SingleFunderTweaklessBit |
		channeldb.AnchorOutputsBit | channeldb.ZeroHtlcTxFeeBit

	v0Fee, v0MaxFee := baseline(anchors)
	for _, chanType := range []channeldb.ChannelType{
		0, channeldb.SingleFunderTweaklessBit,
		anchors | channeldb.SimpleTaprootFeatureBit,
	} {
		fee, maxFee := baseline(chanType)
		require.Equal(t, v0Fee, fee)
		require.Equal(t, v0MaxFee, maxFee)
	}

	// The closing transaction of the mock channel has two outputs with
	// empty scripts, so the two estimates differ by the witness of the
	// funding input alone.
	var v0Estimator, shrincsEstimator input.TxWeightEstimator
	v0Estimator.AddWitnessInput(input.MultiSigWitnessSize)
	shrincsEstimator.AddWitnessInput(input.ShrincsFundingWitnessSize)
	for _, estimator := range []*input.TxWeightEstimator{
		&v0Estimator, &shrincsEstimator,
	} {
		estimator.AddTxOutput(&wire.TxOut{})
		estimator.AddTxOutput(&wire.TxOut{})
	}

	shrincsFee, shrincsMaxFee := baseline(
		anchors | channeldb.ShrincsFundingBit,
	)
	require.Equal(
		t, feeRate.FeeForVByte(lntypes.VByte(v0Estimator.VSize())),
		v0Fee,
	)
	require.Equal(
		t, feeRate.FeeForVByte(
			lntypes.VByte(shrincsEstimator.VSize()),
		), shrincsFee,
	)
	require.Equal(t, shrincsFee*defaultMaxFeeMultiplier, shrincsMaxFee)

	// The fee pays the relay fee of the transaction with its SHRINCS
	// witness, which the fee of a segwit v0 close would not.
	relayFee := btcutil.Amount(shrincsEstimator.VSize())
	require.GreaterOrEqual(t, shrincsFee, relayFee)
	require.Less(t, v0Fee, relayFee)
}

// shrincsMockChannel is a mock channel with SHRINCS funding keys that tells
// the state of its funding key.
type shrincsMockChannel struct {
	mockChannel

	keyState input.ShrincsKeyState
}

// ShrincsFundingKeyState returns the state of the funding key of the mock.
func (m *shrincsMockChannel) ShrincsFundingKeyState() (input.ShrincsKeyState,
	bool) {

	return m.keyState, true
}

// TestInitFeeBaselineShrincsStateless tests that the fee baseline of a
// channel with SHRINCS funding keys pays for a stateless signature of ours
// when our funding key makes no stateful ones anymore, and for stateful
// signatures as long as it does.
func TestInitFeeBaselineShrincsStateless(t *testing.T) {
	t.Parallel()

	const feeRate = chainfee.SatPerKWeight(1000)

	baseline := func(keyState input.ShrincsKeyState) (btcutil.Amount,
		btcutil.Amount) {

		channel := &shrincsMockChannel{keyState: keyState}
		channel.chanType = channeldb.SingleFunderTweaklessBit |
			channeldb.AnchorOutputsBit |
			channeldb.ZeroHtlcTxFeeBit | channeldb.ShrincsFundingBit

		chanCloser := NewChanCloser(
			ChanCloseCfg{
				Channel:      channel,
				FeeEstimator: &SimpleCoopFeeEstimator{},
			}, DeliveryAddrWithKey{}, feeRate, 0, nil,
			lntypes.Local,
		)
		require.NoError(t, chanCloser.initFeeBaseline())

		return chanCloser.idealFeeSat, chanCloser.maxFee
	}

	statefulFee, statefulMaxFee := baseline(input.ShrincsKeyFresh)
	liveFee, _ := baseline(input.ShrincsKeyLive)
	require.Equal(t, statefulFee, liveFee)

	// A stateless signature is 4891 bytes larger than the largest
	// stateful one that the estimate is made for.
	const extraWeight = input.ShrincsStatelessSigSize -
		input.ShrincsFundingMaxSigSize
	require.EqualValues(t, 4891, extraWeight)
	extraFee := feeRate.FeeForWeight(extraWeight)
	require.Positive(t, extraFee)

	for _, keyState := range []input.ShrincsKeyState{
		input.ShrincsKeyExhausted, input.ShrincsKeyRecovered,
	} {
		fee, maxFee := baseline(keyState)
		require.Equal(t, statefulFee+extraFee, fee)
		require.Greater(t, maxFee, statefulMaxFee)
		require.Equal(t, fee*defaultMaxFeeMultiplier, maxFee)
	}
}

// TestInitFeeBaselineWithAuxCloseOutputs tests that aux close outputs are
// accounted for in the initial fee baseline calculation.
func TestInitFeeBaselineWithAuxCloseOutputs(t *testing.T) {
	t.Parallel()

	localScript := bytes.Repeat([]byte{0x11}, 34)
	remoteScript := bytes.Repeat([]byte{0x22}, 34)
	extraScript := bytes.Repeat([]byte{0x33}, 34)

	channel := &mockChannel{
		initiator: true,
	}

	newCloser := func(auxCloser fn.Option[AuxChanCloser]) *ChanCloser {
		closer := NewChanCloser(
			ChanCloseCfg{
				Channel:      channel,
				FeeEstimator: &SimpleCoopFeeEstimator{},
				AuxCloser:    auxCloser,
			},
			DeliveryAddrWithKey{
				DeliveryAddress: localScript,
			},
			chainfee.FeePerKwFloor, 0, nil, lntypes.Local,
		)
		closer.remoteDeliveryScript = remoteScript

		return closer
	}

	closerNoAux := newCloser(fn.None[AuxChanCloser]())
	require.NoError(t, closerNoAux.initFeeBaseline())

	closerWithAux := newCloser(fn.Some[AuxChanCloser](&mockAuxChanCloser{
		extraScript: extraScript,
	}))
	require.NoError(t, closerWithAux.initFeeBaseline())

	localOutput := &wire.TxOut{
		PkScript: localScript,
		Value:    0,
	}
	remoteOutput := &wire.TxOut{
		PkScript: remoteScript,
		Value:    0,
	}
	extraOutput := &wire.TxOut{
		PkScript: extraScript,
		Value:    0,
	}

	expectedFeeNoAux := calcCoopCloseFee(
		0, localOutput, remoteOutput, nil, chainfee.FeePerKwFloor,
	)
	expectedFeeWithAux := calcCoopCloseFee(
		0, localOutput, remoteOutput, []*wire.TxOut{extraOutput},
		chainfee.FeePerKwFloor,
	)

	require.Equal(t, expectedFeeNoAux, closerNoAux.idealFeeSat)
	require.Equal(t, expectedFeeWithAux, closerWithAux.idealFeeSat)
	require.Greater(t, closerWithAux.idealFeeSat, closerNoAux.idealFeeSat)
}

// TestValidateAuxShape tests that concrete aux close outputs are matched
// against the shape declared for fee estimation, independent of ordering.
func TestValidateAuxShape(t *testing.T) {
	t.Parallel()

	shape := func(outs ...AuxCloseOutputShape) fn.Option[AuxCloseShape] {
		return fn.Some(AuxCloseShape{Outputs: outs})
	}
	outputs := func(outs ...lnwallet.CloseOutput) fn.Option[AuxCloseOutputs] { //nolint:ll
		return fn.Some(AuxCloseOutputs{ExtraCloseOutputs: outs})
	}
	closeOut := func(isLocal bool, scriptSize int) lnwallet.CloseOutput {
		return lnwallet.CloseOutput{
			TxOut: wire.TxOut{
				PkScript: make([]byte, scriptSize),
			},
			IsLocal: isLocal,
		}
	}

	testCases := []struct {
		name       string
		shape      fn.Option[AuxCloseShape]
		auxOutputs fn.Option[AuxCloseOutputs]
		valid      bool
	}{{
		name:       "both absent",
		shape:      fn.None[AuxCloseShape](),
		auxOutputs: fn.None[AuxCloseOutputs](),
		valid:      true,
	}, {
		name: "matching outputs in different order",
		shape: shape(
			AuxCloseOutputShape{IsLocal: true, PkScriptSize: 34},
			AuxCloseOutputShape{IsLocal: false, PkScriptSize: 34},
		),
		auxOutputs: outputs(
			closeOut(false, 34), closeOut(true, 34),
		),
		valid: true,
	}, {
		name:       "undeclared output",
		shape:      fn.None[AuxCloseShape](),
		auxOutputs: outputs(closeOut(true, 34)),
		valid:      false,
	}, {
		name: "missing output",
		shape: shape(
			AuxCloseOutputShape{IsLocal: true, PkScriptSize: 34},
		),
		auxOutputs: fn.None[AuxCloseOutputs](),
		valid:      false,
	}, {
		name: "script size mismatch",
		shape: shape(
			AuxCloseOutputShape{IsLocal: true, PkScriptSize: 34},
		),
		auxOutputs: outputs(closeOut(true, 35)),
		valid:      false,
	}, {
		name: "ownership mismatch",
		shape: shape(
			AuxCloseOutputShape{IsLocal: true, PkScriptSize: 34},
		),
		auxOutputs: outputs(closeOut(false, 34)),
		valid:      false,
	}}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateAuxShape(
				testCase.shape, testCase.auxOutputs,
			)
			if testCase.valid {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrAuxShapeMismatch)
			}
		})
	}
}

// TestMaxFeeBailOut tests that once the negotiated fee rate rises above our
// maximum fee, we'll return an error and refuse to process a co-op close
// message.
func TestMaxFeeBailOut(t *testing.T) {
	t.Parallel()

	const (
		absoluteFee = btcutil.Amount(1000)
		idealFee    = chainfee.SatPerKWeight(253)
	)

	for _, isInitiator := range []bool{true, false} {

		t.Run(fmt.Sprintf("initiator=%v", isInitiator), func(t *testing.T) {
			t.Parallel()

			// First, we'll make our mock channel, and use that to
			// instantiate our channel closer.
			closeCfg := ChanCloseCfg{
				Channel: &mockChannel{
					initiator: isInitiator,
				},
				FeeEstimator: &mockCoopFeeEstimator{
					targetFee: absoluteFee,
				},
				MaxFee: idealFee * 2,
			}
			chanCloser := NewChanCloser(
				closeCfg, DeliveryAddrWithKey{}, idealFee, 0,
				nil, lntypes.Remote,
			)

			// We'll now force the channel state into the
			// closeFeeNegotiation state so we can skip straight to
			// the juicy part. We'll also set our last fee sent so
			// we'll attempt to actually "negotiate" here.
			chanCloser.state = closeFeeNegotiation
			chanCloser.lastFeeProposal = absoluteFee

			// Next, we'll make a ClosingSigned message that
			// proposes a fee that's above the specified max fee.
			//
			// NOTE: We use the absoluteFee here since our mock
			// always returns this fee for the CalcFee method which
			// is used to translate a fee rate
			// into an absolute fee amount in sats.
			closeMsg := &lnwire.ClosingSigned{
				FeeSatoshis: absoluteFee * 2,
			}

			_, err := chanCloser.ReceiveClosingSigned(*closeMsg)

			switch isInitiator {
			// If we're the initiator, then we expect an error at
			// this point.
			case true:
				require.ErrorIs(
					t, err, ErrProposalExceedsMaxFee,
				)

			// Otherwise, we expect things to fail for some other
			// reason (invalid sig, etc).
			case false:
				require.NotErrorIs(
					t, err, ErrProposalExceedsMaxFee,
				)
			}
		})
	}
}

// TestParseUpfrontShutdownAddress tests the we are able to parse the upfront
// shutdown address properly.
func TestParseUpfrontShutdownAddress(t *testing.T) {
	t.Parallel()

	var (
		testnetAddress = "tb1qdfkmwwgdaa5dnezrlhtftvmj5qn2kwgp7n0z6r"
		regtestAddress = "bcrt1q09crvvuj95x5nk64wsxf5n6ky0kr8358vpx4d8"
	)

	tests := []struct {
		name        string
		address     string
		params      chaincfg.Params
		expectedErr string
	}{
		{
			name:        "invalid closing address",
			address:     "non-valid-address",
			params:      chaincfg.RegressionNetParams,
			expectedErr: "invalid address",
		},
		{
			name:        "closing address from another net",
			address:     testnetAddress,
			params:      chaincfg.RegressionNetParams,
			expectedErr: "not a regtest address",
		},
		{
			name:    "valid p2wkh closing address",
			address: regtestAddress,
			params:  chaincfg.RegressionNetParams,
		},
	}

	for _, tc := range tests {

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseUpfrontShutdownAddress(
				tc.address, &tc.params,
			)

			if tc.expectedErr != "" {
				require.ErrorContains(t, err, tc.expectedErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

// TestTaprootFastClose tests that we are able to properly execute a fast close
// (skip negotiation) for taproot channels.
func TestTaprootFastClose(t *testing.T) {
	t.Parallel()

	aliceChan := newMockTaprootChan(t, true)
	bobChan := newMockTaprootChan(t, false)

	// We'll create two distinct broadcast signals to ensure that each party
	// broadcasts at the correct time.
	aliceBroadcast := make(chan struct{}, 1)
	bobBroadcast := make(chan struct{}, 1)

	idealFee := chainfee.SatPerKWeight(506)

	// Next, we'll make a channel for Alice and Bob, with Alice being the
	// initiator.
	aliceCloser := NewChanCloser(
		ChanCloseCfg{
			Channel:      aliceChan,
			MusigSession: newMockMusigSession(),
			BroadcastTx: func(_ *wire.MsgTx, _ string) error {
				aliceBroadcast <- struct{}{}
				return nil
			},
			MaxFee:       chainfee.SatPerKWeight(1000),
			FeeEstimator: &SimpleCoopFeeEstimator{},
			DisableChannel: func(wire.OutPoint) error {
				return nil
			},
		}, DeliveryAddrWithKey{}, idealFee, 0, nil, lntypes.Local,
	)
	require.NoError(t, aliceCloser.initFeeBaseline())

	bobCloser := NewChanCloser(
		ChanCloseCfg{
			Channel:      bobChan,
			MusigSession: newMockMusigSession(),
			MaxFee:       chainfee.SatPerKWeight(1000),
			BroadcastTx: func(_ *wire.MsgTx, _ string) error {
				bobBroadcast <- struct{}{}
				return nil
			},
			FeeEstimator: &SimpleCoopFeeEstimator{},
			DisableChannel: func(wire.OutPoint) error {
				return nil
			},
		}, DeliveryAddrWithKey{}, idealFee, 0, nil, lntypes.Remote,
	)
	require.NoError(t, bobCloser.initFeeBaseline())

	// With our set up complete, we'll now initialize the shutdown
	// procedure kicked off by Alice.
	msg, err := aliceCloser.ShutdownChan()
	require.NoError(t, err)
	require.NotNil(t, msg)

	// Bob will then process this message. As he's the responder, he should
	// only send the shutdown message back to Alice.
	oShutdown, err := bobCloser.ReceiveShutdown(*msg)
	require.NoError(t, err)
	oClosingSigned, err := bobCloser.BeginNegotiation()
	require.NoError(t, err)
	tx, _ := bobCloser.ClosingTx()
	require.Nil(t, tx)
	require.True(t, oShutdown.IsSome())
	require.True(t, oClosingSigned.IsNone())

	// Alice should process the shutdown message, and create a closing
	// signed of her own.
	oShutdown, err = aliceCloser.ReceiveShutdown(oShutdown.UnwrapOrFail(t))
	require.NoError(t, err)
	oClosingSigned, err = aliceCloser.BeginNegotiation()
	require.NoError(t, err)
	tx, _ = aliceCloser.ClosingTx()
	require.Nil(t, tx)
	require.True(t, oShutdown.IsNone())
	require.True(t, oClosingSigned.IsSome())

	aliceClosingSigned := oClosingSigned.UnwrapOrFail(t)

	// Next, Bob will process the closing signed message, and send back a
	// new one that should match exactly the offer Alice sent.
	oClosingSigned, err = bobCloser.ReceiveClosingSigned(aliceClosingSigned)
	require.NoError(t, err)
	tx, _ = bobCloser.ClosingTx()
	require.NotNil(t, tx)
	require.True(t, oClosingSigned.IsSome())

	bobClosingSigned := oClosingSigned.UnwrapOrFail(t)

	// At this point, Bob has accepted the offer, so he can broadcast the
	// closing transaction, and considers the channel closed.
	_, err = lnutils.RecvOrTimeout(bobBroadcast, time.Second*1)
	require.NoError(t, err)

	// Bob's fee proposal should exactly match Alice's initial fee.
	require.Equal(
		t, aliceClosingSigned.FeeSatoshis, bobClosingSigned.FeeSatoshis,
	)

	// If we modify Bob's offer, and try to have Alice process it, then she
	// should reject it.
	ogOffer := bobClosingSigned.FeeSatoshis
	bobClosingSigned.FeeSatoshis /= 2

	_, err = aliceCloser.ReceiveClosingSigned(bobClosingSigned)
	require.Error(t, err)
	require.Contains(t, err.Error(), "was not accepted")

	// We'll now restore the original offer before passing it on to Alice.
	bobClosingSigned.FeeSatoshis = ogOffer

	// If we use the original offer, then Alice should accept this message,
	// and finalize the shutdown process. We expect a message here as Alice
	// will echo back the final message.
	oClosingSigned, err = aliceCloser.ReceiveClosingSigned(bobClosingSigned)
	require.NoError(t, err)
	tx, _ = aliceCloser.ClosingTx()
	require.NotNil(t, tx)
	require.True(t, oClosingSigned.IsSome())

	aliceClosingSigned = oClosingSigned.UnwrapOrFail(t)

	// Alice should now also broadcast her closing transaction.
	_, err = lnutils.RecvOrTimeout(aliceBroadcast, time.Second*1)
	require.NoError(t, err)

	// Finally, Bob will process Alice's echo message, and conclude.
	oClosingSigned, err = bobCloser.ReceiveClosingSigned(aliceClosingSigned)
	require.NoError(t, err)
	tx, _ = bobCloser.ClosingTx()
	require.NotNil(t, tx)
	require.True(t, oClosingSigned.IsNone())

	// Every MarkCoopBroadcasted call must have a real close tx.
	// A nil tx would set ChanStatusCoopBroadcasted without a
	// stored transaction, creating the limbo state described in
	// https://github.com/lightninglabs/taproot-assets/issues/2108.
	require.NotEmpty(t, aliceChan.coopBroadcastTxns,
		"expected at least one MarkCoopBroadcasted call "+
			"from alice")
	require.NotEmpty(t, bobChan.coopBroadcastTxns,
		"expected at least one MarkCoopBroadcasted call "+
			"from bob")
	for i, broadcastTx := range aliceChan.coopBroadcastTxns {
		require.NotNilf(t, broadcastTx,
			"alice MarkCoopBroadcasted call %d had nil tx", i)
	}
	for i, broadcastTx := range bobChan.coopBroadcastTxns {
		require.NotNilf(t, broadcastTx,
			"bob MarkCoopBroadcasted call %d had nil tx", i)
	}
}

// TestCalcCoopCloseFeeCoversVSize asserts that the co-op close fee covers
// the virtual size of the close transaction at the given fee rate. The
// weight estimate of a taproot close is 615 weight units, which is 154
// vbytes, so at the 1 sat/vbyte relay floor the fee must be 154 sats, not
// the 153 sats that the raw weight yields.
func TestCalcCoopCloseFeeCoversVSize(t *testing.T) {
	t.Parallel()

	p2trScript := make([]byte, input.P2TRSize)
	localOut := &wire.TxOut{PkScript: p2trScript}
	extraOuts := []*wire.TxOut{{PkScript: p2trScript}}

	var weightEstimator input.TxWeightEstimator
	weightEstimator.AddWitnessInput(input.TaprootSignatureWitnessSize)
	weightEstimator.AddTxOutput(localOut)
	weightEstimator.AddTxOutput(extraOuts[0])
	vSize := lntypes.VByte(weightEstimator.VSize())

	// 250 sat/kw is exactly 1 sat/vbyte.
	feeRate := chainfee.SatPerKWeight(250)
	fee := calcCoopCloseFee(
		channeldb.SimpleTaprootFeatureBit, localOut, nil, extraOuts,
		feeRate,
	)

	require.Equal(t, feeRate.FeeForVByte(vSize), fee)
	require.GreaterOrEqual(
		t, fee, btcutil.Amount(vSize)*btcutil.Amount(
			feeRate.FeePerVByte(),
		),
	)
	require.Greater(t, fee, feeRate.FeeForWeight(weightEstimator.Weight()))
}

// shrincsSigningChannel is a mock channel with SHRINCS funding keys that
// counts the closing offers it signs.
type shrincsSigningChannel struct {
	mockChannel

	signed int
}

// CreateCloseProposal signs a closing offer, which uses up a one-time key.
func (m *shrincsSigningChannel) CreateCloseProposal(_ btcutil.Amount, _,
	_ []byte, _ ...lnwallet.ChanCloseOpt) (input.Signature, *wire.MsgTx,
	btcutil.Amount, error) {

	m.signed++

	return input.ShrincsSignature{byte(m.signed)}, nil, 0, nil
}

// TestShrincsCloseOffers tests that the fee negotiation of a channel with
// SHRINCS funding keys can't be made to use up the funding key: an offer for
// a fee that was offered before is not signed again, and the number of
// different fees that are offered is bounded.
func TestShrincsCloseOffers(t *testing.T) {
	t.Parallel()

	channel := &shrincsSigningChannel{}
	channel.chanType = channeldb.SingleFunderTweaklessBit |
		channeldb.AnchorOutputsBit | channeldb.ZeroHtlcTxFeeBit |
		channeldb.ShrincsFundingBit

	chanCloser := NewChanCloser(
		ChanCloseCfg{
			Channel:      channel,
			FeeEstimator: &SimpleCoopFeeEstimator{},
		}, DeliveryAddrWithKey{}, chainfee.SatPerKWeight(1000), 0, nil,
		lntypes.Local,
	)

	offer := func(fee btcutil.Amount) *lnwire.ClosingSigned {
		t.Helper()

		closeSigned, err := chanCloser.proposeCloseSigned(fee)
		require.NoError(t, err)
		require.Equal(t, fee, closeSigned.FeeSatoshis)
		require.Equal(t, fee, chanCloser.lastFeeProposal)

		return closeSigned
	}

	// Two offers for two fees take two signatures.
	first := offer(1000)
	require.Equal(t, 1, channel.signed)
	second := offer(2000)
	require.Equal(t, 2, channel.signed)
	require.NotEqual(
		t, lnwire.ShrincsSigBytes(first.ShrincsSig),
		lnwire.ShrincsSigBytes(second.ShrincsSig),
	)

	// Going back to the first fee, as a peer can make us do by moving
	// its own offers back and forth, takes none: it is the same message.
	require.Same(t, first, offer(1000))
	require.Same(t, second, offer(2000))
	require.Same(t, first, offer(1000))
	require.Equal(t, 2, channel.signed)

	// The number of fees that we sign for has a limit.
	for fee := btcutil.Amount(3000); channel.signed <
		MaxShrincsCloseOffers; fee += 1000 {
		offer(fee)
	}
	require.Equal(t, MaxShrincsCloseOffers, channel.signed)
	require.Equal(t, lnwallet.ShrincsCloseMargin/2, channel.signed)

	_, err := chanCloser.proposeCloseSigned(1_000_000)
	require.ErrorIs(t, err, ErrTooManyShrincsCloseOffers)
	require.Equal(t, MaxShrincsCloseOffers, channel.signed)

	// The offers that were made still stand.
	require.Same(t, first, offer(1000))
	require.Equal(t, MaxShrincsCloseOffers, channel.signed)
}
