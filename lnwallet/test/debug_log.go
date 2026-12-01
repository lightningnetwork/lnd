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

// captureWalletLogs routes the neutrino and btcwallet logs into memory for the
// duration of the test and prints the most recent lines if the test fails.
// Unit tests are built with the nolog tag, so without this a wallet that stops
// syncing leaves no trace of which component stalled.
func captureWalletLogs(t *testing.T) {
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

	t.Cleanup(func() {
		neutrino.UseLogger(btclog.Disabled)
		chain.UseLogger(btclog.Disabled)
		wallet.UseLogger(btclog.Disabled)

		if t.Failed() {
			t.Logf("Last %d neutrino/btcwallet log lines:\n%s",
				numDebugLogLines, ring.String())
		}
	})
}
