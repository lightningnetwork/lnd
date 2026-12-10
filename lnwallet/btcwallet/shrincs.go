package btcwallet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
)

var (
	// shrincsStateBucket is the top level bucket of the wallet database
	// that holds the epoch of the SHRINCS keys of the wallet, and the
	// number of the next key of every key family.
	shrincsStateBucket = []byte("lnd-shrincs-state")

	// shrincsEpochKey is the key of the epoch in the state bucket. The
	// wallet has it once it knows which keys the wallets of its seed
	// before it handed out.
	shrincsEpochKey = []byte("epoch")

	// shrincsTreeBucket is the top level bucket of the wallet database
	// that holds the tops of the stateful trees of the SHRINCS keys of
	// the wallet. They are public tree nodes.
	shrincsTreeBucket = []byte("lnd-shrincs-trees")
)

const (
	// shrincsEpochProbe is the number of P2MR addresses at the start of
	// an epoch that the wallet looks for on chain to tell whether a
	// wallet of its seed used the epoch.
	shrincsEpochProbe = 20

	// shrincsKeyWait is how long a request for a new SHRINCS key waits
	// for the wallet to find out which keys the earlier wallets of its
	// seed handed out, before it fails.
	shrincsKeyWait = 10 * time.Second

	// shrincsKeyPoll is how often such a request looks again.
	shrincsKeyPoll = 20 * time.Millisecond

	// shrincsEpochLookahead is the number of epochs after the current day
	// and after the last used epoch that the wallet looks at. A wallet
	// that was created on the day of an earlier one starts in the epoch
	// after it, so epochs can run ahead of the calendar.
	shrincsEpochLookahead = 3
)

// shrincsDBKey returns the key of a SHRINCS key in the buckets of the wallet
// database.
func shrincsDBKey(keyLoc keychain.KeyLocator, treeDepth uint8) []byte {
	var key [9]byte
	binary.BigEndian.PutUint32(key[0:4], uint32(keyLoc.Family))
	binary.BigEndian.PutUint32(key[4:8], keyLoc.Index)
	key[8] = treeDepth

	return key[:]
}

// shrincsTreeStore keeps the tops of the trees of the SHRINCS keys of a
// wallet in its database.
type shrincsTreeStore struct {
	db walletdb.DB
}

// FetchShrincsTree returns what was stored for a key, or nil.
//
// NOTE: This is part of the input.ShrincsTreeStore interface.
func (s *shrincsTreeStore) FetchShrincsTree(keyLoc keychain.KeyLocator,
	treeDepth uint8) ([]byte, error) {

	var tree []byte
	err := walletdb.View(s.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(shrincsTreeBucket)
		if bucket == nil {
			return nil
		}

		stored := bucket.Get(shrincsDBKey(keyLoc, treeDepth))
		if stored != nil {
			tree = append([]byte{}, stored...)
		}

		return nil
	})

	return tree, err
}

// StoreShrincsTree stores the tree of a key.
//
// NOTE: This is part of the input.ShrincsTreeStore interface.
func (s *shrincsTreeStore) StoreShrincsTree(keyLoc keychain.KeyLocator,
	treeDepth uint8, tree []byte) error {

	return walletdb.Update(s.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(shrincsTreeBucket)
		if err != nil {
			return err
		}

		return bucket.Put(shrincsDBKey(keyLoc, treeDepth), tree)
	})
}

// shrincsKeys is the state of the SHRINCS keys of a wallet that lives in
// memory.
type shrincsKeys struct {
	mu sync.Mutex

	// epoch is the epoch of the wallet, once it is known.
	epoch    uint32
	hasEpoch bool

	// scanning is set while the wallet looks for the keys of earlier
	// wallets of its seed.
	scanning bool
}

// shrincsEpoch returns the epoch of the wallet. It returns false as long as
// the wallet doesn't know which keys the wallets of its seed before it handed
// out: no key of the wallet can be told from a recovered one until then.
func (b *BtcWallet) shrincsEpoch() (uint32, bool, error) {
	b.shrincs.mu.Lock()
	defer b.shrincs.mu.Unlock()

	if b.shrincs.hasEpoch {
		return b.shrincs.epoch, true, nil
	}

	err := walletdb.View(b.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(shrincsStateBucket)
		if bucket == nil {
			return nil
		}

		if stored := bucket.Get(shrincsEpochKey); len(stored) == 4 {
			b.shrincs.epoch = binary.BigEndian.Uint32(stored)
			b.shrincs.hasEpoch = true
		}

		return nil
	})

	return b.shrincs.epoch, b.shrincs.hasEpoch, err
}

// raiseShrincsEpoch moves the wallet to the given epoch, unless it is in a
// later one already. The keys that the wallet handed out before become
// recovered keys, which only sign statelessly.
func (b *BtcWallet) raiseShrincsEpoch(epoch uint32) error {
	if epoch > input.MaxShrincsEpoch {
		return fmt.Errorf("shrincs key epoch %d is past the last "+
			"one", epoch)
	}

	b.shrincs.mu.Lock()
	defer b.shrincs.mu.Unlock()

	err := walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(shrincsStateBucket)
		if err != nil {
			return err
		}

		if stored := bucket.Get(shrincsEpochKey); len(stored) == 4 {
			epoch = max(epoch, binary.BigEndian.Uint32(stored))
		}

		var value [4]byte
		binary.BigEndian.PutUint32(value[:], epoch)

		return bucket.Put(shrincsEpochKey, value[:])
	})
	if err != nil {
		return err
	}

	b.shrincs.epoch = epoch
	b.shrincs.hasEpoch = true

	return nil
}

// RaiseShrincsEpoch makes sure that the wallet hands out no SHRINCS key of
// the given epoch or of an epoch before it anymore. It is for keys that come
// to the wallet from outside, such as the keys of a channel backup: they
// were handed out by a wallet of the same seed, so they must stay different
// from every key this wallet makes.
//
// The wallet must know its own epoch first: a wallet that got an epoch from
// here alone would never look for the funds of the wallets before it.
func (b *BtcWallet) RaiseShrincsEpoch(usedEpoch uint32) error {
	_, ok, err := b.waitShrincsEpoch(shrincsKeyWait)
	if err != nil {
		return err
	}
	if !ok {
		return input.ErrShrincsKeysNotReady
	}

	return b.raiseShrincsEpoch(usedEpoch + 1)
}

// NextShrincsKey returns the locator of a wallet key of the given key family
// that no SHRINCS key was derived from yet.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (b *BtcWallet) NextShrincsKey(
	family keychain.KeyFamily) (keychain.KeyLocator, error) {

	epoch, ok, err := b.waitShrincsEpoch(shrincsKeyWait)
	if err != nil {
		return keychain.KeyLocator{}, err
	}
	if !ok {
		return keychain.KeyLocator{}, input.ErrShrincsKeysNotReady
	}

	// The number of the next key of the family is stored with the epoch
	// it belongs to: a new epoch starts with key zero.
	var stateKey [8]byte
	copy(stateKey[:], "next")
	binary.BigEndian.PutUint32(stateKey[4:], uint32(family))

	var number uint32
	err = walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(shrincsStateBucket)
		if err != nil {
			return err
		}

		number = 0
		stored := bucket.Get(stateKey[:])
		if len(stored) == 8 &&
			binary.BigEndian.Uint32(stored) == epoch {

			number = binary.BigEndian.Uint32(stored[4:])
		}
		if number > input.MaxShrincsKeyNumber {
			return fmt.Errorf("no shrincs keys of family %d "+
				"left in epoch %d", family, epoch)
		}

		var value [8]byte
		binary.BigEndian.PutUint32(value[:], epoch)
		binary.BigEndian.PutUint32(value[4:], number+1)

		return bucket.Put(stateKey[:], value[:])
	})
	if err != nil {
		return keychain.KeyLocator{}, err
	}

	return keychain.KeyLocator{
		Family: family,
		Index:  input.ShrincsKeyIndex(epoch, number),
	}, nil
}

// waitShrincsEpoch returns the epoch of the wallet. If the wallet doesn't
// know it yet, it starts looking for the keys of the earlier wallets of its
// seed, and gives that the given time. For a seed that is new, or a chain
// without P2MR outputs since the birthday of the seed, that takes a moment.
func (b *BtcWallet) waitShrincsEpoch(timeout time.Duration) (uint32, bool,
	error) {

	deadline := time.Now().Add(timeout)
	for {
		epoch, ok, err := b.shrincsEpoch()
		if err != nil || ok {
			return epoch, ok, err
		}

		b.startShrincsScan()
		if time.Now().After(deadline) {
			return 0, false, nil
		}
		time.Sleep(shrincsKeyPoll)
	}
}

// ShrincsKeyRecovered returns whether the SHRINCS key derived from the wallet
// key at the locator is one that this wallet did not hand out. As long as the
// wallet doesn't know its epoch, that goes for every key.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (b *BtcWallet) ShrincsKeyRecovered(
	keyLoc keychain.KeyLocator) (bool, error) {

	epoch, ok, err := b.shrincsEpoch()
	if err != nil {
		return false, err
	}

	return !ok || input.ShrincsKeyEpoch(keyLoc.Index) != epoch, nil
}

// ShrincsKeyState returns the state of a SHRINCS key that the wallet keeps
// the counter of.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (b *BtcWallet) ShrincsKeyState(keyLoc keychain.KeyLocator,
	treeDepth uint8) (input.ShrincsKeyState, error) {

	recovered, err := b.ShrincsKeyRecovered(keyLoc)
	if err != nil {
		return 0, err
	}
	if recovered {
		return input.ShrincsKeyRecovered, nil
	}

	var counter uint64
	err = walletdb.View(b.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(shrincsCounterBucket)
		if bucket == nil {
			return nil
		}

		stored := bucket.Get(shrincsDBKey(keyLoc, treeDepth))
		if len(stored) == 8 {
			counter = binary.BigEndian.Uint64(stored)
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	return input.ShrincsCounterState(
		counter, uint64(1)<<min(treeDepth, 63),
	), nil
}

// ShrincsKeysReady returns whether the wallet can hand out SHRINCS keys. If
// it can't yet, the wallet starts looking for the keys of the earlier
// wallets of its seed, unless it is at it already.
func (b *BtcWallet) ShrincsKeysReady() bool {
	_, ok, err := b.shrincsEpoch()
	if err != nil {
		return false
	}
	if !ok {
		b.startShrincsScan()
	}

	return ok
}

// startShrincsScan starts looking for the SHRINCS keys of the earlier wallets
// of the seed, in the background. It does nothing if a scan is running, or if
// the wallet is not in sync with the chain yet: the scan has to see every
// block up to the tip.
func (b *BtcWallet) startShrincsScan() {
	if !b.wallet.ChainSynced() {
		return
	}

	b.shrincs.mu.Lock()
	if b.shrincs.scanning || b.shrincs.hasEpoch {
		b.shrincs.mu.Unlock()
		return
	}
	b.shrincs.scanning = true
	b.shrincs.mu.Unlock()

	go func() {
		err := b.recoverShrincsKeys()
		if err != nil {
			log.Errorf("Unable to look for the SHRINCS keys of "+
				"earlier wallets: %v", err)
		}

		b.shrincs.mu.Lock()
		b.shrincs.scanning = false
		b.shrincs.mu.Unlock()
	}()
}

// shrincsCandidate is a P2MR address that a wallet of the seed may have
// handed out.
type shrincsCandidate struct {
	epoch  uint32
	number uint32
	addr   *input.ShrincsWalletAddr
}

// shrincsWalletAddrAt returns the P2MR address of the wallet for the key
// with the given number of an epoch. It builds the stateful tree of the key
// without keeping it.
func (b *BtcWallet) shrincsWalletAddrAt(epoch,
	number uint32) (*input.ShrincsWalletAddr, error) {

	keyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsWallet,
		Index:  input.ShrincsKeyIndex(epoch, number),
	}
	priv, err := b.deriveKeyByLocator(keyLoc)
	if err != nil {
		return nil, err
	}

	seed := input.ShrincsSeedFromPrivKey(priv)
	key, err := shrincs.GenerateKey(seed[:], shrincs.Structure{
		Shape: shrincs.ShapeBalanced,
		Depth: input.ShrincsWalletTreeDepth,
	})
	if err != nil {
		return nil, err
	}

	var pubKey input.ShrincsPubKey
	copy(pubKey[:], key.PubKey().Serialize())

	return input.NewShrincsWalletAddr(
		keyLoc, input.ShrincsWalletTreeDepth, pubKey,
	)
}

// shrincsCandidates derives the P2MR addresses for the given numbers of the
// given epochs, on all CPUs.
func (b *BtcWallet) shrincsCandidates(
	want []shrincsCandidate) ([]shrincsCandidate, error) {

	var (
		wg       sync.WaitGroup
		next     = make(chan int)
		firstErr error
		errOnce  sync.Once
	)
	for range min(runtime.GOMAXPROCS(0), len(want)) {
		wg.Go(func() {
			for i := range next {
				addr, err := b.shrincsWalletAddrAt(
					want[i].epoch, want[i].number,
				)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					continue
				}
				want[i].addr = addr
			}
		})
	}
	for i := range want {
		next <- i
	}
	close(next)
	wg.Wait()

	return want, firstErr
}

// rescanner is implemented by the wallets that can look at the chain again
// for a set of addresses.
type rescanner interface {
	SubmitRescan(job *base.RescanJob) <-chan error
}

// recoverShrincsKeys finds out which SHRINCS keys the wallets that were
// created from the seed of this wallet before it handed out, as far as the
// chain can tell: it looks for the P2MR addresses of every epoch since the
// birthday of the seed. The addresses it finds are added to the wallet with
// their outputs. Their keys are recovered keys, so the wallet spends those
// outputs with stateless signatures. The wallet then picks an epoch for its
// own keys that is after every epoch it found in use.
func (b *BtcWallet) recoverShrincsKeys() error {
	birthday, err := b.wallet.BirthdayBlock()
	if err != nil {
		return err
	}
	tip := b.wallet.SyncedTo()

	today := input.ShrincsEpochAt(time.Now())
	firstEpoch := min(
		input.ShrincsEpochAt(b.wallet.AddrManager().Birthday()),
		today,
	)

	// Every P2MR output since the birthday. The addresses of the wallets
	// before this one can only be among them.
	programs := make(map[[32]byte]struct{})
	for height := birthday.Height; height <= tip.Height; height++ {
		hash, err := b.GetBlockHash(int64(height))
		if err != nil {
			return err
		}
		block, err := b.GetBlock(hash)
		if err != nil {
			return err
		}

		for _, tx := range block.Transactions {
			for _, txOut := range tx.TxOut {
				script := txOut.PkScript
				if !txscript.IsPayToMerkleRoot(script) {
					continue
				}

				var program [32]byte
				copy(program[:], script[2:])
				programs[program] = struct{}{}
			}
		}
	}

	// Look for the first addresses of every epoch. In an epoch that has
	// one of them on chain, keep looking until as many addresses in a
	// row as the recovery window is wide are not on chain. An epoch in
	// use also moves the last epoch to look at.
	var (
		window    = max(b.cfg.RecoveryWindow, shrincsEpochProbe)
		lastEpoch = today + shrincsEpochLookahead
		probed    = make(map[uint32]uint32)
		lastUsed  = make(map[uint32]uint32)
		found     []shrincsCandidate
	)
	for len(programs) > 0 {
		var want []shrincsCandidate
		lastEpoch = min(lastEpoch, input.MaxShrincsEpoch)
		for epoch := firstEpoch; epoch <= lastEpoch; epoch++ {
			limit := uint32(shrincsEpochProbe)
			if last, ok := lastUsed[epoch]; ok {
				limit = last + 1 + window
			}
			limit = min(limit, input.MaxShrincsKeyNumber+1)

			for n := probed[epoch]; n < limit; n++ {
				want = append(want, shrincsCandidate{
					epoch:  epoch,
					number: n,
				})
			}
			probed[epoch] = max(probed[epoch], limit)
		}
		if len(want) == 0 {
			break
		}

		candidates, err := b.shrincsCandidates(want)
		if err != nil {
			return err
		}
		for _, candidate := range candidates {
			_, ok := programs[candidate.addr.MerkleRoot]
			if !ok {
				continue
			}

			found = append(found, candidate)
			lastUsed[candidate.epoch] = max(
				lastUsed[candidate.epoch], candidate.number,
			)
			lastEpoch = max(
				lastEpoch,
				candidate.epoch+shrincsEpochLookahead,
			)
		}
	}

	// Add what was found to the wallet, and let it look at the chain
	// again for these addresses: that brings in their outputs.
	epoch := today
	if len(found) > 0 {
		addrs := make([]address.Address, 0, len(found))
		for _, candidate := range found {
			managedAddr, err := b.wallet.ImportMerkleRootScript(
				waddrmgr.KeyScopeBIP0086,
				candidate.addr.MerkleRoot,
				candidate.addr.Encode(), birthday, false,
			)
			duplicate := waddrmgr.IsError(
				err, waddrmgr.ErrDuplicateAddress,
			)
			switch {
			// The scan was interrupted after this step before.
			case duplicate:
				root := candidate.addr.MerkleRoot
				addr, err := address.NewAddressP2MR(
					root[:], b.netParams,
				)
				if err != nil {
					return err
				}
				addrs = append(addrs, addr)

			case err != nil:
				return err

			default:
				addrs = append(addrs, managedAddr.Address())
			}

			epoch = max(epoch, candidate.epoch+1)
		}

		wallet, ok := b.wallet.(rescanner)
		if !ok {
			return errors.New("wallet can't rescan for the " +
				"recovered p2mr addresses")
		}
		err := <-wallet.SubmitRescan(&base.RescanJob{
			Addrs:      addrs,
			BlockStamp: *birthday,
		})
		if err != nil {
			return fmt.Errorf("unable to rescan for the "+
				"recovered p2mr addresses: %w", err)
		}

		log.Infof("Recovered %d P2MR addresses of earlier wallets "+
			"of the seed, their SHRINCS keys only sign "+
			"statelessly", len(found))
	}

	log.Infof("SHRINCS keys of the wallet are of epoch %d", epoch)

	return b.raiseShrincsEpoch(epoch)
}
