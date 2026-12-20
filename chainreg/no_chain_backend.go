package chainreg

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/chainntnfs"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/routing/chainview"
)

var (
	// defaultFee is the fee that is returned by NoChainBackend.
	defaultFee = chainfee.FeePerKwFloor

	// noChainBackendName is the backend name returned by NoChainBackend.
	noChainBackendName = "nochainbackend"

	// errNotImplemented is the error that is returned by NoChainBackend for
	// any operation that is not supported by it. Such paths should in
	// practice never been hit, so seeing this error either means a remote
	// signing instance was used for an unsupported purpose or a previously
	// forgotten edge case path was hit.
	errNotImplemented = errors.New("not implemented in nochainbackend " +
		"mode")

	// noChainBackendBestHash is the chain hash of the chain tip that is
	// returned by NoChainBackend.
	noChainBackendBestHash = &chainhash.Hash{0x01}

	// noChainBackendBestHeight is the best height that is returned by
	// NoChainBackend.
	noChainBackendBestHeight int32 = 1
)

// NoChainBackend is a mock implementation of the following interfaces:
//   - chainview.FilteredChainView
//   - chainntnfs.ChainNotifier
//   - chainfee.Estimator
type NoChainBackend struct {
}

func (n *NoChainBackend) EstimateFeePerKW(uint32) (chainfee.SatPerKWeight,
	error) {

	return defaultFee, nil
}

func (n *NoChainBackend) RelayFeePerKW() chainfee.SatPerKWeight {
	return defaultFee
}

func (n *NoChainBackend) RegisterConfirmationsNtfn(*chainhash.Hash, []byte,
	uint32, uint32,
	...chainntnfs.NotifierOption) (*chainntnfs.ConfirmationEvent, error) {

	return nil, errNotImplemented
}

func (n *NoChainBackend) RegisterSpendNtfn(*wire.OutPoint, []byte,
	uint32) (*chainntnfs.SpendEvent, error) {

	return nil, errNotImplemented
}

func (n *NoChainBackend) RegisterBlockEpochNtfn(
	*chainntnfs.BlockEpoch) (*chainntnfs.BlockEpochEvent, error) {

	epochChan := make(chan *chainntnfs.BlockEpoch)
	return &chainntnfs.BlockEpochEvent{
		Epochs: epochChan,
		Cancel: func() {
			close(epochChan)
		},
	}, nil
}

func (n *NoChainBackend) Started() bool {
	return true
}

func (n *NoChainBackend) FilteredBlocks() <-chan *chainview.FilteredBlock {
	return make(chan *chainview.FilteredBlock)
}

func (n *NoChainBackend) DisconnectedBlocks() <-chan *chainview.FilteredBlock {
	return make(chan *chainview.FilteredBlock)
}

func (n *NoChainBackend) UpdateFilter([]graphdb.EdgePoint, uint32) error {
	return nil
}

func (n *NoChainBackend) FilterBlock(*chainhash.Hash) (*chainview.FilteredBlock,
	error) {

	return nil, errNotImplemented
}

func (n *NoChainBackend) Start() error {
	return nil
}

func (n *NoChainBackend) Stop() error {
	return nil
}

var _ chainview.FilteredChainView = (*NoChainBackend)(nil)
var _ chainntnfs.ChainNotifier = (*NoChainBackend)(nil)
var _ chainfee.Estimator = (*NoChainBackend)(nil)

// NoChainSource is a mock implementation of chain.Interface.
// The mock is designed to return static values where necessary to make any
// caller believe the chain is fully synced to virtual block height 1 (hash
// 0x0000..0001). That should avoid calls to other methods completely since they
// are only used for advancing the chain forward.
type NoChainSource struct {
	mu        sync.Mutex
	notifChan chan interface{}

	BestBlockTime time.Time

	// GenesisHash is the genesis block hash of the active network. When
	// set, height 0 resolves to GenesisHash and height 1 sets PrevBlock to
	// GenesisHash so wallet.Manager's initial chain scan links cleanly.
	GenesisHash *chainhash.Hash
}

// blockHeaderForHash constructs a synthetic block header linking height 1 to
// GenesisHash when configured.
func (n *NoChainSource) blockHeaderForHash(
	hash *chainhash.Hash) wire.BlockHeader {

	var prevBlock chainhash.Hash
	if n.GenesisHash != nil && hash != nil &&
		*hash == *noChainBackendBestHash {

		prevBlock = *n.GenesisHash
	}

	return wire.BlockHeader{
		PrevBlock: prevBlock,
		Timestamp: n.BestBlockTime,
	}
}

// Start initializes the static notification channel with a buffered
// RescanFinished marker so legacy Notifications consumers observe completion
// without spawning a background goroutine.
func (n *NoChainSource) Start(_ context.Context) error {
	ch := make(chan interface{}, 1)
	ch <- &chain.RescanFinished{
		Hash:   noChainBackendBestHash,
		Height: noChainBackendBestHeight,
		Time:   n.BestBlockTime,
	}

	n.mu.Lock()
	n.notifChan = ch
	n.mu.Unlock()

	return nil
}

func (n *NoChainSource) Stop() {
}

func (n *NoChainSource) WaitForShutdown() {
}

func (n *NoChainSource) GetBestBlock() (*chainhash.Hash, int32, error) {
	return noChainBackendBestHash, noChainBackendBestHeight, nil
}

// GetBestBlockStamp returns the static best block with the configured best
// block time.
func (n *NoChainSource) GetBestBlockStamp(
	ctx context.Context) (*waddrmgr.BlockStamp, error) {

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &waddrmgr.BlockStamp{
		Hash:      *noChainBackendBestHash,
		Height:    noChainBackendBestHeight,
		Timestamp: n.BestBlockTime,
	}, nil
}

// GetBlock returns an empty synthetic block for hash.
func (n *NoChainSource) GetBlock(hash *chainhash.Hash) (*wire.MsgBlock, error) {
	return &wire.MsgBlock{
		Header:       n.blockHeaderForHash(hash),
		Transactions: []*wire.MsgTx{},
	}, nil
}

// GetBlockHash returns GenesisHash at height 0 when configured and the static
// best hash otherwise.
func (n *NoChainSource) GetBlockHash(height int64) (*chainhash.Hash, error) {
	if height == 0 && n.GenesisHash != nil {
		genesis := *n.GenesisHash
		return &genesis, nil
	}

	return noChainBackendBestHash, nil
}

// GetBlockHeader returns a synthetic block header for hash.
func (n *NoChainSource) GetBlockHeader(
	hash *chainhash.Hash) (*wire.BlockHeader, error) {

	hdr := n.blockHeaderForHash(hash)
	return &hdr, nil
}

func (n *NoChainSource) IsCurrent() bool {
	return true
}

// GetCFilter returns errNotImplemented so wallet syncers fall back to full
// block fetching on nochainbackend nodes.
func (n *NoChainSource) GetCFilter(*chainhash.Hash,
	wire.FilterType) (*gcs.Filter, error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) FilterBlocks(
	*chain.FilterBlocksRequest) (*chain.FilterBlocksResponse, error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) BlockStamp() (*waddrmgr.BlockStamp, error) {
	return nil, errNotImplemented
}

func (n *NoChainSource) SendRawTransaction(*wire.MsgTx, bool) (*chainhash.Hash,
	error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) Rescan(*chainhash.Hash, []address.Address,
	map[wire.OutPoint]address.Address) error {

	return nil
}

func (n *NoChainSource) NotifyReceived([]address.Address) error {
	return nil
}

// NotifySpent is a no-op outpoint watch registration for nochainbackend nodes.
func (n *NoChainSource) NotifySpent([]*wire.OutPoint) error {
	return nil
}

// WatchAddrsFromTip is a no-op live address watch registration for
// nochainbackend nodes.
func (n *NoChainSource) WatchAddrsFromTip(context.Context,
	[]address.Address) error {

	return nil
}

func (n *NoChainSource) NotifyBlocks() error {
	return nil
}

func (n *NoChainSource) Notifications() <-chan interface{} {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.notifChan
}

// noChainEventSub is a no-op chain.EventSubscription for NoChainSource.
type noChainEventSub struct{}

// Compile-time check that noChainEventSub satisfies chain.EventSubscription.
var _ chain.EventSubscription = noChainEventSub{}

// BlockEvents returns nil because NoChainSource never emits live block events.
func (noChainEventSub) BlockEvents() <-chan chain.Event {
	return nil
}

// MempoolTxns returns nil because NoChainSource never emits live mempool txns.
func (noChainEventSub) MempoolTxns() <-chan *wtxmgr.TxRecord {
	return nil
}

// Done returns nil because NoChainSource never closes a live event stream.
func (noChainEventSub) Done() <-chan struct{} {
	return nil
}

// Err returns nil because NoChainSource never terminates a live event stream.
func (noChainEventSub) Err() error {
	return nil
}

// Cancel is a no-op because NoChainSource has no live event stream.
func (noChainEventSub) Cancel() {}

// WatchAddrs is a no-op address watch registration for NoChainSource.
func (noChainEventSub) WatchAddrs(context.Context, []address.Address) error {
	return nil
}

// WatchOutputs is a no-op outpoint watch registration for NoChainSource.
func (noChainEventSub) WatchOutputs(context.Context,
	[]chain.WatchedOutput) error {

	return nil
}

// SubscribeChainEvents returns a no-op subscription because NoChainSource
// produces no live chain events.
func (n *NoChainSource) SubscribeChainEvents(
	context.Context) chain.EventSubscription {

	return noChainEventSub{}
}

func (n *NoChainSource) BackEnd() string {
	return noChainBackendName
}

func (n *NoChainSource) TestMempoolAccept([]*wire.MsgTx,
	float64) ([]*btcjson.TestMempoolAcceptResult, error) {

	return nil, nil
}

// SubmitPackage is a stub implementation of the chain.Interface method for
// NoChainSource; there is no chain backend, so it always returns
// errNotImplemented.
func (n *NoChainSource) SubmitPackage([]*wire.MsgTx,
	*float64) (*btcjson.SubmitPackageResult, error) {

	return nil, errNotImplemented
}

func (n *NoChainSource) MapRPCErr(err error) error {
	return err
}

// GetBlockHashes returns static hashes for each height in the inclusive range.
func (n *NoChainSource) GetBlockHashes(startHeight,
	endHeight int64) ([]chainhash.Hash, error) {

	if endHeight < startHeight {
		return nil, nil
	}

	hashes := make([]chainhash.Hash, 0, endHeight-startHeight+1)
	for h := startHeight; h <= endHeight; h++ {
		hash, err := n.GetBlockHash(h)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, *hash)
	}

	return hashes, nil
}

// GetCFilters returns errNotImplemented so wallet syncers fall back to full
// block fetching on nochainbackend nodes.
func (n *NoChainSource) GetCFilters([]chainhash.Hash,
	wire.FilterType) ([]*gcs.Filter, error) {

	return nil, errNotImplemented
}

// GetBlocks returns empty synthetic blocks for each requested hash.
func (n *NoChainSource) GetBlocks(
	hashes []chainhash.Hash) ([]*wire.MsgBlock, error) {

	blocks := make([]*wire.MsgBlock, len(hashes))
	for i := range hashes {
		blk, err := n.GetBlock(&hashes[i])
		if err != nil {
			return nil, err
		}
		blocks[i] = blk
	}

	return blocks, nil
}

// GetBlockHeaders returns synthetic headers for each requested hash.
func (n *NoChainSource) GetBlockHeaders(
	hashes []chainhash.Hash) ([]*wire.BlockHeader, error) {

	headers := make([]*wire.BlockHeader, len(hashes))
	for i := range hashes {
		hdr, err := n.GetBlockHeader(&hashes[i])
		if err != nil {
			return nil, err
		}
		headers[i] = hdr
	}

	return headers, nil
}

var _ chain.Interface = (*NoChainSource)(nil)
