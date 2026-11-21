package wtdb

import (
	"testing"

	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/watchtower/blob"
	"github.com/lightningnetwork/lnd/watchtower/wtpolicy"
	"github.com/stretchr/testify/require"
)

// TestInsertStateUpdateWriteFailureWatermark verifies that a failed write
// reports the last durable sequence number instead of the proposed sequence.
func TestInsertStateUpdateWriteFailureWatermark(t *testing.T) {
	t.Parallel()

	bdb, err := NewBoltBackendCreator(
		true, t.TempDir(), "watchtower.db",
	)(&kvdb.BoltConfig{DBTimeout: kvdb.DefaultDBTimeout})
	require.NoError(t, err)

	db, err := OpenTowerDB(bdb)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	var sessionID SessionID
	session := &SessionInfo{
		ID: sessionID,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistAnchorCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 2,
		},
	}
	require.NoError(t, db.InsertSessionInfo(session))

	commitType, err := session.Policy.BlobType.CommitmentType(nil)
	require.NoError(t, err)
	kit, err := commitType.EmptyJusticeKit()
	require.NoError(t, err)
	testBlob := make([]byte, blob.Size(kit))

	firstUpdate := &SessionStateUpdate{
		ID:            sessionID,
		SeqNum:        1,
		EncryptedBlob: testBlob,
	}
	lastApplied, err := db.InsertStateUpdate(firstUpdate)
	require.NoError(t, err)
	require.Equal(t, uint16(1), lastApplied)

	// Remove the session's hint index so the next update fails after its
	// session and state-update writes have been staged in the transaction.
	err = kvdb.Update(db.db, func(tx kvdb.RwTx) error {
		updateIndex := tx.ReadWriteBucket(updateIndexBkt)
		if updateIndex == nil {
			return ErrUninitializedDB
		}

		return updateIndex.DeleteNestedBucket(sessionID[:])
	}, func() {})
	require.NoError(t, err)

	secondUpdate := &SessionStateUpdate{
		ID:            sessionID,
		SeqNum:        2,
		LastApplied:   1,
		Hint:          blob.BreachHint{1},
		EncryptedBlob: testBlob,
	}
	lastApplied, err = db.InsertStateUpdate(secondUpdate)
	require.ErrorIs(t, err, ErrNoSessionHintIndex)
	require.Equal(t, uint16(1), lastApplied)

	storedSession, err := db.GetSessionInfo(&sessionID)
	require.NoError(t, err)
	require.Equal(t, uint16(1), storedSession.LastApplied)

	matches, err := db.QueryMatches([]blob.BreachHint{secondUpdate.Hint})
	require.NoError(t, err)
	require.Empty(t, matches)
}
