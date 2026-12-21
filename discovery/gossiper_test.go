package discovery

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	prand "math/rand"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/davecgh/go-spew/spew"
	"github.com/lightninglabs/neutrino/cache"
	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/batch"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/graph"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/netann"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/ticker"
	tmock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func init() {
	// BOLT 7 requires node ID 1 to be the lexicographically lesser of the
	// two node keys, and the node ordering fix enforces it during
	// validation. Sort the shared test node keys once so every test
	// fixture builds compliant announcements without per-call handling.
	keys := []*btcec.PrivateKey{selfKeyPriv, remoteKeyPriv1, remoteKeyPriv2}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if bytes.Compare(keys[i].PubKey().SerializeCompressed(),
				keys[j].PubKey().SerializeCompressed()) > 0 {

				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	selfKeyPriv, remoteKeyPriv1, remoteKeyPriv2 = keys[0], keys[1], keys[2]
	selfKeyDesc.PubKey = selfKeyPriv.PubKey()
	remoteKeyPub1 = remoteKeyPriv1.PubKey()
}

var (
	testAddr = &net.TCPAddr{IP: (net.IP)([]byte{0xA, 0x0, 0x0, 0x1}),
		Port: 9000}
	testAddrs    = []net.Addr{testAddr}
	testFeatures = lnwire.NewRawFeatureVector()
	testKeyLoc   = keychain.KeyLocator{Family: keychain.KeyFamilyNodeKey}

	selfKeyPriv, _ = btcec.NewPrivateKey()
	selfKeyDesc    = &keychain.KeyDescriptor{
		PubKey:     selfKeyPriv.PubKey(),
		KeyLocator: testKeyLoc,
	}

	bitcoinKeyPriv1, _ = btcec.NewPrivateKey()
	bitcoinKeyPub1     = bitcoinKeyPriv1.PubKey()

	remoteKeyPriv1, _ = btcec.NewPrivateKey()
	remoteKeyPub1     = remoteKeyPriv1.PubKey()

	bitcoinKeyPriv2, _ = btcec.NewPrivateKey()
	bitcoinKeyPub2     = bitcoinKeyPriv2.PubKey()

	remoteKeyPriv2, _ = btcec.NewPrivateKey()

	trickleDelay     = time.Millisecond * 100
	retransmitDelay  = time.Hour * 1
	proofMatureDelta uint32

	// The test timestamp + rebroadcast interval makes sure messages won't
	// be rebroadcasted automaticallty during the tests.
	testTimestamp       = uint32(1234567890)
	rebroadcastInterval = time.Hour * 1000000
)

// TODO(elle): replace mockGraphSource with testify.Mock.
type mockGraphSource struct {
	t          *testing.T
	bestHeight uint32

	mu            sync.Mutex
	nodes         []models.Node
	infos         map[uint64]models.ChannelEdgeInfo
	edges         map[uint64][]models.ChannelEdgePolicy
	zombies       map[uint64][][33]byte
	chansToReject map[uint64]struct{}

	updateEdgeCount     int
	pauseGetChannelByID chan chan struct{}
}

func newMockRouter(t *testing.T, height uint32) *mockGraphSource {
	return &mockGraphSource{
		t:          t,
		bestHeight: height,
		infos:      make(map[uint64]models.ChannelEdgeInfo),
		edges: make(
			map[uint64][]models.ChannelEdgePolicy,
		),
		zombies:             make(map[uint64][][33]byte),
		chansToReject:       make(map[uint64]struct{}),
		pauseGetChannelByID: make(chan chan struct{}, 1),
	}
}

var _ graph.ChannelGraphSource = (*mockGraphSource)(nil)

func (r *mockGraphSource) AddNode(_ context.Context, node *models.Node,
	_ ...batch.SchedulerOption) error {

	r.mu.Lock()
	defer r.mu.Unlock()

	r.nodes = append(r.nodes, *node)
	return nil
}

func (r *mockGraphSource) MarkZombieEdge(scid uint64) error {
	return r.MarkEdgeZombie(
		lnwire.NewShortChanIDFromInt(scid), [33]byte{}, [33]byte{},
	)
}

func (r *mockGraphSource) IsZombieEdge(chanID lnwire.ShortChannelID) (bool,
	error) {

	r.mu.Lock()
	defer r.mu.Unlock()

	_, ok := r.zombies[chanID.ToUint64()]

	return ok, nil
}

func (r *mockGraphSource) AddEdge(_ context.Context,
	info *models.ChannelEdgeInfo, _ ...batch.SchedulerOption) error {

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.infos[info.ChannelID]; ok {
		return errors.New("info already exist")
	}

	if _, ok := r.chansToReject[info.ChannelID]; ok {
		return errors.New("validation failed")
	}

	r.infos[info.ChannelID] = *info
	return nil
}

func (r *mockGraphSource) queueValidationFail(chanID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.chansToReject[chanID] = struct{}{}
}

func (r *mockGraphSource) UpdateEdge(_ context.Context,
	edge *models.ChannelEdgePolicy, _ ...batch.SchedulerOption) error {

	r.mu.Lock()
	defer func() {
		r.updateEdgeCount++
		r.mu.Unlock()
	}()

	if len(r.edges[edge.ChannelID]) == 0 {
		r.edges[edge.ChannelID] = make([]models.ChannelEdgePolicy, 2)
	}

	if edge.ChannelFlags&lnwire.ChanUpdateDirection == 0 {
		r.edges[edge.ChannelID][0] = *edge
	} else {
		r.edges[edge.ChannelID][1] = *edge
	}

	return nil
}

func (r *mockGraphSource) CurrentBlockHeight() (uint32, error) {
	return r.bestHeight, nil
}

func (r *mockGraphSource) AddProof(chanID lnwire.ShortChannelID,
	proof *models.ChannelAuthProof) error {

	r.mu.Lock()
	defer r.mu.Unlock()

	chanIDInt := chanID.ToUint64()
	info, ok := r.infos[chanIDInt]
	if !ok {
		return errors.New("channel does not exist")
	}

	info.AuthProof = proof
	r.infos[chanIDInt] = info

	return nil
}

func (r *mockGraphSource) ForEachNode(
	func(node *models.Node) error) error {

	return nil
}

func (r *mockGraphSource) ForAllOutgoingChannels(_ context.Context,
	cb func(i *models.ChannelEdgeInfo,
		c *models.ChannelEdgePolicy) error, _ func()) error {

	r.mu.Lock()
	defer r.mu.Unlock()

	chans := make(map[uint64]graphdb.ChannelEdge)
	for _, info := range r.infos {

		edgeInfo := chans[info.ChannelID]
		edgeInfo.Info = &info
		chans[info.ChannelID] = edgeInfo
	}
	for _, edges := range r.edges {

		edge := chans[edges[0].ChannelID]
		edge.Policy1 = &edges[0]
		chans[edges[0].ChannelID] = edge
	}

	for _, channel := range chans {
		if err := cb(channel.Info, channel.Policy1); err != nil {
			return err
		}
	}

	return nil
}

func (r *mockGraphSource) GetChannelByID(chanID lnwire.ShortChannelID) (
	*models.ChannelEdgeInfo,
	*models.ChannelEdgePolicy,
	*models.ChannelEdgePolicy, error) {

	select {
	// Check if a pause request channel has been loaded. If one has, then we
	// wait for it to be closed before continuing.
	case pauseChan := <-r.pauseGetChannelByID:
		select {
		case <-pauseChan:
		case <-time.After(time.Second * 30):
			r.t.Fatal("timeout waiting for pause channel")
		}
	default:
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	chanIDInt := chanID.ToUint64()
	chanInfo, ok := r.infos[chanIDInt]
	if !ok {
		pubKeys, isZombie := r.zombies[chanIDInt]
		if !isZombie {
			return nil, nil, nil, graphdb.ErrEdgeNotFound
		}

		zombieEdge, err := models.NewV1Channel(
			0, chainhash.Hash{}, pubKeys[0], pubKeys[1],
			&models.ChannelV1Fields{},
		)
		if err != nil {
			return nil, nil, nil, err
		}

		return zombieEdge, nil, nil, graphdb.ErrZombieEdge
	}

	edges := r.edges[chanID.ToUint64()]
	if len(edges) == 0 {
		return &chanInfo, nil, nil, nil
	}

	var edge1 *models.ChannelEdgePolicy
	if !reflect.DeepEqual(edges[0], models.ChannelEdgePolicy{}) {
		edge1 = &edges[0]
	}

	var edge2 *models.ChannelEdgePolicy
	if !reflect.DeepEqual(edges[1], models.ChannelEdgePolicy{}) {
		edge2 = &edges[1]
	}

	return &chanInfo, edge1, edge2, nil
}

func (r *mockGraphSource) FetchNode(_ context.Context,
	nodePub route.Vertex) (*models.Node, error) {

	for _, node := range r.nodes {
		if bytes.Equal(nodePub[:], node.PubKeyBytes[:]) {
			return &node, nil
		}
	}

	return nil, graphdb.ErrGraphNodeNotFound
}

// IsStaleNode returns true if the graph source has a node announcement for the
// target node with a more recent timestamp.
func (r *mockGraphSource) IsStaleNode(_ context.Context,
	nodePub route.Vertex, timestamp time.Time) bool {

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, node := range r.nodes {
		if node.PubKeyBytes == nodePub {
			return node.LastUpdate.After(timestamp) ||
				node.LastUpdate.Equal(timestamp)
		}
	}

	// If we did not find the node among our existing graph nodes, we
	// require the node to already have a channel in the graph to not be
	// considered stale.
	for _, info := range r.infos {
		if info.NodeKey1Bytes == nodePub {
			return false
		}
		if info.NodeKey2Bytes == nodePub {
			return false
		}
	}
	return true
}

// IsPublicNode determines whether the given vertex is seen as a public node in
// the graph from the graph's source node's point of view.
func (r *mockGraphSource) IsPublicNode(node route.Vertex) (bool, error) {
	for _, info := range r.infos {
		if !bytes.Equal(node[:], info.NodeKey1Bytes[:]) &&
			!bytes.Equal(node[:], info.NodeKey2Bytes[:]) {
			continue
		}

		if info.AuthProof != nil {
			return true, nil
		}
	}
	return false, nil
}

// IsKnownEdge returns true if the graph source already knows of the passed
// channel ID either as a live or zombie channel.
func (r *mockGraphSource) IsKnownEdge(chanID lnwire.ShortChannelID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	chanIDInt := chanID.ToUint64()
	_, exists := r.infos[chanIDInt]
	_, isZombie := r.zombies[chanIDInt]
	return exists || isZombie
}

// IsStaleEdgePolicy returns true if the graph source has a channel edge for
// the passed channel ID (and flags) that have a more recent timestamp.
func (r *mockGraphSource) IsStaleEdgePolicy(chanID lnwire.ShortChannelID,
	timestamp time.Time, flags lnwire.ChanUpdateChanFlags) bool {

	r.mu.Lock()
	defer r.mu.Unlock()

	chanIDInt := chanID.ToUint64()
	edges, ok := r.edges[chanIDInt]
	if !ok {
		// Since the edge doesn't exist, we'll check our zombie index as
		// well.
		_, isZombie := r.zombies[chanIDInt]
		if !isZombie {
			return false
		}

		// Since it exists within our zombie index, we'll check that it
		// respects the router's live edge horizon to determine whether
		// it is stale or not.
		return time.Since(timestamp) > graph.DefaultChannelPruneExpiry
	}

	switch {
	case flags&lnwire.ChanUpdateDirection == 0 &&
		!reflect.DeepEqual(edges[0], models.ChannelEdgePolicy{}):

		return !timestamp.After(edges[0].LastUpdate)

	case flags&lnwire.ChanUpdateDirection == 1 &&
		!reflect.DeepEqual(edges[1], models.ChannelEdgePolicy{}):

		return !timestamp.After(edges[1].LastUpdate)

	default:
		return false
	}
}

// MarkEdgeLive clears an edge from our zombie index, deeming it as live.
//
// NOTE: This method is part of the ChannelGraphSource interface.
func (r *mockGraphSource) MarkEdgeLive(_ lnwire.GossipVersion,
	chanID lnwire.ShortChannelID) error {

	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.zombies, chanID.ToUint64())
	return nil
}

// MarkEdgeZombie marks an edge as a zombie within our zombie index.
func (r *mockGraphSource) MarkEdgeZombie(chanID lnwire.ShortChannelID, pubKey1,
	pubKey2 [33]byte) error {

	r.mu.Lock()
	defer r.mu.Unlock()

	r.zombies[chanID.ToUint64()] = [][33]byte{pubKey1, pubKey2}

	return nil
}

type mockNotifier struct {
	clientCounter uint32
	epochClients  map[uint32]chan *chainntnfs.BlockEpoch

	sync.RWMutex
}

func newMockNotifier() *mockNotifier {
	return &mockNotifier{
		epochClients: make(map[uint32]chan *chainntnfs.BlockEpoch),
	}
}

func (m *mockNotifier) RegisterConfirmationsNtfn(txid *chainhash.Hash,
	_ []byte, numConfs, _ uint32,
	opts ...chainntnfs.NotifierOption) (*chainntnfs.ConfirmationEvent, error) {

	return nil, nil
}

func (m *mockNotifier) RegisterSpendNtfn(outpoint *wire.OutPoint, _ []byte,
	_ uint32) (*chainntnfs.SpendEvent, error) {
	return nil, nil
}

func (m *mockNotifier) notifyBlock(hash chainhash.Hash, height uint32) {
	m.RLock()
	defer m.RUnlock()

	for _, client := range m.epochClients {
		client <- &chainntnfs.BlockEpoch{
			Height: int32(height),
			Hash:   &hash,
		}
	}
}

func (m *mockNotifier) RegisterBlockEpochNtfn(
	bestBlock *chainntnfs.BlockEpoch) (*chainntnfs.BlockEpochEvent, error) {
	m.RLock()
	defer m.RUnlock()

	epochChan := make(chan *chainntnfs.BlockEpoch)
	clientID := m.clientCounter
	m.clientCounter++
	m.epochClients[clientID] = epochChan

	return &chainntnfs.BlockEpochEvent{
		Epochs: epochChan,
		Cancel: func() {},
	}, nil
}

func (m *mockNotifier) Start() error {
	return nil
}

func (m *mockNotifier) Started() bool {
	return true
}

func (m *mockNotifier) Stop() error {
	return nil
}

type annBatch struct {
	nodeAnn1 *lnwire.NodeAnnouncement1
	nodeAnn2 *lnwire.NodeAnnouncement1

	chanAnn *lnwire.ChannelAnnouncement1

	chanUpdAnn1 *lnwire.ChannelUpdate1
	chanUpdAnn2 *lnwire.ChannelUpdate1

	localProofAnn  *lnwire.AnnounceSignatures1
	remoteProofAnn *lnwire.AnnounceSignatures1
}

func (ctx *testCtx) createLocalAnnouncements(blockHeight uint32) (*annBatch,
	error) {

	return ctx.createAnnouncements(blockHeight, selfKeyPriv, remoteKeyPriv1)
}

func (ctx *testCtx) createRemoteAnnouncements(blockHeight uint32) (*annBatch,
	error) {

	return ctx.createAnnouncements(
		blockHeight, remoteKeyPriv1, remoteKeyPriv2,
	)
}

func (ctx *testCtx) createAnnouncements(blockHeight uint32, key1,
	key2 *btcec.PrivateKey) (*annBatch, error) {

	var err error
	var batch annBatch
	timestamp := testTimestamp

	batch.nodeAnn1, err = createNodeAnnouncement(key1, timestamp)
	if err != nil {
		return nil, err
	}

	batch.nodeAnn2, err = createNodeAnnouncement(key2, timestamp)
	if err != nil {
		return nil, err
	}

	batch.chanAnn, err = ctx.createChannelAnnouncement(
		blockHeight, key1, key2,
	)
	if err != nil {
		return nil, err
	}

	batch.remoteProofAnn = &lnwire.AnnounceSignatures1{
		ShortChannelID: lnwire.ShortChannelID{
			BlockHeight: blockHeight,
		},
		NodeSignature:    batch.chanAnn.NodeSig2,
		BitcoinSignature: batch.chanAnn.BitcoinSig2,
	}

	batch.localProofAnn = &lnwire.AnnounceSignatures1{
		ShortChannelID: lnwire.ShortChannelID{
			BlockHeight: blockHeight,
		},
		NodeSignature:    batch.chanAnn.NodeSig1,
		BitcoinSignature: batch.chanAnn.BitcoinSig1,
	}

	batch.chanUpdAnn1, err = createUpdateAnnouncement(
		blockHeight, 0, key1, timestamp,
	)
	if err != nil {
		return nil, err
	}

	batch.chanUpdAnn2, err = createUpdateAnnouncement(
		blockHeight, 1, key2, timestamp,
	)
	if err != nil {
		return nil, err
	}

	return &batch, nil

}

func createNodeAnnouncement(priv *btcec.PrivateKey, timestamp uint32,
	extraBytes ...[]byte) (*lnwire.NodeAnnouncement1, error) {

	var err error
	k := hex.EncodeToString(priv.Serialize())
	alias, err := lnwire.NewNodeAlias("kek" + k[:10])
	if err != nil {
		return nil, err
	}

	a := &lnwire.NodeAnnouncement1{
		Timestamp: timestamp,
		Addresses: testAddrs,
		Alias:     alias,
		Features:  testFeatures,
	}
	copy(a.NodeID[:], priv.PubKey().SerializeCompressed())
	if len(extraBytes) == 1 {
		a.ExtraOpaqueData = extraBytes[0]
	}

	signer := mock.SingleSigner{Privkey: priv}
	sig, err := netann.SignAnnouncement(&signer, testKeyLoc, a)
	if err != nil {
		return nil, err
	}

	a.Signature, err = lnwire.NewSigFromSignature(sig)
	if err != nil {
		return nil, err
	}

	return a, nil
}

func createUpdateAnnouncement(blockHeight uint32,
	flags lnwire.ChanUpdateChanFlags,
	nodeKey *btcec.PrivateKey, timestamp uint32,
	extraBytes ...[]byte) (*lnwire.ChannelUpdate1, error) {

	var err error

	htlcMinMsat := lnwire.MilliSatoshi(100)
	a := &lnwire.ChannelUpdate1{
		ChainHash: *chaincfg.MainNetParams.GenesisHash,
		ShortChannelID: lnwire.ShortChannelID{
			BlockHeight: blockHeight,
		},
		Timestamp:       timestamp,
		MessageFlags:    lnwire.ChanUpdateRequiredMaxHtlc,
		ChannelFlags:    flags,
		TimeLockDelta:   uint16(prand.Int63()),
		HtlcMinimumMsat: htlcMinMsat,

		// Since the max HTLC must be greater than the min HTLC to pass channel
		// update validation, set it to double the min htlc.
		HtlcMaximumMsat: 2 * htlcMinMsat,
		FeeRate:         uint32(prand.Int31()),
		BaseFee:         uint32(prand.Int31()),
	}
	if len(extraBytes) == 1 {
		a.ExtraOpaqueData = extraBytes[0]
	}

	err = signUpdate(nodeKey, a)
	if err != nil {
		return nil, err
	}

	return a, nil
}

func signUpdate(nodeKey *btcec.PrivateKey, a *lnwire.ChannelUpdate1) error {
	signer := mock.SingleSigner{Privkey: nodeKey}
	sig, err := netann.SignAnnouncement(&signer, testKeyLoc, a)
	if err != nil {
		return err
	}

	a.Signature, err = lnwire.NewSigFromSignature(sig)
	if err != nil {
		return err
	}

	return nil
}

// fundingTxPrepType determines how we will prep the mock Chain for calls during
// a test run.
type fundingTxPrepType int

const (
	// fundingTxPrepTypeGood is the default type and will result in a valid
	// block and funding transaction being returned by the mock Chain.
	fundingTxPrepTypeGood fundingTxPrepType = iota

	// fundingTxPrepTypeNone will result in the mock Chain not being prepped
	// for any calls.
	fundingTxPrepTypeNone

	// fundingTxPrepTypeInvalidOutput will result in the mock Chain
	// behaving such that the funding transaction it returns in a block is
	// invalid.
	fundingTxPrepTypeInvalidOutput

	// fundingTxPrepTypeNoTx will result in the mock Chain behaving such
	// the desired block cannot be found.
	fundingTxPrepTypeNoTx

	// fundingTxPrepTypeSpent will result in the mock Chain behaving such
	// that the block is valid but the GetUtxo call will return a
	// btcwallet.ErrOutputSpent error.
	fundingTxPrepTypeSpent
)

type fundingTxOpts struct {
	extraBytes    []byte
	fundingTxPrep fundingTxPrepType
}

type fundingTxOption func(*fundingTxOpts)

func withExtraBytes(extraBytes []byte) fundingTxOption {
	return func(opts *fundingTxOpts) {
		opts.extraBytes = extraBytes
	}
}

func withFundingTxPrep(prep fundingTxPrepType) fundingTxOption {
	return func(opts *fundingTxOpts) {
		opts.fundingTxPrep = prep
	}
}

func (ctx *testCtx) createAnnouncementWithoutProof(blockHeight uint32,
	key1, key2 *btcec.PublicKey,
	options ...fundingTxOption) *lnwire.ChannelAnnouncement1 {

	var opts fundingTxOpts
	for _, opt := range options {
		opt(&opts)
	}

	switch opts.fundingTxPrep {
	case fundingTxPrepTypeGood:
		info := makeFundingTxInBlock(ctx.t)

		ctx.chain.On("GetBlockHash", int64(blockHeight)).
			Return(&chainhash.Hash{}, nil).Once()

		ctx.chain.On("GetBlock", tmock.Anything).
			Return(info.fundingBlock, nil).Once()

		ctx.chain.On(
			"GetUtxo", tmock.Anything, tmock.Anything,
			tmock.Anything, tmock.Anything,
		).Return(info.fundingTx, nil).Once()

	case fundingTxPrepTypeInvalidOutput:
		fundingTx := wire.NewMsgTx(2)
		_, txOut, err := input.GenFundingPkScript(
			remoteKeyPub1.SerializeCompressed(),
			remoteKeyPriv2.PubKey().SerializeCompressed(), 1000,
		)
		require.NoError(ctx.t, err)
		fundingTx.TxOut = append(fundingTx.TxOut, txOut)

		ctx.chain.On(
			"GetBlockHash", int64(blockHeight),
		).Return(&chainhash.Hash{}, nil).Once()

		ctx.chain.On(
			"GetBlock", tmock.Anything,
		).Return(
			&wire.MsgBlock{
				Transactions: []*wire.MsgTx{fundingTx},
			}, nil,
		).Once()

	case fundingTxPrepTypeSpent:
		info := makeFundingTxInBlock(ctx.t)

		ctx.chain.On(
			"GetBlockHash", int64(blockHeight),
		).Return(&chainhash.Hash{}, nil).Once()

		ctx.chain.On(
			"GetBlock", tmock.Anything,
		).Return(info.fundingBlock, nil).Once()

		ctx.chain.On(
			"GetUtxo", tmock.Anything, tmock.Anything,
			tmock.Anything, tmock.Anything,
		).Return(nil, btcwallet.ErrOutputSpent).Once()

	case fundingTxPrepTypeNoTx:
		ctx.chain.On("GetBlockHash", int64(blockHeight)).Return(
			&chainhash.Hash{}, nil,
		).Once()
		ctx.chain.On("GetBlock", tmock.Anything).Return(
			nil, fmt.Errorf("block not found"),
		).Once()

	case fundingTxPrepTypeNone:
	}

	a := &lnwire.ChannelAnnouncement1{
		ChainHash: *chaincfg.MainNetParams.GenesisHash,
		ShortChannelID: lnwire.ShortChannelID{
			BlockHeight: blockHeight,
			TxIndex:     0,
			TxPosition:  0,
		},
		Features: testFeatures,
	}
	// BOLT 7 requires node ID 1 to be the lexicographically lesser of the
	// two node keys. The caller may pass the keys in either order, so we
	// sort them before building the announcement.
	if bytes.Compare(key1.SerializeCompressed(),
		key2.SerializeCompressed()) > 0 {

		key1, key2 = key2, key1
	}

	copy(a.NodeID1[:], key1.SerializeCompressed())
	copy(a.NodeID2[:], key2.SerializeCompressed())
	copy(a.BitcoinKey1[:], bitcoinKeyPub1.SerializeCompressed())
	copy(a.BitcoinKey2[:], bitcoinKeyPub2.SerializeCompressed())
	a.ExtraOpaqueData = opts.extraBytes

	return a
}

type fundingTxInfo struct {
	chanUtxo     *wire.OutPoint
	fundingBlock *wire.MsgBlock
	fundingTx    *wire.TxOut
}

func makeFundingTxInBlock(t *testing.T) *fundingTxInfo {
	fundingTx := wire.NewMsgTx(2)
	_, tx, err := input.GenFundingPkScript(
		bitcoinKeyPub1.SerializeCompressed(),
		bitcoinKeyPub2.SerializeCompressed(),
		int64(1000),
	)
	require.NoError(t, err)

	fundingTx.TxOut = append(fundingTx.TxOut, tx)
	chanUtxo := &wire.OutPoint{
		Hash:  fundingTx.TxHash(),
		Index: 0,
	}

	block := &wire.MsgBlock{
		Transactions: []*wire.MsgTx{fundingTx},
	}

	return &fundingTxInfo{
		chanUtxo:     chanUtxo,
		fundingBlock: block,
		fundingTx:    tx,
	}
}

func (ctx *testCtx) createRemoteChannelAnnouncement(blockHeight uint32,
	opts ...fundingTxOption) (*lnwire.ChannelAnnouncement1, error) {

	return ctx.createChannelAnnouncement(
		blockHeight, remoteKeyPriv1, remoteKeyPriv2, opts...,
	)
}

func (ctx *testCtx) createChannelAnnouncement(blockHeight uint32, key1,
	key2 *btcec.PrivateKey,
	opts ...fundingTxOption) (*lnwire.ChannelAnnouncement1, error) {
	// BOLT 7 requires node ID 1 to be the lexicographically lesser of the
	// two node keys. Sort the keys before building and signing the
	// announcement so every signature lands in the right position.
	if bytes.Compare(key1.PubKey().SerializeCompressed(),
		key2.PubKey().SerializeCompressed()) > 0 {

		key1, key2 = key2, key1
	}

	a := ctx.createAnnouncementWithoutProof(
		blockHeight, key1.PubKey(), key2.PubKey(), opts...,
	)
	var err error

	// The node signatures cover the announcement under the node keys,
	// and the bitcoin signatures cover the same digest under the bitcoin
	// keys paired with each node's position.
	sign := func(signer *btcec.PrivateKey) (lnwire.Sig, error) {
		sig, err := netann.SignAnnouncement(
			&mock.SingleSigner{Privkey: signer}, testKeyLoc, a,
		)
		if err != nil {
			return lnwire.Sig{}, err
		}

		return lnwire.NewSigFromSignature(sig)
	}

	if a.NodeSig1, err = sign(key1); err != nil {
		return nil, err
	}
	if a.NodeSig2, err = sign(key2); err != nil {
		return nil, err
	}
	if a.BitcoinSig1, err = sign(bitcoinKeyPriv1); err != nil {
		return nil, err
	}
	if a.BitcoinSig2, err = sign(bitcoinKeyPriv2); err != nil {
		return nil, err
	}

	return a, nil
}

func mockFindChannel(node *btcec.PublicKey, chanID lnwire.ChannelID) (
	*chanstate.OpenChannel, error) {

	return &chanstate.OpenChannel{}, nil
}

type testCtx struct {
	t                  *testing.T
	gossiper           *AuthenticatedGossiper
	router             *mockGraphSource
	notifier           *mockNotifier
	broadcastedMessage chan msgWithSenders
	chain              *lnmock.MockChain
}

func createTestCtx(t *testing.T, startHeight uint32, isChanPeer bool) (
	*testCtx, error) {

	// Next we'll initialize an instance of the channel router with mock
	// versions of the chain and channel notifier. As we don't need to test
	// any p2p functionality, the peer send and switch send,
	// broadcast functions won't be populated.
	notifier := newMockNotifier()
	router := newMockRouter(t, startHeight)
	chain := &lnmock.MockChain{}
	t.Cleanup(func() {
		chain.AssertExpectations(t)
	})

	db := channeldb.OpenForTesting(t, t.TempDir())

	waitingProofStore, err := channeldb.NewWaitingProofStore(db)
	if err != nil {
		return nil, err
	}

	broadcastedMessage := make(chan msgWithSenders, 10)

	isAlias := func(lnwire.ShortChannelID) bool {
		return false
	}

	signAliasUpdate := func(*lnwire.ChannelUpdate1) (*ecdsa.Signature,
		error) {

		return nil, nil
	}

	findBaseByAlias := func(lnwire.ShortChannelID) (lnwire.ShortChannelID,
		error) {

		return lnwire.ShortChannelID{}, fmt.Errorf("no base scid")
	}

	getAlias := func(lnwire.ChannelID) (lnwire.ShortChannelID, error) {
		return lnwire.ShortChannelID{}, fmt.Errorf("no peer alias")
	}

	hID := lnwire.ShortChannelID{BlockHeight: startHeight}
	channelSeries := newMockChannelGraphTimeSeries(hID)

	gossiper := New(Config{
		ChanSeries:  channelSeries,
		ChainIO:     chain,
		ChainParams: &chaincfg.MainNetParams,
		Notifier:    notifier,
		Broadcast: func(senders map[route.Vertex]struct{},
			msgs ...lnwire.Message) error {

			for _, msg := range msgs {
				broadcastedMessage <- msgWithSenders{
					msg:     msg,
					senders: senders,
				}
			}

			return nil
		},
		NotifyWhenOnline: func(target [33]byte,
			peerChan chan<- lnpeer.Peer) {

			pk, _ := btcec.ParsePubKey(target[:])
			peerChan <- &mockPeer{pk, nil, nil, atomic.Bool{}}
		},
		NotifyWhenOffline: func(_ [33]byte) <-chan struct{} {
			c := make(chan struct{})
			return c
		},
		FetchSelfAnnouncement: func() lnwire.NodeAnnouncement1 {
			return lnwire.NodeAnnouncement1{
				Timestamp: testTimestamp,
			}
		},
		UpdateSelfAnnouncement: func() (lnwire.NodeAnnouncement1,
			error) {

			return lnwire.NodeAnnouncement1{
				Timestamp: testTimestamp,
			}, nil
		},
		Graph:                 router,
		TrickleDelay:          trickleDelay,
		RetransmitTicker:      ticker.NewForce(retransmitDelay),
		RebroadcastInterval:   rebroadcastInterval,
		ProofMatureDelta:      proofMatureDelta,
		WaitingProofStore:     waitingProofStore,
		MessageStore:          newMockMessageStore(),
		RotateTicker:          ticker.NewForce(DefaultSyncerRotationInterval),
		HistoricalSyncTicker:  ticker.NewForce(DefaultHistoricalSyncInterval),
		NumActiveSyncers:      3,
		AnnSigner:             &mock.SingleSigner{Privkey: selfKeyPriv},
		SubBatchDelay:         1 * time.Millisecond,
		MinimumBatchSize:      10,
		MaxChannelUpdateBurst: DefaultMaxChannelUpdateBurst,
		ChannelUpdateInterval: DefaultChannelUpdateInterval,
		IsAlias:               isAlias,
		SignAliasUpdate:       signAliasUpdate,
		FindBaseByAlias:       findBaseByAlias,
		GetAlias:              getAlias,
		FindChannel:           mockFindChannel,
		ScidCloser:            newMockScidCloser(isChanPeer),
		BanThreshold:          DefaultBanThreshold,
	}, selfKeyDesc)

	if err := gossiper.Start(); err != nil {
		return nil, fmt.Errorf("unable to start router: %w", err)
	}

	// Mark the graph as synced in order to allow the announcements to be
	// broadcast.
	gossiper.syncMgr.markGraphSynced()

	t.Cleanup(func() {
		gossiper.Stop()
	})

	return &testCtx{
		t:                  t,
		router:             router,
		notifier:           notifier,
		gossiper:           gossiper,
		broadcastedMessage: broadcastedMessage,
		chain:              chain,
	}, nil
}

// TestProcessAnnouncement checks that mature announcements are propagated to
// the router subsystem.
func TestProcessAnnouncement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	timestamp := testTimestamp
	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	assertSenderExistence := func(sender *btcec.PublicKey, msg msgWithSenders) {
		t.Helper()

		if _, ok := msg.senders[route.NewVertex(sender)]; !ok {
			t.Fatalf("sender=%x not present in %v",
				sender.SerializeCompressed(), spew.Sdump(msg))
		}
	}

	nodePeer := &mockPeer{remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{}}

	// First, we'll craft a valid remote channel announcement and send it to
	// the gossiper so that it can be processed.
	ca, err := tCtx.createRemoteChannelAnnouncement(0)
	require.NoError(t, err, "can't create channel announcement")

	err = mustProcess(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ca, nodePeer,
		),
	)
	require.NoError(t, err, "can't process remote announcement")

	// The announcement should be broadcast and included in our local view
	// of the graph.
	select {
	case msg := <-tCtx.broadcastedMessage:
		assertSenderExistence(nodePeer.IdentityKey(), msg)
	case <-time.After(2 * trickleDelay):
		t.Fatal("announcement wasn't proceeded")
	}

	if len(tCtx.router.infos) != 1 {
		t.Fatalf("edge wasn't added to router: %v", err)
	}

	// We'll craft an invalid channel update, setting no message flags.
	ua, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create update announcement")
	ua.MessageFlags = 0

	// We send an invalid channel update and expect it to fail.
	err = mustProcess(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ua, nodePeer,
		),
	)
	require.ErrorContains(t, err, "max htlc flag not set for channel "+
		"update")

	// We should not broadcast the channel update.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("gossiper should not have broadcast channel update")
	case <-time.After(2 * trickleDelay):
	}

	// We'll then craft the channel policy of the remote party and also send
	// it to the gossiper.
	ua, err = createUpdateAnnouncement(0, 0, remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create update announcement")

	err = mustProcess(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ua, nodePeer,
		),
	)
	require.NoError(t, err, "can't process remote announcement")

	// The channel policy should be broadcast to the rest of the network.
	select {
	case msg := <-tCtx.broadcastedMessage:
		assertSenderExistence(nodePeer.IdentityKey(), msg)
	case <-time.After(2 * trickleDelay):
		t.Fatal("announcement wasn't proceeded")
	}

	if len(tCtx.router.edges) != 1 {
		t.Fatalf("edge update wasn't added to router: %v", err)
	}

	// Finally, we'll craft the remote party's node announcement.
	na, err := createNodeAnnouncement(remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create node announcement")

	err = mustProcess(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, na, nodePeer,
		),
	)
	require.NoError(t, err, "can't process remote announcement")

	// It should also be broadcast to the network and included in our local
	// view of the graph.
	select {
	case msg := <-tCtx.broadcastedMessage:
		assertSenderExistence(nodePeer.IdentityKey(), msg)
	case <-time.After(2 * trickleDelay):
		t.Fatal("announcement wasn't proceeded")
	}

	if len(tCtx.router.nodes) != 1 {
		t.Fatalf("node wasn't added to router: %v", err)
	}
}

// TestPrematureAnnouncement checks that premature announcements are not
// propagated to the router subsystem.
func TestPrematureAnnouncement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	timestamp := testTimestamp

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	_, err = createNodeAnnouncement(remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create node announcement")

	nodePeer := &mockPeer{remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{}}

	// Pretending that we receive the valid channel announcement from
	// remote side, but block height of this announcement is greater than
	// highest know to us, for that reason it should be ignored and not
	// added to the router.
	ca, err := tCtx.createRemoteChannelAnnouncement(
		1, withFundingTxPrep(fundingTxPrepTypeNone),
	)
	require.NoError(t, err, "can't create channel announcement")

	_ = mustProcess(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ca, nodePeer,
		),
	)

	if len(tCtx.router.infos) != 0 {
		t.Fatal("edge was added to router")
	}
}

// TestSignatureAnnouncementLocalFirst ensures that the AuthenticatedGossiper
// properly processes partial and fully announcement signatures message.
func TestSignatureAnnouncementLocalFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	// Set up a channel that we can use to inspect the messages sent
	// directly from the gossiper.
	sentMsgs := make(chan lnwire.Message, 10)
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(
		target [33]byte, peerChan chan<- lnpeer.Peer) {

		pk, _ := btcec.ParsePubKey(target[:])

		select {
		case peerChan <- &mockPeer{
			pk, sentMsgs, tCtx.gossiper.quit, atomic.Bool{},
		}:
		case <-tCtx.gossiper.quit:
		}
	}

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")
	remotePeer := &mockPeer{
		remoteKey, sentMsgs, tCtx.gossiper.quit, atomic.Bool{},
	}

	// Recreate lightning network topology. Initialize router with channel
	// between two nodes.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	require.NoError(t, err, "unable to process channel ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.NoError(t, err, "unable to process channel update")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.nodeAnn1,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// The local ChannelUpdate should now be sent directly to the remote peer,
	// such that the edge can be used for routing, regardless if this channel
	// is announced or not (private channel).
	select {
	case msg := <-sentMsgs:
		assertMessage(t, batch.chanUpdAnn1, msg)
	case <-time.After(1 * time.Second):
		t.Fatal("gossiper did not send channel update to peer")
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process channel update")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Pretending that we receive local channel announcement from funding
	// manager, thereby kick off the announcement exchange process.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	require.NoError(t, err, "unable to process local proof")

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("announcements were broadcast")
	case <-time.After(2 * trickleDelay):
	}

	number := 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 1 {
		t.Fatal("wrong number of objects in storage")
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process remote proof")

	for i := 0; i < 5; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(time.Second):
			t.Fatal("announcement wasn't broadcast")
		}
	}

	number = 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil && err != channeldb.ErrWaitingProofNotFound {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 0 {
		t.Fatal("waiting proof should be removed from storage")
	}
}

// TestOrphanSignatureAnnouncement ensures that the gossiper properly
// processes announcement with unknown channel ids.
func TestOrphanSignatureAnnouncement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	// Set up a channel that we can use to inspect the messages sent
	// directly from the gossiper.
	sentMsgs := make(chan lnwire.Message, 10)
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(
		target [33]byte, peerChan chan<- lnpeer.Peer) {

		pk, _ := btcec.ParsePubKey(target[:])

		select {
		case peerChan <- &mockPeer{
			pk, sentMsgs, tCtx.gossiper.quit, atomic.Bool{},
		}:
		case <-tCtx.gossiper.quit:
		}
	}

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")
	remotePeer := &mockPeer{
		remoteKey, sentMsgs, tCtx.gossiper.quit, atomic.Bool{},
	}

	// Pretending that we receive local channel announcement from funding
	// manager, thereby kick off the announcement exchange process, in
	// this case the announcement should be added in the orphan batch
	// because we haven't announce the channel yet.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	require.NoError(t, err, "unable to proceed announcement")

	number := 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 1 {
		t.Fatal("wrong number of objects in storage")
	}

	// Recreate lightning network topology. Initialize router with channel
	// between two nodes.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))

	require.NoError(t, err, "unable to process")

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.NoError(t, err, "unable to process")

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.nodeAnn1,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// The local ChannelUpdate should now be sent directly to the remote peer,
	// such that the edge can be used for routing, regardless if this channel
	// is announced or not (private channel).
	select {
	case msg := <-sentMsgs:
		assertMessage(t, batch.chanUpdAnn1, msg)
	case <-time.After(1 * time.Second):
		t.Fatal("gossiper did not send channel update to peer")
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// After that we process local announcement, and waiting to receive
	// the channel announcement.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	require.NoError(t, err, "unable to process")

	// The local proof should be sent to the remote peer.
	select {
	case msg := <-sentMsgs:
		assertMessage(t, batch.localProofAnn, msg)
	case <-time.After(2 * time.Second):
		t.Fatalf("local proof was not sent to peer")
	}

	// And since both remote and local announcements are processed, we
	// should be broadcasting the final channel announcements.
	for i := 0; i < 5; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(time.Second):
			t.Fatal("announcement wasn't broadcast")
		}
	}

	number = 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(p *channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 0 {
		t.Fatalf("wrong number of objects in storage: %v", number)
	}
}

// TestOrphanSignatureAnnouncementZeroConf ensures that orphan proofs for a
// zero-conf channel are only admitted after confirmation and under the real
// on-chain SCID.
func TestOrphanSignatureAnnouncementZeroConf(t *testing.T) {
	t.Parallel()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	channel := &chanstate.OpenChannel{
		ChanType:       chanstate.ZeroConfBit,
		ShortChannelID: lnwire.ShortChannelID{TxIndex: 2},
	}
	channelID := lnwire.ChannelID{1}
	tCtx.gossiper.cfg.FindChannel = func(node *btcec.PublicKey,
		chanID lnwire.ChannelID) (*chanstate.OpenChannel, error) {

		require.True(t, node.IsEqual(remoteKeyPriv1.PubKey()))
		require.Equal(t, channelID, chanID)
		return channel, nil
	}
	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), make(chan lnwire.Message, 1),
		tCtx.gossiper.quit, atomic.Bool{},
	}
	proofAnn := &lnwire.AnnounceSignatures1{ChannelID: channelID}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), proofAnn, remotePeer,
	))
	require.ErrorContains(t, err, "zero-conf channel is not confirmed")

	proof := channeldb.NewWaitingProof(true, proofAnn)
	_, err = tCtx.gossiper.cfg.WaitingProofStore.Get(proof.Key())
	require.ErrorIs(t, err, channeldb.ErrWaitingProofNotFound)

	realScid := lnwire.ShortChannelID{TxIndex: 1}
	channel.SetConfirmedScidForStore(realScid)
	proofAnn.ShortChannelID = realScid

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), proofAnn, remotePeer,
	))
	require.NoError(t, err)

	proof = channeldb.NewWaitingProof(true, proofAnn)
	stored, err := tCtx.gossiper.cfg.WaitingProofStore.Get(proof.Key())
	require.NoError(t, err)
	require.NotNil(t, stored)
}

// TestOrphanSignatureAnnouncementZeroConfChainVerification ensures that an
// orphan announcement signature for a public zero-conf channel arriving before
// MarkRealScid is admitted when its advertised SCID resolves on chain to the
// channel's funding outpoint, while invalid or historical SCIDs and private
// channels are rejected.
func TestOrphanSignatureAnnouncementZeroConfChainVerification(t *testing.T) {
	t.Parallel()

	const (
		broadcastHeight = uint32(100)
		fundingOutIdx   = uint32(1)
	)
	bestHeight := broadcastHeight + proofMatureDelta + 10

	fundingTx := wire.NewMsgTx(2)
	fundingTx.AddTxOut(&wire.TxOut{Value: 100_000})
	fundingTx.AddTxOut(&wire.TxOut{Value: 200_000})
	otherTx := wire.NewMsgTx(2)
	otherTx.AddTxOut(&wire.TxOut{Value: 50_000})

	blockHash := chainhash.Hash{0xaa, 0xbb}
	block := &wire.MsgBlock{
		Transactions: []*wire.MsgTx{otherTx, fundingTx},
	}

	channelID := lnwire.ChannelID{7}
	makeChannel := func(flags lnwire.FundingFlag) *chanstate.OpenChannel {
		return &chanstate.OpenChannel{
			ChanType:               chanstate.ZeroConfBit,
			ChannelFlags:           flags,
			FundingBroadcastHeight: broadcastHeight,
			FundingOutpoint: wire.OutPoint{
				Hash:  fundingTx.TxHash(),
				Index: fundingOutIdx,
			},
			ShortChannelID: lnwire.ShortChannelID{
				BlockHeight: 16_000_000,
				TxIndex:     2,
			},
		}
	}

	testCases := []struct {
		name      string
		flags     lnwire.FundingFlag
		scid      lnwire.ShortChannelID
		mockChain func(*lnmock.MockChain)
		wantErr   string
	}{
		{
			name:  "valid confirmed scid before MarkRealScid",
			flags: lnwire.FFAnnounceChannel,
			scid: lnwire.ShortChannelID{
				BlockHeight: broadcastHeight,
				TxIndex:     1,
				TxPosition:  uint16(fundingOutIdx),
			},
			mockChain: func(c *lnmock.MockChain) {
				c.On(
					"GetBlockHash", int64(broadcastHeight),
				).Return(&blockHash, nil).Once()
				c.On("GetBlock", &blockHash).
					Return(block, nil).Once()
			},
		},
		{
			name:  "sentinel zero block height rejected",
			flags: lnwire.FFAnnounceChannel,
			scid: lnwire.ShortChannelID{
				BlockHeight: 0,
				TxIndex:     1,
				TxPosition:  uint16(fundingOutIdx),
			},
			wantErr: "zero-conf channel is not confirmed",
		},
		{
			name:  "private zero-conf channel rejected",
			flags: 0,
			scid: lnwire.ShortChannelID{
				BlockHeight: broadcastHeight,
				TxIndex:     1,
				TxPosition:  uint16(fundingOutIdx),
			},
			wantErr: "zero-conf channel is not public",
		},
		{
			name:  "pre-broadcast historical height rejected",
			flags: lnwire.FFAnnounceChannel,
			scid: lnwire.ShortChannelID{
				BlockHeight: broadcastHeight -
					zeroConfBroadcastHeightCushion - 1,
				TxIndex:    1,
				TxPosition: uint16(fundingOutIdx),
			},
			wantErr: "precedes channel broadcast height",
		},
		{
			name:  "mismatched output index rejected",
			flags: lnwire.FFAnnounceChannel,
			scid: lnwire.ShortChannelID{
				BlockHeight: broadcastHeight,
				TxIndex:     1,
				TxPosition:  0,
			},
			wantErr: "does not match channel funding output index",
		},
		{
			name:  "mismatched funding txid rejected",
			flags: lnwire.FFAnnounceChannel,
			scid: lnwire.ShortChannelID{
				BlockHeight: broadcastHeight,
				TxIndex:     0,
				TxPosition:  uint16(fundingOutIdx),
			},
			mockChain: func(c *lnmock.MockChain) {
				c.On(
					"GetBlockHash", int64(broadcastHeight),
				).Return(&blockHash, nil).Once()
				c.On("GetBlock", &blockHash).
					Return(block, nil).Once()
			},
			wantErr: "does not match channel funding txid",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tCtx, err := createTestCtx(t, bestHeight, false)
			require.NoError(t, err, "can't create context")

			channel := makeChannel(tc.flags)
			tCtx.gossiper.cfg.FindChannel = func(
				node *btcec.PublicKey,
				chanID lnwire.ChannelID) (
				*chanstate.OpenChannel, error) {

				require.True(
					t, node.IsEqual(
						remoteKeyPriv1.PubKey(),
					),
				)
				require.Equal(t, channelID, chanID)

				return channel, nil
			}
			if tc.mockChain != nil {
				tc.mockChain(tCtx.chain)
			}

			remotePeer := &mockPeer{
				remoteKeyPriv1.PubKey(),
				make(chan lnwire.Message, 1),
				tCtx.gossiper.quit, atomic.Bool{},
			}
			proofAnn := &lnwire.AnnounceSignatures1{
				ChannelID:      channelID,
				ShortChannelID: tc.scid,
			}

			err = mustProcess(
				t, tCtx.gossiper.ProcessRemoteAnnouncement(
					t.Context(), proofAnn, remotePeer,
				),
			)
			proof := channeldb.NewWaitingProof(true, proofAnn)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				_, err = tCtx.gossiper.cfg.WaitingProofStore.
					Get(proof.Key())
				require.ErrorIs(
					t, err,
					channeldb.ErrWaitingProofNotFound,
				)

				return
			}

			require.NoError(t, err)
			stored, err := tCtx.gossiper.cfg.WaitingProofStore.Get(
				proof.Key(),
			)
			require.NoError(t, err)
			require.NotNil(t, stored)
		})
	}
}

// TestOrphanSignatureAnnouncementProofPoisoning ensures that a peer cannot
// seed another channel's proof key and that the legitimate peer can still use
// that key afterward.
func TestOrphanSignatureAnnouncementProofPoisoning(t *testing.T) {
	t.Parallel()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	targetScid := lnwire.ShortChannelID{TxIndex: 1}
	channelID := lnwire.ChannelID{1}
	attackerChannel := &chanstate.OpenChannel{
		ShortChannelID: lnwire.ShortChannelID{TxIndex: 2},
	}
	tCtx.gossiper.cfg.FindChannel = func(node *btcec.PublicKey,
		chanID lnwire.ChannelID) (*chanstate.OpenChannel, error) {

		require.True(t, node.IsEqual(remoteKeyPriv1.PubKey()))
		require.Equal(t, channelID, chanID)
		return attackerChannel, nil
	}

	const announceSignaturesFixedSize = 32 + 8 + 64 + 64
	proofAnn := &lnwire.AnnounceSignatures1{
		ShortChannelID: targetScid,
		ChannelID:      channelID,
		ExtraOpaqueData: bytes.Repeat(
			[]byte{
				1,
			},
			lnwire.MaxMsgBody-announceSignaturesFixedSize,
		),
	}
	serializedSize, err := proofAnn.SerializedSize()
	require.NoError(t, err)
	require.EqualValues(
		t, lnwire.MaxMsgBody+lnwire.MessageTypeSize, serializedSize,
	)
	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), make(chan lnwire.Message, 1),
		tCtx.gossiper.quit, atomic.Bool{},
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), proofAnn, remotePeer,
	))
	require.ErrorContains(t, err, "short channel ID does not match channel")

	proof := channeldb.NewWaitingProof(true, proofAnn)
	_, err = tCtx.gossiper.cfg.WaitingProofStore.Get(proof.Key())
	require.ErrorIs(t, err, channeldb.ErrWaitingProofNotFound)

	legitimateChannel := &chanstate.OpenChannel{
		ShortChannelID: targetScid,
	}
	tCtx.gossiper.cfg.FindChannel = func(node *btcec.PublicKey,
		chanID lnwire.ChannelID) (*chanstate.OpenChannel, error) {

		require.True(t, node.IsEqual(remoteKeyPriv1.PubKey()))
		require.Equal(t, channelID, chanID)
		return legitimateChannel, nil
	}
	proofAnn.ExtraOpaqueData = nil

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), proofAnn, remotePeer,
	))
	require.NoError(t, err)

	proof = channeldb.NewWaitingProof(true, proofAnn)
	stored, err := tCtx.gossiper.cfg.WaitingProofStore.Get(proof.Key())
	require.NoError(t, err)
	require.NotNil(t, stored)
}

// TestSignatureAnnouncementRetryAtStartup tests that if we restart the
// gossiper, it will retry sending the AnnounceSignatures to the peer if it did
// not succeed before shutting down, and the full channel proof is not yet
// assembled.
func TestSignatureAnnouncementRetryAtStartup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")

	// Set up a channel to intercept the messages sent to the remote peer.
	sentToPeer := make(chan lnwire.Message, 1)
	remotePeer := &mockPeer{
		remoteKey, sentToPeer, tCtx.gossiper.quit, atomic.Bool{},
	}

	// Since the reliable send to the remote peer of the local channel proof
	// requires a notification when the peer comes online, we'll capture the
	// channel through which it gets sent to control exactly when to
	// dispatch it.
	notifyPeers := make(chan chan<- lnpeer.Peer, 1)
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(peer [33]byte,
		connectedChan chan<- lnpeer.Peer) {

		notifyPeers <- connectedChan
	}

	// Recreate lightning network topology. Initialize router with channel
	// between two nodes.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	require.NoError(t, err, "unable to process channel ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Pretending that we receive local channel announcement from funding
	// manager, thereby kick off the announcement exchange process.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}

	// The gossiper should register for a notification for when the peer is
	// online.
	select {
	case <-notifyPeers:
	case <-time.After(2 * time.Second):
		t.Fatalf("gossiper did not ask to get notified when " +
			"peer is online")
	}

	// The proof should not be broadcast yet since we're still missing the
	// remote party's.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("announcements were broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// And it shouldn't be sent to the peer either as they are offline.
	select {
	case msg := <-sentToPeer:
		t.Fatalf("received unexpected message: %v", spew.Sdump(msg))
	case <-time.After(time.Second):
	}

	number := 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 1 {
		t.Fatal("wrong number of objects in storage")
	}

	// Restart the gossiper and restore its original NotifyWhenOnline and
	// NotifyWhenOffline methods. This should trigger a new attempt to send
	// the message to the peer.
	require.NoError(t, tCtx.gossiper.Stop())

	isAlias := func(lnwire.ShortChannelID) bool {
		return false
	}

	signAliasUpdate := func(*lnwire.ChannelUpdate1) (*ecdsa.Signature,
		error) {

		return nil, nil
	}

	findBaseByAlias := func(lnwire.ShortChannelID) (lnwire.ShortChannelID,
		error) {

		return lnwire.ShortChannelID{}, fmt.Errorf("no base scid")
	}

	getAlias := func(lnwire.ChannelID) (lnwire.ShortChannelID, error) {
		return lnwire.ShortChannelID{}, fmt.Errorf("no peer alias")
	}

	//nolint:ll
	gossiper := New(Config{
		ChainParams:            &chaincfg.MainNetParams,
		Notifier:               tCtx.gossiper.cfg.Notifier,
		Broadcast:              tCtx.gossiper.cfg.Broadcast,
		NotifyWhenOnline:       tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline,
		NotifyWhenOffline:      tCtx.gossiper.reliableSender.cfg.NotifyWhenOffline,
		FetchSelfAnnouncement:  tCtx.gossiper.cfg.FetchSelfAnnouncement,
		UpdateSelfAnnouncement: tCtx.gossiper.cfg.UpdateSelfAnnouncement,
		Graph:                  tCtx.gossiper.cfg.Graph,
		TrickleDelay:           trickleDelay,
		RetransmitTicker:       ticker.NewForce(retransmitDelay),
		RebroadcastInterval:    rebroadcastInterval,
		ProofMatureDelta:       proofMatureDelta,
		WaitingProofStore:      tCtx.gossiper.cfg.WaitingProofStore,
		MessageStore:           tCtx.gossiper.cfg.MessageStore,
		RotateTicker:           ticker.NewForce(DefaultSyncerRotationInterval),
		HistoricalSyncTicker:   ticker.NewForce(DefaultHistoricalSyncInterval),
		NumActiveSyncers:       3,
		MinimumBatchSize:       10,
		SubBatchDelay:          time.Second * 5,
		IsAlias:                isAlias,
		SignAliasUpdate:        signAliasUpdate,
		FindBaseByAlias:        findBaseByAlias,
		GetAlias:               getAlias,
	}, &keychain.KeyDescriptor{
		PubKey:     tCtx.gossiper.selfKey,
		KeyLocator: tCtx.gossiper.selfKeyLoc,
	})
	require.NoError(t, err, "unable to recreate gossiper")
	if err := gossiper.Start(); err != nil {
		t.Fatalf("unable to start recreated gossiper: %v", err)
	}
	defer gossiper.Stop()

	// Mark the graph as synced in order to allow the announcements to be
	// broadcast.
	gossiper.syncMgr.markGraphSynced()

	tCtx.gossiper = gossiper
	remotePeer.quit = tCtx.gossiper.quit

	// After starting up, the gossiper will see that it has a proof in the
	// WaitingProofStore, and will retry sending its part to the remote.
	// It should register for a notification for when the peer is online.
	var peerChan chan<- lnpeer.Peer
	select {
	case peerChan = <-notifyPeers:
	case <-time.After(2 * time.Second):
		t.Fatalf("gossiper did not ask to get notified when " +
			"peer is online")
	}

	// Notify that peer is now online. This should allow the proof to be
	// sent.
	peerChan <- remotePeer

out:
	for {
		select {
		case msg := <-sentToPeer:
			// Since the ChannelUpdate will also be resent as it is
			// sent reliably, we'll need to filter it out.
			if _, ok := msg.(*lnwire.AnnounceSignatures1); !ok {
				continue
			}

			assertMessage(t, batch.localProofAnn, msg)
			break out
		case <-time.After(2 * time.Second):
			t.Fatalf("gossiper did not send message when peer " +
				"came online")
		}
	}

	// Now exchanging the remote channel proof, the channel announcement
	// broadcast should continue as normal.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}

	select {
	case <-tCtx.broadcastedMessage:
	case <-time.After(time.Second):
		t.Fatal("announcement wasn't broadcast")
	}

	number = 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil && err != channeldb.ErrWaitingProofNotFound {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 0 {
		t.Fatal("waiting proof should be removed from storage")
	}
}

// TestSignatureAnnouncementFullProofWhenRemoteProof tests that if a remote
// proof is received when we already have the full proof, the gossiper will send
// the full proof (ChannelAnnouncement) to the remote peer.
func TestSignatureAnnouncementFullProofWhenRemoteProof(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")

	// Set up a channel we can use to inspect messages sent by the
	// gossiper to the remote peer.
	sentToPeer := make(chan lnwire.Message, 1)
	remotePeer := &mockPeer{
		remoteKey, sentToPeer, tCtx.gossiper.quit, atomic.Bool{},
	}

	// Override NotifyWhenOnline to return the remote peer which we expect
	// meesages to be sent to.
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(peer [33]byte,
		peerChan chan<- lnpeer.Peer) {

		peerChan <- remotePeer
	}

	// Recreate lightning network topology. Initialize router with channel
	// between two nodes.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	require.NoError(t, err, "unable to process channel ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.NoError(t, err, "unable to process channel update")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	select {
	case msg := <-sentToPeer:
		assertMessage(t, batch.chanUpdAnn1, msg)
	case <-time.After(2 * time.Second):
		t.Fatal("gossiper did not send channel update to remove peer")
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.nodeAnn1,
	))
	if err != nil {
		t.Fatalf("unable to process node ann:%v", err)
	}
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process channel update")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Pretending that we receive local channel announcement from funding
	// manager, thereby kick off the announcement exchange process.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	require.NoError(t, err, "unable to process local proof")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process remote proof")

	// We expect the gossiper to send this message to the remote peer.
	select {
	case msg := <-sentToPeer:
		assertMessage(t, batch.localProofAnn, msg)
	case <-time.After(2 * time.Second):
		t.Fatal("did not send local proof to peer")
	}

	// All channel and node announcements should be broadcast.
	for i := 0; i < 5; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(time.Second):
			t.Fatal("announcement wasn't broadcast")
		}
	}

	number := 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil && err != channeldb.ErrWaitingProofNotFound {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 0 {
		t.Fatal("waiting proof should be removed from storage")
	}

	// Now give the gossiper the remote proof yet again. This should
	// trigger a send of the full ChannelAnnouncement.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process remote proof")

	// We expect the gossiper to send this message to the remote peer.
	select {
	case msg := <-sentToPeer:
		_, ok := msg.(*lnwire.ChannelAnnouncement1)
		if !ok {
			t.Fatalf("expected ChannelAnnouncement1, instead got "+
				"%T", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not send local proof to peer")
	}
}

// TestDeDuplicatedAnnouncements ensures that the deDupedAnnouncements struct
// properly stores and delivers the set of de-duplicated announcements.
func TestDeDuplicatedAnnouncements(t *testing.T) {
	t.Parallel()

	timestamp := testTimestamp
	announcements := deDupedAnnouncements{}
	announcements.Reset()
	ctx, err := createTestCtx(t, 0, false)
	require.NoError(t, err)

	// Ensure that after new deDupedAnnouncements struct is created and
	// reset that storage of each announcement type is empty.
	if len(announcements.channelAnnouncements) != 0 {
		t.Fatal("channel announcements map not empty after reset")
	}
	if len(announcements.channelUpdates) != 0 {
		t.Fatal("channel updates map not empty after reset")
	}
	if len(announcements.nodeAnnouncements) != 0 {
		t.Fatal("node announcements map not empty after reset")
	}

	// Ensure that remote channel announcements are properly stored
	// and de-duplicated.
	ca, err := ctx.createRemoteChannelAnnouncement(
		0, withFundingTxPrep(fundingTxPrepTypeNone),
	)
	require.NoError(t, err, "can't create remote channel announcement")

	nodePeer := &mockPeer{bitcoinKeyPub2, nil, nil, atomic.Bool{}}
	announcements.AddMsgs(networkMsg{
		msg:    ca,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.channelAnnouncements) != 1 {
		t.Fatal("new channel announcement not stored in batch")
	}

	// We'll create a second instance of the same announcement with the
	// same channel ID. Adding this shouldn't cause an increase in the
	// number of items as they should be de-duplicated.
	ca2, err := ctx.createRemoteChannelAnnouncement(
		0, withFundingTxPrep(fundingTxPrepTypeNone),
	)
	require.NoError(t, err, "can't create remote channel announcement")
	announcements.AddMsgs(networkMsg{
		msg:    ca2,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.channelAnnouncements) != 1 {
		t.Fatal("channel announcement not replaced in batch")
	}

	// Next, we'll ensure that channel update announcements are properly
	// stored and de-duplicated. We do this by creating two updates
	// announcements with the same short ID and flag.
	ua, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create update announcement")
	announcements.AddMsgs(networkMsg{
		msg:    ua,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.channelUpdates) != 1 {
		t.Fatal("new channel update not stored in batch")
	}

	// Adding the very same announcement shouldn't cause an increase in the
	// number of ChannelUpdate announcements stored.
	ua2, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create update announcement")
	announcements.AddMsgs(networkMsg{
		msg:    ua2,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.channelUpdates) != 1 {
		t.Fatal("channel update not replaced in batch")
	}

	// Adding an announcement with a later timestamp should replace the
	// stored one.
	ua3, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, timestamp+1)
	require.NoError(t, err, "can't create update announcement")
	announcements.AddMsgs(networkMsg{
		msg:    ua3,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.channelUpdates) != 1 {
		t.Fatal("channel update not replaced in batch")
	}

	assertChannelUpdate := func(channelUpdate *lnwire.ChannelUpdate1) {
		channelKey := channelUpdateID{
			ua3.ShortChannelID,
			ua3.ChannelFlags,
		}

		mws, ok := announcements.channelUpdates[channelKey]
		if !ok {
			t.Fatal("channel update not in batch")
		}
		if mws.msg != channelUpdate {
			t.Fatalf("expected channel update %v, got %v)",
				channelUpdate, mws.msg)
		}
	}

	// Check that ua3 is the currently stored channel update.
	assertChannelUpdate(ua3)

	// Adding a channel update with an earlier timestamp should NOT
	// replace the one stored.
	ua4, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create update announcement")
	announcements.AddMsgs(networkMsg{
		msg:    ua4,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.channelUpdates) != 1 {
		t.Fatal("channel update not in batch")
	}
	assertChannelUpdate(ua3)

	// Next well ensure that node announcements are properly de-duplicated.
	// We'll first add a single instance with a node's private key.
	na, err := createNodeAnnouncement(remoteKeyPriv1, timestamp)
	require.NoError(t, err, "can't create node announcement")
	announcements.AddMsgs(networkMsg{
		msg:    na,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.nodeAnnouncements) != 1 {
		t.Fatal("new node announcement not stored in batch")
	}

	// We'll now add another node to the batch.
	na2, err := createNodeAnnouncement(remoteKeyPriv2, timestamp)
	require.NoError(t, err, "can't create node announcement")
	announcements.AddMsgs(networkMsg{
		msg:    na2,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.nodeAnnouncements) != 2 {
		t.Fatal("second node announcement not stored in batch")
	}

	// Adding a new instance of the _same_ node shouldn't increase the size
	// of the node ann batch.
	na3, err := createNodeAnnouncement(remoteKeyPriv2, timestamp)
	require.NoError(t, err, "can't create node announcement")
	announcements.AddMsgs(networkMsg{
		msg:    na3,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.nodeAnnouncements) != 2 {
		t.Fatal("second node announcement not replaced in batch")
	}

	// Ensure that node announcement with different pointer to same public
	// key is still de-duplicated.
	newNodeKeyPointer := remoteKeyPriv2
	na4, err := createNodeAnnouncement(newNodeKeyPointer, timestamp)
	require.NoError(t, err, "can't create node announcement")
	announcements.AddMsgs(networkMsg{
		msg:    na4,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.nodeAnnouncements) != 2 {
		t.Fatal("second node announcement not replaced again in batch")
	}

	// Ensure that node announcement with increased timestamp replaces
	// what is currently stored.
	na5, err := createNodeAnnouncement(remoteKeyPriv2, timestamp+1)
	require.NoError(t, err, "can't create node announcement")
	announcements.AddMsgs(networkMsg{
		msg:    na5,
		peer:   nodePeer,
		source: nodePeer.IdentityKey(),
	})
	if len(announcements.nodeAnnouncements) != 2 {
		t.Fatal("node announcement not replaced in batch")
	}
	nodeID := route.NewVertex(remoteKeyPriv2.PubKey())
	stored, ok := announcements.nodeAnnouncements[nodeID]
	if !ok {
		t.Fatalf("node announcement not found in batch")
	}
	if stored.msg != na5 {
		t.Fatalf("expected de-duped node announcement to be %v, got %v",
			na5, stored.msg)
	}

	// Ensure that announcement batch delivers channel announcements,
	// channel updates, and node announcements in proper order.
	batch := announcements.Emit()
	if batch.length() != 4 {
		t.Fatal("announcement batch incorrect length")
	}

	if !reflect.DeepEqual(batch.localMsgs[0].msg, ca2) {
		t.Fatalf("channel announcement not first in batch: got %v, "+
			"expected %v", spew.Sdump(batch.localMsgs[0].msg),
			spew.Sdump(ca2))
	}

	if !reflect.DeepEqual(batch.localMsgs[1].msg, ua3) {
		t.Fatalf("channel update not next in batch: got %v, "+
			"expected %v", spew.Sdump(batch.localMsgs[1].msg),
			spew.Sdump(ua2))
	}

	// We'll ensure that both node announcements are present. We check both
	// indexes as due to the randomized order of map iteration they may be
	// in either place.
	if !reflect.DeepEqual(batch.localMsgs[2].msg, na) &&
		!reflect.DeepEqual(batch.localMsgs[3].msg, na) {

		t.Fatalf("first node announcement not in last part of batch: "+
			"got %v, expected %v", batch.localMsgs[2].msg,
			na)
	}
	if !reflect.DeepEqual(batch.localMsgs[2].msg, na5) &&
		!reflect.DeepEqual(batch.localMsgs[3].msg, na5) {

		t.Fatalf("second node announcement not in last part of batch: "+
			"got %v, expected %v", batch.localMsgs[3].msg,
			na5)
	}

	// Ensure that after reset, storage of each announcement type
	// in deDupedAnnouncements struct is empty again.
	announcements.Reset()
	if len(announcements.channelAnnouncements) != 0 {
		t.Fatal("channel announcements map not empty after reset")
	}
	if len(announcements.channelUpdates) != 0 {
		t.Fatal("channel updates map not empty after reset")
	}
	if len(announcements.nodeAnnouncements) != 0 {
		t.Fatal("node announcements map not empty after reset")
	}
}

// TestForwardPrivateNodeAnnouncement ensures that we do not forward node
// announcements for nodes who do not intend to publicly advertise themselves.
func TestForwardPrivateNodeAnnouncement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const (
		startingHeight = 100
		timestamp      = 123456
	)

	tCtx, err := createTestCtx(t, startingHeight, false)
	require.NoError(t, err, "can't create context")

	// We'll start off by processing a channel announcement without a proof
	// (i.e., an unadvertised channel), followed by a node announcement for
	// this same channel announcement.
	chanAnn := tCtx.createAnnouncementWithoutProof(
		startingHeight-2, selfKeyDesc.PubKey, remoteKeyPub1,
	)
	pubKey := remoteKeyPriv1.PubKey()

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(chanAnn))
	if err != nil {
		t.Fatalf("unable to process local announcement: %v", err)
	}

	// The gossiper should not broadcast the announcement due to it not
	// having its announcement signatures.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("gossiper should not have broadcast channel announcement")
	case <-time.After(2 * trickleDelay):
	}

	nodeAnn, err := createNodeAnnouncement(remoteKeyPriv1, timestamp)
	require.NoError(t, err, "unable to create node announcement")

	_ = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		nodeAnn,
	))

	// The gossiper should also not broadcast the node announcement due to
	// it not being part of any advertised channels.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("gossiper should not have broadcast node announcement")
	case <-time.After(2 * trickleDelay):
	}

	// Now, we'll attempt to forward the NodeAnnouncement1 for the same node
	// by opening a public channel on the network. We'll create a
	// ChannelAnnouncement and hand it off to the gossiper in order to
	// process it.
	remoteChanAnn, err := tCtx.createRemoteChannelAnnouncement(
		startingHeight - 1,
	)
	require.NoError(t, err, "unable to create remote channel announcement")
	peer := &mockPeer{pubKey, nil, nil, atomic.Bool{}}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, remoteChanAnn, peer,
	))
	if err != nil {
		t.Fatalf("unable to process remote announcement: %v", err)
	}

	select {
	case <-tCtx.broadcastedMessage:
	case <-time.After(2 * trickleDelay):
		t.Fatal("gossiper should have broadcast the channel announcement")
	}

	// We'll recreate the NodeAnnouncement1 with an updated timestamp to
	// prevent a stale update. The NodeAnnouncement1 should now be
	// forwarded.
	nodeAnn, err = createNodeAnnouncement(remoteKeyPriv1, timestamp+1)
	require.NoError(t, err, "unable to create node announcement")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, nodeAnn, peer,
	))
	if err != nil {
		t.Fatalf("unable to process remote announcement: %v", err)
	}

	select {
	case <-tCtx.broadcastedMessage:
	case <-time.After(2 * trickleDelay):
		t.Fatal("gossiper should have broadcast the node announcement")
	}
}

// TestRejectZombieEdge ensures that we properly reject any announcements for
// zombie edges.
func TestRejectZombieEdge(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// We'll start by creating our test context with a batch of
	// announcements.
	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "unable to create test context")

	batch, err := tCtx.createRemoteAnnouncements(0)
	require.NoError(t, err, "unable to create announcements")
	remotePeer := &mockPeer{pk: remoteKeyPriv2.PubKey()}

	// processAnnouncements is a helper closure we'll use to test that we
	// properly process/reject announcements based on whether they're for a
	// zombie edge or not.
	processAnnouncements := func(isZombie bool) {
		t.Helper()

		errChan := tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, batch.chanAnn, remotePeer,
		)
		err := mustProcess(t, errChan)
		if isZombie && err != nil {
			t.Fatalf("expected to reject live channel "+
				"announcement with nil error: %v", err)
		}
		if !isZombie && err != nil {
			t.Fatalf("expected to process live channel "+
				"announcement: %v", err)
		}
		select {
		case <-tCtx.broadcastedMessage:
			if isZombie {
				t.Fatal("expected to not broadcast zombie " +
					"channel announcement")
			}
		case <-time.After(2 * trickleDelay):
			if !isZombie {
				t.Fatal("expected to broadcast live channel " +
					"announcement")
			}
		}

		errChan = tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, batch.chanUpdAnn2, remotePeer,
		)
		err = mustProcess(t, errChan)
		if isZombie && err != nil {
			t.Fatalf("expected to reject zombie channel "+
				"update with nil error: %v", err)
		}
		if !isZombie && err != nil {
			t.Fatalf("expected to process live channel "+
				"update: %v", err)
		}
		select {
		case <-tCtx.broadcastedMessage:
			if isZombie {
				t.Fatal("expected to not broadcast zombie " +
					"channel update")
			}
		case <-time.After(2 * trickleDelay):
			if !isZombie {
				t.Fatal("expected to broadcast live channel " +
					"update")
			}
		}
	}

	// We'll mark the edge for which we'll process announcements for as a
	// zombie within the router. This should reject any announcements for
	// this edge while it remains as a zombie.
	chanID := batch.chanAnn.ShortChannelID
	err = tCtx.router.MarkEdgeZombie(
		chanID, batch.chanAnn.NodeID1, batch.chanAnn.NodeID2,
	)
	if err != nil {
		t.Fatalf("unable to mark channel %v as zombie: %v", chanID, err)
	}

	processAnnouncements(true)

	// If we then mark the edge as live, the edge's zombie status should be
	// overridden and the announcements should be processed.
	err = tCtx.router.MarkEdgeLive(lnwire.GossipVersion1, chanID)
	if err != nil {
		t.Fatalf("unable mark channel %v as zombie: %v", chanID, err)
	}

	processAnnouncements(false)
}

// TestProcessZombieEdgeNowLive ensures that we can detect when a zombie edge
// becomes live by receiving a fresh update.
func TestProcessZombieEdgeNowLive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// We'll start by creating our test context with a batch of
	// announcements.
	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "unable to create test context")

	batch, err := tCtx.createRemoteAnnouncements(0)
	require.NoError(t, err, "unable to create announcements")

	remotePeer := &mockPeer{pk: remoteKeyPriv1.PubKey()}

	// processAnnouncement is a helper closure we'll use to ensure an
	// announcement is properly processed/rejected based on whether the edge
	// is a zombie or not. The expectsErr boolean can be used to determine
	// whether we should expect an error when processing the message, while
	// the isZombie boolean can be used to determine whether the
	// announcement should be or not be broadcast.
	processAnnouncement := func(ann lnwire.Message, isZombie, expectsErr bool) {
		t.Helper()

		errChan := tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ann, remotePeer,
		)

		var err error
		err = mustProcess(t, errChan)
		if expectsErr && err == nil {
			t.Fatal("expected error when processing announcement")
		}
		if !expectsErr && err != nil {
			t.Fatalf("received unexpected error when processing "+
				"announcement: %v", err)
		}

		select {
		case msgWithSenders := <-tCtx.broadcastedMessage:
			if isZombie {
				t.Fatal("expected to not broadcast zombie " +
					"channel message")
			}
			assertMessage(t, ann, msgWithSenders.msg)

		case <-time.After(2 * trickleDelay):
			if !isZombie {
				t.Fatal("expected to broadcast live channel " +
					"message")
			}
		}
	}

	// We'll generate a channel update with a timestamp far enough in the
	// past to consider it a zombie.
	zombieTimestamp := time.Now().Add(-graph.DefaultChannelPruneExpiry)
	batch.chanUpdAnn2.Timestamp = uint32(zombieTimestamp.Unix())
	if err := signUpdate(remoteKeyPriv2, batch.chanUpdAnn2); err != nil {
		t.Fatalf("unable to sign update with new timestamp: %v", err)
	}

	// We'll also add the edge to our zombie index, provide a blank pubkey
	// for the first node as we're simulating the situation where the first
	// node is updating but the second node isn't. In this case we only
	// want to allow a new update from the second node to allow the entire
	// edge to be resurrected.
	chanID := batch.chanAnn.ShortChannelID
	err = tCtx.router.MarkEdgeZombie(
		chanID, [33]byte{}, batch.chanAnn.NodeID2,
	)
	if err != nil {
		t.Fatalf("unable mark channel %v as zombie: %v", chanID, err)
	}

	// If we send a new update but for the other direction of the channel,
	// then it should still be rejected as we want a fresh update from the
	// one that was considered stale.
	batch.chanUpdAnn1.Timestamp = uint32(time.Now().Unix())
	if err := signUpdate(remoteKeyPriv1, batch.chanUpdAnn1); err != nil {
		t.Fatalf("unable to sign update with new timestamp: %v", err)
	}
	processAnnouncement(batch.chanUpdAnn1, true, true)

	// At this point, the channel should still be considered a zombie.
	_, _, _, err = tCtx.router.GetChannelByID(chanID)
	require.ErrorIs(t, err, graphdb.ErrZombieEdge)

	// Attempting to process the current channel update should fail due to
	// its edge being considered a zombie and its timestamp not being within
	// the live horizon. We should not expect an error here since it is just
	// a stale update.
	processAnnouncement(batch.chanUpdAnn2, true, false)

	// Now we'll generate a new update with a fresh timestamp. This should
	// allow the channel update to be processed even though it is still
	// marked as a zombie within the index, since it is a fresh new update.
	// This won't work however since we'll sign it with the wrong private
	// key (remote key 1 rather than remote key 2).
	batch.chanUpdAnn2.Timestamp = uint32(time.Now().Unix())
	if err := signUpdate(remoteKeyPriv1, batch.chanUpdAnn2); err != nil {
		t.Fatalf("unable to sign update with new timestamp: %v", err)
	}

	// We should expect an error due to the signature being invalid.
	processAnnouncement(batch.chanUpdAnn2, true, true)

	// Signing it with the correct private key should allow it to be
	// processed.
	if err := signUpdate(remoteKeyPriv2, batch.chanUpdAnn2); err != nil {
		t.Fatalf("unable to sign update with new timestamp: %v", err)
	}

	// The channel update cannot be successfully processed and broadcast
	// until the channel announcement is. Since the channel update indicates
	// a fresh new update, the gossiper should stash it until it sees the
	// corresponding channel announcement.
	updateErrChan := tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	)

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("expected to not broadcast live channel update " +
			"without announcement")
	case <-time.After(2 * trickleDelay):
	}

	// We'll go ahead and process the channel announcement to ensure the
	// channel update is processed thereafter.
	processAnnouncement(batch.chanAnn, false, false)

	// After successfully processing the announcement, the channel update
	// should have been processed and broadcast successfully as well.
	err = mustProcess(t, updateErrChan)
	if err != nil {
		t.Fatalf("expected to process live channel update: %v", err)
	}

	select {
	case msgWithSenders := <-tCtx.broadcastedMessage:
		assertMessage(t, batch.chanUpdAnn2, msgWithSenders.msg)
	case <-time.After(2 * trickleDelay):
		t.Fatal("expected to broadcast live channel update")
	}
}

// TestReceiveRemoteChannelUpdateFirst tests that if we receive a ChannelUpdate
// from the remote before we have processed our own ChannelAnnouncement, it will
// be reprocessed later, after our ChannelAnnouncement.
func TestReceiveRemoteChannelUpdateFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")

	// Set up a channel that we can use to inspect the messages sent
	// directly from the gossiper.
	sentMsgs := make(chan lnwire.Message, 10)
	remotePeer := &mockPeer{
		remoteKey, sentMsgs, tCtx.gossiper.quit, atomic.Bool{},
	}

	// Override NotifyWhenOnline to return the remote peer which we expect
	// messages to be sent to.
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(peer [33]byte,
		peerChan chan<- lnpeer.Peer) {

		peerChan <- remotePeer
	}

	// Recreate the case where the remote node is sending us its ChannelUpdate
	// before we have been able to process our own ChannelAnnouncement and
	// ChannelUpdate.
	errRemoteAnn := tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	)
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Since the remote ChannelUpdate was added for an edge that
	// we did not already know about, it should have been added
	// to the map of premature ChannelUpdates. Check that nothing
	// was added to the graph.
	chanInfo, e1, e2, err := tCtx.router.GetChannelByID(
		batch.chanUpdAnn1.ShortChannelID,
	)
	if !errors.Is(err, graphdb.ErrEdgeNotFound) {
		t.Fatalf("Expected ErrEdgeNotFound, got: %v", err)
	}
	if chanInfo != nil {
		t.Fatalf("chanInfo was not nil")
	}
	if e1 != nil {
		t.Fatalf("e1 was not nil")
	}
	if e2 != nil {
		t.Fatalf("e2 was not nil")
	}

	// Recreate lightning network topology. Initialize router with channel
	// between two nodes.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.nodeAnn1,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// The local ChannelUpdate should now be sent directly to the remote peer,
	// such that the edge can be used for routing, regardless if this channel
	// is announced or not (private channel).
	select {
	case msg := <-sentMsgs:
		assertMessage(t, batch.chanUpdAnn1, msg)
	case <-time.After(1 * time.Second):
		t.Fatal("gossiper did not send channel update to peer")
	}

	// At this point the remote ChannelUpdate we received earlier should
	// be reprocessed, as we now have the necessary edge entry in the graph.
	err = mustProcess(t, errRemoteAnn)
	if err != nil {
		t.Fatalf("error re-processing remote update: %v", err)
	}

	// Check that the ChannelEdgePolicy was added to the graph.
	chanInfo, e1, e2, err = tCtx.router.GetChannelByID(
		batch.chanUpdAnn1.ShortChannelID,
	)
	require.NoError(t, err, "unable to get channel from router")
	if chanInfo == nil {
		t.Fatalf("chanInfo was nil")
	}
	if e1 == nil {
		t.Fatalf("e1 was nil")
	}
	if e2 == nil {
		t.Fatalf("e2 was nil")
	}

	// Pretending that we receive local channel announcement from funding
	// manager, thereby kick off the announcement exchange process.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("announcements were broadcast")
	case <-time.After(2 * trickleDelay):
	}

	number := 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 1 {
		t.Fatal("wrong number of objects in storage")
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}

	for i := 0; i < 4; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(time.Second):
			t.Fatal("announcement wasn't broadcast")
		}
	}

	number = 0
	if err := tCtx.gossiper.cfg.WaitingProofStore.ForAll(
		func(*channeldb.WaitingProof) error {
			number++
			return nil
		},
		func() {
			number = 0
		},
	); err != nil && err != channeldb.ErrWaitingProofNotFound {
		t.Fatalf("unable to retrieve objects from store: %v", err)
	}

	if number != 0 {
		t.Fatal("waiting proof should be removed from storage")
	}
}

// TestExtraDataChannelAnnouncementValidation tests that we're able to properly
// validate a ChannelAnnouncement that includes opaque bytes that we don't
// currently know of.
func TestExtraDataChannelAnnouncementValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}

	// We'll now create an announcement that contains an extra set of bytes
	// that we don't know of ourselves, but should still include in the
	// final signature check.
	extraBytes := []byte("gotta validate this still!")
	ca, err := tCtx.createRemoteChannelAnnouncement(
		0, withExtraBytes(extraBytes),
	)
	require.NoError(t, err, "can't create channel announcement")

	// We'll now send the announcement to the main gossiper. We should be
	// able to validate this announcement to problem.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, ca, remotePeer,
	))
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}
}

// TestExtraDataChannelUpdateValidation tests that we're able to properly
// validate a ChannelUpdate that includes opaque bytes that we don't currently
// know of.
func TestExtraDataChannelUpdateValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	timestamp := testTimestamp
	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}

	// In this scenario, we'll create two announcements, one regular
	// channel announcement, and another channel update announcement, that
	// has additional data that we won't be interpreting.
	chanAnn, err := tCtx.createRemoteChannelAnnouncement(0)
	require.NoError(t, err, "unable to create chan ann")
	chanUpdAnn1, err := createUpdateAnnouncement(
		0, 0, remoteKeyPriv1, timestamp,
		[]byte("must also validate"),
	)
	require.NoError(t, err, "unable to create chan up")
	chanUpdAnn2, err := createUpdateAnnouncement(
		0, 1, remoteKeyPriv2, timestamp,
		[]byte("must also validate"),
	)
	require.NoError(t, err, "unable to create chan up")

	// We should be able to properly validate all three messages without
	// any issue.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, chanAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, chanUpdAnn1, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, chanUpdAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")
}

// TestExtraDataNodeAnnouncementValidation tests that we're able to properly
// validate a NodeAnnouncement1 that includes opaque bytes that we don't
// currently know of.
func TestExtraDataNodeAnnouncementValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}
	timestamp := testTimestamp

	// We'll create a node announcement that includes a set of opaque data
	// which we don't know of, but will store anyway in order to ensure
	// upgrades can flow smoothly in the future.
	nodeAnn, err := createNodeAnnouncement(
		remoteKeyPriv1, timestamp, []byte("gotta validate"),
	)
	require.NoError(t, err, "can't create node announcement")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, nodeAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")
}

// TestZeroTimestampNodeAnnouncementRejection tests that a NodeAnnouncement with
// a zero timestamp is rejected per BOLT 7.
func TestZeroTimestampNodeAnnouncementRejection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}

	// Create a node announcement with a zero timestamp.
	nodeAnn, err := createNodeAnnouncement(remoteKeyPriv1, 0)
	require.NoError(t, err, "can't create node announcement")

	// Processing the announcement should fail with a zero timestamp error.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, nodeAnn, remotePeer,
	))
	require.Error(t, err)
	require.Contains(t, err.Error(), "zero timestamp")
}

// TestZeroTimestampChannelUpdateRejection tests that a ChannelUpdate with a
// zero timestamp is rejected per BOLT 7.
func TestZeroTimestampChannelUpdateRejection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	remotePeer := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}

	// First, we need to process a channel announcement so that the channel
	// update has a valid channel to refer to.
	chanAnn, err := tCtx.createRemoteChannelAnnouncement(0)
	require.NoError(t, err, "unable to create chan ann")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, chanAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process chan ann")

	// Now create a channel update with a zero timestamp.
	chanUpdAnn, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, 0)
	require.NoError(t, err, "unable to create chan update")

	// Processing the update should fail with a zero timestamp error.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, chanUpdAnn, remotePeer,
	))
	require.Error(t, err)
	require.Contains(t, err.Error(), "zero timestamp")
}

// assertBroadcast checks that num messages are being broadcasted from the
// gossiper. The broadcasted messages are returned.
func assertBroadcast(t *testing.T, ctx *testCtx, num int) []lnwire.Message {
	t.Helper()

	var msgs []lnwire.Message
	for i := 0; i < num; i++ {
		select {
		case msg := <-ctx.broadcastedMessage:
			msgs = append(msgs, msg.msg)
		case <-time.After(time.Second):
			t.Fatalf("expected %d messages to be broadcast, only "+
				"got %d", num, i)
		}
	}

	// No more messages should be broadcast.
	select {
	case msg := <-ctx.broadcastedMessage:
		t.Fatalf("unexpected message was broadcast: %T", msg.msg)
	case <-time.After(2 * trickleDelay):
	}

	return msgs
}

// assertProcessAnnouncement is a helper method that checks that the result of
// processing an announcement is successful.
func assertProcessAnnouncement(t *testing.T, result actor.Future[error]) {
	t.Helper()

	err := mustProcess(t, result)
	if err != nil {
		t.Fatalf("unable to process :%v", err)
	}
}

// TestRetransmit checks that the expected announcements are retransmitted when
// the retransmit ticker ticks.
func TestRetransmit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")
	remotePeer := &mockPeer{remoteKey, nil, nil, atomic.Bool{}}

	// Process a local channel announcement, channel update and node
	// announcement. No messages should be broadcasted yet, since no proof
	// has been exchanged.
	assertProcessAnnouncement(
		t, tCtx.gossiper.ProcessLocalAnnouncement(batch.chanAnn),
	)
	assertBroadcast(t, tCtx, 0)

	assertProcessAnnouncement(
		t, tCtx.gossiper.ProcessLocalAnnouncement(batch.chanUpdAnn1),
	)
	assertBroadcast(t, tCtx, 0)

	assertProcessAnnouncement(
		t, tCtx.gossiper.ProcessLocalAnnouncement(batch.nodeAnn1),
	)
	assertBroadcast(t, tCtx, 0)

	// Add the remote channel update to the gossiper. Similarly, nothing
	// should be broadcasted.
	assertProcessAnnouncement(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, batch.chanUpdAnn2, remotePeer,
		),
	)
	assertBroadcast(t, tCtx, 0)

	// Now add the local and remote proof to the gossiper, which should
	// trigger a broadcast of the announcements.
	assertProcessAnnouncement(
		t, tCtx.gossiper.ProcessLocalAnnouncement(batch.localProofAnn),
	)
	assertBroadcast(t, tCtx, 0)

	assertProcessAnnouncement(
		t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, batch.remoteProofAnn, remotePeer,
		),
	)

	// checkAnncouncments make sure the expected number of channel
	// announcements + channel updates + node announcements are broadcast.
	checkAnnouncements := func(t *testing.T, chanAnns, chanUpds,
		nodeAnns int) {

		t.Helper()

		num := chanAnns + chanUpds + nodeAnns
		anns := assertBroadcast(t, tCtx, num)

		// Count the received announcements.
		var chanAnn, chanUpd, nodeAnn int
		for _, msg := range anns {
			switch msg.(type) {
			case *lnwire.ChannelAnnouncement1:
				chanAnn++
			case *lnwire.ChannelUpdate1:
				chanUpd++
			case *lnwire.NodeAnnouncement1:
				nodeAnn++
			}
		}

		if chanAnn != chanAnns || chanUpd != chanUpds ||
			nodeAnn != nodeAnns {

			t.Fatalf("unexpected number of announcements: "+
				"chanAnn=%d, chanUpd=%d, nodeAnn=%d",
				chanAnn, chanUpd, nodeAnn)
		}
	}

	// All announcements should be broadcast, including the remote channel
	// update.
	checkAnnouncements(t, 1, 2, 1)

	retransmit, ok := tCtx.gossiper.cfg.RetransmitTicker.(*ticker.Force)
	require.True(t, ok)

	// Now let the retransmit ticker tick, which should trigger updates to
	// be rebroadcast.
	now := time.Unix(int64(testTimestamp), 0)
	future := now.Add(rebroadcastInterval + 10*time.Second)
	select {
	case retransmit.Force <- future:
	case <-time.After(2 * time.Second):
		t.Fatalf("unable to force tick")
	}

	// The channel announcement + local channel update + node announcement
	// should be re-broadcast.
	checkAnnouncements(t, 1, 1, 1)
}

// TestNodeAnnouncementNoChannels tests that NodeAnnouncements for nodes with
// no existing channels in the graph do not get forwarded.
func TestNodeAnnouncementNoChannels(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createRemoteAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")
	remotePeer := &mockPeer{remoteKey, nil, nil, atomic.Bool{}}

	// Process the remote node announcement.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	// Since no channels or node announcements were already in the graph,
	// the node announcement should be ignored, and not forwarded.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Now add the node's channel to the graph by processing the channel
	// announcement and channel update.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	// Now process the node announcement again.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	// This time the node announcement should be forwarded. The same should
	// the channel announcement and update be.
	for i := 0; i < 3; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(time.Second):
			t.Fatal("announcement wasn't broadcast")
		}
	}

	// Processing the same node announcement again should be ignored, as it
	// is stale.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process announcement")

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}
}

// TestOptionalFieldsChannelUpdateValidation tests that we're able to properly
// validate the msg flags and max HTLC field of a ChannelUpdate.
func TestOptionalFieldsChannelUpdateValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "can't create context")

	processRemoteAnnouncement := tCtx.gossiper.ProcessRemoteAnnouncement

	chanUpdateHeight := uint32(0)
	timestamp := uint32(123456)
	nodePeer := &mockPeer{remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{}}

	// In this scenario, we'll test whether the message flags field in a
	// channel update is properly handled.
	chanAnn, err := tCtx.createRemoteChannelAnnouncement(chanUpdateHeight)
	require.NoError(t, err, "can't create channel announcement")

	err = mustProcess(t, processRemoteAnnouncement(ctx, chanAnn, nodePeer))
	require.NoError(t, err, "unable to process announcement")

	// The first update should fail from an invalid max HTLC field, which is
	// less than the min HTLC.
	chanUpdAnn, err := createUpdateAnnouncement(
		0, 0, remoteKeyPriv1, timestamp,
	)
	require.NoError(t, err, "unable to create channel update")

	chanUpdAnn.HtlcMinimumMsat = 5000
	chanUpdAnn.HtlcMaximumMsat = 4000
	if err := signUpdate(remoteKeyPriv1, chanUpdAnn); err != nil {
		t.Fatalf("unable to sign channel update: %v", err)
	}

	err = mustProcess(t, processRemoteAnnouncement(
		ctx, chanUpdAnn, nodePeer,
	))
	if err == nil || !strings.Contains(err.Error(), "invalid max htlc") {
		t.Fatalf("expected chan update to error, instead got %v", err)
	}

	// The second update should fail because the message flag is set but
	// the max HTLC field is 0.
	chanUpdAnn.HtlcMinimumMsat = 0
	chanUpdAnn.HtlcMaximumMsat = 0
	if err := signUpdate(remoteKeyPriv1, chanUpdAnn); err != nil {
		t.Fatalf("unable to sign channel update: %v", err)
	}

	err = mustProcess(t, processRemoteAnnouncement(
		ctx, chanUpdAnn, nodePeer,
	))
	if err == nil || !strings.Contains(err.Error(), "invalid max htlc") {
		t.Fatalf("expected chan update to error, instead got %v", err)
	}

	// The third update should not succeed, a channel update with no message
	// flag set is invalid.
	chanUpdAnn.MessageFlags = 0
	if err := signUpdate(remoteKeyPriv1, chanUpdAnn); err != nil {
		t.Fatalf("unable to sign channel update: %v", err)
	}

	err = mustProcess(t, processRemoteAnnouncement(
		ctx, chanUpdAnn, nodePeer,
	))
	require.ErrorContains(t, err, "max htlc flag not set")

	// The final update should succeed.
	chanUpdAnn, err = createUpdateAnnouncement(
		0, 0, remoteKeyPriv1, timestamp,
	)
	require.NoError(t, err, "unable to create channel update")

	if err := signUpdate(remoteKeyPriv1, chanUpdAnn); err != nil {
		t.Fatalf("unable to sign channel update: %v", err)
	}

	err = mustProcess(t, processRemoteAnnouncement(
		ctx, chanUpdAnn, nodePeer,
	))
	require.NoError(t, err, "expected update to be processed")
}

// TestSendChannelUpdateReliably ensures that the latest channel update for a
// channel is always sent upon the remote party reconnecting.
func TestSendChannelUpdateReliably(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// We'll start by creating our test context and a batch of
	// announcements.
	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "unable to create test context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	// We'll also create two keys, one for ourselves and another for the
	// remote party.

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")

	// Set up a channel we can use to inspect messages sent by the
	// gossiper to the remote peer.
	sentToPeer := make(chan lnwire.Message, 1)
	remotePeer := &mockPeer{
		remoteKey, sentToPeer, tCtx.gossiper.quit, atomic.Bool{},
	}

	// Since we first wait to be notified of the peer before attempting to
	// send the message, we'll overwrite NotifyWhenOnline and
	// NotifyWhenOffline to instead give us access to the channel that will
	// receive the notification.
	notifyOnline := make(chan chan<- lnpeer.Peer, 1)
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(_ [33]byte,
		peerChan chan<- lnpeer.Peer) {

		notifyOnline <- peerChan
	}
	notifyOffline := make(chan chan struct{}, 1)
	tCtx.gossiper.reliableSender.cfg.NotifyWhenOffline = func(
		_ [33]byte) <-chan struct{} {

		c := make(chan struct{}, 1)
		notifyOffline <- c
		return c
	}

	// assertMsgSent is a helper closure we'll use to determine if the
	// correct gossip message was sent.
	assertMsgSent := func(msg lnwire.Message) {
		t.Helper()

		select {
		case msgSent := <-sentToPeer:
			assertMessage(t, msg, msgSent)
		case <-time.After(2 * time.Second):
			t.Fatalf("did not send %v message to peer",
				msg.MsgType())
		}
	}

	// Process the channel announcement for which we'll send a channel
	// update for.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	require.NoError(t, err, "unable to process local channel announcement")

	// It should not be broadcast due to not having an announcement proof.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Now, we'll process the channel update.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.NoError(t, err, "unable to process local channel update")

	// It should also not be broadcast due to the announcement not having an
	// announcement proof.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// It should however send it to the peer directly. In order to do so,
	// it'll request a notification for when the peer is online.
	var peerChan chan<- lnpeer.Peer
	select {
	case peerChan = <-notifyOnline:
	case <-time.After(2 * time.Second):
		t.Fatal("gossiper did not request notification upon peer " +
			"connection")
	}

	// We can go ahead and notify the peer, which should trigger the message
	// to be sent.
	peerChan <- remotePeer
	assertMsgSent(batch.chanUpdAnn1)

	// The gossiper should now request a notification for when the peer
	// disconnects. We'll also trigger this now.
	var offlineChan chan struct{}
	select {
	case offlineChan = <-notifyOffline:
	case <-time.After(2 * time.Second):
		t.Fatal("gossiper did not request notification upon peer " +
			"disconnection")
	}

	close(offlineChan)

	// Since it's offline, the gossiper should request another notification
	// for when it comes back online.
	select {
	case peerChan = <-notifyOnline:
	case <-time.After(2 * time.Second):
		t.Fatal("gossiper did not request notification upon peer " +
			"connection")
	}

	// Now that the remote peer is offline, we'll send a new channel update.
	batch.chanUpdAnn1.Timestamp++
	if err := signUpdate(selfKeyPriv, batch.chanUpdAnn1); err != nil {
		t.Fatalf("unable to sign new channel update: %v", err)
	}

	// With the new update created, we'll go ahead and process it.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.NoError(t, err, "unable to process local channel update")

	// It should also not be broadcast due to the announcement not having an
	// announcement proof.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// The message should not be sent since the peer remains offline.
	select {
	case msg := <-sentToPeer:
		t.Fatalf("received unexpected message: %v", spew.Sdump(msg))
	case <-time.After(time.Second):
	}

	// Once again, we'll notify the peer is online and ensure the new
	// channel update is received. This will also cause an offline
	// notification to be requested again.
	peerChan <- remotePeer
	assertMsgSent(batch.chanUpdAnn1)

	select {
	case offlineChan = <-notifyOffline:
	case <-time.After(2 * time.Second):
		t.Fatal("gossiper did not request notification upon peer " +
			"disconnection")
	}

	// We'll then exchange proofs with the remote peer in order to announce
	// the channel.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	require.NoError(t, err, "unable to process local channel proof")

	// No messages should be broadcast as we don't have the full proof yet.
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Our proof should be sent to the remote peer however.
	assertMsgSent(batch.localProofAnn)

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process remote channel proof")

	// Now that we've constructed our full proof, we can assert that the
	// channel has been announced.
	for i := 0; i < 2; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(2 * trickleDelay):
			t.Fatal("expected channel to be announced")
		}
	}

	// With the channel announced, we'll generate a new channel update. This
	// one won't take the path of the reliable sender, as the channel has
	// already been announced. We'll keep track of the old message that is
	// now stale to use later on.
	staleChannelUpdate := batch.chanUpdAnn1
	newChannelUpdate := &lnwire.ChannelUpdate1{}
	*newChannelUpdate = *staleChannelUpdate
	newChannelUpdate.Timestamp++
	if err := signUpdate(selfKeyPriv, newChannelUpdate); err != nil {
		t.Fatalf("unable to sign new channel update: %v", err)
	}

	// Process the new channel update. It should not be sent to the peer
	// directly since the reliable sender only applies when the channel is
	// not announced.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		newChannelUpdate,
	))
	require.NoError(t, err, "unable to process local channel update")
	select {
	case <-tCtx.broadcastedMessage:
	case <-time.After(2 * trickleDelay):
		t.Fatal("channel update was not broadcast")
	}
	select {
	case msg := <-sentToPeer:
		t.Fatalf("received unexpected message: %v", spew.Sdump(msg))
	case <-time.After(time.Second):
	}

	// Then, we'll trigger the reliable sender to send its pending messages
	// by triggering an offline notification for the peer, followed by an
	// online one.
	close(offlineChan)

	select {
	case peerChan = <-notifyOnline:
	case <-time.After(2 * time.Second):
		t.Fatal("gossiper did not request notification upon peer " +
			"connection")
	}

	peerChan <- remotePeer

	// At this point, we should have sent both the AnnounceSignatures and
	// stale ChannelUpdate.
	for i := 0; i < 2; i++ {
		var msg lnwire.Message
		select {
		case msg = <-sentToPeer:
		case <-time.After(time.Second):
			t.Fatal("expected to send message")
		}

		switch msg := msg.(type) {
		case *lnwire.ChannelUpdate1:
			assertMessage(t, staleChannelUpdate, msg)
		case *lnwire.AnnounceSignatures1:
			assertMessage(t, batch.localProofAnn, msg)
		default:
			t.Fatalf("send unexpected %v message", msg.MsgType())
		}
	}

	// Since the messages above are now deemed as stale, they should be
	// removed from the message store.
	err = wait.NoError(func() error {
		msgs, err := tCtx.gossiper.cfg.MessageStore.Messages()
		if err != nil {
			return fmt.Errorf("unable to retrieve pending "+
				"messages: %v", err)
		}
		if len(msgs) != 0 {
			return fmt.Errorf("expected no messages left, found %d",
				len(msgs))
		}
		return nil
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
}

func sendLocalMsg(t *testing.T, ctx *testCtx, msg lnwire.Message,
	optionalMsgFields ...OptionalMsgField) {

	t.Helper()

	err := mustProcess(t, ctx.gossiper.ProcessLocalAnnouncement(
		msg, optionalMsgFields...,
	))
	require.NoError(t, err, "unable to process channel msg")
}

func sendRemoteMsg(t *testing.T, ctx *testCtx, msg lnwire.Message,
	remotePeer lnpeer.Peer) {

	t.Helper()

	err := mustProcess(t, ctx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), msg, remotePeer,
	))
	if err != nil {
		t.Fatalf("unable to process channel msg: %v", err)
	}
}

// mustProcess awaits a gossip future with a 2-second deadline, failing
// the test immediately if the deadline is exceeded.
func mustProcess(t *testing.T, f actor.Future[error]) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	err := AwaitGossipResult(ctx, f)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("gossip message was not processed within deadline")
		return nil
	}

	return err
}

func assertBroadcastMsg(t *testing.T, ctx *testCtx,
	predicate func(lnwire.Message) error) {

	t.Helper()

	// We don't care about the order of the broadcast, only that our target
	// predicate returns true for any of the messages, so we'll continue to
	// retry until either we hit our timeout, or it returns with no error
	// (message found).
	err := wait.NoError(func() error {
		select {
		case msg := <-ctx.broadcastedMessage:
			return predicate(msg.msg)
		case <-time.After(2 * trickleDelay):
			return fmt.Errorf("no message broadcast")
		}
	}, time.Second*5)
	if err != nil {
		t.Fatal(err)
	}
}

// TestPropagateChanPolicyUpdate tests that we're able to issue requests to
// update policies for all channels and also select target channels.
// Additionally, we ensure that we don't propagate updates for any private
// channels.
func TestPropagateChanPolicyUpdate(t *testing.T) {
	t.Parallel()

	// First, we'll make out test context and add 3 random channels to the
	// graph.
	startingHeight := uint32(10)
	ctx, err := createTestCtx(t, startingHeight, false)
	require.NoError(t, err, "unable to create test context")

	const numChannels = 3
	channelsToAnnounce := make([]*annBatch, 0, numChannels)
	for i := 0; i < numChannels; i++ {
		newChan, err := ctx.createLocalAnnouncements(uint32(i + 1))
		if err != nil {
			t.Fatalf("unable to make new channel ann: %v", err)
		}

		channelsToAnnounce = append(channelsToAnnounce, newChan)
	}

	remoteKey := remoteKeyPriv1.PubKey()

	sentMsgs := make(chan lnwire.Message, 10)
	remotePeer := &mockPeer{
		remoteKey, sentMsgs, ctx.gossiper.quit, atomic.Bool{},
	}

	// The forced code path for sending the private ChannelUpdate to the
	// remote peer will be hit, forcing it to request a notification that
	// the remote peer is active. We'll ensure that it targets the proper
	// pubkey, and hand it our mock peer above.
	notifyErr := make(chan error, 1)
	ctx.gossiper.reliableSender.cfg.NotifyWhenOnline = func(
		targetPub [33]byte, peerChan chan<- lnpeer.Peer) {

		if !bytes.Equal(targetPub[:], remoteKey.SerializeCompressed()) {
			notifyErr <- fmt.Errorf("reliableSender attempted to send the "+
				"message to the wrong peer: expected %x got %x",
				remoteKey.SerializeCompressed(),
				targetPub)
		}

		peerChan <- remotePeer
	}

	// With our channel announcements created, we'll now send them all to
	// the gossiper in order for it to process. However, we'll hold back
	// the channel ann proof from the first channel in order to have it be
	// marked as private channel.
	firstChanID := channelsToAnnounce[0].chanAnn.ShortChannelID
	for i, batch := range channelsToAnnounce {
		// channelPoint ensures that each channel policy in the map
		// returned by PropagateChanPolicyUpdate has a unique key. Since
		// the map is keyed by wire.OutPoint, we want to ensure that
		// each channel has a unique channel point.
		channelPoint := ChannelPoint(wire.OutPoint{Index: uint32(i)})

		sendLocalMsg(t, ctx, batch.chanAnn, channelPoint)
		sendLocalMsg(t, ctx, batch.chanUpdAnn1)
		sendLocalMsg(t, ctx, batch.nodeAnn1)

		sendRemoteMsg(t, ctx, batch.chanUpdAnn2, remotePeer)
		sendRemoteMsg(t, ctx, batch.nodeAnn2, remotePeer)

		// We'll skip sending the auth proofs from the first channel to
		// ensure that it's seen as a private channel.
		if batch.chanAnn.ShortChannelID == firstChanID {
			continue
		}

		sendLocalMsg(t, ctx, batch.localProofAnn)
		sendRemoteMsg(t, ctx, batch.remoteProofAnn, remotePeer)
	}

	// Drain out any broadcast or direct messages we might not have read up
	// to this point. We'll also check out notifyErr to detect if the
	// reliable sender had an issue sending to the remote peer.
out:
	for {
		select {
		case <-ctx.broadcastedMessage:
		case <-sentMsgs:
		case err := <-notifyErr:
			t.Fatal(err)

		// Give it 5 seconds to drain out.
		case <-time.After(5 * time.Second):
			break out
		}
	}

	// Now that all of our channels are loaded, we'll attempt to update the
	// policy of all of them.
	const newTimeLockDelta = 100
	var edgesToUpdate []EdgeWithInfo
	err = ctx.router.ForAllOutgoingChannels(t.Context(), func(
		info *models.ChannelEdgeInfo,
		edge *models.ChannelEdgePolicy) error {

		edge.TimeLockDelta = uint16(newTimeLockDelta)
		edgesToUpdate = append(edgesToUpdate, EdgeWithInfo{
			Info: info,
			Edge: edge,
		})

		return nil
	}, func() {})
	require.NoError(t, err)

	err = ctx.gossiper.PropagateChanPolicyUpdate(edgesToUpdate)
	require.NoError(t, err, "unable to chan policies")

	// Two channel updates should now be broadcast, with neither of them
	// being the channel our first private channel.
	for i := 0; i < numChannels-1; i++ {
		assertBroadcastMsg(t, ctx, func(msg lnwire.Message) error {
			upd, ok := msg.(*lnwire.ChannelUpdate1)
			if !ok {
				return fmt.Errorf("channel update not "+
					"broadcast, instead %T was", msg)
			}

			if upd.ShortChannelID == firstChanID {
				return fmt.Errorf("private channel upd " +
					"broadcast")
			}
			if upd.TimeLockDelta != newTimeLockDelta {
				return fmt.Errorf("wrong delta: expected %v, "+
					"got %v", newTimeLockDelta,
					upd.TimeLockDelta)
			}

			return nil
		})
	}

	// Finally the ChannelUpdate should have been sent directly to the
	// remote peer via the reliable sender.
	select {
	case msg := <-sentMsgs:
		upd, ok := msg.(*lnwire.ChannelUpdate1)
		if !ok {
			t.Fatalf("channel update not "+
				"broadcast, instead %T was", msg)
		}
		if upd.TimeLockDelta != newTimeLockDelta {
			t.Fatalf("wrong delta: expected %v, "+
				"got %v", newTimeLockDelta,
				upd.TimeLockDelta)
		}
		if upd.ShortChannelID != firstChanID {
			t.Fatalf("private channel upd " +
				"broadcast")
		}
	case <-time.After(time.Second * 5):
		t.Fatalf("message not sent directly to peer")
	}

	// At this point, no other ChannelUpdate messages should be broadcast
	// as we sent the two public ones to the network, and the private one
	// was sent directly to the peer.
	for {
		select {
		case msg := <-ctx.broadcastedMessage:
			if upd, ok := msg.msg.(*lnwire.ChannelUpdate1); ok {
				if upd.ShortChannelID == firstChanID {
					t.Fatalf("chan update msg received: %v",
						spew.Sdump(msg))
				}
			}
		default:
			return
		}
	}
}

func TestPeerAliasCollisionValidation(t *testing.T) {
	t.Parallel()

	ctx, err := createTestCtx(t, 0, false)
	require.NoError(t, err)
	ctx.gossiper.cfg.AssumeChannelValid = true

	chanAnn, err := ctx.createChannelAnnouncement(
		100, selfKeyPriv, remoteKeyPriv1,
		withFundingTxPrep(fundingTxPrepTypeNone),
	)
	require.NoError(t, err)
	channelUpdate, err := createUpdateAnnouncement(
		100, 0, selfKeyPriv, testTimestamp,
	)
	require.NoError(t, err)

	channelPoint := wire.OutPoint{Index: 1}
	alias := lnwire.ShortChannelID{BlockHeight: 200}
	collisionErr := errors.New("peer alias collides with another channel")

	sendLocalMsg(t, ctx, chanAnn, ChannelPoint(channelPoint))

	var validationCalls int
	var validatedPoint wire.OutPoint
	var validatedAlias lnwire.ShortChannelID
	ctx.gossiper.cfg.ValidatePeerAlias = func(
		gotPoint wire.OutPoint, gotAlias lnwire.ShortChannelID) error {

		validationCalls++
		validatedPoint = gotPoint
		validatedAlias = gotAlias

		return collisionErr
	}

	originalSignAliasUpdate := ctx.gossiper.cfg.SignAliasUpdate
	var signCalls int
	ctx.gossiper.cfg.SignAliasUpdate = func(
		update *lnwire.ChannelUpdate1) (*ecdsa.Signature, error) {

		signCalls++
		return originalSignAliasUpdate(update)
	}

	err = mustProcess(t, ctx.gossiper.ProcessLocalAnnouncement(
		channelUpdate, RemoteAlias(&alias),
	))
	require.ErrorIs(t, err, collisionErr)
	require.Equal(t, 1, validationCalls)
	require.Equal(t, channelPoint, validatedPoint)
	require.Equal(t, alias, validatedAlias)
	require.Zero(t, signCalls)

	ctx.gossiper.cfg.GetAlias = func(lnwire.ChannelID) (
		lnwire.ShortChannelID, error) {

		return alias, nil
	}

	info, edge1, _, err := ctx.router.GetChannelByID(
		chanAnn.ShortChannelID,
	)
	require.NoError(t, err)
	require.NotNil(t, edge1)

	updates, err := ctx.gossiper.processChanPolicyUpdate(
		t.Context(), []EdgeWithInfo{{Info: info, Edge: edge1}},
	)
	require.NoError(t, err)
	require.Empty(t, updates)
	require.Equal(t, 2, validationCalls)
	require.Equal(t, channelPoint, validatedPoint)
	require.Equal(t, alias, validatedAlias)
	require.Zero(t, signCalls)
}

// TestProcessChannelAnnouncementOptionalMsgFields ensures that the gossiper can
// properly handled optional message fields provided by the caller when
// processing a channel announcement.
func TestProcessChannelAnnouncementOptionalMsgFields(t *testing.T) {
	t.Parallel()

	// We'll start by creating our test context and a set of test channel
	// announcements.
	ctx, err := createTestCtx(t, 0, false)
	require.NoError(t, err, "unable to create test context")

	// We set AssumeValid to true for this test so that the full validation
	// of a funding transaction is not done and ie, we don't fetch the
	// channel capacity from the on-chain transaction.
	ctx.gossiper.cfg.AssumeChannelValid = true

	chanAnn1 := ctx.createAnnouncementWithoutProof(
		100, selfKeyDesc.PubKey, remoteKeyPub1,
		withFundingTxPrep(fundingTxPrepTypeNone),
	)
	chanAnn2 := ctx.createAnnouncementWithoutProof(
		101, selfKeyDesc.PubKey, remoteKeyPub1,
		withFundingTxPrep(fundingTxPrepTypeNone),
	)

	// assertOptionalMsgFields is a helper closure that ensures the optional
	// message fields were set as intended.
	assertOptionalMsgFields := func(chanID lnwire.ShortChannelID,
		capacity btcutil.Amount, channelPoint wire.OutPoint) {

		t.Helper()

		edge, _, _, err := ctx.router.GetChannelByID(chanID)
		if err != nil {
			t.Fatalf("unable to get channel by id: %v", err)
		}
		if edge.Capacity != capacity {
			t.Fatalf("expected capacity %v, got %v", capacity,
				edge.Capacity)
		}
		if edge.ChannelPoint != channelPoint {
			t.Fatalf("expected channel point %v, got %v",
				channelPoint, edge.ChannelPoint)
		}
	}

	// We'll process the first announcement without any optional fields. We
	// should see the channel's capacity and outpoint have a zero value.
	sendLocalMsg(t, ctx, chanAnn1)
	assertOptionalMsgFields(chanAnn1.ShortChannelID, 0, wire.OutPoint{})

	// Providing the capacity and channel point as optional fields should
	// propagate them all the way down to the router.
	capacity := btcutil.Amount(1000)
	channelPoint := wire.OutPoint{Index: 1}
	sendLocalMsg(
		t, ctx, chanAnn2, ChannelCapacity(capacity),
		ChannelPoint(channelPoint),
	)
	assertOptionalMsgFields(chanAnn2.ShortChannelID, capacity, channelPoint)
}

func assertMessage(t *testing.T, expected, got lnwire.Message) {
	t.Helper()

	if !reflect.DeepEqual(expected, got) {
		t.Fatalf("expected: %v\ngot: %v", spew.Sdump(expected),
			spew.Sdump(got))
	}
}

// TestSplitAnnouncementsCorrectSubBatches checks that we split a given
// sizes of announcement list into the correct number of batches.
func TestSplitAnnouncementsCorrectSubBatches(t *testing.T) {
	// Create our test harness.
	const blockHeight = 100
	ctx, err := createTestCtx(t, blockHeight, false)
	require.NoError(t, err, "can't create context")

	const subBatchSize = 10

	announcementBatchSizes := []int{2, 5, 20, 45, 80, 100, 1005}
	expectedNumberMiniBatches := []int{1, 1, 2, 5, 8, 10, 101}

	lengthAnnouncementBatchSizes := len(announcementBatchSizes)
	lengthExpectedNumberMiniBatches := len(expectedNumberMiniBatches)

	batchSizeCalculator = func(totalDelay, subBatchDelay time.Duration,
		minimumBatchSize, batchSize int) int {

		return subBatchSize
	}

	if lengthAnnouncementBatchSizes != lengthExpectedNumberMiniBatches {
		t.Fatal("Length of announcementBatchSizes and " +
			"expectedNumberMiniBatches should be equal")
	}

	for testIndex := range announcementBatchSizes {
		var batchSize = announcementBatchSizes[testIndex]
		announcementBatch := make([]msgWithSenders, batchSize)

		splitAnnouncementBatch := ctx.gossiper.splitAnnouncementBatches(
			announcementBatch,
		)

		lengthMiniBatches := len(splitAnnouncementBatch)

		if lengthMiniBatches != expectedNumberMiniBatches[testIndex] {
			t.Fatalf("Expecting %d mini batches, actual %d",
				expectedNumberMiniBatches[testIndex],
				lengthMiniBatches)
		}
	}
}

func assertCorrectSubBatchSize(t *testing.T, expectedSubBatchSize,
	actualSubBatchSize int) {

	t.Helper()

	if actualSubBatchSize != expectedSubBatchSize {
		t.Fatalf("Expecting subBatch size of %d, actual %d",
			expectedSubBatchSize, actualSubBatchSize)
	}
}

// TestCalculateCorrectSubBatchSize checks that we check the correct
// sub batch size for each of the input vectors of batch sizes.
func TestCalculateCorrectSubBatchSizes(t *testing.T) {
	t.Parallel()

	const minimumSubBatchSize = 10
	const batchDelay = time.Duration(100)
	const subBatchDelay = time.Duration(10)

	batchSizes := []int{2, 200, 250, 305, 352, 10010, 1000001}
	expectedSubBatchSize := []int{10, 20, 25, 31, 36, 1001, 100001}

	for testIndex := range batchSizes {
		batchSize := batchSizes[testIndex]
		expectedBatchSize := expectedSubBatchSize[testIndex]

		actualSubBatchSize := calculateSubBatchSize(
			batchDelay, subBatchDelay, minimumSubBatchSize, batchSize,
		)

		assertCorrectSubBatchSize(t, expectedBatchSize, actualSubBatchSize)
	}
}

// TestCalculateCorrectSubBatchSizesDifferentDelay checks that we check the
// correct sub batch size for each of different delay.
func TestCalculateCorrectSubBatchSizesDifferentDelay(t *testing.T) {
	t.Parallel()

	const batchSize = 100
	const minimumSubBatchSize = 10

	batchDelays := []time.Duration{100, 50, 20, 25, 5, 0}
	const subBatchDelay = 10

	expectedSubBatchSize := []int{10, 20, 50, 40, 100, 100}

	for testIndex := range batchDelays {
		batchDelay := batchDelays[testIndex]
		expectedBatchSize := expectedSubBatchSize[testIndex]

		actualSubBatchSize := calculateSubBatchSize(
			batchDelay, subBatchDelay, minimumSubBatchSize, batchSize,
		)

		assertCorrectSubBatchSize(t, expectedBatchSize, actualSubBatchSize)
	}
}

// markGraphSynced allows us to report that the initial historical sync has
// completed.
func (m *SyncManager) markGraphSyncing() {
	atomic.StoreInt32(&m.initialHistoricalSyncCompleted, 0)
}

// TestBroadcastAnnsAfterGraphSynced ensures that we only broadcast
// announcements after the graph has been considered as synced, i.e., after our
// initial historical sync has completed.
func TestBroadcastAnnsAfterGraphSynced(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 10, false)
	require.NoError(t, err, "can't create context")

	// We'll mark the graph as not synced. This should prevent us from
	// broadcasting any messages we've received as part of our initial
	// historical sync.
	tCtx.gossiper.syncMgr.markGraphSyncing()

	assertBroadcast := func(msg lnwire.Message, isRemote bool,
		shouldBroadcast bool) {

		t.Helper()

		nodePeer := &mockPeer{
			remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
		}
		var errChan actor.Future[error]
		if isRemote {
			errChan = tCtx.gossiper.ProcessRemoteAnnouncement(
				ctx, msg, nodePeer,
			)
		} else {
			errChan = tCtx.gossiper.ProcessLocalAnnouncement(msg)
		}

		err := mustProcess(t, errChan)
		if err != nil {
			t.Fatalf("unable to process gossip message: %v",
				err)
		}

		select {
		case <-tCtx.broadcastedMessage:
			if !shouldBroadcast {
				t.Fatal("gossip message was broadcast")
			}
		case <-time.After(2 * trickleDelay):
			if shouldBroadcast {
				t.Fatal("gossip message wasn't broadcast")
			}
		}
	}

	// A remote channel announcement should not be broadcast since the graph
	// has not yet been synced.
	chanAnn1, err := tCtx.createRemoteChannelAnnouncement(0)
	require.NoError(t, err, "unable to create channel announcement")
	assertBroadcast(chanAnn1, true, false)

	// A local channel announcement should be broadcast though, regardless
	// of whether we've synced our graph or not.
	chanUpd, err := createUpdateAnnouncement(0, 0, remoteKeyPriv1, 1)
	require.NoError(t, err, "unable to create channel announcement")
	assertBroadcast(chanUpd, false, true)

	// Mark the graph as synced, which should allow the channel announcement
	// should to be broadcast.
	tCtx.gossiper.syncMgr.markGraphSynced()

	chanAnn2, err := tCtx.createRemoteChannelAnnouncement(1)
	require.NoError(t, err, "unable to create channel announcement")
	assertBroadcast(chanAnn2, true, true)
}

// TestRateLimitDeDup tests that if we get the same channel update in very
// quick succession, then these updates should not be individually considered
// in our rate limiting logic.
//
// NOTE: this only tests the deduplication logic. The main rate limiting logic
// is tested by TestRateLimitChannelUpdates.
func TestRateLimitDeDup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create our test harness.
	const blockHeight = 100
	tCtx, err := createTestCtx(t, blockHeight, false)
	require.NoError(t, err, "can't create context")
	tCtx.gossiper.cfg.RebroadcastInterval = time.Hour

	var findBaseByAliasCount atomic.Int32
	tCtx.gossiper.cfg.FindBaseByAlias = func(alias lnwire.ShortChannelID) (
		lnwire.ShortChannelID, error) {

		findBaseByAliasCount.Add(1)

		return lnwire.ShortChannelID{}, fmt.Errorf("none")
	}

	getUpdateEdgeCount := func() int {
		tCtx.router.mu.Lock()
		defer tCtx.router.mu.Unlock()

		return tCtx.router.updateEdgeCount
	}

	// We set the burst to 2 here. The very first update should not count
	// towards this _and_ any duplicates should also not count towards it.
	tCtx.gossiper.cfg.MaxChannelUpdateBurst = 2
	tCtx.gossiper.cfg.ChannelUpdateInterval = time.Minute

	// The graph should start empty.
	require.Empty(t, tCtx.router.infos)
	require.Empty(t, tCtx.router.edges)

	// We'll create a batch of signed announcements, including updates for
	// both sides, for a channel and process them. They should all be
	// forwarded as this is our first time learning about the channel.
	batch, err := tCtx.createRemoteAnnouncements(blockHeight)
	require.NoError(t, err)

	nodePeer1 := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, nodePeer1,
	))
	require.NoError(t, err)

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn1, nodePeer1,
	))
	require.NoError(t, err)

	nodePeer2 := &mockPeer{
		remoteKeyPriv2.PubKey(), nil, nil, atomic.Bool{},
	}
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, nodePeer2,
	))
	require.NoError(t, err)

	timeout := time.After(2 * trickleDelay)
	for range 3 {
		select {
		case <-tCtx.broadcastedMessage:
		case <-timeout:
			t.Fatal("expected announcement to be broadcast")
		}
	}

	shortChanID := batch.chanAnn.ShortChannelID.ToUint64()
	require.Contains(t, tCtx.router.infos, shortChanID)
	require.Contains(t, tCtx.router.edges, shortChanID)

	// Before we send anymore updates, we want to let our test harness
	// hang during GetChannelByID so that we can ensure that two threads are
	// waiting for the chan.
	pause := make(chan struct{})
	tCtx.router.pauseGetChannelByID <- pause

	// Take note of how many times FindBaseByAlias has been called.
	// It should be 2 since we have processed two channel updates.
	require.EqualValues(t, 2, findBaseByAliasCount.Load())

	// The same is expected for the UpdateEdge call.
	require.EqualValues(t, 2, getUpdateEdgeCount())

	update := *batch.chanUpdAnn1

	// refreshUpdate is a helper that helps us ensure that the update
	// is not seen as stale or as a keep-alive.
	refreshUpdate := func() {
		update.Timestamp++
		update.BaseFee++
		require.NoError(t, signUpdate(remoteKeyPriv1, &update))
	}

	refreshUpdate()

	// Ok, now we will send the same channel update twice in quick
	// succession. We wait for both to have hit the FindBaseByAlias check
	// before we un-pause the GetChannelByID call.
	go func() {
		tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, &update, nodePeer1,
		)
	}()
	go func() {
		tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, &update, nodePeer1,
		)
	}()

	// We know that both are being processed once the count for
	// FindBaseByAlias has increased by 2.
	err = wait.NoError(func() error {
		count := findBaseByAliasCount.Load()

		if count != 4 {
			return fmt.Errorf("expected 4 calls to "+
				"FindBaseByAlias, got %v", count)
		}

		return nil
	}, time.Second*5)
	require.NoError(t, err)

	// Now we can un-pause the thread that grabbed the mutex first.
	close(pause)

	// Only 1 call should have made it past the staleness check to the
	// graph's UpdateEdge call.
	err = wait.NoError(func() error {
		count := getUpdateEdgeCount()
		if count != 3 {
			return fmt.Errorf("expected 3 calls to UpdateEdge, "+
				"got %v", count)
		}

		return nil
	}, time.Second*5)
	require.NoError(t, err)

	// We'll define a helper to assert whether update was broadcast or not.
	assertBroadcast := func(shouldBroadcast bool) {
		t.Helper()

		select {
		case <-tCtx.broadcastedMessage:
			require.True(t, shouldBroadcast)
		case <-time.After(2 * trickleDelay):
			require.False(t, shouldBroadcast)
		}
	}

	processUpdate := func(msg lnwire.Message, peer lnpeer.Peer) {
		err := mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, msg, peer,
		))
		require.NoError(t, err)
	}

	// Show that the last update was broadcast.
	assertBroadcast(true)

	// We should be allowed to send another update now since the rate limit
	// has still not been met.
	refreshUpdate()
	processUpdate(&update, nodePeer1)
	assertBroadcast(true)

	// Our rate limit should be hit now, so a new update should not be
	// broadcast.
	refreshUpdate()
	processUpdate(&update, nodePeer1)
	assertBroadcast(false)
}

// TestRateLimitChannelUpdates ensures that we properly rate limit incoming
// channel updates.
func TestRateLimitChannelUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create our test harness.
	const blockHeight = 100
	tCtx, err := createTestCtx(t, blockHeight, false)
	require.NoError(t, err, "can't create context")
	tCtx.gossiper.cfg.RebroadcastInterval = time.Hour
	tCtx.gossiper.cfg.MaxChannelUpdateBurst = 5
	tCtx.gossiper.cfg.ChannelUpdateInterval = 5 * time.Second

	// The graph should start empty.
	require.Empty(t, tCtx.router.infos)
	require.Empty(t, tCtx.router.edges)

	// We'll create a batch of signed announcements, including updates for
	// both sides, for a channel and process them. They should all be
	// forwarded as this is our first time learning about the channel.
	batch, err := tCtx.createRemoteAnnouncements(blockHeight)
	require.NoError(t, err)

	nodePeer1 := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, nodePeer1,
	))
	require.NoError(t, err)

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn1, nodePeer1,
	))
	require.NoError(t, err)

	nodePeer2 := &mockPeer{
		remoteKeyPriv2.PubKey(), nil, nil, atomic.Bool{},
	}
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, nodePeer2,
	))
	require.NoError(t, err)

	timeout := time.After(2 * trickleDelay)
	for range 3 {
		select {
		case <-tCtx.broadcastedMessage:
		case <-timeout:
			t.Fatal("expected announcement to be broadcast")
		}
	}

	shortChanID := batch.chanAnn.ShortChannelID.ToUint64()
	require.Contains(t, tCtx.router.infos, shortChanID)
	require.Contains(t, tCtx.router.edges, shortChanID)

	// We'll define a helper to assert whether updates should be rate
	// limited or not depending on their contents.
	assertRateLimit := func(update *lnwire.ChannelUpdate1, peer lnpeer.Peer,
		shouldRateLimit bool) {

		t.Helper()

		err := mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, update, peer,
		))
		require.NoError(t, err)

		select {
		case <-tCtx.broadcastedMessage:
			if shouldRateLimit {
				t.Fatal("unexpected channel update broadcast")
			}
		case <-time.After(2 * trickleDelay):
			if !shouldRateLimit {
				t.Fatal("expected channel update broadcast")
			}
		}
	}

	// We'll start with the keep alive case.
	//
	// We rate limit any keep alive updates that have not at least spanned
	// our rebroadcast interval.
	rateLimitKeepAliveUpdate := *batch.chanUpdAnn1
	rateLimitKeepAliveUpdate.Timestamp++
	require.NoError(
		t, signUpdate(remoteKeyPriv1, &rateLimitKeepAliveUpdate),
	)
	assertRateLimit(&rateLimitKeepAliveUpdate, nodePeer1, true)

	keepAliveUpdate := *batch.chanUpdAnn1
	keepAliveUpdate.Timestamp = uint32(
		time.Unix(int64(batch.chanUpdAnn1.Timestamp), 0).
			Add(tCtx.gossiper.cfg.RebroadcastInterval).Unix(),
	)
	require.NoError(t, signUpdate(remoteKeyPriv1, &keepAliveUpdate))
	assertRateLimit(&keepAliveUpdate, nodePeer1, false)

	// Then, we'll move on to the non keep alive cases.
	//
	// For this test, non keep alive updates are rate limited to one per 5
	// seconds with a max burst of 5 per direction. We'll process the max
	// burst of one direction first. None of these should be rate limited.
	updateSameDirection := keepAliveUpdate
	for range uint32(tCtx.gossiper.cfg.MaxChannelUpdateBurst) {
		updateSameDirection.Timestamp++
		updateSameDirection.BaseFee++
		require.NoError(
			t, signUpdate(remoteKeyPriv1, &updateSameDirection),
		)
		assertRateLimit(&updateSameDirection, nodePeer1, false)
	}

	// Following with another update should be rate limited as the max burst
	// has been reached and we haven't ticked at the next interval yet.
	updateSameDirection.Timestamp++
	updateSameDirection.BaseFee++
	require.NoError(t, signUpdate(remoteKeyPriv1, &updateSameDirection))
	assertRateLimit(&updateSameDirection, nodePeer1, true)

	// An update for the other direction should not be rate limited.
	updateDiffDirection := *batch.chanUpdAnn2
	updateDiffDirection.Timestamp++
	updateDiffDirection.BaseFee++
	require.NoError(t, signUpdate(remoteKeyPriv2, &updateDiffDirection))
	assertRateLimit(&updateDiffDirection, nodePeer2, false)

	// Wait for the next interval to tick. Since we've only waited for one,
	// only one more update is allowed.
	<-time.After(tCtx.gossiper.cfg.ChannelUpdateInterval)
	for i := range tCtx.gossiper.cfg.MaxChannelUpdateBurst {
		updateSameDirection.Timestamp++
		updateSameDirection.BaseFee++
		require.NoError(t, signUpdate(remoteKeyPriv1, &updateSameDirection))

		shouldRateLimit := i != 0
		assertRateLimit(&updateSameDirection, nodePeer1, shouldRateLimit)
	}
}

// TestIgnoreOwnAnnouncement tests that the gossiper will ignore announcements
// about our own channels when coming from a remote peer.
func TestIgnoreOwnAnnouncement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")
	remotePeer := &mockPeer{remoteKey, nil, nil, atomic.Bool{}}

	// Try to let the remote peer tell us about the channel we are part of.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, remotePeer,
	))
	// It should be ignored, since the gossiper only cares about local
	// announcements for its own channels.
	if err == nil || !strings.Contains(err.Error(), "ignoring") {
		t.Fatalf("expected gossiper to ignore announcement, got: %v", err)
	}

	// Now do the local channelannouncement, node announcement, and channel
	// update. No messages should be broadcast yet, since we don't have
	// the announcement signatures.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	require.NoError(t, err, "unable to process channel ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.NoError(t, err, "unable to process channel update")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.nodeAnn1,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// We should accept the remote's channel update and node announcement.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanUpdAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process channel update")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("channel update announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.nodeAnn2, remotePeer,
	))
	require.NoError(t, err, "unable to process node ann")
	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("node announcement was broadcast")
	case <-time.After(2 * trickleDelay):
	}

	// Now we exchange the proofs, the messages will be broadcasted to the
	// network.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.localProofAnn,
	))
	require.NoError(t, err, "unable to process local proof")

	select {
	case <-tCtx.broadcastedMessage:
		t.Fatal("announcements were broadcast")
	case <-time.After(2 * trickleDelay):
	}

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.remoteProofAnn, remotePeer,
	))
	require.NoError(t, err, "unable to process remote proof")

	for i := 0; i < 5; i++ {
		select {
		case <-tCtx.broadcastedMessage:
		case <-time.After(time.Second):
			t.Fatal("announcement wasn't broadcast")
		}
	}

	// Finally, we again check that we'll ignore the remote giving us
	// announcements about our own channel.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, remotePeer,
	))
	if err == nil || !strings.Contains(err.Error(), "ignoring") {
		t.Fatalf("expected gossiper to ignore announcement, got: %v", err)
	}
}

// TestRejectCacheChannelAnn checks that if we reject a channel announcement,
// then if we attempt to validate it again, we'll reject it with the proper
// error.
func TestRejectCacheChannelAnn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	// First, we create a channel announcement to send over to our test
	// peer.
	batch, err := tCtx.createRemoteAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	remoteKey, err := btcec.ParsePubKey(batch.nodeAnn2.NodeID[:])
	require.NoError(t, err, "unable to parse pubkey")
	remotePeer := &mockPeer{remoteKey, nil, nil, atomic.Bool{}}

	// Before sending over the announcement, we'll modify it such that we
	// know it will always fail.
	chanID := batch.chanAnn.ShortChannelID.ToUint64()
	tCtx.router.queueValidationFail(chanID)

	// If we process the batch the first time we should get an error.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, remotePeer,
	))
	require.NotNil(t, err)

	// If we process it a *second* time, then we should get an error saying
	// we rejected it already.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, batch.chanAnn, remotePeer,
	))
	errStr := err.Error()
	require.Contains(t, errStr, "recently rejected")
}

// TestFutureMsgCacheEviction checks that when the cache's capacity is reached,
// saving one more item will evict the oldest item.
func TestFutureMsgCacheEviction(t *testing.T) {
	t.Parallel()

	// Create a future message cache with size 1.
	c := newFutureMsgCache(1)

	// Send two messages to the cache, which ends in the first message
	// being evicted.
	//
	// Put the first item.
	id := c.nextMsgID()
	evicted, err := c.Put(id, &cachedFutureMsg{height: 1, size: 1})
	require.NoError(t, err)
	require.False(t, evicted, "should not be evicted")

	// Put the second item.
	id = c.nextMsgID()
	evicted, err = c.Put(id, &cachedFutureMsg{height: 2, size: 1})
	require.NoError(t, err)
	require.True(t, evicted, "should be evicted")

	// The first item should have been evicted.
	//
	// NOTE: msg ID starts at 1, not 0.
	_, err = c.Get(1)
	require.ErrorIs(t, err, cache.ErrElementNotFound)

	// The second item should be found.
	item, err := c.Get(2)
	require.NoError(t, err)
	require.EqualValues(t, 2, item.height, "should be the second item")
}

// TestChanAnnBanningNonChanPeer asserts that non-channel peers who send bogus
// channel announcements are banned properly.
func TestChanAnnBanningNonChanPeer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 1000, false)
	require.NoError(t, err, "can't create context")

	nodePeer1 := &mockPeer{
		remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{},
	}
	nodePeer2 := &mockPeer{
		remoteKeyPriv2.PubKey(), nil, nil, atomic.Bool{},
	}

	// Loop 100 times to get nodePeer banned.
	for i := range DefaultBanThreshold {
		// Craft a valid channel announcement for a channel we don't
		// have. We will ensure that it fails validation by modifying
		// the tx script.
		ca, err := tCtx.createRemoteChannelAnnouncement(
			uint32(i),
			withFundingTxPrep(fundingTxPrepTypeInvalidOutput),
		)
		require.NoError(t, err, "can't create channel announcement")

		err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ca, nodePeer1,
		))
		require.ErrorIs(t, err, ErrInvalidFundingOutput)
	}

	// The peer should be banned now.
	require.True(t, tCtx.gossiper.isBanned(nodePeer1.PubKey()))

	// Assert that nodePeer has been disconnected.
	require.True(t, nodePeer1.disconnected.Load())

	// Mark the UTXO as spent so that we get the ErrChannelSpent error and
	// can thus tests that the gossiper ignores closed channels.
	ca, err := tCtx.createRemoteChannelAnnouncement(
		101, withFundingTxPrep(fundingTxPrepTypeSpent),
	)
	require.NoError(t, err, "can't create channel announcement")

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, ca, nodePeer2,
	))
	require.ErrorIs(t, err, ErrChannelSpent)

	// Check that the announcement's scid is marked as closed.
	isClosed, err := tCtx.gossiper.cfg.ScidCloser.IsClosedScid(
		ctx, ca.ShortChannelID,
	)
	require.Nil(t, err)
	require.True(t, isClosed)

	// Remove the scid from the reject cache.
	key := newRejectCacheKey(
		ca.GossipVersion(),
		ca.ShortChannelID.ToUint64(),
		sourceToPub(nodePeer2.IdentityKey()),
	)

	tCtx.gossiper.recentRejects.Delete(key)

	// The validateFundingTransaction method will mark this channel
	// as a zombie if any error occurs in the chanvalidate.Validate call.
	// For the sake of the rest of the test, however, we mark it as live
	// here.
	_ = tCtx.router.MarkEdgeLive(lnwire.GossipVersion1, ca.ShortChannelID)

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		ctx, ca, nodePeer2,
	))
	require.ErrorContains(t, err, "ignoring closed channel")

}

// TestChanAnnBanningChanPeer asserts that channel peers that are banned don't
// get disconnected.
func TestChanAnnBanningChanPeer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tCtx, err := createTestCtx(t, 1000, true)
	require.NoError(t, err, "can't create context")

	nodePeer := &mockPeer{remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{}}

	// Loop 100 times to get nodePeer banned.
	for i := range DefaultBanThreshold {
		// Craft a valid channel announcement for a channel we don't
		// have. We will ensure that it fails validation by modifying
		// the router.
		ca, err := tCtx.createRemoteChannelAnnouncement(
			uint32(i),
			withFundingTxPrep(fundingTxPrepTypeInvalidOutput),
		)
		require.NoError(t, err, "can't create channel announcement")

		err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
			ctx, ca, nodePeer,
		))
		require.ErrorIs(t, err, ErrInvalidFundingOutput)

	}

	// The peer should be banned now.
	require.True(t, tCtx.gossiper.isBanned(nodePeer.PubKey()))

	// Assert that the peer wasn't disconnected.
	require.False(t, nodePeer.disconnected.Load())
}

// TestChannelOnChainRejectionZombie tests which on-chain validation failures
// mark a channel as a zombie.
func TestChannelOnChainRejectionZombie(t *testing.T) {
	t.Parallel()

	ctx, err := createTestCtx(t, 1000, true)
	require.NoError(t, err)

	// To start,  we'll make an edge for the channel, but we won't add the
	// funding transaction to the mock blockchain, which should cause the
	// validation to fail below.
	chanAnn, err := ctx.createRemoteChannelAnnouncement(
		1, withFundingTxPrep(fundingTxPrepTypeNoTx),
	)
	require.NoError(t, err)

	// We expect this to fail as the transaction isn't present in the
	// chain (nor the block).
	assertChanChainRejection(
		t, ctx, chanAnn, ErrNoFundingTransaction, true,
	)

	// Next, we'll make another channel edge, but actually add it to the
	// graph this time.
	chanAnn, err = ctx.createRemoteChannelAnnouncement(
		2, withFundingTxPrep(fundingTxPrepTypeSpent),
	)
	require.NoError(t, err)

	// Instead now, we'll remove it from the set of UTXOs which should
	// cause the spentness validation to fail.
	assertChanChainRejection(t, ctx, chanAnn, ErrChannelSpent, true)

	// A funding script mismatch only proves that this announcement is
	// invalid. It must not poison the SCID for a later valid announcement.
	chanAnn, err = ctx.createRemoteChannelAnnouncement(
		3, withFundingTxPrep(fundingTxPrepTypeInvalidOutput),
	)
	require.NoError(t, err)
	assertChanChainRejection(
		t, ctx, chanAnn, ErrInvalidFundingOutput, false,
	)
}

func assertChanChainRejection(t *testing.T, ctx *testCtx,
	edge *lnwire.ChannelAnnouncement1, expectedErr error,
	expectZombie bool) {

	t.Helper()

	nodePeer := &mockPeer{bitcoinKeyPub2, nil, nil, atomic.Bool{}}
	errPromise := actor.NewPromise[error]()
	nMsg := &networkMsg{
		msg:        edge,
		isRemote:   true,
		peer:       nodePeer,
		source:     nodePeer.IdentityKey(),
		errPromise: errPromise,
	}

	_, added := ctx.gossiper.handleChanAnnouncement(
		t.Context(), nMsg, edge,
	)
	require.False(t, added)

	err := mustProcess(t, errPromise.Future())
	require.ErrorIs(t, err, expectedErr)

	// Check whether the rejection added the channel to the zombie index.
	isZombie, err := ctx.router.IsZombieEdge(edge.ShortChannelID)
	require.NoError(t, err)
	require.Equal(t, expectZombie, isZombie)
}

// TestRecoverGossipPanic tests that the finalizeGossipProcessing function
// correctly handles panics in gossip goroutines by recovering, logging, and
// sending errors back to callers.
func TestRecoverGossipPanic(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		setupMsg   func() (*networkMsg, actor.Future[error])
		checkError bool
	}{
		{
			name: "panic with full message context",
			setupMsg: func() (*networkMsg, actor.Future[error]) {
				promise := actor.NewPromise[error]()
				nMsg := &networkMsg{
					msg: &lnwire.ChannelUpdate1{
						Timestamp: testTimestamp,
					},
					peer: &mockPeer{
						remoteKeyPub1, nil, nil,
						atomic.Bool{},
					},
					errPromise: promise,
				}

				return nMsg, promise.Future()
			},
			checkError: true,
		},
		{
			name: "panic with nil message",
			setupMsg: func() (*networkMsg, actor.Future[error]) {
				promise := actor.NewPromise[error]()
				nMsg := &networkMsg{
					msg:        nil,
					peer:       nil,
					errPromise: promise,
				}

				return nMsg, promise.Future()
			},
			checkError: true,
		},
		{
			name: "panic with nil error promise",
			setupMsg: func() (*networkMsg, actor.Future[error]) {
				return &networkMsg{
					msg: &lnwire.ChannelUpdate1{
						Timestamp: testTimestamp,
					},
					peer:       nil,
					errPromise: nil,
				}, nil
			},
			checkError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, err := createTestCtx(t, proofMatureDelta, false)
			require.NoError(t, err)

			nMsg, errChan := tc.setupMsg()

			// Initialize a proper job so CompleteJob has a slot
			// to return.
			var jobIDRef *JobID
			if nMsg.msg != nil {
				job, err := ctx.gossiper.vb.InitJobDependencies(
					nMsg.msg,
				)
				require.NoError(t, err)
				jobIDRef = &job
			}

			// Create a function that will panic and then recover.
			panicked := make(chan struct{})
			go func() {
				defer ctx.gossiper.finalizeGossipProcessing(
					t.Context(), "testing",
					nMsg, jobIDRef,
				)
				defer close(panicked)

				panic("test panic")
			}()

			// Wait for the goroutine to complete.
			select {
			case <-panicked:
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for panic recovery")
			}

			// If we expect an error to be sent back, verify it.
			if tc.checkError {
				require.NotNil(t, errChan, "test expects "+
					"error but errChan is nil")
			}
			if tc.checkError && errChan != nil {
				err := mustProcess(t, errChan)
				require.Error(t, err)
				require.Contains(t, err.Error(), "panic while")
				require.Contains(t, err.Error(), "test panic")
			}
		})
	}
}

// TestRecoverGossipPanicBlockedErrorChannel verifies that the panic recovery
// does not hang when the error channel is unbuffered and not being read from.
// The recovery should use a non-blocking send with a default case.
func TestRecoverGossipPanicBlockedErrorChannel(t *testing.T) {
	t.Parallel()

	ctx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err)

	// The Promise-based design means Complete() is always non-blocking,
	// so panic recovery never hangs regardless of whether the caller
	// awaits the result.
	nMsg := &networkMsg{
		msg:        &lnwire.ChannelUpdate1{Timestamp: testTimestamp},
		peer:       &mockPeer{remoteKeyPub1, nil, nil, atomic.Bool{}},
		errPromise: actor.NewPromise[error](),
	}

	// Initialize a proper job so CompleteJob has a slot to return.
	jobID, err := ctx.gossiper.vb.InitJobDependencies(nMsg.msg)
	require.NoError(t, err)

	panicked := make(chan struct{})
	go func() {
		defer ctx.gossiper.finalizeGossipProcessing(
			t.Context(), "testing", nMsg, &jobID,
		)
		defer close(panicked)

		panic("test panic")
	}()

	// Should not hang - the default case should handle blocked channel.
	select {
	case <-panicked:
		// Success - didn't hang.
	case <-time.After(time.Second):
		t.Fatal("panic recovery hung on blocked error channel")
	}
}

// TestRecoverGossipPanicSignalsDependents verifies that when a parent job
// panics during gossip processing, the panic recovery correctly signals
// dependent jobs via the validation barrier so they don't block forever.
func TestRecoverGossipPanicSignalsDependents(t *testing.T) {
	t.Parallel()

	ctx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err)

	// Create a channel announcement directly without mocks. We only need
	// it to register with the validation barrier.
	chanAnn := &lnwire.ChannelAnnouncement1{
		ShortChannelID: lnwire.NewShortChanIDFromInt(12345),
		NodeID1:        [33]byte{0x02},
		NodeID2:        [33]byte{0x03},
	}

	// Register the channel announcement as a parent job.
	parentJobID, err := ctx.gossiper.vb.InitJobDependencies(chanAnn)
	require.NoError(t, err)

	// Create a channel update that depends on this channel announcement.
	// Channel updates wait for their parent channel announcement.
	chanUpdate := &lnwire.ChannelUpdate1{
		ShortChannelID: chanAnn.ShortChannelID,
		Timestamp:      testTimestamp,
	}

	// Register the channel update as a child job.
	childJobID, err := ctx.gossiper.vb.InitJobDependencies(chanUpdate)
	require.NoError(t, err)

	// Start a goroutine that waits for the parent job to complete.
	childDone := make(chan error, 1)
	go func() {
		err := ctx.gossiper.vb.WaitForParents(childJobID, chanUpdate)
		childDone <- err
	}()

	// Give the child goroutine time to start waiting.
	time.Sleep(50 * time.Millisecond)

	// Now simulate the parent job panicking and recovering.
	// The recovery should call SignalDependents.
	errPromise := actor.NewPromise[error]()
	nMsg := &networkMsg{
		msg: chanAnn,
		peer: &mockPeer{
			remoteKeyPub1, nil, nil, atomic.Bool{},
		},
		errPromise: errPromise,
	}

	panicked := make(chan struct{})
	go func() {
		defer ctx.gossiper.finalizeGossipProcessing(
			t.Context(), "testing", nMsg, &parentJobID,
		)
		defer close(panicked)

		panic("parent job panic")
	}()

	// Wait for the panic to be recovered.
	select {
	case <-panicked:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for panic recovery")
	}

	// Verify error was sent back on the parent's error promise.
	err = mustProcess(t, errPromise.Future())
	require.Error(t, err)
	require.Contains(t, err.Error(), "panic while")
	require.Contains(t, err.Error(), "parent job panic")

	// The child job should now be unblocked because SignalDependents
	// was called during panic recovery.
	select {
	case err := <-childDone:
		// Child should complete without error (or with nil if
		// parent jobs are now empty).
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("child job still blocked - SignalDependents " +
			"did not unblock waiting jobs")
	}

	// Clean up the child job. The parent job was already completed by
	// finalizeGossipProcessing.
	ctx.gossiper.vb.CompleteJob()
}

// TestRecoverGossipPanicNilJobID verifies that panic recovery works correctly
// when jobID is nil (e.g., for AnnounceSignatures which bypass the validation
// barrier).
func TestRecoverGossipPanicNilJobID(t *testing.T) {
	t.Parallel()

	ctx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err)

	// Create an announce signatures message (these bypass validation
	// barrier and thus have nil jobID in the recovery path).
	annSigs := &lnwire.AnnounceSignatures1{
		ShortChannelID: lnwire.NewShortChanIDFromInt(12345),
	}

	errPromise := actor.NewPromise[error]()
	nMsg := &networkMsg{
		msg: annSigs,
		peer: &mockPeer{
			remoteKeyPub1, nil, nil, atomic.Bool{},
		},
		errPromise: errPromise,
	}

	// Call finalizeGossipProcessing with nil jobID (simulating the
	// AnnounceSignatures serial processing path).
	panicked := make(chan struct{})
	go func() {
		defer ctx.gossiper.finalizeGossipProcessing(
			t.Context(), "processing", nMsg, nil,
		)
		defer close(panicked)

		panic("announce signatures panic")
	}()

	// Wait for panic recovery.
	select {
	case <-panicked:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for panic recovery")
	}

	// Verify error was sent back.
	err = mustProcess(t, errPromise.Future())
	require.Error(t, err)
	require.Contains(t, err.Error(), "panic while")
	require.Contains(t, err.Error(), "announce signatures panic")
}

// TestGossiperShutdownWrongChainAnnouncement tests that the gossiper can shut
// down cleanly after processing a channel announcement with the wrong chain
// hash. This is a regression test for a bug where the gossiper would deadlock
// on shutdown because more errors were sent on the error channel than it would
// buffer, and no one was reading those error messages.
//
// In this test we trigger the sending of two error messages:
// 1. First send when rejecting the wrong-chain announcement
// 2. Second send when SignalDependents returns an error
//
// Since the error channel had a buffer of 1, the second send would block
// forever, preventing the goroutine from completing and causing Stop() to hang
// on wg.Wait().
func TestGossiperShutdownWrongChainAnnouncement(t *testing.T) {
	t.Parallel()

	// Create a test context with the gossiper configured for MainNet.
	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err)

	// Create a channel announcement with:
	// 1. Wrong chain hash (SimNet instead of MainNet)
	// 2. NodeID1 == NodeID2
	//
	// The first condition triggers the first error message to be sent, and
	// the second condition causes SignalDependents to attempt to remove the
	// same dependent job twice, which then triggers the second error
	// message to be sent.
	wrongChainAnn := &lnwire.ChannelAnnouncement1{
		ChainHash: *chaincfg.SimNetParams.GenesisHash,
		ShortChannelID: lnwire.ShortChannelID{
			BlockHeight: 1,
			TxIndex:     0,
			TxPosition:  0,
		},
		Features: testFeatures,
	}
	// Use the SAME public key for NodeID1 and NodeID2 to trigger the
	// second error message.
	copy(wrongChainAnn.NodeID1[:], remoteKeyPub1.SerializeCompressed())
	copy(wrongChainAnn.NodeID2[:], remoteKeyPub1.SerializeCompressed())
	copy(wrongChainAnn.BitcoinKey1[:], bitcoinKeyPub1.SerializeCompressed())
	copy(wrongChainAnn.BitcoinKey2[:], bitcoinKeyPub2.SerializeCompressed())

	nodePeer := &mockPeer{remoteKeyPub1, nil, nil, atomic.Bool{}}

	// Process the announcement without reading from the error channel,
	// exactly as Brontide does.
	_ = tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), wrongChainAnn, nodePeer,
	)

	// Give the gossiper time to process the announcement.
	time.Sleep(100 * time.Millisecond)

	// Now stop the gossiper. This should complete without hanging.
	// If the bug is present, Stop() will hang forever because a goroutine
	// is blocked trying to send to the error channel a second time.
	require.NoError(t, tCtx.gossiper.Stop())
}

// TestGossipSyncerRace verifies that there is no race when the gossiper flushes
// a pending batch of new announcements to the network while concurrently
// processing a GossipTimestampRange message from a peer.
func TestGossipSyncerRace(t *testing.T) {
	t.Parallel()

	tCtx, err := createTestCtx(t, 0, false)
	require.NoError(t, err)

	nodePeer := &mockPeer{remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{}}

	// Connect the remote peer so it can send us a GossipTimestampRange
	// message.
	tCtx.gossiper.InitSyncState(nodePeer)

	errCh := make(chan error, 1)

	go func() {
		// Wait for the trickle delay to elapse before sending the
		// GossipTimestampRange message.
		time.Sleep(trickleDelay)

		gossipTimestampRange := &lnwire.GossipTimestampRange{
			ChainHash:      tCtx.gossiper.syncMgr.cfg.ChainHash,
			FirstTimestamp: uint32(time.Now().Unix()),
			TimestampRange: 3600,
		}

		err := mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
			t.Context(), gossipTimestampRange, nodePeer,
		))
		errCh <- err
	}()

	// Send a channel announcement from the remote peer, which will be
	// flushed to the network after the trickle delay.
	ca, err := tCtx.createRemoteChannelAnnouncement(0)
	require.NoError(t, err)

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), ca, nodePeer,
	))
	require.NoError(t, err)

	// After the trickle delay, the channel announcement is flushed to the
	// network. At the same time, the peer sends a GossipTimestampRange
	// message, which could trigger a race.
	select {
	case <-tCtx.broadcastedMessage:
	case <-time.After(2 * trickleDelay):
		t.Fatal("announcement was not broadcast")
	}

	// Ensure the goroutine completed successfully.
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for gossip message processing")
	}
}

// TestPrematureAnnouncementProcessing checks that a channel announcement
// carrying a future block height is correctly deferred via isPremature and
// then re-processed once the target block arrives.
func TestPrematureAnnouncementProcessing(t *testing.T) {
	t.Parallel()

	// Start the gossiper at block height 100.
	const startHeight = 100
	tCtx, err := createTestCtx(t, startHeight, false)
	require.NoError(t, err)

	nodePeer := &mockPeer{remoteKeyPriv1.PubKey(), nil, nil, atomic.Bool{}}

	// Create a channel announcement at a future block height (200 > 100).
	// The default fundingTxPrepTypeGood option pre-registers chain mock
	// expectations for height 200, which will be consumed when the
	// announcement is re-processed after the block arrives.
	futureHeight := uint32(200)
	prematureAnn, err := tCtx.createRemoteChannelAnnouncement(futureHeight)
	require.NoError(t, err)

	// Submit the premature announcement. The gossiper should accept it
	// immediately with a nil error (deferred to future block), not block.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), prematureAnn, nodePeer,
	))
	require.NoError(t, err)

	// Advance the block height to 200. This triggers resendFutureMessages,
	// which re-queues the cached announcement copy into the processing
	// pipeline.
	tCtx.notifier.notifyBlock(chainhash.Hash{}, futureHeight)

	// Wait for the announcement to be broadcast. This confirms the gossiper
	// re-processed the deferred announcement and remains fully operational.
	select {
	case <-tCtx.broadcastedMessage:
	case <-time.After(2 * trickleDelay):
		t.Fatal("premature announcement was not " +
			"broadcast after block height advanced")
	}

	// Verify the gossiper is still live by processing a second normal
	// announcement at the current block height. This would time out if
	// the gossiper's networkHandler goroutine were blocked.
	normalAnn, err := tCtx.createRemoteChannelAnnouncement(startHeight)
	require.NoError(t, err)

	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), normalAnn, nodePeer,
	))
	require.NoError(t, err)
}

// TestProcessRemoteAnnouncementPeerQuit verifies that
// ProcessRemoteAnnouncement completes the returned future with ErrPeerQuitting
// when the peer's quit channel is closed before the message can be enqueued.
func TestProcessRemoteAnnouncementPeerQuit(t *testing.T) {
	t.Parallel()

	// Construct a gossiper without starting it so that nobody reads from
	// networkMsgs. This forces the send in the select to block, making the
	// peer quit signal the only ready case.
	gossiper := New(Config{
		ChainParams: &chaincfg.MainNetParams,
	}, selfKeyDesc)

	// Create a peer whose quit channel is already closed.
	quitChan := make(chan struct{})
	close(quitChan)
	peer := &mockPeer{
		pk:   remoteKeyPriv1.PubKey(),
		quit: quitChan,
	}

	f := gossiper.ProcessRemoteAnnouncement(
		t.Context(), &lnwire.ChannelUpdate1{}, peer,
	)

	err := mustProcess(t, f)
	require.ErrorIs(t, err, ErrPeerQuitting)
}

// TestProcessRemoteAnnouncementCtxCancel verifies that
// ProcessRemoteAnnouncement completes the returned future with the context
// error when the context is cancelled before the message can be enqueued.
func TestProcessRemoteAnnouncementCtxCancel(t *testing.T) {
	t.Parallel()

	gossiper := New(Config{
		ChainParams: &chaincfg.MainNetParams,
	}, selfKeyDesc)

	peer := &mockPeer{
		pk:   remoteKeyPriv1.PubKey(),
		quit: make(chan struct{}),
	}

	// Cancel the context before calling ProcessRemoteAnnouncement.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	f := gossiper.ProcessRemoteAnnouncement(
		ctx, &lnwire.ChannelUpdate1{}, peer,
	)

	err := mustProcess(t, f)
	require.ErrorIs(t, err, context.Canceled)
}

// TestProcessRemoteAnnouncementGossiperQuit verifies that
// ProcessRemoteAnnouncement completes the returned future with
// ErrGossiperShuttingDown when the gossiper's quit channel is closed before
// the message can be enqueued.
func TestProcessRemoteAnnouncementGossiperQuit(t *testing.T) {
	t.Parallel()

	gossiper := New(Config{
		ChainParams: &chaincfg.MainNetParams,
	}, selfKeyDesc)

	// Close the gossiper's quit channel to simulate shutdown.
	close(gossiper.quit)

	peer := &mockPeer{
		pk:   remoteKeyPriv1.PubKey(),
		quit: make(chan struct{}),
	}

	f := gossiper.ProcessRemoteAnnouncement(
		t.Context(), &lnwire.ChannelUpdate1{}, peer,
	)

	err := mustProcess(t, f)
	require.ErrorIs(t, err, ErrGossiperShuttingDown)
}

// TestLocalChanUpdateWithoutEdge asserts that a local channel update for an
// edge that isn't in the graph is answered with an error, instead of being
// parked until an announcement arrives that will never come. The caller of a
// local update waits on the result, so parking it would block that caller
// forever.
func TestLocalChanUpdateWithoutEdge(t *testing.T) {
	t.Parallel()

	tCtx, err := createTestCtx(t, proofMatureDelta, false)
	require.NoError(t, err, "can't create context")

	batch, err := tCtx.createLocalAnnouncements(0)
	require.NoError(t, err, "can't generate announcements")

	// We add our channel, then remove its edge from the graph again, as
	// the funding manager does with the alias edge of a zero-conf channel
	// once it confirms.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanAnn,
	))
	require.NoError(t, err, "unable to process channel announcement")

	scid := batch.chanAnn.ShortChannelID.ToUint64()
	tCtx.router.mu.Lock()
	delete(tCtx.router.infos, scid)
	delete(tCtx.router.edges, scid)
	tCtx.router.mu.Unlock()

	// A local update built from the removed edge now reaches the
	// gossiper.
	err = mustProcess(t, tCtx.gossiper.ProcessLocalAnnouncement(
		batch.chanUpdAnn1,
	))
	require.ErrorIs(t, err, graphdb.ErrEdgeNotFound)

	// The update must not be broadcast.
	select {
	case msg := <-tCtx.broadcastedMessage:
		t.Fatalf("unexpected broadcast: %v", msg)
	case <-time.After(2 * trickleDelay):
	}
}

// TestRequestedChannelIsQueryProgress asserts that the gossiper tells the
// syncer of a peer what became of each channel which we requested from that
// peer. This is what tells the syncer whether the peer is making progress on
// our query. A requested channel that we reject isn't progress, and neither is
// a channel which another peer gave us.
func TestRequestedChannelIsQueryProgress(t *testing.T) {
	t.Parallel()

	tCtx, err := createTestCtx(t, 10, false)
	require.NoError(t, err)

	newPeer := func() *mockPeer {
		priv, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		return &mockPeer{priv.PubKey(), nil, nil, atomic.Bool{}}
	}

	// The first peer to connect is chosen for the initial historical
	// sync. We want to start the syncs of the peers we look at ourselves,
	// so that we know when their syncers wait for a reply.
	tCtx.gossiper.InitSyncState(newPeer())

	// newWaitingSyncer connects a peer and starts a historical sync with
	// it. It returns once the syncer of that peer waits for the reply to
	// the first query of the sync.
	newWaitingSyncer := func() (*mockPeer, *GossipSyncer) {
		peer := newPeer()
		tCtx.gossiper.InitSyncState(peer)

		s, ok := tCtx.gossiper.syncMgr.GossipSyncer(peer.PubKey())
		require.True(t, ok)
		require.NoError(t, s.historicalSync())

		// The syncer holds its lock from before it sends the query
		// until it has started to wait for the reply.
		require.Eventually(t, func() bool {
			s.Lock()
			defer s.Unlock()

			return s.syncState() == waitingQueryRangeReply
		}, 5*time.Second, 10*time.Millisecond)

		return peer, s
	}

	peer, syncer := newWaitingSyncer()
	otherPeer, otherSyncer := newWaitingSyncer()

	// pendingChans returns the requested channels which the peer of the
	// syncer has yet to be credited for. It also asserts that we aren't
	// processing any of them at the moment.
	pendingChans := func(s *GossipSyncer) []lnwire.ShortChannelID {
		s.queryWatchdog.mu.Lock()
		defer s.queryWatchdog.mu.Unlock()

		require.Empty(t, s.queryWatchdog.processing)

		chans := make([]lnwire.ShortChannelID, 0)
		for scid := range s.queryWatchdog.requested {
			chans = append(chans, scid)
		}

		return chans
	}

	// Both syncers then request the same two channels from their peers.
	chanAnn, err := tCtx.createRemoteChannelAnnouncement(0)
	require.NoError(t, err)
	badChanAnn, err := tCtx.createRemoteChannelAnnouncement(
		1, withFundingTxPrep(fundingTxPrepTypeInvalidOutput),
	)
	require.NoError(t, err)

	scid, badSCID := chanAnn.ShortChannelID, badChanAnn.ShortChannelID
	requested := []lnwire.ShortChannelID{scid, badSCID}

	syncer.queryWatchdog.arm(time.Hour, requested)
	otherSyncer.queryWatchdog.arm(time.Hour, requested)

	// The first peer gives us one of them, which we add to our graph. Its
	// syncer no longer waits for that channel, while the syncer of the
	// other peer still does.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), chanAnn, peer,
	))
	require.NoError(t, err)

	require.Equal(
		t, []lnwire.ShortChannelID{badSCID}, pendingChans(syncer),
	)
	require.ElementsMatch(t, requested, pendingChans(otherSyncer))

	// The first peer now gives us the other channel, which we reject. Its
	// syncer keeps waiting for that channel.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), badChanAnn, peer,
	))
	require.ErrorIs(t, err, ErrInvalidFundingOutput)

	require.Equal(
		t, []lnwire.ShortChannelID{badSCID}, pendingChans(syncer),
	)
	require.ElementsMatch(t, requested, pendingChans(otherSyncer))

	// The other peer gives us the first channel as well. We know it by
	// now, which isn't held against that peer: it gave us what we asked
	// for.
	err = mustProcess(t, tCtx.gossiper.ProcessRemoteAnnouncement(
		t.Context(), chanAnn, otherPeer,
	))
	require.NoError(t, err)

	require.Equal(
		t, []lnwire.ShortChannelID{badSCID}, pendingChans(syncer),
	)
	require.Equal(
		t, []lnwire.ShortChannelID{badSCID}, pendingChans(otherSyncer),
	)
}
