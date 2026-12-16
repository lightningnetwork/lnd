package wtdb

import (
	"testing"

	"github.com/lightningnetwork/lnd/kvdb"
)

// TestMain starts the embedded postgres instance when the package is built
// with the kvdb_postgres tag, so tests on kvdb.GetTestBackend can reach it.
func TestMain(m *testing.M) {
	kvdb.RunTests(m)
}
