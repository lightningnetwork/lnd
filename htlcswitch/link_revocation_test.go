package htlcswitch

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

type revocationTower struct {
	TowerClient
	backup func(*lnwire.ChannelID, uint64) error
}

func (r revocationTower) BackupState(id *lnwire.ChannelID,
	height uint64) error {

	return r.backup(id, height)
}

// pendingForwardingRevocation leaves Alice one revocation away from forwarding
// Bob's HTLC. The revoked state has a nonzero height.
func pendingForwardingRevocation(t *testing.T, alice,
	bob *lnwallet.LightningChannel) *lnwire.RevokeAndAck {

	t.Helper()
	require.NoError(t, lnwallet.ForceStateTransition(alice, bob))

	amount := lnwire.NewMSatFromSatoshis(10000)
	onion, err := generateRoute(hop.NewLegacyPayload(&sphinx.HopData{
		NextAddress:   [8]byte{7: 42},
		ForwardAmount: uint64(amount),
		OutgoingCltv:  testStartingHeight + 20,
	}))
	require.NoError(t, err)
	add := &lnwire.UpdateAddHTLC{
		Amount:      amount,
		PaymentHash: [32]byte{1},
		Expiry:      testStartingHeight + 40,
		OnionBlob:   onion,
	}
	_, err = bob.AddHTLC(add, nil)
	require.NoError(t, err)
	_, err = alice.ReceiveHTLC(add)
	require.NoError(t, err)

	bobSig, err := bob.SignNextCommitment(t.Context())
	require.NoError(t, err)
	require.NoError(t, alice.ReceiveNewCommitment(bobSig.CommitSigs))
	aliceRev, _, _, err := alice.RevokeCurrentCommitment()
	require.NoError(t, err)
	_, _, err = bob.ReceiveRevocation(aliceRev)
	require.NoError(t, err)
	aliceSig, err := alice.SignNextCommitment(t.Context())
	require.NoError(t, err)
	require.NoError(t, bob.ReceiveNewCommitment(aliceSig.CommitSigs))
	bobRev, _, _, err := bob.RevokeCurrentCommitment()
	require.NoError(t, err)

	return bobRev
}

// TestRemoteRevocationNotifications checks both consumers of a durable
// revocation and the link's decision to forward the newly locked-in HTLC.
func TestRemoteRevocationNotifications(t *testing.T) {
	t.Parallel()

	courtErr := errors.New("court unavailable")
	backupErr := errors.New("backup unavailable")
	towerFailure := LinkFailureError{
		code:          ErrInternalError,
		Warning:       true,
		FailureAction: LinkFailureDisconnect,
	}
	revokeFailure := LinkFailureError{
		code:          ErrInvalidRevocation,
		FailureAction: LinkFailureDisconnect,
	}
	tests := []struct {
		name        string
		courtErr    error
		backupErr   error
		shutdown    bool
		noTower     bool
		rejected    bool
		wantErr     error
		wantFailure *LinkFailureError
		wantCalls   []string
	}{{
		name:      "active",
		wantCalls: []string{"court", "tower", "forward"},
	}, {
		name:      "shutdown",
		shutdown:  true,
		wantCalls: []string{"court", "tower"},
	}, {
		name:      "court failure",
		courtErr:  courtErr,
		wantErr:   courtErr,
		wantCalls: []string{"court", "tower"},
	}, {
		name:        "tower failure",
		backupErr:   backupErr,
		wantErr:     backupErr,
		wantFailure: &towerFailure,
		wantCalls:   []string{"court", "tower", "fail"},
	}, {
		name:      "both fail",
		courtErr:  courtErr,
		backupErr: backupErr,
		wantErr:   courtErr,
		wantCalls: []string{"court", "tower"},
	}, {
		name:      "tower failure during shutdown",
		backupErr: backupErr,
		shutdown:  true,
		wantCalls: []string{"court", "tower"},
	}, {
		name:      "court failure during shutdown",
		courtErr:  courtErr,
		shutdown:  true,
		wantErr:   courtErr,
		wantCalls: []string{"court", "tower"},
	}, {
		name:      "no tower",
		noTower:   true,
		wantCalls: []string{"court", "forward"},
	}, {
		name:        "rejected revocation",
		rejected:    true,
		wantErr:     lnwallet.ErrUnexpectedRevocation,
		wantFailure: &revokeFailure,
		wantCalls:   []string{"fail"},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			alice, bob, err := lnwallet.CreateTestChannels(
				t, channeldb.SingleFunderTweaklessBit,
			)
			require.NoError(t, err)
			link, ok := NewChannelLink(ChannelLinkConfig{
				DisallowQuiescence: true,
			}, alice).(*channelLink)
			require.True(t, ok)

			var (
				calls   []string
				failure *LinkFailureError
				wantSet []channeldb.HTLC
			)
			chanID := lnwire.NewChanIDFromOutPoint(
				bob.ChannelPoint(),
			)
			rev := &lnwire.RevokeAndAck{}
			if !tc.rejected {
				rev = pendingForwardingRevocation(t, alice, bob)
				tip, err := alice.State().RemoteCommitChainTip()
				require.NoError(t, err)
				wantSet = tip.Commitment.Htlcs
				require.Len(t, wantSet, 1)
			}

			oldHeight := alice.State().RemoteCommitment.CommitHeight
			link.cfg.NotifyContractUpdate = func(
				update *contractcourt.ContractUpdate) error {

				calls = append(calls, "court")
				require.Equal(t, contractcourt.RemoteHtlcSet,
					update.HtlcKey)
				require.Equal(t, wantSet, update.Htlcs)

				// Read the package from disk before signaling
				// shutdown at this point in the handler.
				pkgs, err := alice.LoadFwdPkgs()
				require.NoError(t, err)
				require.NotEmpty(t, pkgs)
				pkg := pkgs[len(pkgs)-1]
				require.Equal(t, oldHeight+1, pkg.Height)
				require.Len(t, pkg.Adds, 1)
				require.Equal(t, channeldb.FwdStateLockedIn,
					pkg.State)
				if tc.shutdown {
					link.cg.Quit()
				}

				return tc.courtErr
			}
			if !tc.noTower {
				link.cfg.TowerClient = revocationTower{
					backup: func(
						id *lnwire.ChannelID,
						height uint64) error {

						calls = append(calls, "tower")
						require.Equal(t, &chanID, id)
						require.Equal(t,
							oldHeight, height)

						return tc.backupErr
					}}
			}
			link.cfg.OnChannelFailure = func(id lnwire.ChannelID,
				scid lnwire.ShortChannelID,
				f LinkFailureError) {

				calls = append(calls, "fail")
				require.Equal(t, chanID, id)
				require.Equal(t, alice.ShortChanID(), scid)
				failure = &f
			}
			link.mailBox = newMemoryMailBox(&mailBoxConfig{})
			link.cfg.BestHeight = func() uint32 {
				return testStartingHeight
			}
			link.cfg.ShouldFwdExpAccountability = func() bool {
				return false
			}
			link.cfg.DecodeHopIterators = newMockIteratorDecoder().
				DecodeHopIterators
			link.cfg.ExtractErrorEncrypter = func(
				*btcec.PublicKey) (
				hop.ErrorEncrypter, lnwire.FailCode) {

				return NewMockObfuscator(), lnwire.CodeNone
			}
			link.cfg.ForwardPackets = func(
				_ <-chan struct{}, _ bool,
				pkts ...*htlcPacket) error {

				calls = append(calls, "forward")
				require.Len(t, pkts, 1)
				add, ok := pkts[0].htlc.(*lnwire.UpdateAddHTLC)
				require.True(t, ok)
				require.Equal(
					t, wantSet[0].RHash, add.PaymentHash,
				)
				require.Equal(
					t, lnwire.NewMSatFromSatoshis(10000),
					add.Amount,
				)
				require.Equal(t, uint32(testStartingHeight+20),
					add.Expiry)
				require.Equal(
					t, lnwire.NewShortChanIDFromInt(42),
					pkts[0].outgoingChanID,
				)

				return nil
			}

			err = link.processRemoteRevokeAndAck(t.Context(), rev)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.courtErr != nil {
				require.EqualError(
					t, err,
					"unable to notify contract update: "+
						courtErr.Error(),
				)
			}
			require.Equal(t, tc.wantCalls, calls)
			require.Equal(t, tc.wantFailure, failure)
			require.Equal(t, tc.wantFailure != nil, link.failed)
		})
	}
}
