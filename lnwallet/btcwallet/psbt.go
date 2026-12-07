package btcwallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/pkg/btcunit"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

var (
	// PsbtKeyTypeInputSignatureTweakSingle is a custom/proprietary PSBT key
	// for an input that specifies what single tweak should be applied to
	// the key before signing the input. The value 51 is leet speak for
	// "si", short for "single".
	PsbtKeyTypeInputSignatureTweakSingle = []byte{0x51}

	// PsbtKeyTypeInputSignatureTweakDouble is a custom/proprietary PSBT key
	// for an input that specifies what double tweak should be applied to
	// the key before signing the input. The value d0 is leet speak for
	// "do", short for "double".
	PsbtKeyTypeInputSignatureTweakDouble = []byte{0xd0}

	// ErrInputMissingUTXOInfo is returned if a PSBT input is supplied that
	// does not specify the witness UTXO info.
	ErrInputMissingUTXOInfo = errors.New(
		"input doesn't specify any UTXO info",
	)

	// ErrScriptSpendFeeEstimationUnsupported is returned if a PSBT input is
	// of a script spend type.
	ErrScriptSpendFeeEstimationUnsupported = errors.New(
		"cannot estimate fee for script spend inputs",
	)

	// ErrUnsupportedScript is returned if a supplied pk script is not
	// known or supported.
	ErrUnsupportedScript = errors.New("unsupported or unknown pk script")
)

// FundPsbt creates a fully populated PSBT packet that contains enough inputs to
// fund the outputs specified in the passed in packet with the specified fee
// rate. If there is change left, a change output from the internal wallet is
// added and the index of the change output is returned. Otherwise no additional
// output is created and the index -1 is returned. If no custom change
// scope is specified, the BIP0084 will be used for default accounts and single
// imported public keys. For custom account, no key scope should be provided
// as the coin selection key scope will always be used to generate the change
// address.
// The function argument `allowUtxo` specifies a filter function for utxos
// during coin selection. It should return true for utxos that can be used and
// false for those that should be excluded.
//
// NOTE: If the packet doesn't contain any inputs, coin selection is performed
// automatically. The account parameter must be non-empty as it determines which
// set of coins are eligible for coin selection. If the packet does contain any
// inputs, it is assumed that full coin selection happened externally and no
// additional inputs are added. If the specified inputs aren't enough to fund
// the outputs with the given fee rate, an error is returned. No lock lease is
// acquired for any of the selected/validated inputs. It is in the caller's
// responsibility to lock the inputs before handing them out.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) FundPsbt(packet *psbt.Packet, minConfs int32,
	feeRate chainfee.SatPerKWeight, accountName string,
	changeScope *waddrmgr.KeyScope,
	strategy wallet.CoinSelectionStrategy,
	allowUtxo func(wallet.Utxo) bool) (int32, error) {

	if minConfs < 0 {
		return 0, lnwallet.ErrInvalidMinconf
	}
	if err := psbt.VerifyInputOutputLen(packet, false, false); err != nil {
		return 0, err
	}

	ctx := context.Background()
	feeSatPerKB := btcunit.NewSatPerKVByte(
		btcutil.Amount(feeRate.FeePerKVByte()),
	)

	var changeSource *wallet.ScopedAccount
	switch accountName {
	case lnwallet.DefaultAccountName, waddrmgr.ImportedAddrAccountName:
		scope := waddrmgr.KeyScopeBIP0084
		if changeScope != nil {
			scope = *changeScope
		}
		changeSource = &wallet.ScopedAccount{
			KeyScope:    scope,
			AccountName: lnwallet.DefaultAccountName,
		}

	// Otherwise, map the account name to its key scope to only select
	// inputs from said account. No change key scope should have been
	// specified as a custom account should only have one key scope.
	// Providing a change key scope would break this assumption and lead to
	// non-deterministic behavior by using a different change key scope
	// than the custom account key scope. The change key scope will always
	// be the same as the coin selection.
	default:
		if changeScope != nil {
			return 0, fmt.Errorf("couldn't select a " +
				"custom change type for custom accounts")
		}

		account, err := b.lookupCustomAccountInfo(ctx, accountName)
		if err != nil {
			return 0, err
		}
		changeSource = &wallet.ScopedAccount{
			KeyScope:    account.KeyScope,
			AccountName: accountName,
		}
	}

	intent := &wallet.FundIntent{
		Packet:       packet,
		FeeRate:      feeSatPerKB,
		ChangeSource: changeSource,
		NoLease:      true,
	}

	// When no inputs are pre-populated in the packet, select from all
	// eligible witness UTXOs belonging to the requested account across key
	// scopes, applying any caller-supplied UTXO filter.
	if len(packet.UnsignedTx.TxIn) == 0 {
		utxos, err := b.wallet.ListUnspent(ctx, wallet.UtxoQuery{
			Account:  accountName,
			MinConfs: minConfs,
			MaxConfs: math.MaxInt32,
		})
		if err != nil {
			return 0, err
		}

		eligible := make([]wire.OutPoint, 0, len(utxos))
		for _, u := range utxos {
			if !b.isEligibleAutoCoin(ctx, u) {
				continue
			}
			if allowUtxo != nil && !allowUtxo(*u) {
				continue
			}

			eligible = append(eligible, u.OutPoint)
		}
		if len(eligible) == 0 {
			return 0, insufficientFundsError{}
		}

		intent.Policy = &wallet.InputsPolicy{
			Strategy: strategy,
			MinConfs: uint32(minConfs),
			Source: &wallet.CoinSourceUTXOs{
				UTXOs: eligible,
			},
		}
	}

	result, err := b.wallet.FundPsbt(ctx, intent)
	if err != nil {
		return 0, err
	}

	*packet = *result.Packet

	return result.ChangeIndex, nil
}

// clonePsbtPacket deep-copies packet through wire serialization on a detached
// header copy whose sortable input and output slices are cloned first so
// psbt.Packet.Serialize never reorders caller-owned metadata in place.
//
// TODO(yy): remove once btcwallet exports PSBT cloning.
func clonePsbtPacket(packet *psbt.Packet) (*psbt.Packet, error) {
	detached := *packet
	detached.Inputs = slices.Clone(packet.Inputs)
	for i := range detached.Inputs {
		in := &detached.Inputs[i]
		in.PartialSigs = slices.Clone(in.PartialSigs)
		in.Bip32Derivation = slices.Clone(in.Bip32Derivation)
		in.TaprootScriptSpendSig = slices.Clone(
			in.TaprootScriptSpendSig,
		)
		in.TaprootLeafScript = slices.Clone(in.TaprootLeafScript)
		in.TaprootBip32Derivation = slices.Clone(
			in.TaprootBip32Derivation,
		)
	}
	detached.Outputs = slices.Clone(packet.Outputs)
	for i := range detached.Outputs {
		out := &detached.Outputs[i]
		out.Bip32Derivation = slices.Clone(out.Bip32Derivation)
		out.TaprootBip32Derivation = slices.Clone(
			out.TaprootBip32Derivation,
		)
	}

	var raw bytes.Buffer
	if err := detached.Serialize(&raw); err != nil {
		return nil, err
	}

	return psbt.NewFromRawBytes(&raw, false)
}

// isNonMatchingOriginErr reports whether err indicates that rawPath belongs to
// an absent, watch-only, or invalid-child co-signer key rather than an
// operational Store or vault failure.
func isNonMatchingOriginErr(err error) bool {
	return keychain.IsAccountNotFoundErr(err) ||
		errors.Is(err, wallet.ErrWatchOnlyAccount) ||
		errors.Is(err, hdkeychain.ErrInvalidChild)
}

// psbtOriginMatch captures the resolved wallet path and base public key for
// a spendable PSBT origin owned by this wallet.
type psbtOriginMatch struct {
	walletPath wallet.BIP32Path
	basePub    *btcec.PublicKey
}

// psbtSegwitOrigin pairs a spendable local BIP32 derivation record with
// the key tweak resolved for that origin.
type psbtSegwitOrigin struct {
	deriv *psbt.Bip32Derivation
	tweak wallet.KeyTweak
}

// psbtPreparedInput captures the computed tweak, optional split SegWit v0
// origins, and optional single spendable Taproot origin for one PSBT input.
type psbtPreparedInput struct {
	tweak        wallet.KeyTweak
	segwitLocals []psbtSegwitOrigin
	taprootOrig  *psbtOriginMatch
	taprootDeriv *psbt.TaprootBip32Derivation
}

// evaluateSpendablePsbtOrigin checks whether rawPath resolves to a spendable
// key in this wallet whose untweaked public key matches wantKey and returns
// the matched origin details.
func (b *BtcWallet) evaluateSpendablePsbtOrigin(ctx context.Context,
	rawPath []uint32, wantKey []byte,
	taproot bool) (psbtOriginMatch, bool, error) {

	walletPath, err := b.resolveBIP32Path(rawPath)
	if err != nil {
		return psbtOriginMatch{}, false, nil
	}

	derivedPub, err := b.deriveSpendablePubKeyByBIP32Path(ctx, walletPath)
	if err != nil {
		if isNonMatchingOriginErr(err) {
			return psbtOriginMatch{}, false, nil
		}

		return psbtOriginMatch{}, false, err
	}

	compressed := derivedPub.SerializeCompressed()
	keyMatches := bytes.Equal(compressed, wantKey)
	if taproot {
		keyMatches = bytes.Equal(compressed[1:], wantKey)
	}
	if !keyMatches {
		return psbtOriginMatch{}, false, nil
	}

	return psbtOriginMatch{
		walletPath: walletPath,
		basePub:    derivedPub,
	}, true, nil
}

// extractPsbtInputTweaks parses lnd's proprietary single or double key tweaks
// from in.Unknowns because pinned btcwallet PsbtManager only accepts explicit
// InputTweaks options and ignores Unknowns tweak records.
func extractPsbtInputTweaks(in *psbt.PInput) ([]byte, *btcec.PrivateKey) {
	for _, u := range in.Unknowns {
		if bytes.Equal(u.Key, PsbtKeyTypeInputSignatureTweakSingle) {
			return u.Value, nil
		}
		if bytes.Equal(u.Key, PsbtKeyTypeInputSignatureTweakDouble) {
			doubleTweak, _ := btcec.PrivKeyFromBytes(u.Value)

			return nil, doubleTweak
		}
	}

	return nil, nil
}

// preparePsbtInput converts lnd's proprietary key tweaks into InputTweaks,
// splits SegWit v0 inputs with multiple spendable local keys across single-key
// origins because pinned btcwallet PsbtManager rejects >1 local origin per
// input, and captures candidate Taproot origins for placeholder control-block
// signing.
func (b *BtcWallet) preparePsbtInput(ctx context.Context, idx int,
	origIn *psbt.PInput) (psbtPreparedInput, error) {

	singleTweak, doubleTweak := extractPsbtInputTweaks(origIn)

	var (
		selectedTweak wallet.KeyTweak
		haveTweak     bool
	)
	if singleTweak != nil {
		var err error
		selectedTweak, err = buildKeyTweak(nil, singleTweak, nil)
		if err != nil {
			return psbtPreparedInput{}, fmt.Errorf(
				"input %d invalid key tweak: %w", idx, err,
			)
		}
		haveTweak = true
	}

	pureSegWitMulti := len(origIn.TaprootBip32Derivation) == 0 &&
		len(origIn.Bip32Derivation) > 1
	needDoublePub := doubleTweak != nil

	locals, selectedTweak, haveTweak, err := b.collectPsbtSegwitOrigins(
		ctx, idx, origIn.Bip32Derivation, pureSegWitMulti,
		singleTweak, doubleTweak, selectedTweak, haveTweak,
	)
	if err != nil {
		return psbtPreparedInput{}, err
	}

	hasSyntheticLeafCandidate := len(origIn.TaprootLeafScript) == 1 &&
		len(origIn.TaprootLeafScript[0].ControlBlock) == 33 &&
		len(origIn.TaprootBip32Derivation) > 0

	// Taproot selects a synthetic-leaf candidate only when localTapCount ==
	// 1 so inputs carrying more than one spendable local Taproot origin
	// stay un-narrowed for Wallet.SignPsbt to reject, while also resolving
	// doubleTweak's base public key if BIP32 records did not supply it.
	var (
		singleTapMatch psbtOriginMatch
		singleTapDeriv *psbt.TaprootBip32Derivation
		localTapCount  int
	)
	if hasSyntheticLeafCandidate || (needDoublePub && !haveTweak) {
		for _, d := range origIn.TaprootBip32Derivation {
			if d == nil {
				continue
			}

			match, ok, err := b.evaluateSpendablePsbtOrigin(
				ctx, d.Bip32Path, d.XOnlyPubKey, true,
			)
			if err != nil {
				return psbtPreparedInput{}, err
			}
			if !ok {
				continue
			}

			if !haveTweak && needDoublePub {
				selectedTweak, err = buildKeyTweak(
					match.basePub, nil, doubleTweak,
				)
				if err != nil {
					return psbtPreparedInput{}, fmt.Errorf(
						"input %d invalid key tweak: "+
							"%w", idx, err,
					)
				}
				haveTweak = true
			}
			if !hasSyntheticLeafCandidate {
				break
			}

			localTapCount++
			if localTapCount == 1 {
				singleTapMatch = match
				cloned := *d
				singleTapDeriv = &cloned
			}
			if localTapCount > 1 {
				break
			}
		}
	}

	res := psbtPreparedInput{
		tweak: selectedTweak,
	}
	if len(locals) > 1 {
		res.segwitLocals = locals
	}
	if localTapCount == 1 {
		res.taprootOrig = &singleTapMatch
		res.taprootDeriv = singleTapDeriv
	}

	return res, nil
}

// collectPsbtSegwitOrigins resolves spendable local BIP32 origins on pure
// SegWit v0 multi-origin inputs so SignPsbt can sign each local key, while
// also resolving any double-tweak base public key into the selected tweak.
func (b *BtcWallet) collectPsbtSegwitOrigins(ctx context.Context, idx int,
	derivs []*psbt.Bip32Derivation, pureSegWitMulti bool,
	singleTweak []byte, doubleTweak *btcec.PrivateKey,
	baseTweak wallet.KeyTweak, haveTweak bool) ([]psbtSegwitOrigin,
	wallet.KeyTweak, bool, error) {

	needDoublePub := doubleTweak != nil
	if !pureSegWitMulti && !needDoublePub {
		return nil, baseTweak, haveTweak, nil
	}

	var (
		segwitLocals []psbtSegwitOrigin
		seenPubs     = make(map[string]struct{})
	)
	for _, d := range derivs {
		if d == nil {
			continue
		}

		match, ok, err := b.evaluateSpendablePsbtOrigin(
			ctx, d.Bip32Path, d.PubKey, false,
		)
		if err != nil {
			return nil, baseTweak, haveTweak, err
		}
		if !ok {
			continue
		}

		originTweak := baseTweak
		if needDoublePub {
			originTweak, err = buildKeyTweak(
				match.basePub, singleTweak, doubleTweak,
			)
			if err != nil {
				return nil, baseTweak, haveTweak, fmt.Errorf(
					"input %d invalid key tweak: %w", idx,
					err,
				)
			}
			if !haveTweak {
				baseTweak = originTweak
				haveTweak = true
			}
		}

		if !pureSegWitMulti {
			break
		}

		pubKey := string(d.PubKey)
		if _, seen := seenPubs[pubKey]; seen {
			continue
		}
		seenPubs[pubKey] = struct{}{}

		cloned := *d
		segwitLocals = append(segwitLocals, psbtSegwitOrigin{
			deriv: &cloned,
			tweak: originTweak,
		})
	}

	return segwitLocals, baseTweak, haveTweak, nil
}

// taprootLeafCommittedByControlBlock reports whether ctrl proves leafScript
// into spentOut's P2TR output key. Callers must pass a non-nil P2TR spentOut
// and parsed ctrl.
func taprootLeafCommittedByControlBlock(spentOut *wire.TxOut,
	ctrl *txscript.ControlBlock, leafScript []byte) bool {

	rootHash := ctrl.RootHash(leafScript)
	outKey := txscript.ComputeTaprootOutputKey(
		ctrl.InternalKey, rootHash,
	)

	return bytes.Equal(
		schnorr.SerializePubKey(outKey), spentOut.PkScript[2:34],
	)
}

// isRemoteSignerPlaceholderControlBlock reports whether ctrl matches the
// synthetic 33-byte control block produced by RPCKeyRing.remoteSign, whose
// internal key and parity mirror basePub with no Merkle proof bytes. Callers
// must pass a non-nil basePub and parsed ctrl.
func isRemoteSignerPlaceholderControlBlock(basePub *btcec.PublicKey,
	ctrl *txscript.ControlBlock) bool {

	expectedOdd := basePub.SerializeCompressed()[0] ==
		input.PubKeyFormatCompressedOdd

	return ctrl.OutputKeyYIsOdd == expectedOdd && bytes.Equal(
		schnorr.SerializePubKey(ctrl.InternalKey),
		schnorr.SerializePubKey(basePub),
	)
}

// signSyntheticTaprootLeafInput signs a single-leaf Taproot script-path input
// whose control block matches the RPCKeyRing.remoteSign placeholder (an empty
// inclusion proof mirroring the signer's base public key) directly through
// Wallet.ComputeRawSig because pinned btcwallet PsbtManager enforces a full
// Merkle commitment against the spent P2TR output key. It returns (handled,
// stagedSig, err).
func (b *BtcWallet) signSyntheticTaprootLeafInput(ctx context.Context,
	packet *psbt.Packet, idx int, spentOut *wire.TxOut,
	prevOutFetcher *txscript.MultiPrevOutFetcher,
	sigHashes **txscript.TxSigHashes,
	prepared psbtPreparedInput) (bool, *psbt.TaprootScriptSpendSig,
	error) {

	in := &packet.Inputs[idx]
	if len(prepared.taprootDeriv.LeafHashes) != 1 || spentOut == nil {
		return false, nil, nil
	}

	if !txscript.IsPayToTaproot(spentOut.PkScript) {
		return false, nil, nil
	}

	tapDeriv := prepared.taprootDeriv
	leafScript := in.TaprootLeafScript[0]
	leaf := txscript.TapLeaf{
		LeafVersion: leafScript.LeafVersion,
		Script:      leafScript.Script,
	}
	leafHash := leaf.TapHash()
	if !bytes.Equal(leafHash[:], tapDeriv.LeafHashes[0]) {
		return false, nil, nil
	}

	ctrl, err := txscript.ParseControlBlock(leafScript.ControlBlock)
	if err != nil || ctrl.LeafVersion != leafScript.LeafVersion {
		return false, nil, nil
	}

	// Standard PSBT inputs with a valid control block stay on
	// Wallet.SignPsbt. Genuine malformed or mismatched control blocks
	// that do not match the remote-signer placeholder also stay on
	// Wallet.SignPsbt so commitment checks are not bypassed.
	committed := taprootLeafCommittedByControlBlock(
		spentOut, ctrl, leafScript.Script,
	)
	placeholder := isRemoteSignerPlaceholderControlBlock(
		prepared.taprootOrig.basePub, ctrl,
	)
	if committed || !placeholder {
		return false, nil, nil
	}

	signerPub, err := prepared.tweak.PubKey(prepared.taprootOrig.basePub)
	if err != nil {
		return true, nil, err
	}

	signerXOnly := schnorr.SerializePubKey(signerPub)
	for _, existing := range in.TaprootScriptSpendSig {
		if bytes.Equal(existing.XOnlyPubKey, signerXOnly) &&
			bytes.Equal(existing.LeafHash, leafHash[:]) {

			return true, nil, nil
		}
	}

	if *sigHashes == nil {
		*sigHashes = txscript.NewTxSigHashes(
			packet.UnsignedTx, prevOutFetcher,
		)
	}

	rawSig, err := b.wallet.ComputeRawSig(ctx, &wallet.RawSigParams{
		Tx:         packet.UnsignedTx,
		InputIndex: idx,
		Output:     spentOut,
		SigHashes:  *sigHashes,
		HashType:   in.SighashType,
		Path:       prepared.taprootOrig.walletPath,
		Tweak:      prepared.tweak,
		Details: wallet.TaprootSpendDetails{
			SpendPath:     wallet.ScriptPathSpend,
			WitnessScript: leafScript.Script,
		},
	})
	if err != nil {
		if isNonMatchingOriginErr(err) {
			return true, nil, nil
		}

		return true, nil, err
	}

	sigBytes := bytes.Clone(rawSig[:schnorr.SignatureSize])
	stagedSig := &psbt.TaprootScriptSpendSig{
		XOnlyPubKey: signerXOnly,
		LeafHash:    bytes.Clone(leafHash[:]),
		Signature:   sigBytes,
		SigHash:     in.SighashType,
	}

	return true, stagedSig, nil
}

// psbtSigningStage manages optional lazy working-copy cloning and staged
// synthetic-Taproot signatures during SignPsbt.
type psbtSigningStage struct {
	origPacket     *psbt.Packet
	workingPacket  *psbt.Packet
	prevOutFetcher *txscript.MultiPrevOutFetcher
	sigHashes      *txscript.TxSigHashes
	syntheticSigs  map[int]*psbt.TaprootScriptSpendSig
}

// working returns a lazily cloned copy of origPacket, preserving caller
// inputs while staging derivation filtering or signature mutations safely.
func (s *psbtSigningStage) working() (*psbt.Packet, error) {
	if s.workingPacket == nil {
		cloned, err := clonePsbtPacket(s.origPacket)
		if err != nil {
			return nil, err
		}
		s.workingPacket = cloned
	}

	return s.workingPacket, nil
}

// tryStageSyntheticTaprootInput signs a single-leaf synthetic-Taproot input
// directly when its control block matches the remote-signer placeholder and
// strips Taproot signing fields on the delegated working packet.
func (b *BtcWallet) tryStageSyntheticTaprootInput(ctx context.Context,
	stage *psbtSigningStage, idx int,
	prepared psbtPreparedInput) (bool, error) {

	if prepared.taprootOrig == nil {
		return false, nil
	}

	if stage.prevOutFetcher == nil {
		fetcher, err := wallet.PsbtPrevOutputFetcher(stage.origPacket)
		if err != nil {
			return false, err
		}
		stage.prevOutFetcher = fetcher
	}

	outPoint := stage.origPacket.UnsignedTx.TxIn[idx].PreviousOutPoint
	spentOut := stage.prevOutFetcher.FetchPrevOutput(outPoint)

	// Stage remote-signer synthetic-Taproot signatures outside the
	// delegated packet and clear the input's Taproot fields there so
	// Wallet.SignPsbt skips control-block validation while the caller
	// packet stays untouched until all inputs succeed.
	handled, stagedSig, err := b.signSyntheticTaprootLeafInput(
		ctx, stage.origPacket, idx, spentOut, stage.prevOutFetcher,
		&stage.sigHashes, prepared,
	)
	if err != nil || !handled {
		return false, err
	}

	working, err := stage.working()
	if err != nil {
		return false, err
	}

	workIn := &working.Inputs[idx]
	workIn.Bip32Derivation = nil
	workIn.TaprootBip32Derivation = nil
	workIn.TaprootLeafScript = nil
	workIn.TaprootScriptSpendSig = nil
	if stagedSig != nil {
		stage.syntheticSigs[idx] = stagedSig
	}

	return true, nil
}

// SignPsbt expects a partial transaction with all inputs and outputs fully
// declared and tries to sign all unsigned inputs that have all required fields
// (UTXO information, BIP32 derivation information, witness or sig scripts) set.
// If no error is returned, the PSBT is ready to be given to the next signer or
// to be finalized if lnd was the last signer.
//
// NOTE: This method only signs inputs (and only those it can sign), it does not
// perform any other tasks (such as coin selection, UTXO locking or
// input/output/fee value validation, PSBT finalization). Any input that is
// incomplete will be skipped.
func (b *BtcWallet) SignPsbt(packet *psbt.Packet) ([]uint32, error) {
	err := psbt.InputsReadyToSign(packet)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()

	// SignPsbt coordinates three lnd-specific adaptations around
	// btcwallet's PsbtManager: (1) extracting proprietary Unknowns key
	// tweaks into InputTweaks options, (2) splitting multi-origin SegWit
	// v0 inputs across verified spendable local origins, and (3) staging
	// remote-signer synthetic Taproot leaf control blocks that omit full
	// Merkle proofs.
	stage := &psbtSigningStage{
		origPacket:    packet,
		syntheticSigs: make(map[int]*psbt.TaprootScriptSpendSig),
	}
	var walletTweaks map[int]wallet.KeyTweak
	var extraSegwitOrigins map[int][]psbtSegwitOrigin
	for idx := range packet.Inputs {
		in := &packet.Inputs[idx]
		if len(in.FinalScriptSig) > 0 ||
			len(in.FinalScriptWitness) > 0 {

			continue
		}
		if len(in.Bip32Derivation) == 0 &&
			len(in.TaprootBip32Derivation) == 0 {

			continue
		}

		prepared, err := b.preparePsbtInput(ctx, idx, in)
		if err != nil {
			return nil, err
		}

		// Wallet.SignPsbt accepts at most one spendable local BIP32
		// origin per call, so run the first local origin in the main
		// pass and sign any additional local origins on a follow-up
		// single-origin pass.
		if len(prepared.segwitLocals) > 1 {
			working, err := stage.working()
			if err != nil {
				return nil, err
			}
			working.Inputs[idx].Bip32Derivation =
				[]*psbt.Bip32Derivation{
					prepared.segwitLocals[0].deriv,
				}
			if extraSegwitOrigins == nil {
				extraSegwitOrigins = make(
					map[int][]psbtSegwitOrigin,
				)
			}
			extraSegwitOrigins[idx] = prepared.segwitLocals[1:]
		}

		handled, err := b.tryStageSyntheticTaprootInput(
			ctx, stage, idx, prepared,
		)
		if err != nil {
			return nil, err
		}
		if handled {
			continue
		}

		if err := defaultSegWitV0Sighash(stage, idx); err != nil {
			return nil, err
		}

		if prepared.tweak != (wallet.KeyTweak{}) {
			if walletTweaks == nil {
				walletTweaks = make(map[int]wallet.KeyTweak)
			}
			walletTweaks[idx] = prepared.tweak
		}
	}

	targetPacket := packet
	if stage.workingPacket != nil {
		targetPacket = stage.workingPacket
	}

	res, err := b.wallet.SignPsbt(ctx, &wallet.SignPsbtParams{
		Packet:      targetPacket,
		InputTweaks: walletTweaks,
	})
	if err != nil {
		return nil, err
	}

	extraSigned, err := b.signExtraSegwitOrigins(
		ctx, targetPacket, extraSegwitOrigins,
	)
	if err != nil {
		return nil, err
	}

	// Merge main-pass and extra-pass signed indices without duplicates so
	// every modified input on workingPacket is copied back to packet.
	signedInputs := slices.Clone(res.SignedInputs)
	for _, extraIdx := range extraSigned {
		if !slices.Contains(signedInputs, extraIdx) {
			signedInputs = append(signedInputs, extraIdx)
		}
	}

	// Copy staged signatures onto packet only after signing succeeds so
	// caller-supplied metadata stays intact.
	if stage.workingPacket != nil {
		for _, signedIdx := range signedInputs {
			idx := int(signedIdx)
			packet.Inputs[idx].PartialSigs =
				stage.workingPacket.Inputs[idx].PartialSigs
			packet.Inputs[idx].TaprootKeySpendSig =
				stage.workingPacket.Inputs[idx].
					TaprootKeySpendSig
			packet.Inputs[idx].TaprootScriptSpendSig =
				stage.workingPacket.Inputs[idx].
					TaprootScriptSpendSig
		}
	}
	for idx, stagedSig := range stage.syntheticSigs {
		packet.Inputs[idx].TaprootScriptSpendSig = append(
			packet.Inputs[idx].TaprootScriptSpendSig, stagedSig,
		)
		signedInputs = append(signedInputs, uint32(idx))
	}

	slices.Sort(signedInputs)

	return signedInputs, nil
}

// signExtraSegwitOrigins signs each additional spendable local SegWit v0
// origin for inputs where preparePsbtInput found multiple local keys. Each
// origin runs in isolation against Wallet.SignPsbt and merges new PartialSigs
// back onto targetPacket.
func (b *BtcWallet) signExtraSegwitOrigins(ctx context.Context,
	targetPacket *psbt.Packet,
	extraSegwitOrigins map[int][]psbtSegwitOrigin) ([]uint32, error) {

	if len(extraSegwitOrigins) == 0 {
		return nil, nil
	}

	indices := make([]int, 0, len(extraSegwitOrigins))
	for idx := range extraSegwitOrigins {
		indices = append(indices, idx)
	}
	slices.Sort(indices)

	var signed []uint32
	for _, idx := range indices {
		for _, origin := range extraSegwitOrigins[idx] {
			extraPacket := *targetPacket
			extraPacket.Inputs = make(
				[]psbt.PInput, len(targetPacket.Inputs),
			)
			for j := range targetPacket.Inputs {
				extraPacket.Inputs[j] = targetPacket.Inputs[j]
				if j == idx {
					extraPacket.Inputs[j].PartialSigs =
						slices.Clone(
							targetPacket.Inputs[j].
								PartialSigs,
						)
					extraPacket.Inputs[j].Bip32Derivation =
						[]*psbt.Bip32Derivation{
							origin.deriv,
						}

					continue
				}

				extraPacket.Inputs[j].Bip32Derivation = nil
				extraPacket.Inputs[j].TaprootBip32Derivation =
					nil
			}

			var extraTweaks map[int]wallet.KeyTweak
			if origin.tweak != (wallet.KeyTweak{}) {
				extraTweaks = map[int]wallet.KeyTweak{
					idx: origin.tweak,
				}
			}

			extraRes, err := b.wallet.SignPsbt(
				ctx, &wallet.SignPsbtParams{
					Packet:      &extraPacket,
					InputTweaks: extraTweaks,
				},
			)
			if err != nil {
				return nil, err
			}

			if slices.Contains(extraRes.SignedInputs, uint32(idx)) {
				targetPacket.Inputs[idx].PartialSigs =
					extraPacket.Inputs[idx].PartialSigs
				signed = append(signed, uint32(idx))
			}
		}
	}

	return signed, nil
}

// defaultSegWitV0Sighash sets an omitted SighashType (SigHashDefault) on
// non-Taproot inputs to SigHashAll in stage.working() per BIP-174 so the
// managed signer produces standard 0x01 ECDSA signatures while leaving the
// caller's packet intact.
//
// TODO(yy): remove once btcwallet defaults omitted SighashType to SigHashAll
// for SegWit v0 inputs per BIP-174.
func defaultSegWitV0Sighash(stage *psbtSigningStage, idx int) error {
	in := &stage.origPacket.Inputs[idx]
	if in.SighashType != txscript.SigHashDefault ||
		len(in.TaprootBip32Derivation) > 0 {

		return nil
	}

	spentOut := in.WitnessUtxo
	if spentOut == nil && in.NonWitnessUtxo != nil {
		prevIdx := stage.origPacket.UnsignedTx.TxIn[idx].
			PreviousOutPoint.Index
		if uint64(prevIdx) < uint64(len(in.NonWitnessUtxo.TxOut)) {
			spentOut = in.NonWitnessUtxo.TxOut[prevIdx]
		}
	}
	if spentOut == nil || txscript.IsPayToTaproot(spentOut.PkScript) {
		return nil
	}

	working, err := stage.working()
	if err != nil {
		return err
	}
	working.Inputs[idx].SighashType = txscript.SigHashAll

	return nil
}

// validateSigningMethod attempts to detect the signing method that is required
// to sign for the given PSBT input and makes sure all information is available
// to do so.
func validateSigningMethod(in *psbt.PInput) (input.SignMethod, error) {
	script, err := txscript.ParsePkScript(in.WitnessUtxo.PkScript)
	if err != nil {
		return 0, fmt.Errorf("error detecting signing method, "+
			"couldn't parse pkScript: %v", err)
	}

	switch script.Class() {
	case txscript.WitnessV0PubKeyHashTy, txscript.ScriptHashTy,
		txscript.WitnessV0ScriptHashTy:

		return input.WitnessV0SignMethod, nil

	case txscript.WitnessV1TaprootTy:
		if len(in.TaprootBip32Derivation) == 0 {
			return 0, fmt.Errorf("cannot sign for taproot input " +
				"without taproot BIP0032 derivation info")
		}

		// Currently, we only support creating one signature per input.
		//
		// TODO(guggero): Should we support signing multiple paths at
		// the same time? What are the performance and security
		// implications?
		if len(in.TaprootBip32Derivation) > 1 {
			return 0, fmt.Errorf("unsupported multiple taproot " +
				"BIP0032 derivation info found, can only " +
				"sign for one at a time")
		}

		derivation := in.TaprootBip32Derivation[0]
		switch {
		// No leaf hashes means this is the internal key we're signing
		// with, so it's a key spend. And no merkle root means this is
		// a BIP0086 output we're signing for.
		case len(derivation.LeafHashes) == 0 &&
			len(in.TaprootMerkleRoot) == 0:

			return input.TaprootKeySpendBIP0086SignMethod, nil

		// A non-empty merkle root means we committed to a taproot hash
		// that we need to use in the tap tweak.
		case len(derivation.LeafHashes) == 0:
			// Getting here means the merkle root isn't empty, but
			// is it exactly the length we need?
			if len(in.TaprootMerkleRoot) != sha256.Size {
				return 0, fmt.Errorf("invalid taproot merkle "+
					"root length, got %d expected %d",
					len(in.TaprootMerkleRoot), sha256.Size)
			}

			return input.TaprootKeySpendSignMethod, nil

		// Currently, we only support signing for one leaf at a time.
		//
		// TODO(guggero): Should we support signing multiple paths at
		// the same time? What are the performance and security
		// implications?
		case len(derivation.LeafHashes) == 1:
			// If we're supposed to be signing for a leaf hash, we
			// also expect the leaf script that hashes to that hash
			// in the appropriate field.
			if len(in.TaprootLeafScript) != 1 {
				return 0, fmt.Errorf("specified leaf hash in " +
					"taproot BIP0032 derivation but " +
					"missing taproot leaf script")
			}

			leafScript := in.TaprootLeafScript[0]
			leaf := txscript.TapLeaf{
				LeafVersion: leafScript.LeafVersion,
				Script:      leafScript.Script,
			}
			leafHash := leaf.TapHash()
			if !bytes.Equal(leafHash[:], derivation.LeafHashes[0]) {
				return 0, fmt.Errorf("specified leaf hash in" +
					"taproot BIP0032 derivation but " +
					"corresponding taproot leaf script " +
					"was not found")
			}

			return input.TaprootScriptSpendSignMethod, nil

		default:
			return 0, fmt.Errorf("unsupported number of leaf " +
				"hashes in taproot BIP0032 derivation info, " +
				"can only sign for one at a time")
		}

	default:
		return 0, fmt.Errorf("unsupported script class for signing "+
			"PSBT: %v", script.Class())
	}
}

// EstimateInputWeight estimates the weight of a PSBT input and adds it to the
// passed in TxWeightEstimator. It returns an error if the input type is
// unknown or unsupported. Only inputs that have a known witness size are
// supported, which is P2WKH, NP2WKH and P2TR (key spend path).
func EstimateInputWeight(in *psbt.PInput, w *input.TxWeightEstimator) error {
	if in.WitnessUtxo == nil {
		return ErrInputMissingUTXOInfo
	}

	pkScript := in.WitnessUtxo.PkScript
	switch {
	case txscript.IsPayToScriptHash(pkScript):
		w.AddNestedP2WKHInput()

	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		w.AddP2WKHInput()

	case txscript.IsPayToWitnessScriptHash(pkScript):
		return fmt.Errorf("P2WSH inputs are not supported, cannot "+
			"estimate witness size for script spend: %w",
			ErrScriptSpendFeeEstimationUnsupported)

	case txscript.IsPayToTaproot(pkScript):
		signMethod, err := validateSigningMethod(in)
		if err != nil {
			return fmt.Errorf("error determining p2tr signing "+
				"method: %w", err)
		}

		switch signMethod {
		// For p2tr key spend paths.
		case input.TaprootKeySpendBIP0086SignMethod,
			input.TaprootKeySpendSignMethod:

			w.AddTaprootKeySpendInput(in.SighashType)

		// For p2tr script spend path.
		case input.TaprootScriptSpendSignMethod:
			return fmt.Errorf("P2TR inputs are not supported, "+
				"cannot estimate witness size for script "+
				"spend: %w",
				ErrScriptSpendFeeEstimationUnsupported)

		default:
			return fmt.Errorf("unsupported signing method for "+
				"PSBT signing: %v", signMethod)
		}

	default:
		return fmt.Errorf("unknown input type for script %x: %w",
			pkScript, ErrUnsupportedScript)
	}

	return nil
}

// FinalizePsbt expects a partial transaction with all inputs and outputs fully
// declared and tries to sign all inputs that belong to the specified account.
// Lnd must be the last signer of the transaction. That means, if there are any
// unsigned non-witness inputs or inputs without UTXO information attached or
// inputs without witness data that do not belong to lnd's wallet, this method
// will fail. If no error is returned, the PSBT is ready to be extracted and the
// final TX within to be broadcast.
//
// NOTE: This method does NOT publish the transaction after it's been
// finalized successfully.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) FinalizePsbt(packet *psbt.Packet, accountName string) error {
	var (
		keyScope   *waddrmgr.KeyScope
		accountNum uint32
	)
	switch accountName {
	// If the default/imported account name was specified, we'll provide a
	// nil key scope to FundPsbt, allowing it to sign inputs from both key
	// scopes (NP2WKH, P2WKH).
	case lnwallet.DefaultAccountName:
		accountNum = defaultAccount

	case waddrmgr.ImportedAddrAccountName:
		accountNum = importedAccount

	// Otherwise, map the account name to its key scope and internal account
	// number to determine if the inputs belonging to this account should be
	// signed.
	default:
		scope, account, err := b.lookupFirstCustomAccount(accountName)
		if err != nil {
			return err
		}
		keyScope = &scope
		accountNum = account
	}

	watchOnly, err := b.isWatchOnlyAccount(keyScope, accountNum)
	if err != nil {
		return fmt.Errorf("unable to determine if account is "+
			"watch-only: %w", err)
	}

	// Before delegating to the base wallet's FinalizePsbt (which relies on
	// FetchInputInfo/UTXO DB lookup to identify signable inputs), we first
	// attempt to sign any non-wallet-owned inputs that have BIP32
	// derivation information. This handles cases like multisig P2WSH where
	// the wallet has the signing key (via BIP32 derivation path) but
	// doesn't own the script address in its UTXO set. Wallet-owned inputs
	// are skipped here so they are signed once by b.wallet.FinalizePsbt,
	// and watch-only accounts are never signed.
	var signErr error
	if !watchOnly {
		signErr = b.signNonWalletInputs(packet)
	}

	err = b.wallet.FinalizePsbtDeprecated(keyScope, accountNum, packet)
	if err != nil {
		if signErr != nil {
			return fmt.Errorf("%w (prior BIP32 signing error: %w)",
				err, signErr)
		}

		return err
	}

	// Ensure all finalized inputs adhere to BIP-174 in memory by clearing
	// any non-final signature or metadata fields that btcwallet's
	// FinalizePsbt leaves behind when setting FinalScriptWitness directly.
	for idx := range packet.Inputs {
		clearFinalizedInputFields(&packet.Inputs[idx])
	}

	return nil
}

// isWatchOnlyAccount reports whether the resolved (keyScope, accountNum) pair
// is watch-only, matching waddrmgr.Manager.IsWatchOnlyAccount semantics.
func (b *BtcWallet) isWatchOnlyAccount(keyScope *waddrmgr.KeyScope,
	accountNum uint32) (bool, error) {

	if b.wallet.AddrManager().WatchOnly() {
		return true, nil
	}

	// Match waddrmgr.Manager.IsWatchOnlyAccount, which treats the default
	// imported account as watch-only.
	if accountNum == importedAccount {
		return true, nil
	}

	scope := waddrmgr.KeyScopeBIP0084
	if keyScope != nil {
		scope = *keyScope
	}

	props, err := b.wallet.AccountProperties(scope, accountNum)
	if err != nil {
		return false, err
	}

	return props.IsWatchOnly, nil
}

// isWalletOwnedInput reports whether the base wallet owns the outpoint in its
// UTXO store and can resolve its derivation info (the exact conditions under
// which btcwallet's FinalizePsbt signs an input via FetchInputInfo).
func (b *BtcWallet) isWalletOwnedInput(prevOut *wire.OutPoint) bool {
	_, txOut, _, err := b.wallet.FetchOutpointInfo(prevOut)
	if err != nil {
		return false
	}

	_, err = b.wallet.FetchDerivationInfo(txOut.PkScript)

	return err == nil
}

// signNonWalletInputs signs all unfinalized PSBT inputs that are not owned by
// the base wallet's UTXO database but carry BIP32 derivation paths belonging to
// this wallet. Per-input errors are logged and aggregated without aborting the
// remaining inputs.
func (b *BtcWallet) signNonWalletInputs(packet *psbt.Packet) error {
	// If the packet is not ready to sign, let b.wallet.FinalizePsbt return
	// its canonical validation error directly.
	if err := psbt.InputsReadyToSign(packet); err != nil {
		return nil
	}

	var signErrs []error
	for idx, txIn := range packet.UnsignedTx.TxIn {
		in := &packet.Inputs[idx]
		if len(in.FinalScriptWitness) > 0 ||
			len(in.FinalScriptSig) > 0 {

			continue
		}

		// Skip wallet-owned UTXOs so b.wallet.FinalizePsbt validates
		// and signs them once without double-signing.
		if b.isWalletOwnedInput(&txIn.PreviousOutPoint) {
			continue
		}

		err := b.signSingleNonWalletInput(packet, idx)
		if err != nil {
			log.Warnf("FinalizePsbt: BIP32 signing failed for "+
				"input %d: %v", idx, err)
			signErrs = append(
				signErrs, fmt.Errorf("input %d: %w", idx, err),
			)
		}
	}

	return errors.Join(signErrs...)
}

// signSingleNonWalletInput signs a single non-wallet-owned input via SignPsbt
// on a shallow packet copy that strips derivations from all other inputs so a
// bad input cannot abort remaining inputs.
func (b *BtcWallet) signSingleNonWalletInput(packet *psbt.Packet,
	idx int) error {

	in := &packet.Inputs[idx]
	if len(in.Bip32Derivation) == 0 &&
		len(in.TaprootBip32Derivation) == 0 {

		return nil
	}

	singlePacket := *packet
	singlePacket.Inputs = make([]psbt.PInput, len(packet.Inputs))
	for j := range packet.Inputs {
		singlePacket.Inputs[j] = packet.Inputs[j]
		if j == idx {
			singlePacket.Inputs[j].PartialSigs = slices.Clone(
				packet.Inputs[j].PartialSigs,
			)
			singlePacket.Inputs[j].TaprootScriptSpendSig =
				slices.Clone(
					packet.Inputs[j].TaprootScriptSpendSig,
				)

			continue
		}

		singlePacket.Inputs[j].Bip32Derivation = nil
		singlePacket.Inputs[j].TaprootBip32Derivation = nil
	}

	signedInputs, err := b.SignPsbt(&singlePacket)
	if err != nil {
		return err
	}

	if slices.Contains(signedInputs, uint32(idx)) {
		packet.Inputs[idx].PartialSigs =
			singlePacket.Inputs[idx].PartialSigs
		packet.Inputs[idx].TaprootKeySpendSig =
			singlePacket.Inputs[idx].TaprootKeySpendSig
		packet.Inputs[idx].TaprootScriptSpendSig =
			singlePacket.Inputs[idx].TaprootScriptSpendSig
	}

	return nil
}

// clearFinalizedInputFields clears non-final signing metadata on an input that
// already has FinalScriptWitness or FinalScriptSig populated, matching BIP-174.
func clearFinalizedInputFields(in *psbt.PInput) {
	if len(in.FinalScriptWitness) == 0 && len(in.FinalScriptSig) == 0 {
		return
	}

	in.PartialSigs = nil
	in.SighashType = 0
	in.RedeemScript = nil
	in.WitnessScript = nil
	in.Bip32Derivation = nil
	in.TaprootKeySpendSig = nil
	in.TaprootScriptSpendSig = nil
	in.TaprootLeafScript = nil
	in.TaprootBip32Derivation = nil
	in.TaprootInternalKey = nil
	in.TaprootMerkleRoot = nil
}

// DecorateInputs fetches the UTXO information of all inputs it can identify and
// adds the required information to the package's inputs. The failOnUnknown
// boolean controls whether the method should return an error if it cannot
// identify an input or if it should just skip it.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) DecorateInputs(packet *psbt.Packet,
	failOnUnknown bool) error {

	_, err := b.wallet.DecorateInputs(
		context.Background(), packet, !failOnUnknown,
	)

	return err
}

// lookupCustomAccountInfo returns the first custom account found across
// waddrmgr.DefaultKeyScopes in fixed order. Callers handle reserved names
// (default and imported) first. Historically, custom accounts could be
// created under multiple scopes before cross-scope uniqueness was enforced,
// so fixed DefaultKeyScopes ordering keeps resolution deterministic relative
// to unordered ListAccountsByName results.
func (b *BtcWallet) lookupCustomAccountInfo(ctx context.Context,
	name string) (wallet.AccountInfo, error) {

	accounts, err := b.listAccountsByName(ctx, name)
	if err != nil {
		return wallet.AccountInfo{}, err
	}

	return *accounts[0], nil
}

// lookupFirstCustomAccount returns the first custom account found. In theory,
// there should be only one custom account for the given name. However, due to a
// lack of check, users could have created custom accounts with various key
// scopes. This behaviour has been fixed but, we still need to handle this
// specific case to avoid non-deterministic behaviour implied by LookupAccount.
func (b *BtcWallet) lookupFirstCustomAccount(
	name string) (waddrmgr.KeyScope, uint32, error) {

	var (
		account  *waddrmgr.AccountProperties
		keyScope waddrmgr.KeyScope
	)
	for _, scope := range waddrmgr.DefaultKeyScopes {
		var err error
		account, err = b.wallet.AccountPropertiesByName(scope, name)
		if waddrmgr.IsError(err, waddrmgr.ErrAccountNotFound) {
			continue
		}
		if err != nil {
			return keyScope, 0, err
		}

		keyScope = scope

		break
	}
	if account == nil {
		return waddrmgr.KeyScope{}, 0, newAccountNotFoundError(name)
	}

	return keyScope, account.AccountNumber, nil
}

// Bip32DerivationFromKeyDesc returns the default and Taproot BIP-0032 key
// derivation information from the given key descriptor information.
func Bip32DerivationFromKeyDesc(keyDesc keychain.KeyDescriptor,
	coinType uint32) (*psbt.Bip32Derivation, *psbt.TaprootBip32Derivation,
	string) {

	bip32Derivation := &psbt.Bip32Derivation{
		PubKey: keyDesc.PubKey.SerializeCompressed(),
		Bip32Path: []uint32{
			keychain.BIP0043Purpose + hdkeychain.HardenedKeyStart,
			coinType + hdkeychain.HardenedKeyStart,
			uint32(keyDesc.Family) +
				uint32(hdkeychain.HardenedKeyStart),
			0,
			keyDesc.Index,
		},
	}

	derivationPath := fmt.Sprintf(
		"m/%d'/%d'/%d'/%d/%d", keychain.BIP0043Purpose, coinType,
		keyDesc.Family, 0, keyDesc.Index,
	)

	return bip32Derivation, &psbt.TaprootBip32Derivation{
		XOnlyPubKey:          bip32Derivation.PubKey[1:],
		MasterKeyFingerprint: bip32Derivation.MasterKeyFingerprint,
		Bip32Path:            bip32Derivation.Bip32Path,
		LeafHashes:           make([][]byte, 0),
	}, derivationPath
}

// Bip32DerivationFromAddress returns the default and Taproot BIP-0032 key
// derivation information from the given wallet address metadata.
func Bip32DerivationFromAddress(
	addr *wallet.AddressInfo) (*psbt.Bip32Derivation,
	*psbt.TaprootBip32Derivation, string, error) {

	if addr == nil || addr.PubKey == nil {
		return nil, nil, "", fmt.Errorf("address is not a pubkey " +
			"address")
	}

	if addr.Derivation == nil {
		return nil, nil, "", fmt.Errorf("address is an imported " +
			"public key, can't derive BIP32 path")
	}

	var masterKeyFingerprint uint32
	if addr.Derivation.MasterKeyFingerprint != nil {
		masterKeyFingerprint = uint32(
			*addr.Derivation.MasterKeyFingerprint,
		)
	}

	scope := addr.Derivation.KeyScope
	bip32Derivation := &psbt.Bip32Derivation{
		PubKey:               addr.PubKey.SerializeCompressed(),
		MasterKeyFingerprint: masterKeyFingerprint,
		Bip32Path: []uint32{
			scope.Purpose + hdkeychain.HardenedKeyStart,
			scope.Coin + hdkeychain.HardenedKeyStart,
			addr.Derivation.Account + hdkeychain.HardenedKeyStart,
			addr.Derivation.Branch,
			addr.Derivation.Index,
		},
	}

	derivationPath := fmt.Sprintf(
		"m/%d'/%d'/%d'/%d/%d", scope.Purpose, scope.Coin,
		addr.Derivation.Account, addr.Derivation.Branch,
		addr.Derivation.Index,
	)

	return bip32Derivation, &psbt.TaprootBip32Derivation{
		XOnlyPubKey:          bip32Derivation.PubKey[1:],
		MasterKeyFingerprint: bip32Derivation.MasterKeyFingerprint,
		Bip32Path:            bip32Derivation.Bip32Path,
		LeafHashes:           make([][]byte, 0),
	}, derivationPath, nil
}
