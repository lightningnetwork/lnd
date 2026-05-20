package chanstate_test

import (
	"strconv"
	"testing"

	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// benchFwdPkgScenario describes the shape of the synthetic fwd pkg DB used by
// the load benchmarks: numChannels independent channels, each carrying
// pkgsPerChannel forwarding packages with a mix of adds and settle/fails.
type benchFwdPkgScenario struct {
	numChannels    int
	pkgsPerChannel int
}

// populateFwdPkgs writes a synthetic fwd pkg database for the provided
// scenario. All channels are populated within a single write transaction so
// that benchmark setup is dominated by the work under test rather than by the
// fsync cost of one write tx per channel.
func populateFwdPkgs(b *testing.B, db kvdb.Backend,
	scenario benchFwdPkgScenario) []lnwire.ShortChannelID {

	b.Helper()

	sources := make([]lnwire.ShortChannelID, 0, scenario.numChannels)
	for i := range scenario.numChannels {
		// Skip 0 to avoid collisions with hop.Source-style sentinels.
		shortChanID := lnwire.NewShortChanIDFromInt(uint64(i + 1))
		sources = append(sources, shortChanID)
	}

	err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		for _, shortChanID := range sources {
			packager := chanstate.NewChannelPackager(shortChanID)
			for h := range scenario.pkgsPerChannel {
				fwdPkg := chanstate.NewFwdPkg(
					shortChanID, uint64(h),
					testAdds(), testSettleFails(),
				)
				if err := packager.AddFwdPkg(
					tx, fwdPkg,
				); err != nil {
					return err
				}
			}
		}

		return nil
	}, func() {})
	require.NoError(b, err)

	return sources
}

// benchScenarios is the matrix exercised by the load benchmarks. The 1k+ case
// matches the motivating production scenario.
var benchScenarios = []benchFwdPkgScenario{
	{numChannels: 100, pkgsPerChannel: 1},
	{numChannels: 500, pkgsPerChannel: 1},
	{numChannels: 1000, pkgsPerChannel: 1},
	{numChannels: 2000, pkgsPerChannel: 1},
	{numChannels: 1000, pkgsPerChannel: 4},
}

// BenchmarkLoadChannelFwdPkgsPerTx measures the prior strategy of opening one
// read transaction per channel to load that channel's forwarding packages.
func BenchmarkLoadChannelFwdPkgsPerTx(b *testing.B) {
	for _, scenario := range benchScenarios {
		name := benchName(scenario)
		b.Run(name, func(b *testing.B) {
			db := makeFwdPkgBenchDB(b)
			sources := populateFwdPkgs(b, db, scenario)

			pkgr := chanstate.NewSwitchPackager()
			loadPerChannel := pkgr.LoadChannelFwdPkgs

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				totalPkgs := 0
				for _, source := range sources {
					var pkgs []*chanstate.FwdPkg
					loadTx := func(tx kvdb.RTx) error {
						var err error
						pkgs, err = loadPerChannel(
							tx, source,
						)

						return err
					}
					err := kvdb.View(db, loadTx, func() {
						pkgs = nil
					})
					if err != nil {
						b.Fatal(err)
					}
					totalPkgs += len(pkgs)
				}

				if totalPkgs == 0 {
					b.Fatal(
						"expected fwd pkgs to be " +
							"loaded",
					)
				}
			}
		})
	}
}

// BenchmarkLoadChannelFwdPkgsSet measures the batched query which loads
// forwarding packages for the entire set of channels in a single read
// transaction.
func BenchmarkLoadChannelFwdPkgsSet(b *testing.B) {
	for _, scenario := range benchScenarios {
		name := benchName(scenario)
		b.Run(name, func(b *testing.B) {
			db := makeFwdPkgBenchDB(b)
			sources := populateFwdPkgs(b, db, scenario)

			pkgr := chanstate.NewSwitchPackager()

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				var pkgs []*chanstate.FwdPkg
				err := kvdb.View(db, func(tx kvdb.RTx) error {
					var err error
					pkgs, err = pkgr.LoadChannelFwdPkgsSet(
						tx, sources,
					)

					return err
				}, func() {
					pkgs = nil
				})
				if err != nil {
					b.Fatal(err)
				}

				if len(pkgs) == 0 {
					b.Fatal(
						"expected fwd pkgs to be " +
							"loaded",
					)
				}
			}
		})
	}
}

// benchName produces a deterministic, parseable sub-benchmark name. This shape
// is important so that benchstat can pair the per-tx and batched variants when
// computing deltas.
func benchName(s benchFwdPkgScenario) string {
	return "channels=" + strconv.Itoa(s.numChannels) +
		"/pkgs=" + strconv.Itoa(s.pkgsPerChannel)
}

// makeFwdPkgBenchDB constructs a fresh on-disk fwd pkg database for the
// benchmark to operate on. We use the standard bolt backend here since this is
// the same backend used by lnd in practice for fwd pkg storage.
func makeFwdPkgBenchDB(b *testing.B) kvdb.Backend {
	b.Helper()

	path := b.TempDir() + "/fwdpkg.db"
	bdb, err := kvdb.Create(
		kvdb.BoltBackendName, path, true, kvdb.DefaultDBTimeout, false,
	)
	require.NoError(b, err, "unable to open boltdb")

	b.Cleanup(func() {
		_ = bdb.Close()
	})

	return bdb
}
