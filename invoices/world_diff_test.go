package invoices_test

import (
	"database/sql"
	"flag"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diffSeeds is how many seeds TestWorldDiffStores runs on each store.
var diffSeeds = flag.Int("world.diffseeds", 20, "traces for each store")

// diffStep is what the outside saw of a step.
type diffStep struct {
	op    opKind
	lines []string
	rows  []invpkg.Invoice

	// height is the best height after the step.
	height uint32
}

// diffRun is a run of one of the two registries.
type diffRun struct {
	cfg   worldConfig
	steps []diffStep

	// slots is the invoice that each HTLC pays, by circuit key.
	slots map[string]*worldSlot
}

// runForDiff runs a trace on one of the two registries. It ends with the heal.
func runForDiff(t *testing.T, tr trace, db invpkg.InvoiceDB,
	cfg worldConfig) *diffRun {

	run := &diffRun{cfg: cfg, slots: make(map[string]*worldSlot)}
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(cfg, db)
		record := func(op opKind) {
			// A step can end at the very time of a deadline. The
			// current registry only acts once that time is over.
			time.Sleep(time.Millisecond)
			w.settle()

			step := diffStep{op: op, lines: w.log, height: w.height}
			w.log = nil
			rows := w.oracle.read()
			for _, n := range slices.Sorted(maps.Keys(rows)) {
				step.rows = append(step.rows, *rows[n])
			}
			run.steps = append(run.steps, step)
		}
		for _, step := range tr.steps {
			w.run(step)
			record(step.op.kind)
		}
		w.heal()
		record(numOps)
		for key, htlc := range w.htlcs {
			run.slots[key.String()] = w.slots[htlc.slot]
		}
		w.close()
	})

	return run
}

// The differences that we want, by their ids in docs/invoice_registry_core.md.
const (
	diffRepeat    = "D-2: event for an unchanged state"
	diffAmpEvent  = "D-3: event of an AMP set"
	diffMemory    = "D-6: expired HTLC of a memory set"
	diffDuplicate = "D-8: duplicate HTLC that expires earlier"
	diffHoldTime  = "D-9: hold time after a restart"
	diffCollect   = "D-10: row canceled by an expired HTLC"
	diffLabel     = "D-11: other label of the same refusal"
	diffAddEvent  = "D-12: HTLCs in the event of a new row"
	diffOldTimer  = "D-13: timer of a deleted row"
	diffReused    = "D-14: add index of a deleted row"
)

// allDiffs holds each of the differences.
var allDiffs = []string{
	diffRepeat, diffAmpEvent, diffMemory, diffDuplicate, diffHoldTime,
	diffCollect, diffLabel, diffAddEvent, diffOldTimer, diffReused,
}

var (
	// settleIndex matches the settle index in a line.
	settleIndex = regexp.MustCompile(
		`( settle=| set\w+:\w+/\d+#)[1-9]\d*`,
	)

	// setText matches an AMP set in a line.
	setText = regexp.MustCompile(` set[0-9a-f]{4}:`)

	// clientLine matches a line about a client event.
	clientLine = regexp.MustCompile(
		`^client (\d+) (new|settled) #(\d+) (\w+) (.*)$`,
	)

	// failLine matches a line about an HTLC that fails.
	failLine = regexp.MustCompile(
		`^(\(.*?\)) fail (.*) height=\d+ to (.*)$`,
	)
)

// diffLabels holds the refusals that have another label in the new registry.
// The keys are the labels of the current one.
var diffLabels = map[string][]string{
	// A settle or a cancel that finds an invoice in the wrong state.
	"unable to locate invoice": {"invoice still open"},
	"htlc already settled":     {"invoice already settled"},

	// A cancel of a memory set whose address is taken by now.
	"error": {"invoice with payemnt addr already exists"},

	// A spontaneous AMP HTLC whose set or hash belongs to another row. The
	// new registry asks the interceptor first.
	"invoice not found": {
		"invoice interceptor failed", "external validation failed",
		"amp reconstruction failed",
	},
}

// differ compares two runs.
type differ struct {
	old, new *diffRun

	// told is the state that each client of the current registry knows of
	// each invoice.
	told map[string]string

	// state is the state of each invoice before the step.
	state map[string]string

	// seen is the highest add index that each client of the current
	// registry knows of.
	seen map[string]int

	// used counts the differences.
	used map[string]int
}

// plain returns the lines of a step without the parts that may differ. The
// finals of a step reach the current registry in the order of a map, so the
// settle indexes and the order of lines depend on chance there.
func (s diffStep) plain() []string {
	lines := make([]string, 0, len(s.lines))
	for _, line := range s.lines {
		_, line, _ = strings.Cut(line, " ")
		lines = append(lines, settleIndex.ReplaceAllString(line, "$1+"))
	}
	slices.Sort(lines)

	return lines
}

// without returns the lines of a that are not in b.
func without(a, b []string) []string {
	b = slices.Clone(b)

	var rest []string
	for _, line := range a {
		if n := slices.Index(b, line); n >= 0 {
			b = slices.Delete(b, n, n+1)
			continue
		}
		rest = append(rest, line)
	}

	return rest
}

// compare compares the runs step by step. It ends early if the runs part for a
// reason that we want. It returns the difference that we don't want, or "".
func (d *differ) compare() string {
	for n := range d.old.steps {
		before, now := d.old.steps[n], d.new.steps[n]
		if why := d.parts(n); why != "" {
			d.used[why]++
			return ""
		}

		gone := without(before.plain(), now.plain())
		added := without(now.plain(), before.plain())
		gone, added = d.explain(before, gone, added)
		if len(gone)+len(added) != 0 {
			return fmt.Sprintf("step %d\nonly current:\n%s\n"+
				"only new:\n%s\ncurrent:\n%s\nnew:\n%s", n+1,
				strings.Join(gone, "\n"),
				strings.Join(added, "\n"),
				strings.Join(before.lines, "\n"),
				strings.Join(now.lines, "\n"))
		}
		if diff := diffRows(before.rows, now.rows); diff != "" {
			return fmt.Sprintf("step %d: %s", n+1, diff)
		}
	}

	return ""
}

// parts returns the wanted difference that makes the rows of the runs differ
// from this step on, or "".
func (d *differ) parts(n int) string {
	before, now := d.old.steps[n], d.new.steps[n]

	// The cancel of an invoice whose HTLCs all expired deletes its row.
	if d.new.cfg.collect && before.op == opExpire &&
		len(now.rows) < len(before.rows) {

		for _, row := range before.rows {
			if row.State != invpkg.ContractCanceled &&
				!hasRow(now.rows, row.AddIndex) {

				return ""
			}
		}

		return diffCollect
	}

	// An HTLC of a memory set fails when its resolver says so, and not
	// only when its timer ends.
	if before.op == opExpire {
		for _, line := range without(now.plain(), before.plain()) {
			m := failLine.FindStringSubmatch(line)
			if m != nil && m[2] == "expiry too soon" &&
				d.new.slots[m[1]].kind == "bolt12" {

				return diffMemory
			}
		}
	}

	// The current registry keeps the timers of a row that it deleted, and
	// they also hit the next row or memory set with the same hash.
	if d.new.cfg.collect && d.oldTimer(n) || d.oldHold(n) {
		return diffOldTimer
	}

	for _, row := range before.rows {
		if !canceledEarlier(row, now.rows) {
			continue
		}

		// The current registry goes by the expiry of the HTLCs that
		// were there when the set was complete. A single HTLC that
		// comes later doesn't count.
		for _, htlc := range row.Htlcs {
			if len(row.Htlcs) > 1 && htlc.MppTotalAmt == 0 &&
				htlc.Expiry <= before.height+worldHoldDelta {

				return diffDuplicate
			}
		}

		// The current registry forgets the hold time of an accepted
		// keysend invoice in a restart.
		restart := func(s diffStep) bool {
			return s.op == opNodeRestart
		}
		if d.new.cfg.keysendHold != 0 && row.IsKeysend() &&
			slices.ContainsFunc(d.old.steps[:n+1], restart) {

			return diffHoldTime
		}
	}

	return ""
}

// oldTimer returns true if the current registry ended a row or a set in a step
// because of the timer of a row that was there before.
func (d *differ) oldTimer(n int) bool {
	before, now := d.old.steps[n], d.new.steps[n]
	for _, row := range now.rows {
		if d.hadRow(n, row.Terms.PaymentAddr, row.CreationDate) &&
			endedEarlier(before.rows, row) {

			return true
		}
	}

	for _, line := range without(before.plain(), now.plain()) {
		m := failLine.FindStringSubmatch(line)
		if m == nil || m[2] != "canceled" {
			continue
		}
		slot := d.old.slots[m[1]]
		if d.hadRow(n, slot.addr, time.Time{}) ||
			d.hadRow(n, slot.foreign, time.Time{}) {

			return true
		}
	}

	return false
}

// oldHold returns true if the MPP timer that the current registry applied to an
// HTLC in a step can be the one of an earlier hold. It failed the HTLC before,
// and a replay brought it back.
func (d *differ) oldHold(n int) bool {
	before, now := d.old.steps[n], d.new.steps[n]
	for _, line := range without(before.plain(), now.plain()) {
		m := failLine.FindStringSubmatch(line)
		if m == nil || m[2] != "mpp timeout" {
			continue
		}

		failed := func(line string) bool {
			old := failLine.FindStringSubmatch(line)

			return old != nil && old[1] == m[1]
		}
		for _, step := range d.old.steps[:n] {
			if slices.ContainsFunc(step.plain(), failed) {
				return true
			}
		}
	}

	return false
}

// hadRow returns true if an earlier step had a row with a payment address,
// other than the one that was created at the given time.
func (d *differ) hadRow(n int, addr [32]byte, created time.Time) bool {
	for _, step := range d.old.steps[:n] {
		for _, row := range step.rows {
			if !row.CreationDate.Equal(created) &&
				row.Terms.PaymentAddr == addr {

				return true
			}
		}
	}

	return false
}

// endedEarlier returns true if the current registry deleted a row of the new
// one, or canceled an HTLC of it earlier.
func endedEarlier(rows []invpkg.Invoice, row invpkg.Invoice) bool {
	n := slices.IndexFunc(rows, func(other invpkg.Invoice) bool {
		return other.AddIndex == row.AddIndex
	})
	if n < 0 || rows[n].State == invpkg.ContractCanceled {
		return row.State == invpkg.ContractOpen
	}
	for key, htlc := range rows[n].Htlcs {
		other := row.Htlcs[key]
		if htlc.State == invpkg.HtlcStateCanceled &&
			(other.State == invpkg.HtlcStateAccepted ||
				htlc.ResolveTime.Before(other.ResolveTime)) {

			return true
		}
	}

	return false
}

// canceledEarlier returns true if the new registry canceled an accepted invoice
// before the current one did. Its row can be gone by then.
func canceledEarlier(row invpkg.Invoice, rows []invpkg.Invoice) bool {
	n := slices.IndexFunc(rows, func(other invpkg.Invoice) bool {
		return other.AddIndex == row.AddIndex
	})
	if row.State == invpkg.ContractAccepted {
		return n < 0 || rows[n].State == invpkg.ContractCanceled
	}
	if n < 0 || rows[n].State != invpkg.ContractCanceled {
		return false
	}

	for key, htlc := range row.Htlcs {
		other := rows[n].Htlcs[key]
		if row.State == invpkg.ContractCanceled &&
			other.ResolveTime.Before(htlc.ResolveTime) {

			return true
		}
	}

	return false
}

// explain removes the lines whose difference we want.
func (d *differ) explain(step diffStep, gone, added []string) ([]string,
	[]string) {

	gone = slices.DeleteFunc(gone, func(line string) bool {
		m := clientLine.FindStringSubmatch(line)
		if m == nil {
			fail := failLine.FindStringSubmatch(line)
			for n, other := range added {
				if d.relabeled(line, other, fail) {
					added = slices.Delete(added, n, n+1)
					d.used[diffLabel]++

					return true
				}
			}

			return false
		}

		// The new registry tells a client of a row that comes with
		// its HTLCs, like of any other row, without them.
		if m[4] == "Open" {
			bare := line[:strings.Index(line, "settle=0")+8]
			n := slices.Index(added, bare)
			if n < 0 {
				return false
			}
			added = slices.Delete(added, n, n+1)
			d.used[diffAddEvent]++

			return true
		}

		// The invoice had this state before the step, or the client
		// learns the next one in the same step.
		known := d.told[m[1]+"/"+m[3]] == m[4] || d.state[m[3]] == m[4]
		if known || d.last(step, m[1], m[3]) != m[4] {
			d.used[diffRepeat]++

			return true
		}

		return false
	})

	added = slices.DeleteFunc(added, func(line string) bool {
		m := clientLine.FindStringSubmatch(line)
		switch {
		case m == nil || m[4] != "Open":
			return false

		case setText.MatchString(line):
			d.used[diffAmpEvent]++

		// The current registry goes by the add index alone.
		case d.seen[m[1]] >= number(m[3]):
			d.used[diffReused]++

		default:
			return false
		}

		return true
	})

	for _, line := range step.lines {
		_, line, _ = strings.Cut(line, " ")
		if m := clientLine.FindStringSubmatch(line); m != nil {
			d.told[m[1]+"/"+m[3]] = m[4]
			if m[4] == "Open" {
				d.seen[m[1]] = max(d.seen[m[1]], number(m[3]))
			}
		}
	}
	d.state = make(map[string]string)
	for _, row := range step.rows {
		d.state[fmt.Sprint(row.AddIndex)] = row.State.String()
	}

	return gone, added
}

// number returns the number in a match.
func number(text string) int {
	n, err := strconv.Atoi(text)
	if err != nil {
		panic(err)
	}

	return n
}

// last returns the last state of an invoice that a client learned in a step.
func (d *differ) last(step diffStep, client, invoice string) string {
	var state string
	for _, line := range step.lines {
		_, line, _ = strings.Cut(line, " ")
		m := clientLine.FindStringSubmatch(line)
		if m != nil && m[1] == client && m[3] == invoice {
			state = m[4]
		}
	}

	return state
}

// relabeled returns true if two lines are the same refusal with two labels.
func (d *differ) relabeled(before, now string, fail []string) bool {
	if fail != nil {
		kind := d.old.slots[fail[1]].kind
		if kind != "amp" && kind != "spontaneous" {
			return false
		}
	}
	for label, others := range diffLabels {
		for _, other := range others {
			if !strings.Contains(before, label) {
				continue
			}
			if strings.Replace(before, label, other, 1) == now {
				return true
			}
		}
	}

	return false
}

// hasRow returns true if there is a row with an add index.
func hasRow(rows []invpkg.Invoice, index uint64) bool {
	return slices.ContainsFunc(rows, func(row invpkg.Invoice) bool {
		return row.AddIndex == index
	})
}

// diffRows compares all fields of the rows. Only the order of the settle
// indexes may differ.
func diffRows(before, now []invpkg.Invoice) string {
	if len(before) != len(now) {
		return fmt.Sprintf("%d and %d rows", len(before), len(now))
	}

	var settles [2][]uint64
	for n := range before {
		a, b := before[n], now[n]
		settles[0] = append(settles[0], takeSettles(&a)...)
		settles[1] = append(settles[1], takeSettles(&b)...)

		var diff diffText
		if !assert.Equal(&diff, a, b) {
			return fmt.Sprintf("row %d: %s", a.AddIndex, diff.text)
		}
	}
	slices.Sort(settles[0])
	slices.Sort(settles[1])
	if !slices.Equal(settles[0], settles[1]) {
		return fmt.Sprintf("settle indexes %v and %v", settles[0],
			settles[1])
	}

	return ""
}

// diffText keeps what an assertion prints.
type diffText struct {
	text string
}

// Errorf keeps the text.
func (d *diffText) Errorf(format string, args ...any) {
	d.text = fmt.Sprintf(format, args...)
}

// takeSettles removes the settle indexes from a row, and returns them. An index
// of zero stays, since it means that nothing settled.
func takeSettles(row *invpkg.Invoice) []uint64 {
	var indexes []uint64
	take := func(index *uint64) {
		if *index != 0 {
			indexes = append(indexes, *index)
			*index = math.MaxUint64
		}
	}

	take(&row.SettleIndex)
	row.AMPState = maps.Clone(row.AMPState)
	for id, state := range row.AMPState {
		take(&state.SettleIndex)
		row.AMPState[id] = state
	}

	return indexes
}

// diffStore makes the stores of the two runs of a trace.
type diffStore func(t *testing.T, cfg *worldConfig) invpkg.InvoiceDB

// compareRuns runs traces on both registries, each on its own store. It counts
// how often each of the differences comes up.
func compareRuns(t *testing.T, seeds []uint64, used map[string]int,
	open diffStore) {

	for _, seed := range seeds {
		tr := drawTrace(seedDraw(seed), diffSteps, 0)

		var runs [2]*diffRun
		for n, v2 := range []bool{false, true} {
			cfg := tr.cfg
			cfg.v2, cfg.late = v2, true
			db := open(t, &cfg)
			runs[n] = runForDiff(t, tr, db, cfg)
		}

		d := &differ{
			old: runs[0], new: runs[1], used: used,
			told: make(map[string]string),
			seen: make(map[string]int),
		}
		diff := d.compare()
		require.Empty(t, diff, "seed %d", seed)
	}
}

// seedRange returns a number of seeds.
func seedRange(first uint64, n int) []uint64 {
	seeds := make([]uint64, n)
	for i := range seeds {
		seeds[i] = first + uint64(i)
	}

	return seeds
}

// diffSteps is how many steps a trace has at most.
const diffSteps = 25

// TestWorldDiff runs traces without faults on both registries, and compares
// what comes out: the resolutions, the results of the calls, the client events
// and the rows. Each difference has to be one of allDiffs.
//
// There are no faults, since the current registry loses notifications then.
// The traces do restart links and nodes, and replay HTLCs.
func TestWorldDiff(t *testing.T) {
	// In the first of the two rare ones, the timer of a deleted row ends
	// the next one. In the other, an AMP invoice gets a new set after its
	// expiry.
	seeds := append(seedRange(1, 2000), 11381, 6762, 173)
	used := make(map[string]int)
	for _, reuse := range []bool{false, true} {
		compareRuns(t, seeds, used, func(*testing.T,
			*worldConfig) invpkg.InvoiceDB {

			db := newMemStore(clock.NewDefaultClock())
			db.reuse = reuse

			return db
		})
	}
	t.Logf("differences: %v", used)

	for _, diff := range allDiffs {
		require.NotZero(t, used[diff], "%s doesn't happen", diff)
	}
}

// TestWorldDiffStores compares the registries on the stores of lnd.
func TestWorldDiffStores(t *testing.T) {
	seeds := seedRange(*worldSeed, *diffSeeds)
	openSQL := func(t *testing.T, db *sqldb.BaseDB,
		cfg *worldConfig) invpkg.InvoiceDB {

		hash := [32]byte{0xaa}
		id, err := db.Queries.InsertOffer(
			t.Context(), sqlc.InsertOfferParams{
				Hash:      hash[:],
				Encoded:   "lno1test",
				CreatedAt: testTime,
			},
		)
		require.NoError(t, err)
		cfg.offerID = id

		return invpkg.NewSQLStore(
			sqldb.NewTransactionExecutor(
				db, func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
					return db.WithTx(tx)
				},
			), clock.NewDefaultClock(),
		)
	}

	t.Run("KV", func(t *testing.T) {
		t.Parallel()

		compareRuns(t, seeds, make(map[string]int), func(t *testing.T,
			cfg *worldConfig) invpkg.InvoiceDB {

			// This store has no BOLT 12 invoices.
			cfg.bolt12 = false
			db, err := channeldb.MakeTestInvoiceDB(
				t, channeldb.OptionClock(
					clock.NewDefaultClock(),
				),
			)
			require.NoError(t, err)

			return db
		})
	})

	t.Run("SQLite", func(t *testing.T) {
		t.Parallel()

		compareRuns(t, seeds, make(map[string]int), func(t *testing.T,
			cfg *worldConfig) invpkg.InvoiceDB {

			return openSQL(t, sqldb.NewTestSqliteDB(t).BaseDB, cfg)
		})
	})

	t.Run("Postgres", func(t *testing.T) {
		t.Parallel()

		fixture := sqldb.NewTestPgFixture(
			t, sqldb.DefaultPostgresFixtureLifetime,
		)
		t.Cleanup(func() { fixture.TearDown(t) })

		compareRuns(t, seeds, make(map[string]int), func(t *testing.T,
			cfg *worldConfig) invpkg.InvoiceDB {

			db := sqldb.NewTestPostgresDB(t, fixture)

			return openSQL(t, db.BaseDB, cfg)
		})
	})
}

// TestAmpSetSettlesOnce checks that a client gets one event for an AMP set with
// two parts, on each store. The settle index of the event has to be the one of
// the row, or the client takes the event and the row for two sets.
func TestAmpSetSettlesOnce(t *testing.T) {
	pay := func(b uint8) worldOp {
		return worldOp{kind: opPay, a: slotSpontaneous, b: b, c: 6}
	}
	subscribe := worldOp{kind: opSubAll, a: 1}

	// The first set has one part, and the second has two.
	first, left, right := pay(0), pay(32+8), pay(32+16+8)
	traces := map[string][]worldStep{
		"live": {
			{op: first}, {op: subscribe}, {op: left}, {op: right},
		},
		"backlog": {
			{op: first}, {op: left}, {
				op: subscribe, chaos: chaosOverlap, nth: 1,
				second: right,
			},
		},
	}
	stores := map[string]func(t *testing.T) invpkg.InvoiceDB{
		"KV": func(t *testing.T) invpkg.InvoiceDB {
			db, err := channeldb.MakeTestInvoiceDB(
				t, channeldb.OptionClock(
					clock.NewDefaultClock(),
				),
			)
			require.NoError(t, err)

			return db
		},
		"SQLite": func(t *testing.T) invpkg.InvoiceDB {
			db := sqldb.NewTestSqliteDB(t).BaseDB

			return invpkg.NewSQLStore(
				sqldb.NewTransactionExecutor(db, func(
					tx *sql.Tx) invpkg.SQLInvoiceQueries {

					return db.WithTx(tx)
				}), clock.NewDefaultClock(),
			)
		},
	}
	for name, open := range stores {
		for kind, steps := range traces {
			t.Run(name+" "+kind, func(t *testing.T) {
				db := open(t)
				synctest.Test(t, func(t *testing.T) {
					w := newWorld(worldConfig{
						v2: true, check: true,
					}, db)
					for _, step := range steps {
						w.run(step)
					}
					w.close()
					require.Empty(t, w.failures, w.log)

					// The client got both sets.
					log := strings.Join(w.log, "\n")
					require.Equal(t, 1, strings.Count(
						log, "client 0 settled",
					), log)
				})
			})
		}
	}
}
