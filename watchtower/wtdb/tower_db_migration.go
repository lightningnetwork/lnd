package wtdb

import (
	"fmt"

	"github.com/lightningnetwork/lnd/kvdb"
)

// migrateTowerSessionReservations reconstructs the global reservation
// aggregate from all sessions created before reservation accounting existed.
func migrateTowerSessionReservations(tx kvdb.RwTx) error {
	sessions := tx.ReadBucket(sessionsBkt)
	if sessions == nil {
		return ErrUninitializedDB
	}

	var reserved uint64
	err := sessions.ForEach(func(k, v []byte) error {
		if v == nil {
			return fmt.Errorf("%w: nested bucket in sessions",
				ErrInvalidSessionReservation)
		}

		session, err := getSession(sessions, k)
		if err != nil {
			return err
		}

		sessionReservation := sessionReservedUpdates(
			session.Policy.MaxUpdates,
		)
		if reserved > ^uint64(0)-sessionReservation {
			return fmt.Errorf("%w: aggregate overflow",
				ErrInvalidSessionReservation)
		}

		reserved += sessionReservation

		return nil
	})
	if err != nil {
		return err
	}

	return putReservedUpdates(tx, reserved)
}
