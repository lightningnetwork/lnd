package btcwallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"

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
	// In signedInputs we return the indices of psbt inputs that were signed
	// by our wallet. This way the caller can check if any inputs were signed.
	var signedInputs []uint32

	// Let's check that this is actually something we can and want to sign.
	// We need at least one input and one output. In addition each
	// input needs nonWitness Utxo or witness Utxo data specified.
	err := psbt.InputsReadyToSign(packet)
	if err != nil {
		return nil, err
	}

	// Go through each input that doesn't have final witness data attached
	// to it already and try to sign it. If there is nothing more to sign or
	// there are inputs that we don't know how to sign, we won't return any
	// error. So it's possible we're not the final signer.
	tx := packet.UnsignedTx
	prevOutputFetcher, err := wallet.PsbtPrevOutputFetcher(packet)
	if err != nil {
		return nil, err
	}
	sigHashes := txscript.NewTxSigHashes(tx, prevOutputFetcher)
	for idx := range tx.TxIn {
		signed, err := b.signPsbtInput(packet, sigHashes, idx)
		if err != nil {
			return nil, err
		}
		if signed {
			signedInputs = append(signedInputs, uint32(idx))
		}
	}

	return signedInputs, nil
}

// signPsbtInput attempts to sign a single PSBT input using all matching BIP32
// derivation paths owned by this wallet. It returns true if at least one new
// signature was added to the input.
func (b *BtcWallet) signPsbtInput(packet *psbt.Packet,
	sigHashes *txscript.TxSigHashes, idx int) (bool, error) {

	tx := packet.UnsignedTx
	in := &packet.Inputs[idx]

	// We can only sign if we have UTXO information available. Since we
	// don't finalize, we just skip over any input that we know we can't do
	// anything with. Since we only support signing witness inputs, we only
	// look at the witness UTXO being set.
	if in.WitnessUtxo == nil {
		return false, nil
	}

	// Skip this input if it's already finalized.
	if len(in.FinalScriptWitness) > 0 || len(in.FinalScriptSig) > 0 {
		return false, nil
	}

	// Skip this input if there is no derivation info available.
	// DecorateInputsDeprecated populates only TaprootBip32Derivation for
	// P2TR inputs per BIP-371, so handle that when Bip32Derivation is empty.
	if len(in.Bip32Derivation) == 0 {
		if txscript.IsPayToTaproot(in.WitnessUtxo.PkScript) &&
			len(in.TaprootBip32Derivation) > 0 {

			return b.signPsbtInputTaprootDerivations(
				in, tx, sigHashes, idx,
			)
		}

		return false, nil
	}

	// Iterate through all BIP32 derivation entries so that multisig inputs
	// with multiple cosigner derivation paths (which BIP-174 sorts by
	// pubkey) find and sign with every key belonging to this wallet.
	var inputSigned bool
	for _, derivationInfo := range in.Bip32Derivation {
		if derivationInfo == nil {
			continue
		}

		// Let's try and derive the key now. This method will decide if
		// it's a BIP49/84/86 key for normal on-chain funds or a key of
		// the custom purpose 1017 key scope.
		walletPath, err := b.resolveBIP32Path(derivationInfo.Bip32Path)
		if err != nil {
			log.Warnf("SignPsbt: Skipping derivation on input %d, "+
				"error resolving signing path: %v", idx, err)
			continue
		}
		privKey, err := b.wallet.DerivePrivKey(
			context.Background(), walletPath,
		)
		if err != nil {
			log.Warnf("SignPsbt: Skipping derivation on input %d, "+
				"error deriving signing key: %v", idx, err)
			continue
		}

		// We need to make sure we actually derived the key that was
		// expected to be derived.
		pubKeysEqual := bytes.Equal(
			derivationInfo.PubKey,
			privKey.PubKey().SerializeCompressed(),
		)
		if !pubKeysEqual {
			log.Warnf("SignPsbt: Skipping derivation on input %d, "+
				"derived public key %x does not match bip32 "+
				"derivation info public key %x", idx,
				privKey.PubKey().SerializeCompressed(),
				derivationInfo.PubKey)
			continue
		}

		// Do we need to tweak anything? Single or double tweaks are
		// sent as custom/proprietary fields in the PSBT input section.
		privKey = maybeTweakPrivKeyPsbt(in.Unknowns, privKey)

		// What kind of signature is expected from us and do we have all
		// information we need?
		signMethod, err := validateSigningMethod(in)
		if err != nil {
			return false, err
		}

		signed, err := signPsbtInputWithKey(
			in, tx, sigHashes, idx, privKey, signMethod,
		)
		if err != nil {
			return false, err
		}
		if signed {
			inputSigned = true
		}
	}

	return inputSigned, nil
}

// signPsbtInputTaprootDerivations attempts to sign a Taproot PSBT input when
// only TaprootBip32Derivation records are populated.
func (b *BtcWallet) signPsbtInputTaprootDerivations(in *psbt.PInput,
	tx *wire.MsgTx, sigHashes *txscript.TxSigHashes,
	idx int) (bool, error) {

	var inputSigned bool
	for _, trDeriv := range in.TaprootBip32Derivation {
		if trDeriv == nil {
			continue
		}

		walletPath, err := b.resolveBIP32Path(trDeriv.Bip32Path)
		if err != nil {
			log.Warnf("SignPsbt: Skipping taproot derivation on "+
				"input %d, error resolving signing path: %v",
				idx, err)
			continue
		}
		privKey, err := b.wallet.DerivePrivKey(
			context.Background(), walletPath,
		)
		if err != nil {
			log.Warnf("SignPsbt: Skipping taproot derivation on "+
				"input %d, error deriving signing key: %v",
				idx, err)
			continue
		}

		derivedXOnly := schnorr.SerializePubKey(privKey.PubKey())
		if !bytes.Equal(trDeriv.XOnlyPubKey, derivedXOnly) {
			log.Warnf("SignPsbt: Skipping taproot derivation on "+
				"input %d, derived public key %x does not "+
				"match taproot derivation key %x", idx,
				derivedXOnly, trDeriv.XOnlyPubKey)
			continue
		}

		privKey = maybeTweakPrivKeyPsbt(in.Unknowns, privKey)
		signMethod, err := validateSigningMethod(in)
		if err != nil {
			return false, err
		}

		signed, err := signPsbtInputWithKey(
			in, tx, sigHashes, idx, privKey, signMethod,
		)
		if err != nil {
			return false, err
		}
		if signed {
			inputSigned = true
		}
	}

	return inputSigned, nil
}

// signPsbtInputWithKey signs a PSBT input with a single derived private key
// using the validated signing method. It returns true if a new signature was
// added, or false if the signature was already present.
func signPsbtInputWithKey(in *psbt.PInput, tx *wire.MsgTx,
	sigHashes *txscript.TxSigHashes, idx int, privKey *btcec.PrivateKey,
	signMethod input.SignMethod) (bool, error) {

	switch signMethod {
	// For p2wkh, np2wkh and p2wsh.
	case input.WitnessV0SignMethod:
		return signSegWitV0(in, tx, sigHashes, idx, privKey)

	// For p2tr BIP0086 key spend only.
	case input.TaprootKeySpendBIP0086SignMethod:
		rootHash := make([]byte, 0)
		return signSegWitV1KeySpend(
			in, tx, sigHashes, idx, privKey, rootHash,
		)

	// For p2tr with script commitment key spend path.
	case input.TaprootKeySpendSignMethod:
		rootHash := in.TaprootMerkleRoot
		return signSegWitV1KeySpend(
			in, tx, sigHashes, idx, privKey, rootHash,
		)

	// For p2tr script spend path.
	case input.TaprootScriptSpendSignMethod:
		leafScript := in.TaprootLeafScript[0]
		leaf := txscript.TapLeaf{
			LeafVersion: leafScript.LeafVersion,
			Script:      leafScript.Script,
		}

		return signSegWitV1ScriptSpend(
			in, tx, sigHashes, idx, privKey, leaf,
		)

	default:
		return false, fmt.Errorf("unsupported signing method for "+
			"PSBT signing: %v", signMethod)
	}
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

// signSegWitV0 attempts to generate a signature for a SegWit version 0 input
// and stores it in the PartialSigs field. It returns false without modifying
// the input if a partial signature for the derived public key is already
// present.
func signSegWitV0(in *psbt.PInput, tx *wire.MsgTx,
	sigHashes *txscript.TxSigHashes, idx int,
	privKey *btcec.PrivateKey) (bool, error) {

	pubKeyBytes := privKey.PubKey().SerializeCompressed()
	if hasPartialSig(in.PartialSigs, pubKeyBytes) {
		return false, nil
	}

	// Extract the correct witness and/or legacy scripts now, depending on
	// the type of input we sign. The txscript package has the peculiar
	// requirement that the PkScript of a P2PKH must be given as the witness
	// script in order for it to arrive at the correct sighash. That's why
	// we call it subScript here instead of witness script.
	subScript := prepareScriptsV0(in)

	// Per BIP-174, an omitted PSBT_IN_SIGHASH_TYPE (zero value) defaults to
	// SIGHASH_ALL for SegWit v0 inputs.
	hashType := in.SighashType
	if hashType == txscript.SigHashDefault {
		hashType = txscript.SigHashAll
	}

	// We have everything we need for signing the input now.
	sig, err := txscript.RawTxInWitnessSignature(
		tx, sigHashes, idx, in.WitnessUtxo.Value, subScript,
		hashType, privKey,
	)
	if err != nil {
		return false, fmt.Errorf("error signing input %d: %w", idx, err)
	}
	in.PartialSigs = append(in.PartialSigs, &psbt.PartialSig{
		PubKey:    pubKeyBytes,
		Signature: sig,
	})

	return true, nil
}

// signSegWitV1KeySpend attempts to generate a signature for a SegWit version 1
// (p2tr) input and stores it in the TaprootKeySpendSig field. It returns false
// if a Taproot key spend signature is already present.
func signSegWitV1KeySpend(in *psbt.PInput, tx *wire.MsgTx,
	sigHashes *txscript.TxSigHashes, idx int, privKey *btcec.PrivateKey,
	tapscriptRootHash []byte) (bool, error) {

	if len(in.TaprootKeySpendSig) > 0 {
		return false, nil
	}

	rawSig, err := txscript.RawTxInTaprootSignature(
		tx, sigHashes, idx, in.WitnessUtxo.Value,
		in.WitnessUtxo.PkScript, tapscriptRootHash, in.SighashType,
		privKey,
	)
	if err != nil {
		return false, fmt.Errorf("error signing taproot input %d: %w",
			idx, err)
	}

	in.TaprootKeySpendSig = rawSig

	return true, nil
}

// signSegWitV1ScriptSpend attempts to generate a signature for a SegWit version
// 1 (p2tr) input and stores it in the TaprootScriptSpendSig field. It returns
// false if a signature for the same leaf and x-only public key is already
// present.
func signSegWitV1ScriptSpend(in *psbt.PInput, tx *wire.MsgTx,
	sigHashes *txscript.TxSigHashes, idx int, privKey *btcec.PrivateKey,
	leaf txscript.TapLeaf) (bool, error) {

	leafHash := leaf.TapHash()
	xOnlyPubKey := in.TaprootBip32Derivation[0].XOnlyPubKey
	if hasTaprootScriptSpendSig(
		in.TaprootScriptSpendSig, xOnlyPubKey, leafHash[:],
	) {

		return false, nil
	}

	rawSig, err := txscript.RawTxInTapscriptSignature(
		tx, sigHashes, idx, in.WitnessUtxo.Value,
		in.WitnessUtxo.PkScript, leaf, in.SighashType, privKey,
	)
	if err != nil {
		return false, fmt.Errorf("error signing taproot script "+
			"input %d: %w", idx, err)
	}

	in.TaprootScriptSpendSig = append(
		in.TaprootScriptSpendSig, &psbt.TaprootScriptSpendSig{
			XOnlyPubKey: xOnlyPubKey,
			LeafHash:    leafHash[:],
			// We snip off the sighash flag from the end (if it was
			// specified in the first place.)
			Signature: rawSig[:schnorr.SignatureSize],
			SigHash:   in.SighashType,
		},
	)

	return true, nil
}

// hasPartialSig reports whether a partial signature for the given compressed
// public key already exists in sigs.
func hasPartialSig(sigs []*psbt.PartialSig, pubKey []byte) bool {
	for _, sig := range sigs {
		if sig != nil && bytes.Equal(sig.PubKey, pubKey) {
			return true
		}
	}

	return false
}

// hasTaprootScriptSpendSig reports whether a Taproot script spend signature for
// the given x-only public key and leaf hash already exists in sigs.
func hasTaprootScriptSpendSig(sigs []*psbt.TaprootScriptSpendSig,
	xOnlyPubKey, leafHash []byte) bool {

	for _, sig := range sigs {
		if sig != nil &&
			bytes.Equal(sig.XOnlyPubKey, xOnlyPubKey) &&
			bytes.Equal(sig.LeafHash, leafHash) {

			return true
		}
	}

	return false
}

// prepareScriptsV0 returns the appropriate witness v0 and/or legacy scripts,
// depending on the type of input that should be signed.
func prepareScriptsV0(in *psbt.PInput) []byte {
	switch {
	// It's a NP2WKH input:
	case len(in.RedeemScript) > 0:
		return in.RedeemScript

	// It's a P2WSH input:
	case len(in.WitnessScript) > 0:
		return in.WitnessScript

	// It's a P2WKH input:
	default:
		return in.WitnessUtxo.PkScript
	}
}

// maybeTweakPrivKeyPsbt examines if there are any tweak parameters given in the
// custom/proprietary PSBT fields and may perform a mapping on the passed
// private key in order to utilize the tweaks, if populated.
func maybeTweakPrivKeyPsbt(unknowns []*psbt.Unknown,
	privKey *btcec.PrivateKey) *btcec.PrivateKey {

	// There can be other custom/unknown keys in a PSBT that we just ignore.
	// Key tweaking is optional and only one tweak (single _or_ double) can
	// ever be applied (at least for any use cases described in the BOLT
	// spec).
	for _, u := range unknowns {
		if bytes.Equal(u.Key, PsbtKeyTypeInputSignatureTweakSingle) {
			return input.TweakPrivKey(privKey, u.Value)
		}

		if bytes.Equal(u.Key, PsbtKeyTypeInputSignatureTweakDouble) {
			doubleTweakKey, _ := btcec.PrivKeyFromBytes(
				u.Value,
			)
			return input.DeriveRevocationPrivKey(
				privKey, doubleTweakKey,
			)
		}
	}

	return privKey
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

	tx := packet.UnsignedTx
	prevOutputFetcher, err := wallet.PsbtPrevOutputFetcher(packet)
	if err != nil {
		return err
	}
	sigHashes := txscript.NewTxSigHashes(tx, prevOutputFetcher)

	var signErrs []error
	for idx, txIn := range tx.TxIn {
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

		_, err := b.signPsbtInput(packet, sigHashes, idx)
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

	return b.wallet.DecorateInputsDeprecated(packet, failOnUnknown)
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
