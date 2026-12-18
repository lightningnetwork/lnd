package port

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNextAvailablePortWraps asserts that NextAvailablePort wraps around to
// the start of the range when the port file holds the last port of the range,
// or a value past it, instead of reporting that no port is available.
func TestNextAvailablePortWraps(t *testing.T) {
	for _, lastPort := range []int{65534, 70000} {
		t.Run(strconv.Itoa(lastPort), func(t *testing.T) {
			// Point the port file at a fresh temp directory, so the
			// test neither reads nor moves the port counter that
			// other test runs on this machine share.
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("TMP", dir)

			portFile := filepath.Join(dir, uniquePortFile)
			err := os.WriteFile(
				portFile, []byte(strconv.Itoa(lastPort)), 0600,
			)
			require.NoError(t, err)

			port := NextAvailablePort()
			require.GreaterOrEqual(t, port, defaultNodePort)
			require.Less(t, port, 65535)

			stored, err := os.ReadFile(portFile)
			require.NoError(t, err)
			require.Equal(t, strconv.Itoa(port), string(stored))
		})
	}
}
