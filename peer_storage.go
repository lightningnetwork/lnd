package lnd

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/routing/route"
)

// peerStorageRetention is the number of blocks we keep a peer's blob after
// its last channel with us has closed. BOLT 1 asks for at least 2016 blocks,
// so a peer that lost its data has about two weeks to come back for it.
const peerStorageRetention = 2016

// stalePeerStorageOwners returns the peers whose blob can be deleted: they
// have no open channel with us, none of their channels is still closing, and
// their last channel closed at least peerStorageRetention blocks before
// height.
//
// A peer whose channels were all canceled before their funding confirmed is
// stale right away. Such channels never existed on chain, so there is nothing
// for the peer to recover, and their close records carry no close height to
// wait from. A peer we hold no close record for is kept, since we can't tell
// how long ago its channels closed.
func stalePeerStorageOwners(owners []route.Vertex,
	hasOpenChannel func(route.Vertex) (bool, error),
	closed []*channeldb.ChannelCloseSummary,
	height uint32) ([]route.Vertex, error) {

	type closeInfo struct {
		lastHeight uint32
		confirmed  bool
		pending    bool
	}

	closes := make(map[route.Vertex]*closeInfo)
	for _, summary := range closed {
		if summary.RemotePub == nil {
			continue
		}

		owner := route.NewVertex(summary.RemotePub)
		info, ok := closes[owner]
		if !ok {
			info = &closeInfo{}
			closes[owner] = info
		}

		info.pending = info.pending || summary.IsPending

		if summary.CloseType == channeldb.FundingCanceled {
			continue
		}

		info.confirmed = true
		info.lastHeight = max(info.lastHeight, summary.CloseHeight)
	}

	var stale []route.Vertex
	for _, owner := range owners {
		open, err := hasOpenChannel(owner)
		if err != nil {
			return nil, err
		}
		if open {
			continue
		}

		info, ok := closes[owner]
		if !ok || info.pending {
			continue
		}

		if info.confirmed &&
			height < info.lastHeight+peerStorageRetention {

			continue
		}

		stale = append(stale, owner)
	}

	return stale, nil
}

// prunePeerStorage deletes the blobs of peers whose last channel closed long
// enough ago, see stalePeerStorageOwners.
func (s *server) prunePeerStorage() error {
	owners, err := s.miscDB.FetchPeerStorageOwners()
	if err != nil {
		return fmt.Errorf("unable to list peer storage: %w", err)
	}
	if len(owners) == 0 {
		return nil
	}

	_, height, err := s.cc.ChainIO.GetBestBlock()
	if err != nil {
		return fmt.Errorf("unable to get best block: %w", err)
	}

	closed, err := s.chanStateDB.FetchClosedChannels(false)
	if err != nil && !errors.Is(err, channeldb.ErrNoClosedChannels) {
		return fmt.Errorf("unable to fetch closed channels: %w", err)
	}

	hasOpenChannel := func(owner route.Vertex) (bool, error) {
		pubKey, err := btcec.ParsePubKey(owner[:])
		if err != nil {
			return false, err
		}

		channels, err := s.chanStateDB.FetchOpenChannels(pubKey)
		if err != nil {
			return false, err
		}

		return len(channels) > 0, nil
	}

	stale, err := stalePeerStorageOwners(
		owners, hasOpenChannel, closed, uint32(height),
	)
	if err != nil {
		return err
	}

	for _, owner := range stale {
		srvrLog.Infof("Deleting peer storage of %v, its last channel "+
			"closed more than %d blocks ago", owner,
			peerStorageRetention)

		if err := s.miscDB.DeletePeerStorage(owner); err != nil {
			return fmt.Errorf("unable to delete peer storage: %w",
				err)
		}
	}

	return nil
}
