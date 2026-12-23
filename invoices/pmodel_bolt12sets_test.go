package invoices_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// pmodelDir is the P model of the BOLT 12 memory sets.
const pmodelDir = "../formal/p/bolt12sets"

// pmodelRow is one row of the exported registry table: one registry call of a
// script, its result, the HTLCs that got a hodl resolution during the call
// (bitmasks: HTLC 1 -> 1, HTLC 2 -> 2, AMP HTLC -> 4), the row under the
// payment hash after the call (HTLC states: -1 absent, 0 accepted,
// 1 canceled, 2 pending settle, 3 settled), and the row of the spontaneous
// AMP invoice under AMPRowKey of its payment address. The JSON keys are the
// field names of the P model's export.
//
//nolint:tagliatelle
type pmodelRow struct {
	Script  int    `json:"script"`
	Step    int    `json:"step"`
	Op      string `json:"op"`
	Res     string `json:"res"`
	Reason  string `json:"reason"`
	IsErr   bool   `json:"isErr"`
	Settled int    `json:"settled"`
	Failed  int    `json:"failed"`
	HasRow  bool   `json:"hasRow"`
	Kind    string `json:"kind"`
	St      string `json:"st"`
	H1      int    `json:"h1"`
	H2      int    `json:"h2"`
	HAmp    int    `json:"hAmp"`
	AmpRow  bool   `json:"ampRow"`
	AmpSt   string `json:"ampSt"`
	AmpHtlc int    `json:"ampHtlc"`
}

// pmodelTable is the exported table with the digest of the model sources.
type pmodelTable struct {
	SchemaVersion int `json:"schema_version"`
	Producer      struct {
		Sources     []string `json:"sources"`
		ModelSHA256 string   `json:"model_sha256"`
	} `json:"producer"`
	Rows []pmodelRow `json:"rows"`
}

// pmodelAmpID is the HTLC id of the spontaneous AMP HTLC in the model.
const pmodelAmpID = 100

// pmodelAmpAddr is the payment address of the spontaneous AMP HTLC.
var pmodelAmpAddr = [32]byte{0xee}

// loadPModelTable reads the registry table and fails when the model sources
// changed since the export.
func loadPModelTable(t *testing.T) pmodelTable {
	t.Helper()

	// PMODEL_BOLT12_TABLE selects another exported table, such as
	// registry_table_v2.json or registry_table_v0.json for a replay
	// against the code before the fixes they model. Those two are not
	// checked in: formal/p/scripts/check.sh writes them with
	// OLD_TABLES=1.
	name := os.Getenv("PMODEL_BOLT12_TABLE")
	if name == "" {
		name = "registry_table.json"
	}
	raw, err := os.ReadFile(filepath.Join(pmodelDir, "traces", name))
	require.NoError(t, err)

	var table pmodelTable
	require.NoError(t, json.Unmarshal(raw, &table))
	require.Equal(t, 1, table.SchemaVersion)
	require.NotEmpty(t, table.Rows)

	h := sha256.New()
	for _, name := range table.Producer.Sources {
		path := filepath.Join(pmodelDir, "src", name)
		if name == "table_export.p" {
			path = filepath.Join(pmodelDir, "test", name)
		}
		src, err := os.ReadFile(path)
		require.NoError(t, err)

		h.Write([]byte(name + "\n"))
		h.Write(src)
	}

	// The list of sources must be the one the export script digests.
	srcs, err := filepath.Glob(filepath.Join(pmodelDir, "src", "*.p"))
	require.NoError(t, err)
	require.Len(t, table.Producer.Sources, len(srcs)+1)

	require.Equal(t, table.Producer.ModelSHA256,
		hex.EncodeToString(h.Sum(nil)),
		"model sources changed: rerun formal/p/scripts/check.sh with "+
			"UPDATE_TABLES=1")

	return table
}

// pmodelResult maps a NotifyExitHopHtlc result to the model's names.
func pmodelResult(t *testing.T, res invpkg.HtlcResolution,
	err error) (string, string, bool) {

	t.Helper()

	if err != nil {
		return "R_None", "FR_None", true
	}

	switch r := res.(type) {
	case nil:
		return "R_Accept", "FR_None", false

	case *invpkg.HtlcSettleResolution:
		return "R_Settle", "FR_None", false

	case *invpkg.HtlcFailResolution:
		return "R_Fail", pmodelReason(r.Outcome), false
	}

	t.Fatalf("unknown resolution %T", res)

	return "", "", false
}

// pmodelReason maps a fail result to the model's tReason.
func pmodelReason(outcome invpkg.FailResolutionResult) string {
	switch outcome {
	case invpkg.ResultInvoiceNotFound:
		return "FR_Foreign"

	case invpkg.ResultMppTimeout:
		return "FR_Timeout"

	case invpkg.ResultCanceled:
		return "FR_Canceled"

	case invpkg.ResultInvoiceNotOpen:
		return "FR_NotOpen"

	case invpkg.ResultReplayToCanceled:
		return "FR_Replay"

	case invpkg.ResultHtlcInvoiceTypeMismatch:
		return "FR_Other"
	}

	return "unmapped: " + outcome.String()
}

// pmodelHtlcCode maps an HTLC state to the model's export code.
func pmodelHtlcCode(inv invpkg.Invoice, id uint64) int {
	htlc, ok := inv.Htlcs[getCircuitKey(id)]
	if !ok {
		return -1
	}

	switch htlc.State {
	case invpkg.HtlcStateAccepted:
		return 0

	case invpkg.HtlcStateCanceled:
		return 1

	case invpkg.HtlcStatePendingSettle:
		return 2

	case invpkg.HtlcStateSettled:
		return 3
	}

	return 100 + int(htlc.State)
}

// pmodelState maps a contract state to the model's tState.
func pmodelState(state invpkg.ContractState) string {
	switch state {
	case invpkg.ContractOpen:
		return "S_Open"

	case invpkg.ContractAccepted:
		return "S_Accepted"

	case invpkg.ContractPendingSettle:
		return "S_PendingSettle"

	case invpkg.ContractSettled:
		return "S_Settled"

	case invpkg.ContractCanceled:
		return "S_Canceled"
	}

	return "unmapped: " + state.String()
}

// pmodelFaultDB is an invoice store whose AddInvoice, while lostAck is set,
// writes the row and then returns an error, as when the commit ack is lost.
type pmodelFaultDB struct {
	invpkg.InvoiceDB

	lostAck atomic.Bool
}

// AddInvoice writes the row and returns errAddInvoice while lostAck is set.
func (f *pmodelFaultDB) AddInvoice(ctx context.Context,
	invoice *invpkg.Invoice, hash lntypes.Hash) (uint64, error) {

	addIndex, err := f.InvoiceDB.AddInvoice(ctx, invoice, hash)
	if err != nil || !f.lostAck.Load() {
		return addIndex, err
	}

	return 0, errAddInvoice
}

// TestPModelBolt12SetsRegistryTable replays every script of the exported
// registry table of the P model against the real registry over the SQLite
// store: two BOLT 12 shards of one invoice, a spontaneous AMP HTLC under the
// same payment hash, AddInvoice of a hold invoice under the hash,
// CancelInvoice of the hash, CancelInvoice whose write of a memory set
// commits and returns an error, and the MPP timer of the first shard, in
// every order up to three calls. Each call must give the model's result, the
// model's hodl resolutions, and leave the model's row under the hash and the
// model's row under AMPRowKey of the AMP HTLC's payment address.
func TestPModelBolt12SetsRegistryTable(t *testing.T) {
	t.Parallel()

	table := loadPModelTable(t)

	scripts := make(map[int][]pmodelRow)
	for _, row := range table.Rows {
		scripts[row.Script] = append(scripts[row.Script], row)
	}
	ids := make([]int, 0, len(scripts))
	for id, rows := range scripts {
		sort.Slice(rows, func(i, j int) bool {
			return rows[i].Step < rows[j].Step
		})
		for i, row := range rows {
			require.Equal(t, i, row.Step, "script %d", id)
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)

	for _, id := range ids {
		rows := scripts[id]
		ops := make([]string, 0, len(rows))
		for _, row := range rows {
			ops = append(ops, strings.TrimPrefix(row.Op, "T_"))
		}
		name := fmt.Sprintf("%03d_%s", id, strings.Join(ops, "_"))

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			replayPModelScript(t, rows)
		})
	}
}

// pmodelToldSooner holds the scripts in which the second implementation of the
// registry fails the held part of a set sooner than the model, with the bit of
// the part. In each, the cancel of the set wrote the row but lost the ack, and
// the last call reads the row. The model fails the held part only once its MPP
// timer runs, and the second implementation as soon as it reads the row.
var pmodelToldSooner = map[int]int{
	91:  1,
	94:  1,
	141: 2,
	143: 2,
}

// replayPModelScript runs one script on a fresh registry and compares each
// call with its row.
func replayPModelScript(t *testing.T, rows []pmodelRow) {
	// The registry under test uses the store of base through
	// pmodelFaultDB, so that one call can lose the ack of its write.
	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	faultDB := &pmodelFaultDB{InvoiceDB: base.idb}
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	cfg.AcceptAMP = true
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB,
			*clock.TestClock) {

			return faultDB, base.clock
		},
	)
	hash := preimage.Hash()

	// One hodl channel per HTLC for the whole script, as one link that
	// replays its HTLC keeps listening.
	chans := map[uint64]chan interface{}{
		1:           make(chan interface{}, 16),
		2:           make(chan interface{}, 16),
		pmodelAmpID: make(chan interface{}, 16),
	}
	bits := map[uint64]int{1: 1, 2: 2, pmodelAmpID: 4}

	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	child := sharer.Child(0)
	ampPayload := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, pmodelAmpAddr),
		amp: record.NewAMP(child.Share, [32]byte{0xef}, 0),
	}

	notify := func(id uint64, payload *mockPayload) (string, string,
		bool) {

		res, err := ctx.registry.NotifyExitHopHtlc(
			hash, testInvoiceAmount/2, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(id), chans[id], nil,
			payload,
		)

		return pmodelResult(t, res, err)
	}

	for _, row := range rows {
		res, reason, isErr := "R_None", "FR_None", false
		switch row.Op {
		case "T_B12a":
			res, reason, isErr = notify(
				1, bolt12Payload(pathID, testInvoiceAmount),
			)

		case "T_B12b":
			res, reason, isErr = notify(
				2, bolt12Payload(pathID, testInvoiceAmount),
			)

		case "T_Amp":
			res, reason, isErr = notify(pmodelAmpID, ampPayload)

		case "T_Hold":
			_, err := ctx.registry.AddInvoice(
				t.Context(), newInvoice(t, true, false), hash,
			)
			isErr = err != nil

		case "T_Cancel":
			err := ctx.registry.CancelInvoice(t.Context(), hash)
			isErr = err != nil

		case "T_CancelLostAck":
			faultDB.lostAck.Store(true)
			err := ctx.registry.CancelInvoice(t.Context(), hash)
			faultDB.lostAck.Store(false)
			isErr = err != nil

		case "T_Timer1":
			err := ctx.registry.CancelSingleHtlc(
				invpkg.InvoiceRefByHashAndAddr(hash, pathID),
				getCircuitKey(1), invpkg.ResultMppTimeout,
			)
			isErr = err != nil

		default:
			t.Fatalf("unknown op %v", row.Op)
		}

		settled, failed := 0, 0
		for id, ch := range chans {
		drain:
			for {
				select {
				case msg := <-ch:
					switch msg.(type) {
					case *invpkg.HtlcSettleResolution:
						settled |= bits[id]

					case *invpkg.HtlcFailResolution:
						failed |= bits[id]

					default:
						t.Fatalf("unknown hodl "+
							"message %T", msg)
					}

				default:
					break drain
				}
			}
		}

		hasRow, kind, st := false, "K_Bolt12", "S_Open"
		h1, h2, hAmp := -1, -1, -1
		inv, err := ctx.idb.LookupInvoice(
			t.Context(), invpkg.InvoiceRefByHash(hash),
		)
		switch {
		case errors.Is(err, invpkg.ErrInvoiceNotFound):

		case err != nil:
			t.Fatalf("lookup: %v", err)

		default:
			hasRow = true
			st = pmodelState(inv.State)
			switch {
			case inv.IsBolt12:
				kind = "K_Bolt12"

			case inv.IsAMP():
				kind = "K_Amp"

			case inv.HodlInvoice:
				kind = "K_Hold"

			default:
				kind = "unknown"
			}
			h1 = pmodelHtlcCode(inv, 1)
			h2 = pmodelHtlcCode(inv, 2)
			hAmp = pmodelHtlcCode(inv, pmodelAmpID)
		}

		// The spontaneous AMP invoice is stored under AMPRowKey of
		// its payment address, never under the HTLC's hash.
		ampRow, ampSt, ampHtlc := false, "S_Open", -1
		ampInv, err := ctx.idb.LookupInvoice(
			t.Context(), invpkg.InvoiceRefByHash(
				invpkg.AMPRowKey(pmodelAmpAddr),
			),
		)
		switch {
		case errors.Is(err, invpkg.ErrInvoiceNotFound):

		case err != nil:
			t.Fatalf("lookup of the AMP row: %v", err)

		default:
			require.True(t, ampInv.IsAMP())
			ampRow = true
			ampSt = pmodelState(ampInv.State)
			ampHtlc = pmodelHtlcCode(ampInv, pmodelAmpID)
		}

		got := pmodelRow{
			Script: row.Script, Step: row.Step, Op: row.Op,
			Res: res, Reason: reason, IsErr: isErr,
			Settled: settled, Failed: failed, HasRow: hasRow,
			Kind: kind, St: st, H1: h1, H2: h2, HAmp: hAmp,
			AmpRow: ampRow, AmpSt: ampSt, AmpHtlc: ampHtlc,
		}
		if bit, ok := pmodelToldSooner[row.Script]; ok &&
			testRegistryV2 && row.Step == 2 {

			require.Zero(t, row.Failed)
			row.Failed = bit
		}
		require.Equal(t, row, got, "step %d (%v)", row.Step, row.Op)
	}
}
