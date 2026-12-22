package lnmock

import (
	"context"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/stretchr/testify/mock"
)

// MockChain is a mock implementation of the Chain interface.
type MockChain struct {
	mock.Mock
}

// Compile-time constraint to ensure MockChain implements the Chain interface.
var _ chain.Interface = (*MockChain)(nil)

func (m *MockChain) Start(_ context.Context) error {
	args := m.Called()

	return args.Error(0)
}

func (m *MockChain) Stop() {
	m.Called()
}

func (m *MockChain) WaitForShutdown() {
	m.Called()
}

func (m *MockChain) GetBestBlock() (*chainhash.Hash, int32, error) {
	args := m.Called()

	if args.Get(0) == nil {
		return nil, args.Get(1).(int32), args.Error(2)
	}

	return args.Get(0).(*chainhash.Hash), args.Get(1).(int32), args.Error(2)
}

func (m *MockChain) GetBestBlockStamp(
	ctx context.Context) (*waddrmgr.BlockStamp, error) {

	args := m.Called(ctx)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*waddrmgr.BlockStamp), args.Error(1)
}

func (m *MockChain) GetBlock(hash *chainhash.Hash) (*wire.MsgBlock, error) {
	args := m.Called(hash)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*wire.MsgBlock), args.Error(1)
}

func (m *MockChain) GetBlockHash(height int64) (*chainhash.Hash, error) {
	args := m.Called(height)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*chainhash.Hash), args.Error(1)
}

func (m *MockChain) GetBlockHeader(hash *chainhash.Hash) (
	*wire.BlockHeader, error) {

	args := m.Called(hash)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*wire.BlockHeader), args.Error(1)
}

func (m *MockChain) GetUtxo(op *wire.OutPoint, pkScript []byte,
	heightHint uint32, cancel <-chan struct{}) (*wire.TxOut, error) {

	args := m.Called(op, pkScript, heightHint, cancel)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*wire.TxOut), args.Error(1)
}

func (m *MockChain) IsCurrent() bool {
	args := m.Called()

	return args.Bool(0)
}

// GetCFilter returns the mocked compact filter for hash and filterType.
func (m *MockChain) GetCFilter(hash *chainhash.Hash,
	filterType wire.FilterType) (*gcs.Filter, error) {

	args := m.Called(hash, filterType)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*gcs.Filter), args.Error(1)
}

func (m *MockChain) FilterBlocks(req *chain.FilterBlocksRequest) (
	*chain.FilterBlocksResponse, error) {

	args := m.Called(req)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*chain.FilterBlocksResponse), args.Error(1)
}

func (m *MockChain) BlockStamp() (*waddrmgr.BlockStamp, error) {
	args := m.Called()

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*waddrmgr.BlockStamp), args.Error(1)
}

func (m *MockChain) SendRawTransaction(tx *wire.MsgTx, allowHighFees bool) (
	*chainhash.Hash, error) {

	args := m.Called(tx, allowHighFees)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*chainhash.Hash), args.Error(1)
}

func (m *MockChain) Rescan(startHash *chainhash.Hash, addrs []address.Address,
	outPoints map[wire.OutPoint]address.Address) error {

	args := m.Called(startHash, addrs, outPoints)

	return args.Error(0)
}

func (m *MockChain) NotifyReceived(addrs []address.Address) error {
	args := m.Called(addrs)

	return args.Error(0)
}

// NotifySpent records the mocked outpoint watch registration.
func (m *MockChain) NotifySpent(outPoints []*wire.OutPoint) error {
	args := m.Called(outPoints)

	return args.Error(0)
}

// WatchAddrsFromTip records the mocked live address watch registration.
func (m *MockChain) WatchAddrsFromTip(ctx context.Context,
	addrs []address.Address) error {

	args := m.Called(ctx, addrs)

	return args.Error(0)
}

func (m *MockChain) NotifyBlocks() error {
	args := m.Called()

	return args.Error(0)
}

func (m *MockChain) Notifications() <-chan interface{} {
	args := m.Called()

	return args.Get(0).(<-chan interface{})
}

// SubscribeChainEvents returns the mocked chain event subscription.
func (m *MockChain) SubscribeChainEvents(
	ctx context.Context) chain.EventSubscription {

	args := m.Called(ctx)

	return args.Get(0).(chain.EventSubscription)
}

func (m *MockChain) BackEnd() string {
	args := m.Called()

	return args.String(0)
}

func (m *MockChain) TestMempoolAccept(txns []*wire.MsgTx, maxFeeRate float64) (
	[]*btcjson.TestMempoolAcceptResult, error) {

	args := m.Called(txns, maxFeeRate)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).([]*btcjson.TestMempoolAcceptResult), args.Error(1)
}

// SubmitPackage is a mock implementation of the chain.Interface method.
func (m *MockChain) SubmitPackage(txns []*wire.MsgTx,
	maxFeeRate *float64) (*btcjson.SubmitPackageResult, error) {

	args := m.Called(txns, maxFeeRate)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*btcjson.SubmitPackageResult), args.Error(1)
}

func (m *MockChain) MapRPCErr(err error) error {
	args := m.Called(err)

	return args.Error(0)
}

// GetBlockHashes returns the mocked block hashes in the inclusive height range.
func (m *MockChain) GetBlockHashes(startHeight,
	endHeight int64) ([]chainhash.Hash, error) {

	args := m.Called(startHeight, endHeight)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).([]chainhash.Hash), args.Error(1)
}

// GetCFilters returns the mocked compact filters for hashes.
func (m *MockChain) GetCFilters(hashes []chainhash.Hash,
	filterType wire.FilterType) ([]*gcs.Filter, error) {

	args := m.Called(hashes, filterType)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).([]*gcs.Filter), args.Error(1)
}

// GetBlocks returns the mocked full blocks for hashes.
func (m *MockChain) GetBlocks(
	hashes []chainhash.Hash) ([]*wire.MsgBlock, error) {

	args := m.Called(hashes)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).([]*wire.MsgBlock), args.Error(1)
}

// GetBlockHeaders returns the mocked block headers for hashes.
func (m *MockChain) GetBlockHeaders(
	hashes []chainhash.Hash) ([]*wire.BlockHeader, error) {

	args := m.Called(hashes)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).([]*wire.BlockHeader), args.Error(1)
}
