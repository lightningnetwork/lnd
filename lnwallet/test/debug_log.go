package lnwallettest

import (
	"bytes"
	"sync"
	"testing"

	"github.com/btcsuite/btclog"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/neutrino"
)

// numDebugLogLines is the number of most recent log lines kept in memory and
// printed when the wallet test suite fails. Neutrino logs a few thousand
// lines while it syncs many blocks, so this is sized to still cover the last
// test case plus a full wallet sync timeout at the chosen log levels.
const numDebugLogLines = 10000

// logRing is an io.Writer that keeps the most recent log lines in memory. The
// btclog backend issues exactly one Write call per log line.
type logRing struct {
	mu    sync.Mutex
	lines [][]byte
	next  int
	full  bool
}

// newLogRing returns a logRing that holds up to size lines.
func newLogRing(size int) *logRing {
	return &logRing{
		lines: make([][]byte, size),
	}
}

// Write stores a copy of the given log line, overwriting the oldest one once
// the ring is full.
func (r *logRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lines[r.next] = append([]byte(nil), p...)
	r.next = (r.next + 1) % len(r.lines)
	if r.next == 0 {
		r.full = true
	}

	return len(p), nil
}

// String returns the stored log lines from oldest to newest.
func (r *logRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	var buf bytes.Buffer
	if r.full {
		for _, line := range r.lines[r.next:] {
			buf.Write(line)
		}
	}
	for _, line := range r.lines[:r.next] {
		buf.Write(line)
	}

	return buf.String()
}

// walletLogRing installs the dependency loggers once in the neutrino test
// process. Replacing them during cleanup can race with shutdown goroutines
// that still read the package-wide loggers.
var walletLogRing = sync.OnceValue(func() *logRing {
	ring := newLogRing(numDebugLogLines)
	backend := btclog.NewBackend(ring)

	neutrinoLog := backend.Logger("BTCN")
	neutrinoLog.SetLevel(btclog.LevelDebug)
	neutrino.UseLogger(neutrinoLog)

	chainLog := backend.Logger("CHIO")
	chainLog.SetLevel(btclog.LevelDebug)
	chain.UseLogger(chainLog)

	// The wallet logs every skipped address at debug level, which would
	// flush everything else out of the ring, so keep it at info.
	walletLog := backend.Logger("BTWL")
	walletLog.SetLevel(btclog.LevelInfo)
	wallet.UseLogger(walletLog)

	return ring
})

// captureWalletLogs prints recent wallet logs if the neutrino suite fails.
func captureWalletLogs(t *testing.T) {
	t.Helper()

	ring := walletLogRing()

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Last %d neutrino/btcwallet log lines:\n%s",
				numDebugLogLines, ring.String())
		}
	})
}

// dumpWalletLogs prints the captured neutrino and btcwallet logs. It is used
// where a known stall is reported non-fatally, so the evidence still lands
// in the job output even though the test does not fail.
func dumpWalletLogs(t *testing.T) {
	t.Helper()

	t.Logf("Last %d neutrino/btcwallet log lines:\n%s",
		numDebugLogLines, walletLogRing().String())
}
