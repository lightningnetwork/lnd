package wtdb_test

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/watchtower"
	"github.com/lightningnetwork/lnd/watchtower/blob"
	"github.com/lightningnetwork/lnd/watchtower/wtdb"
	"github.com/lightningnetwork/lnd/watchtower/wtmock"
	"github.com/lightningnetwork/lnd/watchtower/wtpolicy"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

var (
	testBlob = make(
		[]byte, blob.NonceSize+blob.V0PlaintextSize+
			blob.CiphertextExpansion,
	)
)

// dbInit is a closure used to initialize a watchtower.DB instance.
type dbInit func(*testing.T) watchtower.DB

// towerDBHarness holds the resources required to execute the tower db tests.
type towerDBHarness struct {
	t  *testing.T
	db watchtower.DB
}

// newTowerDBHarness initializes a fresh test harness for testing watchtower.DB
// implementations.
func newTowerDBHarness(t *testing.T, init dbInit) *towerDBHarness {
	db := init(t)

	h := &towerDBHarness{
		t:  t,
		db: db,
	}

	return h
}

// insertSession attempts to isnert the passed session and asserts that the
// error returned matches expErr.
func (h *towerDBHarness) insertSession(s *wtdb.SessionInfo, expErr error) {
	h.t.Helper()

	err := h.db.InsertSessionInfo(s)
	require.ErrorIs(h.t, err, expErr)
}

// getSession retrieves the session identified by id, asserting that the call
// returns expErr. If successful, the found session is returned.
func (h *towerDBHarness) getSession(id *wtdb.SessionID,
	expErr error) *wtdb.SessionInfo {

	h.t.Helper()

	session, err := h.db.GetSessionInfo(id)
	require.ErrorIs(h.t, err, expErr)

	return session
}

// insertUpdate attempts to insert the passed state update and asserts that the
// error returned matches expErr. If successful, the session's last applied
// value is returned.
func (h *towerDBHarness) insertUpdate(s *wtdb.SessionStateUpdate,
	expErr error) uint16 {

	h.t.Helper()

	lastApplied, err := h.db.InsertStateUpdate(s)
	require.ErrorIs(h.t, err, expErr)

	return lastApplied
}

// deleteSession attempts to delete the session identified by id and asserts
// that the error returned from DeleteSession matches the expected error.
func (h *towerDBHarness) deleteSession(id wtdb.SessionID, expErr error) {
	h.t.Helper()

	err := h.db.DeleteSession(id)
	require.ErrorIs(h.t, err, expErr)
}

// queryMatches queries that database for the passed breach hint, returning all
// matches found.
func (h *towerDBHarness) queryMatches(hint blob.BreachHint) []wtdb.Match {
	h.t.Helper()

	matches, err := h.db.QueryMatches([]blob.BreachHint{hint})
	require.NoError(h.t, err)

	return matches
}

// hasUpdate queries the database for the passed breach hint, asserting that
// only one match is present and that the hints indeed match. If successful, the
// match is returned.
func (h *towerDBHarness) hasUpdate(hint blob.BreachHint) wtdb.Match {
	h.t.Helper()

	matches := h.queryMatches(hint)
	require.Len(h.t, matches, 1)

	match := matches[0]
	require.Equal(h.t, hint, match.Hint)

	return match
}

// testInsertSession asserts that a session can only be inserted if a session
// with the same session id does not already exist.
func testInsertSession(h *towerDBHarness) {
	var id wtdb.SessionID
	h.getSession(&id, wtdb.ErrSessionNotFound)

	session := &wtdb.SessionInfo{
		ID: id,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType: blob.TypeAltruistCommit,
			},
			MaxUpdates: 100,
		},
		RewardAddress: []byte{0x01, 0x02, 0x03},
	}

	// Try to insert the session, which should fail since the policy doesn't
	// meet the current sanity checks.
	h.insertSession(session, wtpolicy.ErrSweepFeeRateTooLow)

	// Now assign a sane sweep fee rate to the policy, inserting should
	// succeed.
	session.Policy.SweepFeeRate = wtpolicy.DefaultSweepFeeRate
	h.insertSession(session, nil)

	session2 := h.getSession(&id, nil)
	require.Equal(h.t, session, session2)

	h.insertSession(session, nil)

	// Insert a state update to fully commit the session parameters.
	update := &wtdb.SessionStateUpdate{
		ID:            id,
		SeqNum:        1,
		EncryptedBlob: testBlob,
	}
	h.insertUpdate(update, nil)

	// Trying to insert a new session under the same ID should fail.
	h.insertSession(session, wtdb.ErrSessionAlreadyExists)
}

// testMultipleMatches asserts that if multiple sessions insert state updates
// with the same breach hint that all will be returned from QueryMatches.
func testMultipleMatches(h *towerDBHarness) {
	const numUpdates = 3

	// Create a new session and send updates with all the same hint.
	var hint blob.BreachHint
	for i := 0; i < numUpdates; i++ {
		id := *id(i)
		session := &wtdb.SessionInfo{
			ID: id,
			Policy: wtpolicy.Policy{
				TxPolicy: wtpolicy.TxPolicy{
					BlobType:     blob.TypeAltruistCommit,
					SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
				},
				MaxUpdates: 3,
			},
			RewardAddress: []byte{},
		}
		h.insertSession(session, nil)

		update := &wtdb.SessionStateUpdate{
			ID:            id,
			SeqNum:        1,
			Hint:          hint, // Use same hint to cause multiple matches
			EncryptedBlob: testBlob,
		}
		h.insertUpdate(update, nil)
	}

	// Query the db for matches on the chosen hint.
	matches := h.queryMatches(hint)
	require.Len(h.t, matches, numUpdates)

	// Assert that the hints are what we asked for, and compute the set of
	// sessions returned.
	sessions := make(map[wtdb.SessionID]struct{})
	for _, match := range matches {
		require.Equal(h.t, hint, match.Hint)
		sessions[match.ID] = struct{}{}
	}

	// Assert that the sessions returned match the session ids of the
	// sessions we initially created.
	for i := 0; i < numUpdates; i++ {
		_, ok := sessions[*id(i)]
		require.Truef(h.t, ok, "match for session %v not found", *id(i))
	}
}

// testStateUpdateRetransmission verifies that retransmission is idempotent. The
// client may advance its acknowledgement watermark and re-encrypt the justice
// kit, but it cannot replace the stored kit or allocate another hint at the
// same sequence number.
func testStateUpdateRetransmission(h *towerDBHarness) {
	sessionID := id(0)
	session := &wtdb.SessionInfo{
		ID: *sessionID,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistAnchorCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 2,
		},
		RewardAddress: []byte{},
	}
	h.insertSession(session, nil)

	firstUpdate := updateFromInt(sessionID, 1, 0)
	secondUpdate := updateFromInt(sessionID, 2, 0)
	require.Equal(h.t, uint16(1), h.insertUpdate(firstUpdate, nil))
	require.Equal(h.t, uint16(2), h.insertUpdate(secondUpdate, nil))

	// A conflicting hint must not advance the client's acknowledgement
	// watermark or allocate another hint bucket.
	changedHint := updateFromInt(sessionID, 2, 1)
	changedHint.Hint[0] ^= 1
	require.Equal(h.t, uint16(2), h.insertUpdate(
		changedHint, wtdb.ErrSeqNumAlreadyApplied,
	))
	require.Empty(h.t, h.queryMatches(changedHint.Hint))

	storedSession := h.getSession(sessionID, nil)
	require.Equal(h.t, uint16(2), storedSession.LastApplied)
	require.Equal(h.t, uint16(0), storedSession.ClientLastApplied)

	// A retry may carry new ciphertext because justice kits are encrypted
	// with a random nonce. Acknowledge it, but preserve the first stored
	// ciphertext while advancing the client's acknowledgement watermark.
	changedBlob := updateFromInt(sessionID, 2, 1)
	changedBlob.EncryptedBlob[0] ^= 1
	require.Equal(h.t, uint16(2), h.insertUpdate(changedBlob, nil))

	storedSession = h.getSession(sessionID, nil)
	require.Equal(h.t, uint16(2), storedSession.LastApplied)
	require.Equal(h.t, uint16(1), storedSession.ClientLastApplied)

	storedUpdate := h.hasUpdate(secondUpdate.Hint)
	require.Equal(h.t, secondUpdate.EncryptedBlob,
		storedUpdate.EncryptedBlob)
}

// TestTowerDBRetransmissionProperty checks that arbitrary ciphertext changes
// preserve the stored update, while arbitrary hint changes are rejected.
func TestTowerDBRetransmissionProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		db := wtmock.NewTowerDB()
		sessionID := id(0)
		session := &wtdb.SessionInfo{
			ID: *sessionID,
			Policy: wtpolicy.Policy{
				TxPolicy: wtpolicy.TxPolicy{
					BlobType:     blob.TypeAltruistAnchorCommit,
					SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
				},
				MaxUpdates: 2,
			},
			RewardAddress: []byte{},
		}
		if err := db.InsertSessionInfo(session); err != nil {
			t.Fatalf("unable to insert session: %v", err)
		}

		firstUpdate := updateFromInt(sessionID, 1, 0)
		original := updateFromInt(sessionID, 2, 0)
		if _, err := db.InsertStateUpdate(firstUpdate); err != nil {
			t.Fatalf("unable to insert first update: %v", err)
		}
		if _, err := db.InsertStateUpdate(original); err != nil {
			t.Fatalf("unable to insert original update: %v", err)
		}

		replay := updateFromInt(
			sessionID, 2,
			uint16(rapid.IntRange(0, 1).Draw(t, "last_applied")),
		)
		sameHint := rapid.Bool().Draw(t, "same_hint")
		if !sameHint {
			idx := rapid.IntRange(
				0, len(replay.Hint)-1,
			).Draw(t, "hint_index")
			replay.Hint[idx] ^= byte(rapid.IntRange(
				1, 255,
			).Draw(t, "hint_delta"))
		}

		sameBlob := rapid.Bool().Draw(t, "same_blob")
		if !sameBlob {
			idx := rapid.IntRange(
				0, len(replay.EncryptedBlob)-1,
			).Draw(t, "blob_index")
			replay.EncryptedBlob[idx] ^= byte(rapid.IntRange(
				1, 255,
			).Draw(t, "blob_delta"))
		}

		var (
			priorHintMatches []wtdb.Match
			err              error
		)
		if !sameHint {
			priorHintMatches, err = db.QueryMatches([]blob.BreachHint{
				replay.Hint,
			})
			if err != nil {
				t.Fatalf("unable to query replay hint: %v", err)
			}
		}

		lastApplied, err := db.InsertStateUpdate(replay)
		switch {
		case sameHint && err != nil:
			t.Fatalf("same-hint replay failed: %v", err)

		case !sameHint && err != wtdb.ErrSeqNumAlreadyApplied:
			t.Fatalf("conflicting hint returned %v", err)
		}
		if lastApplied != 2 {
			t.Fatalf("last applied changed: got %d", lastApplied)
		}

		matches, err := db.QueryMatches([]blob.BreachHint{
			original.Hint,
		})
		if err != nil {
			t.Fatalf("unable to query original hint: %v", err)
		}
		if len(matches) != 1 {
			t.Fatalf("original match count changed: %d", len(matches))
		}
		if !bytes.Equal(
			matches[0].EncryptedBlob, original.EncryptedBlob,
		) {

			t.Fatal("stored encrypted blob changed")
		}

		if !sameHint {
			matches, err = db.QueryMatches([]blob.BreachHint{
				replay.Hint,
			})
			if err != nil {
				t.Fatalf("unable to query replay hint: %v", err)
			}
			if !reflect.DeepEqual(matches, priorHintMatches) {
				t.Fatalf("conflicting hint matches changed: got %v, "+
					"want %v", matches, priorHintMatches)
			}
		}

		storedSession, err := db.GetSessionInfo(sessionID)
		if err != nil {
			t.Fatalf("unable to load session: %v", err)
		}
		expectedClientLastApplied := uint16(0)
		if sameHint {
			expectedClientLastApplied = replay.LastApplied
		}
		if storedSession.ClientLastApplied != expectedClientLastApplied {
			t.Fatalf("client last applied changed: got %d, want %d",
				storedSession.ClientLastApplied,
				expectedClientLastApplied)
		}
	})
}

// TestTowerDBRetransmissionAfterRestart verifies that an acknowledged retry
// resolves against the persisted update and preserves its original ciphertext.
func TestTowerDBRetransmissionAfterRestart(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()
	dbCfg := &kvdb.BoltConfig{DBTimeout: kvdb.DefaultDBTimeout}
	openDB := func() *wtdb.TowerDB {
		bdb, err := wtdb.NewBoltBackendCreator(
			true, dbPath, "watchtower.db",
		)(dbCfg)
		require.NoError(t, err)

		db, err := wtdb.OpenTowerDB(bdb)
		require.NoError(t, err)

		return db
	}

	sessionID := id(0)
	session := &wtdb.SessionInfo{
		ID: *sessionID,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistAnchorCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 2,
		},
		RewardAddress: []byte{},
	}

	db := openDB()
	require.NoError(t, db.InsertSessionInfo(session))

	firstUpdate := updateFromInt(sessionID, 1, 0)
	secondUpdate := updateFromInt(sessionID, 2, 0)
	_, err := db.InsertStateUpdate(firstUpdate)
	require.NoError(t, err)
	_, err = db.InsertStateUpdate(secondUpdate)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	db = openDB()
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	changedBlob := updateFromInt(sessionID, 2, 1)
	changedBlob.EncryptedBlob[0] ^= 1
	lastApplied, err := db.InsertStateUpdate(changedBlob)
	require.NoError(t, err)
	require.Equal(t, uint16(2), lastApplied)

	matches, err := db.QueryMatches([]blob.BreachHint{secondUpdate.Hint})
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, secondUpdate.EncryptedBlob, matches[0].EncryptedBlob)

	changedHint := updateFromInt(sessionID, 2, 1)
	changedHint.Hint[0] ^= 1
	lastApplied, err = db.InsertStateUpdate(changedHint)
	require.ErrorIs(t, err, wtdb.ErrSeqNumAlreadyApplied)
	require.Equal(t, uint16(2), lastApplied)
	matches, err = db.QueryMatches([]blob.BreachHint{changedHint.Hint})
	require.NoError(t, err)
	require.Empty(t, matches)
}

// testLookoutTip asserts that the database properly stores and returns the
// lookout tip block epochs. It also asserts that the epoch returned is nil when
// no tip has ever been set.
func testLookoutTip(h *towerDBHarness) {
	// Retrieve lookout tip on fresh db.
	epoch, err := h.db.GetLookoutTip()
	require.NoError(h.t, err)

	// Assert that the epoch is nil.
	require.Nil(h.t, epoch)

	// Create a closure that inserts an epoch, retrieves it, and asserts
	// that the returned epoch matches what was inserted.
	setAndCheck := func(i int) {
		expEpoch := epochFromInt(1)
		err = h.db.SetLookoutTip(expEpoch)
		require.NoError(h.t, err)

		epoch, err = h.db.GetLookoutTip()
		require.NoError(h.t, err)

		require.Equal(h.t, expEpoch, epoch)
	}

	// Set and assert the lookout tip.
	for i := 0; i < 5; i++ {
		setAndCheck(i)
	}
}

// testDeleteSession asserts the behavior of a tower database when deleting
// session data. The test asserts that the only proper the target session is
// remmoved, and that only updates for a particular session are pruned.
func testDeleteSession(h *towerDBHarness) {
	// First, create a session so that the database is not empty.
	id0 := id(0)
	session0 := &wtdb.SessionInfo{
		ID: *id0,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	}
	h.insertSession(session0, nil)

	// Now, attempt to delete a session which does not exist, that is also
	// different from the first one created.
	id1 := id(1)
	h.deleteSession(*id1, wtdb.ErrSessionNotFound)

	// The first session should still be present.
	h.getSession(id0, nil)

	// Now insert a second session under a different id.
	session1 := &wtdb.SessionInfo{
		ID: *id1,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	}
	h.insertSession(session1, nil)

	// Create and insert updates for both sessions that have the same hint.
	var hint blob.BreachHint
	update0 := &wtdb.SessionStateUpdate{
		ID:            *id0,
		Hint:          hint,
		SeqNum:        1,
		EncryptedBlob: testBlob,
	}
	update1 := &wtdb.SessionStateUpdate{
		ID:            *id1,
		Hint:          hint,
		SeqNum:        1,
		EncryptedBlob: testBlob,
	}

	// Insert both updates should succeed.
	h.insertUpdate(update0, nil)
	h.insertUpdate(update1, nil)

	// Remove the new session, which should succeed.
	h.deleteSession(*id1, nil)

	// The first session should still be present.
	h.getSession(id0, nil)

	// The second session should be removed.
	h.getSession(id1, wtdb.ErrSessionNotFound)

	// Assert that only one update is still present.
	matches := h.queryMatches(hint)
	require.Len(h.t, matches, 1)

	// Assert that the update belongs to the first session.
	require.Equal(h.t, *id0, matches[0].ID)

	// Finally, remove the first session added.
	h.deleteSession(*id0, nil)

	// The session should no longer be present.
	h.getSession(id0, wtdb.ErrSessionNotFound)

	// No matches should exist for this hint.
	matches = h.queryMatches(hint)
	require.Zero(h.t, len(matches))
}

type stateUpdateTest struct {
	session    *wtdb.SessionInfo
	sessionErr error
	updates    []*wtdb.SessionStateUpdate
	updateErrs []error
}

func runStateUpdateTest(test stateUpdateTest) func(*towerDBHarness) {
	return func(h *towerDBHarness) {
		// We may need to modify the initial session as we process
		// updates to discern the expected state of the session. We'll
		// create a copy of the test session if necessary to prevent
		// mutations from impacting other tests.
		var expSession *wtdb.SessionInfo

		// Create the session if the tests requests one.
		if test.session != nil {
			// Copy the initial session and insert it into the
			// database.
			ogSession := *test.session
			expErr := test.sessionErr
			h.insertSession(&ogSession, expErr)

			if expErr != nil {
				return
			}

			// Copy the initial state of the accepted session.
			expSession = &wtdb.SessionInfo{}
			*expSession = *test.session
		}

		require.Lenf(h.t, test.updates, len(test.updateErrs),
			"malformed test case, num updates should match num "+
				"errors")

		// Send any updates provided in the test.
		for i, update := range test.updates {
			expErr := test.updateErrs[i]
			h.insertUpdate(update, expErr)

			if expErr != nil {
				continue
			}

			// Don't perform the following checks and modifications
			// if we don't have an expected session to compare
			// against.
			if expSession == nil {
				continue
			}

			// Update the session's last applied and client last
			// applied.
			expSession.LastApplied = update.SeqNum
			expSession.ClientLastApplied = update.LastApplied

			match := h.hasUpdate(update.Hint)
			require.Equal(h.t, expSession, match.SessionInfo)
		}
	}
}

var stateUpdateNoSession = stateUpdateTest{
	session: nil,
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 1, 0),
	},
	updateErrs: []error{
		wtdb.ErrSessionNotFound,
	},
}

var stateUpdateExhaustSession = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 1, 0),
		updateFromInt(id(0), 2, 0),
		updateFromInt(id(0), 3, 0),
		updateFromInt(id(0), 4, 0),
	},
	updateErrs: []error{
		nil, nil, nil, wtdb.ErrSessionConsumed,
	},
}

var stateUpdateSeqNumEqualLastApplied = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 1, 0),
		updateFromInt(id(0), 2, 1),
		updateFromInt(id(0), 3, 2),
		updateFromInt(id(0), 3, 3),
	},
	updateErrs: []error{
		nil, nil, nil, wtdb.ErrSeqNumAlreadyApplied,
	},
}

var stateUpdateSeqNumLTLastApplied = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 1, 0),
		updateFromInt(id(0), 2, 1),
		updateFromInt(id(0), 1, 2),
	},
	updateErrs: []error{
		nil, nil, wtdb.ErrSeqNumAlreadyApplied,
	},
}

var stateUpdateSeqNumZeroInvalid = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 0, 0),
	},
	updateErrs: []error{
		wtdb.ErrSeqNumAlreadyApplied,
	},
}

var stateUpdateSkipSeqNum = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 2, 0),
	},
	updateErrs: []error{
		wtdb.ErrUpdateOutOfOrder,
	},
}

var stateUpdateRevertSeqNum = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 1, 0),
		updateFromInt(id(0), 2, 0),
		updateFromInt(id(0), 1, 0),
	},
	updateErrs: []error{
		nil, nil, wtdb.ErrUpdateOutOfOrder,
	},
}

var stateUpdateRevertLastApplied = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		updateFromInt(id(0), 1, 0),
		updateFromInt(id(0), 2, 1),
		updateFromInt(id(0), 3, 2),
		updateFromInt(id(0), 4, 1),
	},
	updateErrs: []error{
		nil, nil, nil, wtdb.ErrLastAppliedReversion,
	},
}

var stateUpdateInvalidBlobSize = stateUpdateTest{
	session: &wtdb.SessionInfo{
		ID: *id(0),
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: 3,
		},
		RewardAddress: []byte{},
	},
	updates: []*wtdb.SessionStateUpdate{
		{
			ID:            *id(0),
			SeqNum:        1,
			LastApplied:   0,
			EncryptedBlob: []byte{0x01, 0x02, 0x03}, // too $hort
		},
	},
	updateErrs: []error{
		wtdb.ErrInvalidBlobSize,
	},
}

func TestTowerDB(t *testing.T) {
	dbCfg := &kvdb.BoltConfig{DBTimeout: kvdb.DefaultDBTimeout}
	dbs := []struct {
		name string
		init dbInit
	}{
		{
			name: "fresh boltdb",
			init: func(t *testing.T) watchtower.DB {
				path := t.TempDir()

				bdb, err := wtdb.NewBoltBackendCreator(
					true, path, "watchtower.db",
				)(dbCfg)
				require.NoError(t, err)

				db, err := wtdb.OpenTowerDB(bdb)
				require.NoError(t, err)

				t.Cleanup(func() {
					db.Close()
				})

				return db
			},
		},
		{
			name: "reopened boltdb",
			init: func(t *testing.T) watchtower.DB {
				path := t.TempDir()

				bdb, err := wtdb.NewBoltBackendCreator(
					true, path, "watchtower.db",
				)(dbCfg)
				require.NoError(t, err)

				db, err := wtdb.OpenTowerDB(bdb)
				require.NoError(t, err)
				db.Close()

				// Open the db again, ensuring we test a
				// different path during open and that all
				// buckets remain initialized.
				bdb, err = wtdb.NewBoltBackendCreator(
					true, path, "watchtower.db",
				)(dbCfg)
				require.NoError(t, err)

				db, err = wtdb.OpenTowerDB(bdb)
				require.NoError(t, err)

				t.Cleanup(func() {
					db.Close()
				})

				return db
			},
		},
		{
			name: "mock",
			init: func(t *testing.T) watchtower.DB {
				return wtmock.NewTowerDB()
			},
		},
	}

	tests := []struct {
		name string
		run  func(*towerDBHarness)
	}{
		{
			name: "create session",
			run:  testInsertSession,
		},
		{
			name: "delete session",
			run:  testDeleteSession,
		},
		{
			name: "state update no session",
			run:  runStateUpdateTest(stateUpdateNoSession),
		},
		{
			name: "state update exhaust session",
			run:  runStateUpdateTest(stateUpdateExhaustSession),
		},
		{
			name: "state update seqnum equal last applied",
			run: runStateUpdateTest(
				stateUpdateSeqNumEqualLastApplied,
			),
		},
		{
			name: "state update seqnum less than last applied",
			run: runStateUpdateTest(
				stateUpdateSeqNumLTLastApplied,
			),
		},
		{
			name: "state update seqnum zero invalid",
			run:  runStateUpdateTest(stateUpdateSeqNumZeroInvalid),
		},
		{
			name: "state update skip seqnum",
			run:  runStateUpdateTest(stateUpdateSkipSeqNum),
		},
		{
			name: "state update revert seqnum",
			run:  runStateUpdateTest(stateUpdateRevertSeqNum),
		},
		{
			name: "state update revert last applied",
			run:  runStateUpdateTest(stateUpdateRevertLastApplied),
		},
		{
			name: "invalid blob size",
			run:  runStateUpdateTest(stateUpdateInvalidBlobSize),
		},
		{
			name: "multiple breach matches",
			run:  testMultipleMatches,
		},
		{
			name: "state update retransmission",
			run:  testStateUpdateRetransmission,
		},
		{
			name: "lookout tip",
			run:  testLookoutTip,
		},
	}

	for _, database := range dbs {
		db := database
		t.Run(db.name, func(t *testing.T) {
			t.Parallel()

			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					h := newTowerDBHarness(t, db.init)

					test.run(h)
				})
			}
		})
	}
}

// id creates a session id from an integer.
func id(i int) *wtdb.SessionID {
	var id wtdb.SessionID
	binary.BigEndian.PutUint32(id[:4], uint32(i))
	return &id
}

// updateFromInt creates a unique update for a given (session, seqnum) pair. The
// lastApplied argument can be used to construct updates simulating different
// levels of synchronicity between client and db.
func updateFromInt(id *wtdb.SessionID, i int,
	lastApplied uint16) *wtdb.SessionStateUpdate {

	// Ensure the hint is unique.
	var hint blob.BreachHint
	copy(hint[:4], id[:4])
	binary.BigEndian.PutUint16(hint[4:6], uint16(i))

	kit, _ := blob.AnchorCommitment.EmptyJusticeKit()
	blobSize := blob.Size(kit)

	return &wtdb.SessionStateUpdate{
		ID:            *id,
		Hint:          hint,
		SeqNum:        uint16(i),
		LastApplied:   lastApplied,
		EncryptedBlob: bytes.Repeat([]byte{byte(i)}, blobSize),
	}
}

// epochFromInt creates a block epoch from an integer.
func epochFromInt(i int) *chainntnfs.BlockEpoch {
	var hash chainhash.Hash
	binary.BigEndian.PutUint32(hash[:4], uint32(i))

	return &chainntnfs.BlockEpoch{
		Hash:   &hash,
		Height: int32(i),
	}
}
