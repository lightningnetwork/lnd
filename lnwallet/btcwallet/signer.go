package btcwallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// isOwnedDefaultScopeOutput reports whether out belongs to the wallet outside
// non-default internal key scopes (such as purpose 1017 on KVDB).
func (b *BtcWallet) isOwnedDefaultScopeOutput(ctx context.Context,
	out *base.Output) bool {

	if out == nil || !out.IsOurs {
		return false
	}

	// Exclude KVDB waddrmgr-indexed internal key scopes.
	// TODO(yy): remove it once kvdb is deprecated.
	if len(out.Addresses) > 0 &&
		b.isInternalScopeKVDBAddr(ctx, out.Addresses[0]) {

		return false
	}

	return true
}

// FetchOutpointInfo queries for the WalletController's knowledge of the passed
// outpoint. If the base wallet determines this output is under its control,
// then the original txout should be returned. Otherwise, a non-nil error value
// of ErrNotMine should be returned instead.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) FetchOutpointInfo(prevOut *wire.OutPoint) (*lnwallet.Utxo,
	error) {

	ctx := context.Background()

	// Resolve wallet ownership and output metadata from the parent tx
	// history rather than the unspent UTXO set so prevout lookups continue
	// succeeding after an unconfirmed or confirmed spend.
	detail, err := b.wallet.GetTx(ctx, prevOut.Hash)
	if err != nil {
		if errors.Is(err, base.ErrTxNotFound) {
			return nil, base.ErrNotMine
		}

		return nil, err
	}

	var matched *base.Output
	for i := range detail.Outputs {
		if uint32(detail.Outputs[i].Index) == prevOut.Index {
			matched = &detail.Outputs[i]
			break
		}
	}
	if !b.isOwnedDefaultScopeOutput(ctx, matched) {
		return nil, base.ErrNotMine
	}

	prevTx := wire.NewMsgTx(2)
	err = prevTx.Deserialize(bytes.NewReader(detail.RawTx))
	if err != nil {
		return nil, err
	}

	addressType := witnessAddressType(matched.PkScript)

	return &lnwallet.Utxo{
		AddressType:   addressType,
		Value:         matched.Amount,
		PkScript:      matched.PkScript,
		Confirmations: int64(detail.Confirmations),
		OutPoint:      *prevOut,
		PrevTx:        prevTx,
	}, nil
}

// FetchDerivationInfo queries for the wallet's knowledge of the passed
// pkScript and constructs the derivation info and returns it.
func (b *BtcWallet) FetchDerivationInfo(
	pkScript []byte) (*psbt.Bip32Derivation, error) {

	_, addrs, _, err := txscript.ExtractPkScriptAddrs(pkScript, b.netParams)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("unable to extract address from "+
			"pkScript %x", pkScript)
	}

	return b.wallet.GetDerivationInfo(context.Background(), addrs[0])
}

// ScriptForOutput returns the address, witness program and redeem script for a
// given UTXO. An error is returned if the UTXO does not belong to our wallet or
// it is not a managed pubKey address.
func (b *BtcWallet) ScriptForOutput(output *wire.TxOut) (
	*base.OutputScriptInfo, error) {

	if output == nil {
		return nil, errors.New("output cannot be nil")
	}

	ctx := context.Background()
	info, err := b.wallet.ScriptForOutput(ctx, *output)
	if err != nil {
		return nil, err
	}

	return &info, nil
}

// resolveBIP32Path validates a 5-element hardened-prefix BIP32 path and
// converts it into a wallet.BIP32Path for this wallet's configured scopes.
func (b *BtcWallet) resolveBIP32Path(path []uint32) (base.BIP32Path, error) {
	// Make sure we get a full path with exactly 5 elements. A path is
	// either a custom purpose one with 4 dynamic and one static elements:
	//    m/1017'/coinType'/keyFamily'/0/index
	// Or a default BIP49/89 one with 5 elements:
	//    m/purpose'/coinType'/account'/change/index
	const expectedDerivationPathDepth = 5
	if len(path) != expectedDerivationPathDepth {
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
			"derivation path, expected path length %d, instead "+
			"was %d", expectedDerivationPathDepth, len(path))
	}

	// Assert that the first three parts of the path are actually hardened
	// to avoid under-flowing the uint32 type.
	if err := assertHardened(path[0], path[1], path[2]); err != nil {
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
			"derivation path, expected first three elements to "+
			"be hardened: %w", err)
	}

	purpose := path[0] - hdkeychain.HardenedKeyStart
	coinType := path[1] - hdkeychain.HardenedKeyStart
	account := path[2] - hdkeychain.HardenedKeyStart
	change, index := path[3], path[4]

	// Is this a custom lnd internal purpose key?
	switch purpose {
	case keychain.BIP0043Purpose:
		// Make sure it's for the same coin type as our wallet's
		// keychain scope.
		if coinType != b.chainKeyScope.Coin {
			return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
				"derivation path, expected coin type %d, "+
				"instead was %d", b.chainKeyScope.Coin,
				coinType)
		}

		return keychain.LightningBIP32Path(
			b.chainKeyScope, keychain.KeyLocator{
				Family: keychain.KeyFamily(account),
				Index:  index,
			},
		), nil

	// Is it a standard, BIP defined purpose that the wallet understands?
	case waddrmgr.KeyScopeBIP0044.Purpose,
		waddrmgr.KeyScopeBIP0049Plus.Purpose,
		waddrmgr.KeyScopeBIP0084.Purpose,
		waddrmgr.KeyScopeBIP0086.Purpose:

		// We're going to continue below the switch statement to avoid
		// unnecessary indentation for this default case.

	// Currently, there is no way to import any other key scopes than the
	// one custom purpose or standard ones into lnd's wallet. So we
	// shouldn't accept any other scopes to sign for.
	default:
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 "+
			"derivation path, unknown purpose %d", purpose)
	}

	// Okay, we made sure it's a BIP49/84/86 key, so we need to build its
	// base.BIP32Path now. Interestingly, btcwallet never actually uses a
	// coin type other than 0 for those keys, so we need to make sure this
	// behavior is replicated here.
	if coinType != 0 {
		return base.BIP32Path{}, fmt.Errorf("invalid BIP32 " +
			"derivation path, coin type must be 0 for BIP49/84 " +
			"btcwallet keys")
	}

	scope := waddrmgr.KeyScope{
		Purpose: purpose,
		Coin:    coinType,
	}

	return base.BIP32Path{
		KeyScope: scope,
		DerivationPath: waddrmgr.DerivationPath{
			InternalAccount: account,
			Account:         account,
			Branch:          change,
			Index:           index,
		},
	}, nil
}

// assertHardened makes sure each given element is >= 2^31.
func assertHardened(elements ...uint32) error {
	for idx, element := range elements {
		if element < hdkeychain.HardenedKeyStart {
			return fmt.Errorf("element at index %d is not hardened",
				idx)
		}
	}

	return nil
}

// deriveSpendablePubKeyByBIP32Path derives the spendable public key for a
// locator path, rejecting watch-only wallets and accounts.
func (b *BtcWallet) deriveSpendablePubKeyByBIP32Path(ctx context.Context,
	walletPath base.BIP32Path) (*btcec.PublicKey, error) {

	if b.wallet.IsWatchOnly() {
		return nil, base.ErrWatchOnlyAccount
	}

	selector := base.NewAccountSelectorByNumber(
		walletPath.KeyScope,
		base.AccountNumber(walletPath.DerivationPath.Account),
	)
	acct, err := b.wallet.GetAccount(ctx, selector)
	if err != nil {
		return nil, err
	}
	if acct.IsWatchOnly {
		return nil, base.ErrWatchOnlyAccount
	}

	// DerivePubKey derives from the neutered account extended public key,
	// so hardened branch or child indices must derive through the private
	// key and zero the secret immediately after extracting its public key.
	derivPath := walletPath.DerivationPath
	if derivPath.Branch >= hdkeychain.HardenedKeyStart ||
		derivPath.Index >= hdkeychain.HardenedKeyStart {

		privKey, err := b.wallet.DerivePrivKey(ctx, walletPath)
		if err != nil {
			return nil, err
		}
		defer privKey.Zero()

		return privKey.PubKey(), nil
	}

	// Derive the public child from the account selected by the wallet path.
	return b.wallet.DerivePubKey(ctx, base.DerivePubKeyParams{
		Account: base.NewAccountSelectorByNumber(
			walletPath.KeyScope,
			base.AccountNumber(derivPath.Account),
		),
		Branch: derivPath.Branch,
		Index:  derivPath.Index,
	})
}

// verifiedSpendableBIP32Path converts derivation into a BIP32Path and confirms
// the local spendable wallet derives pubKey at that path, preventing imported
// watch-only xpub addresses that collide with local derived account numbers
// from signing with local keys.
func (b *BtcWallet) verifiedSpendableBIP32Path(ctx context.Context,
	derivation *base.AddressDerivation,
	pubKey *btcec.PublicKey) (base.BIP32Path, error) {

	path := base.BIP32Path{
		KeyScope: derivation.KeyScope,
		DerivationPath: waddrmgr.DerivationPath{
			InternalAccount: derivation.Account,
			Account:         derivation.Account,
			Branch:          derivation.Branch,
			Index:           derivation.Index,
		},
	}

	derivedPub, err := b.deriveSpendablePubKeyByBIP32Path(ctx, path)
	if err != nil {
		if keychain.IsAccountNotFoundErr(err) {
			return base.BIP32Path{}, base.ErrNoAssocPrivateKey
		}

		return base.BIP32Path{}, err
	}
	if !derivedPub.IsEqual(pubKey) {
		return base.BIP32Path{}, base.ErrNoAssocPrivateKey
	}

	return path, nil
}

// deriveKeyByLocator attempts to derive a key stored in the wallet given a
// valid key locator.
func (b *BtcWallet) deriveKeyByLocator(
	keyLoc keychain.KeyLocator) (*btcec.PrivateKey, error) {

	return b.wallet.DerivePrivKey(
		context.Background(),
		keychain.LightningBIP32Path(b.chainKeyScope, keyLoc),
	)
}

// resolveSigningKey resolves the BIP-32 derivation path, deriving the base
// public key only when needBasePub is true (for revocation double tweaks)
// without exporting private key material from the wallet.
func (b *BtcWallet) resolveSigningKey(ctx context.Context,
	keyDesc *keychain.KeyDescriptor, needBasePub bool) (base.BIP32Path,
	*btcec.PublicKey, error) {

	if !keyDesc.KeyLocator.IsEmpty() || keyDesc.PubKey == nil {
		path := keychain.LightningBIP32Path(
			b.chainKeyScope, keyDesc.KeyLocator,
		)

		pubKey := keyDesc.PubKey
		if needBasePub && pubKey == nil {
			var err error
			pubKey, err = b.deriveSpendablePubKeyByBIP32Path(
				ctx, path,
			)
			if err != nil {
				return base.BIP32Path{}, nil, err
			}
		}

		return path, pubKey, nil
	}

	hash160 := address.Hash160(keyDesc.PubKey.SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(hash160, b.netParams)
	if err != nil {
		return base.BIP32Path{}, nil, err
	}

	addrInfo, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        addr,
		SkipBalance: true,
	})
	switch {
	case errors.Is(err, base.ErrAddressNotFound):
		path := keychain.LightningBIP32Path(
			b.chainKeyScope, keyDesc.KeyLocator,
		)

		return path, keyDesc.PubKey, nil

	case err != nil:
		return base.BIP32Path{}, nil, err

	case addrInfo.Derivation != nil:
		path, err := b.verifiedSpendableBIP32Path(
			ctx, addrInfo.Derivation, addrInfo.PubKey,
		)
		if err != nil {
			return base.BIP32Path{}, nil, err
		}

		return path, addrInfo.PubKey, nil

	default:
		return base.BIP32Path{}, nil, fmt.Errorf("address %v "+
			"has no derivation path", addr)
	}
}

// fetchPrivKey attempts to retrieve the raw private key corresponding to the
// passed public key if populated, or the key descriptor path (if non-empty).
func (b *BtcWallet) fetchPrivKey(
	keyDesc *keychain.KeyDescriptor) (*btcec.PrivateKey, error) {

	ctx := context.Background()

	if !keyDesc.KeyLocator.IsEmpty() || keyDesc.PubKey == nil {
		return b.deriveKeyByLocator(keyDesc.KeyLocator)
	}

	hash160 := address.Hash160(keyDesc.PubKey.SerializeCompressed())
	addr, err := address.NewAddressWitnessPubKeyHash(hash160, b.netParams)
	if err != nil {
		return nil, err
	}

	key, err := b.wallet.GetPrivKeyForAddress(ctx, addr)
	switch {
	// If we didn't find this key in the wallet, then there's a chance that
	// this is actually an "empty" key locator. The legacy KeyLocator
	// format failed to properly distinguish an empty key locator from the
	// very first in the index (0, 0).IsEmpty() == true.
	case errors.Is(err, base.ErrAddressNotFound):
		return b.deriveKeyByLocator(keyDesc.KeyLocator)

	case err != nil:
		return nil, err

	default:
		return key, nil
	}
}

// buildKeyTweak constructs a wallet.KeyTweak applying the revocation double
// tweak first and the additive single tweak second using only public key
// metadata and tweak scalars so the base private key remains inside keyVault.
func buildKeyTweak(basePub *btcec.PublicKey, singleTweak []byte,
	doubleTweak *btcec.PrivateKey) (base.KeyTweak, error) {

	if singleTweak == nil && doubleTweak == nil {
		return base.KeyTweak{}, nil
	}

	var singleScalar btcec.ModNScalar
	if singleTweak != nil {
		singleScalar.SetByteSlice(singleTweak)
	}

	if doubleTweak == nil {
		return base.NewAddTweak(singleScalar.Bytes())
	}

	// Lightning revocation private keys follow BOLT 3's two-party blinding
	// equation (input.DeriveRevocationPrivKey):
	//   revocationPriv = basePriv * H(basePub || revokePub) +
	//                    revokePriv * H(revokePub || basePub)
	// Because keyVault holds basePriv internally and evaluates
	// mul*basePriv + add, set mul = H(basePub || revokePub) so it scales
	// the vault-held base key, and set add = revokePriv * H(revokePub ||
	// basePub) (+ singleTweak when present) as the additive scalar.
	revokeTweakBytes := input.SingleTweakBytes(
		basePub, doubleTweak.PubKey(),
	)
	var revokeMulScalar btcec.ModNScalar
	revokeMulScalar.SetByteSlice(revokeTweakBytes)

	commitTweakBytes := input.SingleTweakBytes(
		doubleTweak.PubKey(), basePub,
	)
	var commitAddScalar btcec.ModNScalar
	commitAddScalar.SetByteSlice(commitTweakBytes)
	commitAddScalar.Mul(&doubleTweak.Key)

	if singleTweak != nil {
		commitAddScalar.Add(&singleScalar)
	}

	return base.NewMulAddTweak(
		revokeMulScalar.Bytes(), commitAddScalar.Bytes(),
	)
}

// SignOutputRaw generates a signature for the passed transaction according to
// the data within the passed SignDescriptor.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SignOutputRaw(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (input.Signature, error) {

	ctx := context.Background()
	witnessScript := signDesc.WitnessScript

	path, basePub, err := b.resolveSigningKey(
		ctx, &signDesc.KeyDesc, signDesc.DoubleTweak != nil,
	)
	if err != nil {
		return nil, err
	}

	tweak, err := buildKeyTweak(
		basePub, signDesc.SingleTweak, signDesc.DoubleTweak,
	)
	if err != nil {
		return nil, err
	}

	// In case of a taproot output any signature is always a Schnorr
	// signature, based on the new tapscript sighash algorithm.
	if txscript.IsPayToTaproot(signDesc.Output.PkScript) {
		// Prefer PrevOutputFetcher over a caller-supplied SigHashes
		// cache because callers may pass a v0-only cache that omits
		// Taproot sighash fields.
		sigHashes := signDesc.SigHashes
		if signDesc.PrevOutputFetcher != nil {
			sigHashes = txscript.NewTxSigHashes(
				tx, signDesc.PrevOutputFetcher,
			)
		}

		// Are we spending a script path or the key path? The API is
		// slightly different, so we need to account for that to get
		// the raw signature.
		var details base.TaprootSpendDetails
		switch signDesc.SignMethod {
		case input.TaprootKeySpendBIP0086SignMethod:
			details = base.TaprootSpendDetails{
				SpendPath: base.KeyPathSpend,
			}

		case input.TaprootKeySpendSignMethod:
			details = base.TaprootSpendDetails{
				SpendPath: base.KeyPathSpend,
				Tweak:     signDesc.TapTweak,
			}

		case input.TaprootScriptSpendSignMethod:
			details = base.TaprootSpendDetails{
				SpendPath:     base.ScriptPathSpend,
				WitnessScript: witnessScript,
			}

		default:
			return nil, fmt.Errorf("unknown sign method: %v",
				signDesc.SignMethod)
		}

		rawSig, err := b.wallet.ComputeRawSig(ctx, &base.RawSigParams{
			Tx:         tx,
			InputIndex: signDesc.InputIndex,
			Output:     signDesc.Output,
			SigHashes:  sigHashes,
			HashType:   signDesc.HashType,
			Path:       path,
			Tweak:      tweak,
			Details:    details,
		})
		if err != nil {
			return nil, err
		}

		// The signature returned above might have a sighash flag
		// attached if a non-default type was used. We'll slice this
		// off if it exists to ensure we can properly parse the raw
		// signature.
		sig, err := schnorr.ParseSignature(
			rawSig[:schnorr.SignatureSize],
		)
		if err != nil {
			return nil, err
		}

		return sig, nil
	}

	rawSig, err := b.wallet.ComputeRawSig(ctx, &base.RawSigParams{
		Tx:         tx,
		InputIndex: signDesc.InputIndex,
		Output:     signDesc.Output,
		SigHashes:  signDesc.SigHashes,
		HashType:   signDesc.HashType,
		Path:       path,
		Tweak:      tweak,
		Details: base.SegwitV0SpendDetails{
			WitnessScript: witnessScript,
		},
	})
	if err != nil {
		return nil, err
	}

	return ecdsa.ParseDERSignature(rawSig)
}

// taprootComputeSigHashes resolves the sighash cache for a tweaked Taproot
// input-script spend, preferring PrevOutputFetcher when supplied so a v0-only
// cache is rebuilt cleanly, and only using a single-output canned fetcher for
// single-input txns.
func taprootComputeSigHashes(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (*txscript.TxSigHashes, error) {

	switch {
	case signDesc.PrevOutputFetcher != nil:
		return txscript.NewTxSigHashes(
			tx, signDesc.PrevOutputFetcher,
		), nil

	case signDesc.SigHashes != nil:
		return signDesc.SigHashes, nil

	case len(tx.TxIn) == 1:
		return txscript.NewTxSigHashes(
			tx, txscript.NewCannedPrevOutputFetcher(
				signDesc.Output.PkScript,
				signDesc.Output.Value,
			),
		), nil

	default:
		return nil, errors.New("multi-input taproot spend requires " +
			"prev output fetcher or sig hashes")
	}
}

// ComputeInputScript generates a complete InputScript for the passed
// transaction with the signature as defined within the passed SignDescriptor.
// This method is capable of generating the proper input script for both
// regular p2wkh output and p2wkh outputs nested within a regular p2sh output.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ComputeInputScript(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (*input.Script, error) {

	ctx := context.Background()

	// Untweaked single-key spends can use ComputeUnlockingScript directly.
	if signDesc.SingleTweak == nil && signDesc.DoubleTweak == nil {
		script, err := b.wallet.ComputeUnlockingScript(
			ctx, &base.UnlockingScriptParams{
				Tx:         tx,
				InputIndex: signDesc.InputIndex,
				Output:     signDesc.Output,
				SigHashes:  signDesc.SigHashes,
				HashType:   signDesc.HashType,
			},
		)
		if err != nil {
			return nil, err
		}

		return &input.Script{
			Witness:   script.Witness,
			SigScript: script.SigScript,
		}, nil
	}

	// When a tweak is specified, resolve the owned output metadata and sign
	// through ComputeRawSig with KeyTweak so private keys stay in keyVault.
	scriptInfo, err := b.ScriptForOutput(signDesc.Output)
	if err != nil {
		return nil, err
	}
	if scriptInfo.Derivation == nil || scriptInfo.PubKey == nil {
		return nil, errors.New("tweaked input script requires " +
			"derived pubkey address")
	}

	path, err := b.verifiedSpendableBIP32Path(
		ctx, scriptInfo.Derivation, scriptInfo.PubKey,
	)
	if err != nil {
		return nil, err
	}

	tweak, err := buildKeyTweak(
		scriptInfo.PubKey, signDesc.SingleTweak, signDesc.DoubleTweak,
	)
	if err != nil {
		return nil, err
	}
	tweakedPub, err := tweak.PubKey(scriptInfo.PubKey)
	if err != nil {
		return nil, err
	}

	// Resolve the Taproot sighash cache from PrevOutputFetcher first so a
	// caller-supplied v0-only cache cannot produce invalid signatures.
	if txscript.IsPayToTaproot(signDesc.Output.PkScript) {
		sigHashes, err := taprootComputeSigHashes(tx, signDesc)
		if err != nil {
			return nil, err
		}

		rawSig, err := b.wallet.ComputeRawSig(ctx, &base.RawSigParams{
			Tx:         tx,
			InputIndex: signDesc.InputIndex,
			Output:     signDesc.Output,
			SigHashes:  sigHashes,
			HashType:   signDesc.HashType,
			Path:       path,
			Tweak:      tweak,
			Details: base.TaprootSpendDetails{
				SpendPath: base.KeyPathSpend,
			},
		})
		if err != nil {
			return nil, err
		}

		return &input.Script{
			Witness: wire.TxWitness{rawSig},
		}, nil
	}

	sigHashes := signDesc.SigHashes
	if sigHashes == nil {
		sigHashes = txscript.NewTxSigHashes(
			tx, txscript.NewCannedPrevOutputFetcher(
				signDesc.Output.PkScript, signDesc.Output.Value,
			),
		)
	}

	p2pkhAddr, err := address.NewAddressPubKeyHash(
		address.Hash160(tweakedPub.SerializeCompressed()), b.netParams,
	)
	if err != nil {
		return nil, err
	}
	subScript, err := txscript.PayToAddrScript(p2pkhAddr)
	if err != nil {
		return nil, err
	}

	rawSig, err := b.wallet.ComputeRawSig(ctx, &base.RawSigParams{
		Tx:         tx,
		InputIndex: signDesc.InputIndex,
		Output:     signDesc.Output,
		SigHashes:  sigHashes,
		HashType:   signDesc.HashType,
		Path:       path,
		Tweak:      tweak,
		Details: base.SegwitV0SpendDetails{
			WitnessScript: subScript,
		},
	})
	if err != nil {
		return nil, err
	}

	sigWithHashType := make([]byte, len(rawSig)+1)
	copy(sigWithHashType, rawSig)
	sigWithHashType[len(rawSig)] = byte(signDesc.HashType)

	return &input.Script{
		Witness: wire.TxWitness{
			sigWithHashType, tweakedPub.SerializeCompressed(),
		},
		SigScript: scriptInfo.SigScript,
	}, nil
}

// A compile time check to ensure that BtcWallet implements the Signer
// interface.
var _ input.Signer = (*BtcWallet)(nil)

// SignMessage attempts to sign a target message with the private key that
// corresponds to the passed key locator. If the target private key is unable to
// be found, then an error will be returned. The actual digest signed is the
// double SHA-256 of the passed message.
//
// NOTE: This is a part of the MessageSigner interface.
func (b *BtcWallet) SignMessage(keyLoc keychain.KeyLocator,
	msg []byte, doubleHash bool) (*ecdsa.Signature, error) {

	ctx := context.Background()
	path := keychain.LightningBIP32Path(b.chainKeyScope, keyLoc)

	var msgDigest []byte
	if doubleHash {
		msgDigest = chainhash.DoubleHashB(msg)
	} else {
		msgDigest = chainhash.HashB(msg)
	}

	sig, err := b.wallet.SignDigest(ctx, path, &base.SignDigestIntent{
		Digest:  msgDigest,
		SigType: base.SigTypeECDSA,
	})
	if err != nil {
		return nil, err
	}

	ecdsaSig, ok := sig.(base.ECDSASignature)
	if !ok {
		return nil, fmt.Errorf("unexpected signature type %T", sig)
	}

	return ecdsaSig.Signature, nil
}

// SignCompactWithAddr signs a 32-byte message digest using Bitcoin's
// recoverable ECDSA signature format for a wallet-owned address. Callers must
// supply a valid concrete address.Address and an exact 32-byte digest; as an
// exported btcwallet API taking an unconstrained []byte slice, this method
// rejects a nil address interface before wallet lookup and rejects non-32-byte
// digests rather than relying on walletrpc callers.
func (b *BtcWallet) SignCompactWithAddr(addr address.Address,
	digest []byte) ([]byte, error) {

	// Validate inputs at the exported package boundary: reject a nil
	// address interface before calling into the wallet, and require an
	// exact 32-byte digest so signing cannot silently truncate or pad a
	// wrong-length input into a signature over a different digest.
	if addr == nil {
		return nil, errors.New("address cannot be nil")
	}
	if len(digest) != chainhash.HashSize {
		return nil, fmt.Errorf("invalid digest length %d, expected %d",
			len(digest), chainhash.HashSize)
	}

	ctx := context.Background()

	addrInfo, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        addr,
		SkipBalance: true,
	})
	if err != nil {
		return nil, fmt.Errorf("address could not be found in the "+
			"wallet database: %w", err)
	}
	if addrInfo.PubKey == nil {
		return nil, errors.New("private key to address is unknown")
	}

	if addrInfo.Derivation != nil {
		path, err := b.verifiedSpendableBIP32Path(
			ctx, addrInfo.Derivation, addrInfo.PubKey,
		)
		if err != nil {
			return nil, fmt.Errorf("no private key could be "+
				"fetched from wallet database: %w", err)
		}

		sig, err := b.wallet.SignDigest(
			ctx, path, &base.SignDigestIntent{
				Digest:     digest,
				SigType:    base.SigTypeECDSA,
				CompactSig: true,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("no private key could be "+
				"fetched from wallet database: %w", err)
		}

		compactSig, ok := sig.(base.CompactSignature)
		if !ok {
			return nil, fmt.Errorf("unexpected compact signature "+
				"type %T", sig)
		}

		return []byte(compactSig), nil
	}

	privKey, err := b.wallet.GetPrivKeyForAddress(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("no private key could be "+
			"fetched from wallet database: %w", err)
	}

	return ecdsa.SignCompact(privKey, digest, addrInfo.Compressed), nil
}

// Compile-time check to ensure that BtcWallet implements MessageSigner.
var _ lnwallet.MessageSigner = (*BtcWallet)(nil)
