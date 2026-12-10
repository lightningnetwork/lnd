package lnwallet

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// DefaultShrincsTreeDepth is the default depth of the stateful tree of a
// SHRINCS funding key. A key of depth 16 makes 65536 stateful signatures of
// 790 bytes, one for every commitment the remote party gets. Once they are
// used up, the key only makes stateless signatures, which are too large for
// a commitment: the channel can't be updated anymore and must be closed.
const DefaultShrincsTreeDepth = 16

// shrincsKeyBinder is implemented by the funding intents that can make a
// funding output for SHRINCS funding keys.
type shrincsKeyBinder interface {
	BindShrincsKeys(localKey, remoteKey input.ShrincsPubKey)
}

// shrincsSigner returns the signer of SHRINCS funding keys.
func shrincsSigner(signer input.Signer) (input.ShrincsSigner, error) {
	s, ok := signer.(input.ShrincsSigner)
	if !ok {
		return nil, input.ErrNoShrincsSigner
	}

	return s, nil
}

// shrincsTreeDepth returns the depth of the stateful tree of new SHRINCS
// funding keys.
func (l *LightningWallet) shrincsTreeDepth() uint8 {
	if l.Cfg.ShrincsTreeDepth != 0 {
		return l.Cfg.ShrincsTreeDepth
	}

	return DefaultShrincsTreeDepth
}

// OwnAddrType returns the type of the addresses that the wallet pays its own
// funds to, wherever lnd picks the address: the sweeps of channel outputs and
// the change of funding transactions.
func (l *LightningWallet) OwnAddrType() AddressType {
	if l.Cfg.ShrincsWalletAddrs {
		return ShrincsMerkleRoot
	}

	return TaprootPubkey
}

// shrincsSpareKeys are the SHRINCS keys of a channel that was never funded:
// the keys of a reservation that was cancelled before either key signed.
type shrincsSpareKeys struct {
	fundingKeyLoc keychain.KeyLocator
	fundingKey    input.ShrincsPubKey
	treeDepth     uint8

	commitKeyLoc keychain.KeyLocator
	commitKey    input.ShrincsPubKey
}

// takeSpareShrincsKeys returns the keys of a cancelled reservation whose
// funding key has a tree of the given depth, if there are any.
func (l *LightningWallet) takeSpareShrincsKeys(
	treeDepth uint8) (shrincsSpareKeys, bool) {

	l.shrincsSpareMtx.Lock()
	defer l.shrincsSpareMtx.Unlock()

	for i, spare := range l.shrincsSpare {
		if spare.treeDepth != treeDepth {
			continue
		}
		l.shrincsSpare = append(
			l.shrincsSpare[:i], l.shrincsSpare[i+1:]...,
		)

		return spare, true
	}

	return shrincsSpareKeys{}, false
}

// releaseShrincsKeys keeps the SHRINCS keys of a reservation that is
// cancelled for the next reservation, if none of them has signed anything.
// Building the trees of the keys of a channel is the expensive part of
// answering a request to open one, and a peer can have it done for nothing
// by not going on with the funding flow. Keys that were never used are as
// good as new, so the next request doesn't build them again.
//
// The lock of the reservation must be held.
func (l *LightningWallet) releaseShrincsKeys(res *ChannelReservation) {
	shrincsFunding := res.partialState.ShrincsFunding
	if shrincsFunding == nil || res.shrincsKeysUsed {
		return
	}

	// The reservation is gone, but nothing can sign with its keys behind
	// our back anymore from here on.
	res.shrincsKeysUsed = true

	l.shrincsSpareMtx.Lock()
	defer l.shrincsSpareMtx.Unlock()

	l.shrincsSpare = append(l.shrincsSpare, shrincsSpareKeys{
		fundingKeyLoc: shrincsFunding.LocalKeyLoc,
		fundingKey:    shrincsFunding.LocalKey,
		treeDepth:     shrincsFunding.TreeDepth,
		commitKeyLoc:  shrincsFunding.LocalCommitKeyLoc,
		commitKey:     shrincsFunding.LocalCommitKey,
	})
}

// newShrincsKeys returns the SHRINCS keys of a new channel: the keys of a
// reservation that was cancelled before they signed, or keys that are
// derived from the next wallet keys. Every channel gets keys of its own, so
// that the state counter of a key belongs to one channel.
func (l *LightningWallet) newShrincsKeys(
	treeDepth uint8) (shrincsSpareKeys, error) {

	if spare, ok := l.takeSpareShrincsKeys(treeDepth); ok {
		return spare, nil
	}

	signer, err := shrincsSigner(l.Cfg.Signer)
	if err != nil {
		return shrincsSpareKeys{}, err
	}

	keys := shrincsSpareKeys{treeDepth: treeDepth}
	keys.fundingKeyLoc, err = signer.NextShrincsKey(
		keychain.KeyFamilyShrincsFunding,
	)
	if err != nil {
		return shrincsSpareKeys{}, err
	}
	keys.commitKeyLoc, err = signer.NextShrincsKey(
		keychain.KeyFamilyShrincsCommit,
	)
	if err != nil {
		return shrincsSpareKeys{}, err
	}

	keys.fundingKey, err = signer.ShrincsPubKey(
		keys.fundingKeyLoc, treeDepth,
	)
	if err != nil {
		return shrincsSpareKeys{}, err
	}
	keys.commitKey, err = signer.ShrincsPubKey(
		keys.commitKeyLoc, input.ShrincsCommitTreeDepth,
	)
	if err != nil {
		return shrincsSpareKeys{}, err
	}

	return keys, nil
}

// initShrincsFunding gives a new channel its SHRINCS keys, and adds them to
// our contribution, together with the revocation hash of our first
// commitment.
func (l *LightningWallet) initShrincsFunding(res *ChannelReservation,
	firstCommitSecret []byte) error {

	keys, err := l.newShrincsKeys(l.shrincsTreeDepth())
	if err != nil {
		return err
	}

	res.partialState.ShrincsFunding = &chanstate.ShrincsFunding{
		LocalKeyLoc:       keys.fundingKeyLoc,
		LocalKey:          keys.fundingKey,
		TreeDepth:         keys.treeDepth,
		LocalCommitKeyLoc: keys.commitKeyLoc,
		LocalCommitKey:    keys.commitKey,
	}

	revHash := input.ShrincsRevocationHash(firstCommitSecret)
	res.ourContribution.ShrincsFundingKey = &keys.fundingKey
	res.ourContribution.ShrincsCommitKey = &keys.commitKey
	res.ourContribution.FirstRevocationHash = &revHash

	return nil
}

// bindShrincsFunding records the SHRINCS keys of the remote party and the
// revocation hash of its first commitment once its contribution is known.
// The funding keys of both parties give the funding output, so the funding
// intent learns them as well.
func (l *LightningWallet) bindShrincsFunding(res *ChannelReservation) error {
	chanState := res.partialState
	if !chanState.ChanType.HasShrincsFunding() {
		return nil
	}

	their := res.theirContribution
	switch {
	case their.ShrincsFundingKey == nil:
		return fmt.Errorf("remote party sent no shrincs funding key")

	case their.ShrincsCommitKey == nil:
		return fmt.Errorf("remote party sent no shrincs commitment " +
			"key")

	case their.FirstRevocationHash == nil:
		return fmt.Errorf("remote party sent no revocation hash for " +
			"its first commitment")

	case chanState.ShrincsFunding == nil:
		return fmt.Errorf("no local shrincs funding key")
	}
	shrincsFunding := chanState.ShrincsFunding

	// Both parties must have a funding key of their own: the funding
	// leaf needs two different keys.
	_, err := input.ShrincsFundingLeaf(
		shrincsFunding.LocalKey, *their.ShrincsFundingKey,
	)
	if err != nil {
		return err
	}

	// A party that uses our commitment key as its own could not be told
	// apart from us on chain. Nothing good comes from that.
	if *their.ShrincsCommitKey == shrincsFunding.LocalCommitKey {
		return fmt.Errorf("shrincs commitment keys must differ")
	}

	shrincsFunding.RemoteKey = *their.ShrincsFundingKey
	shrincsFunding.RemoteCommitKey = *their.ShrincsCommitKey
	shrincsFunding.RemoteRevHash = *their.FirstRevocationHash

	binder, ok := res.fundingIntent.(shrincsKeyBinder)
	if !ok {
		return fmt.Errorf("funding intent %T can't make a funding "+
			"output for shrincs keys", res.fundingIntent)
	}
	binder.BindShrincsKeys(
		shrincsFunding.LocalKey, shrincsFunding.RemoteKey,
	)

	return nil
}

// firstShrincsCommitKeys returns the option that gives the first commitment
// transactions of a channel with SHRINCS funding keys their SHRINCS keys and
// revocation hashes. For any other channel the option does nothing.
func (l *LightningWallet) firstShrincsCommitKeys(
	res *ChannelReservation) CreateCommitOpt {

	shrincsFunding := res.partialState.ShrincsFunding
	if !res.partialState.ChanType.HasShrincsFunding() ||
		shrincsFunding == nil ||
		res.ourContribution.FirstRevocationHash == nil {

		return func(*createCommitOpts) {}
	}

	// bindShrincsFunding has checked the contribution of the remote
	// party, so the keys can't fail.
	localKeys, _ := NewShrincsCommitKeys(
		shrincsFunding, lntypes.Local,
		*res.ourContribution.FirstRevocationHash,
	)
	remoteKeys, _ := NewShrincsCommitKeys(
		shrincsFunding, lntypes.Remote, shrincsFunding.RemoteRevHash,
	)

	return WithShrincsCommitKeys(localKeys, remoteKeys)
}

// shrincsFundingOutput returns the funding output of a channel with SHRINCS
// funding keys.
func shrincsFundingOutput(shrincsFunding *chanstate.ShrincsFunding,
	capacity btcutil.Amount) (*wire.TxOut, error) {

	if shrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	_, fundingOutput, err := input.GenShrincsFundingScript(
		shrincsFunding.LocalKey, shrincsFunding.RemoteKey,
		int64(capacity),
	)

	return fundingOutput, err
}

// signShrincsCommit signs the first commitment transaction of the remote
// party with our SHRINCS funding key. The channel is not in the database yet,
// so the signature takes the first state counter of the key from the channel
// state in memory, which is stored with the channel.
func (l *LightningWallet) signShrincsCommit(res *ChannelReservation,
	commitTx *wire.MsgTx, fundingOutput *wire.TxOut) (input.Signature,
	error) {

	signer, err := shrincsSigner(l.Cfg.Signer)
	if err != nil {
		return nil, err
	}

	shrincsFunding := res.partialState.ShrincsFunding
	if shrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	// From here on the keys of the reservation are no longer new. This
	// is set before the signature exists, so that a reservation can't be
	// cancelled into handing out a key that has signed.
	res.shrincsKeysUsed = true

	counter := shrincsFunding.NextCounter
	sig, err := signShrincsFunding(
		signer, shrincsFunding, counter, commitTx, fundingOutput,
	)
	if err != nil {
		return nil, err
	}
	shrincsFunding.NextCounter = counter + 1

	return sig, nil
}

// verifyShrincsCommit verifies the SHRINCS signature of the remote party for
// our first commitment transaction.
func (l *LightningWallet) verifyShrincsCommit(res *ChannelReservation,
	commitSig input.Signature, commitTx *wire.MsgTx) error {

	chanState := res.partialState
	fundingOutput, err := shrincsFundingOutput(
		chanState.ShrincsFunding, chanState.Capacity,
	)
	if err != nil {
		return err
	}

	err = verifyShrincsFunding(
		chanState.ShrincsFunding, commitTx, fundingOutput,
		commitSig.Serialize(), true,
	)
	if err != nil {
		return fmt.Errorf("counterparty's commitment signature is "+
			"invalid: %w", err)
	}

	return nil
}

// signShrincsFunding signs a transaction that spends the funding output of a
// channel with our SHRINCS funding key and the given state counter.
//
// A counter must never sign two different transactions. The caller must make
// sure that the counter is spent on disk before it releases the signature.
func signShrincsFunding(signer input.ShrincsSigner,
	shrincsFunding *chanstate.ShrincsFunding, counter uint64,
	tx *wire.MsgTx, fundingOutput *wire.TxOut) (input.ShrincsSignature,
	error) {

	leaf, err := input.ShrincsFundingLeaf(
		shrincsFunding.LocalKey, shrincsFunding.RemoteKey,
	)
	if err != nil {
		return nil, err
	}

	return input.SignShrincsFunding(
		signer, shrincsFunding.LocalKeyLoc, shrincsFunding.TreeDepth,
		counter, tx, fundingOutput, leaf,
	)
}

// verifyShrincsFunding verifies the SHRINCS signature of the remote party for
// a transaction that spends the funding output of a channel. The signature
// for a commitment transaction must also be one its fee pays for.
func verifyShrincsFunding(shrincsFunding *chanstate.ShrincsFunding,
	tx *wire.MsgTx, fundingOutput *wire.TxOut, sig []byte,
	commitment bool) error {

	if shrincsFunding == nil {
		return chanstate.ErrNoShrincsFunding
	}

	leaf, err := input.ShrincsFundingLeaf(
		shrincsFunding.LocalKey, shrincsFunding.RemoteKey,
	)
	if err != nil {
		return err
	}

	// The fee of a commitment pays for stateful signatures. A larger
	// signature would lower the fee rate of the commitment.
	if commitment {
		if err := input.CheckShrincsCommitSigSize(sig); err != nil {
			return err
		}
	}

	return input.VerifyShrincsFundingSig(
		tx, fundingOutput, leaf, shrincsFunding.RemoteKey, sig,
	)
}

// ShrincsCloseMargin is the part of the default reserve of stateful signatures
// of a SHRINCS funding key that is not there for HTLCs: it covers fee updates
// and the signatures of the closing negotiation.
const ShrincsCloseMargin = 64

// ShrincsCloseReserve returns the number of stateful signatures of a SHRINCS
// funding key that are held back for the end of a channel. Once no more than
// the reserve are left, the channel should stop taking new HTLCs and close
// cooperatively, while the reserve pays for what is still needed until then:
// the commitments that remove the HTLCs that are in flight, fee updates and
// the closing transaction.
//
// A configured reserve is used as it is. The default is one signature for
// every HTLC that a commitment can hold, as removing an HTLC takes at most
// one signature of each party, and the margin. Neither is ever more than half
// of the signatures of the key, so that a small key still gets to sign.
func ShrincsCloseReserve(capacity uint64, maxHtlcs uint64,
	configured uint64) uint64 {

	reserve := configured
	if reserve == 0 {
		reserve = maxHtlcs + ShrincsCloseMargin
	}

	return min(reserve, capacity/2)
}

// ShrincsKeyReserve returns the number of stateful signatures that the local
// SHRINCS funding key of the channel has left, and the reserve that is held
// back for closing the channel. A configured reserve of zero selects the
// default. It returns false for a channel without SHRINCS funding keys.
func (lc *LightningChannel) ShrincsKeyReserve(
	configured uint64) (uint64, uint64, bool) {

	left, ok := lc.channelState.ShrincsSignaturesLeft()
	if !ok {
		return 0, 0, false
	}

	// A funding key that became a recovered key has no stateful
	// signature left to give, whatever its counter says.
	if state, _ := lc.ShrincsFundingKeyState(); !state.Stateful() {
		left = 0
	}

	maxHtlcs := uint64(lc.channelState.LocalChanCfg.MaxAcceptedHtlcs) +
		uint64(lc.channelState.RemoteChanCfg.MaxAcceptedHtlcs)
	reserve := ShrincsCloseReserve(
		lc.channelState.ShrincsFunding.Capacity(), maxHtlcs,
		configured,
	)

	return left, reserve, true
}

// ShrincsFundingKeyState returns the state of the local SHRINCS funding key
// of the channel, which tells whether its next signature is a stateful one.
// It returns false for a channel without SHRINCS funding keys.
func (lc *LightningChannel) ShrincsFundingKeyState() (input.ShrincsKeyState,
	bool) {

	left, ok := lc.channelState.ShrincsSignaturesLeft()
	if !ok {
		return 0, false
	}
	shrincsFunding := lc.channelState.ShrincsFunding

	// A signer that can't tell says the key is its own.
	signer, err := shrincsSigner(lc.Signer)
	if err == nil {
		recovered, err := signer.ShrincsKeyRecovered(
			shrincsFunding.LocalKeyLoc,
		)
		if err == nil && recovered {
			return input.ShrincsKeyRecovered, true
		}
	}

	capacity := shrincsFunding.Capacity()

	return input.ShrincsCounterState(capacity-left, capacity), true
}

// ErrShrincsKeyExhausted is returned when the SHRINCS funding key of a
// channel has no stateful signatures left for a commitment of the remote
// party.
var ErrShrincsKeyExhausted = fmt.Errorf("shrincs funding key exhausted")

// signShrincsFunding signs a transaction that spends the funding output of
// the channel with our SHRINCS funding key. The signature gets a state
// counter that is spent on disk first, so it can be released right away.
//
// Once the stateful tree of our key is used up, the signer falls back to
// stateless signatures. Those are too large for a commitment of the remote
// party, which makes this fail unless stateless signatures are allowed: for
// a transaction whose fee doesn't depend on the size of the signature.
func (lc *LightningChannel) signShrincsFunding(tx *wire.MsgTx,
	allowStateless bool) (input.ShrincsSignature, error) {

	signer, err := shrincsSigner(lc.Signer)
	if err != nil {
		return nil, err
	}

	shrincsFunding := lc.channelState.ShrincsFunding
	if shrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	counter, err := lc.channelState.ReserveShrincsCounter()
	if err != nil {
		return nil, fmt.Errorf("unable to reserve shrincs counter: %w",
			err)
	}

	sig, err := signShrincsFunding(
		signer, shrincsFunding, counter, tx, lc.signDesc.Output,
	)
	if err != nil {
		return nil, err
	}

	if !allowStateless {
		err := input.CheckShrincsCommitSigSize(sig)
		if err != nil {
			return nil, fmt.Errorf("%w: the %d stateful "+
				"signatures of the shrincs funding key are "+
				"used up, close the channel",
				ErrShrincsKeyExhausted,
				uint64(1)<<shrincsFunding.TreeDepth)
		}
	}

	return sig, nil
}

// verifyShrincsFunding verifies the SHRINCS signature of the remote party for
// a transaction that spends the funding output of the channel.
func (lc *LightningChannel) verifyShrincsFunding(tx *wire.MsgTx, sig []byte,
	commitment bool) error {

	return verifyShrincsFunding(
		lc.channelState.ShrincsFunding, tx, lc.signDesc.Output, sig,
		commitment,
	)
}

// shrincsFundingWitness returns the witness that spends the funding output of
// the channel with a SHRINCS signature of each party.
func (lc *LightningChannel) shrincsFundingWitness(ourSig,
	theirSig []byte) (wire.TxWitness, error) {

	shrincsFunding := lc.channelState.ShrincsFunding
	if shrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	return input.ShrincsFundingWitness(
		shrincsFunding.LocalKey, ourSig, shrincsFunding.RemoteKey,
		theirSig,
	)
}

// getShrincsSignedCommitTx returns the local commitment transaction of a
// channel with SHRINCS funding keys, with its witness: our SHRINCS signature,
// and the one the remote party sent with the commitment.
//
// Every call signs with another state counter of our SHRINCS key. Our own
// signature can be a stateless one: we pay for its size ourselves.
func (lc *LightningChannel) getShrincsSignedCommitTx() (*wire.MsgTx, error) {
	localCommit := lc.channelState.LocalCommitment
	if len(localCommit.CommitSig) == 0 {
		return nil, fmt.Errorf("no shrincs signature of the remote " +
			"party for the local commitment")
	}

	commitTx := localCommit.CommitTx.Copy()
	ourSig, err := lc.signShrincsFunding(commitTx, true)
	if err != nil {
		return nil, err
	}

	witness, err := lc.shrincsFundingWitness(ourSig, localCommit.CommitSig)
	if err != nil {
		return nil, err
	}
	commitTx.TxIn[0].Witness = witness

	return commitTx, nil
}

// ErrNoShrincsRevHash is returned when the remote party of a channel with
// SHRINCS funding keys didn't send the revocation hash of a commitment.
var ErrNoShrincsRevHash = fmt.Errorf("no revocation hash for the commitment " +
	"of the remote party")

// ErrShrincsRevHashMismatch is returned when the per commitment secret that
// the remote party reveals isn't the one behind the revocation hash of the
// commitment it revokes.
var ErrShrincsRevHashMismatch = fmt.Errorf("revocation hash mismatch")

// remoteNextShrincsCommitKeys returns what the outputs of the next commitment
// of the remote party commit to: its revocation hash came with its
// commitment point.
func (lc *LightningChannel) remoteNextShrincsCommitKeys() (*ShrincsCommitKeys,
	error) {

	shrincsFunding := lc.channelState.ShrincsFunding
	if shrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	revHash, err := shrincsFunding.RemoteNextRevHash.UnwrapOrErr(
		ErrNoShrincsRevHash,
	)
	if err != nil {
		return nil, err
	}

	return NewShrincsCommitKeys(shrincsFunding, lntypes.Remote, revHash)
}

// verifyShrincsRevocation checks a revocation of the remote party of a
// channel with SHRINCS funding keys: the secret it reveals must be the one
// behind the revocation hash of the commitment it revokes, and the message
// must carry the revocation hash that goes with its next commitment point.
// It returns that hash. For any other channel it returns nil.
func (lc *LightningChannel) verifyShrincsRevocation(
	revMsg *lnwire.RevokeAndAck) (*[32]byte, error) {

	if !lc.channelState.ChanType.HasShrincsFunding() {
		return nil, nil
	}

	shrincsFunding := lc.channelState.ShrincsFunding
	if shrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	revHash := input.ShrincsRevocationHash(revMsg.Revocation[:])
	if revHash != shrincsFunding.RemoteRevHash {
		return nil, ErrShrincsRevHashMismatch
	}

	// The hash of the commitment that becomes the current one must be
	// known, and the message must bring the one after it.
	if shrincsFunding.RemoteNextRevHash.IsNone() {
		return nil, ErrNoShrincsRevHash
	}
	nextRevHash := lnwire.ShrincsRevHash(revMsg.ShrincsRevocationHash)
	if nextRevHash == nil {
		return nil, ErrNoShrincsRevHash
	}

	return nextRevHash, nil
}

// advanceShrincsRevHashes moves the revocation hashes of the remote party
// along with its revocation points: the hash of its next commitment becomes
// the one of its current commitment, and the passed hash the one of its next
// commitment. It does nothing for a channel without SHRINCS funding keys.
func (lc *LightningChannel) advanceShrincsRevHashes(nextRevHash *[32]byte) {
	shrincsFunding := lc.channelState.ShrincsFunding
	if nextRevHash == nil || shrincsFunding == nil {
		return
	}

	shrincsFunding.RemoteRevHash = shrincsFunding.RemoteNextRevHash.
		UnwrapOr(shrincsFunding.RemoteRevHash)
	shrincsFunding.RemoteNextRevHash = fn.Some(*nextRevHash)
}

// shrincsCommitSignDesc returns the sign descriptor that spends a commitment
// output through one of its paths with our SHRINCS commitment key, if the
// script of the output is the one of a channel with SHRINCS funding keys. For
// the script of any other channel it returns nil.
func shrincsCommitSignDesc(chanState *chanstate.OpenChannel,
	script input.ScriptDescriptor, path input.ScriptPath,
	value int64) (*input.SignDescriptor, error) {

	merkleRootScript, ok := script.(input.MerkleRootDescriptor)
	if !ok {
		return nil, nil
	}
	if chanState.ShrincsFunding == nil {
		return nil, chanstate.ErrNoShrincsFunding
	}

	return input.ShrincsCommitSignDesc(
		merkleRootScript, path,
		chanState.ShrincsFunding.LocalCommitKeyLoc, value,
	)
}
