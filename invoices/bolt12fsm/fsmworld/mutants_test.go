package fsmworld

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mutant removes or weakens one rule of the core. Each must be caught by the
// generic harness (the invariants on generated traces), not only by the exact
// table, so that the harness is shown to test the rule.
type mutant struct {
	// name says which rule the mutant breaks.
	name string

	// from and to are the exact text of states.go replaced; from must
	// occur once.
	from, to string

	// killer is the invariant tag the harness must report.
	killer string
}

// mutants lists one mutant per rule.
var mutants = []mutant{
	{
		name: "duplicate write goes to the caller as a store error",
		from: "\t\tnext, effects := dropSet(s.HtlcSet)\n" +
			"\t\teffects = append(effects, " +
			"foreignOutcome(req)...)\n\n" +
			"\t\treturn to(next, effects...), nil\n\n" +
			"\t// The memory set does not change.",
		to: "\t\treturn to(idle(s.HtlcSet),\n\t\t\tReturnError{Key: " +
			"req.Key, Cause: CauseStore}), nil\n\n" +
			"\t// The memory set does not change.",
		killer: "error:",
	},
	{
		name: "spontaneous AMP HTLC under the hash of a memory set " +
			"makes an invoice",
		from:   "\tcase SpontaneousInvoice:\n\t\tif set.Held {",
		to:     "\tcase SpontaneousInvoice:\n\t\tif false {",
		killer: "made a spontaneous AMP invoice under the hash",
	},
	{
		name: "foreign row on arrival keeps the memory set",
		from: "\tnext, effects := dropSet(set)\n" +
			"\teffects = append(effects, failCurrent(key, " +
			"CodeInvoiceNotFound))",
		to: "\tnext, effects := idle(set), []Effect(nil)\n" +
			"\teffects = append(effects, failCurrent(key, " +
			"CodeInvoiceNotFound))",
		killer: "foreign:",
	},
	{
		name: "foreign row by hash keeps the memory set",
		from: "\tcase answer.Lookup == LookupRow:\n" +
			"\t\tnext, effects := dropSet(s.HtlcSet)",
		to: "\tcase answer.Lookup == LookupRow:\n" +
			"\t\tnext, effects := idle(s.HtlcSet), []Effect(nil)",
		killer: "foreign:",
	},
	{
		name: "own row keeps the memory set and evaluates it",
		from: "\tcase answer.Lookup == LookupRow && answer.Own:",
		to: "\tcase answer.Lookup == LookupRow && answer.Own && " +
			"false:",
		killer: "",
	},
	{
		name: "acknowledged write keeps the memory set",
		from: "\t\tif s.HtlcSet.Held {\n\t\t\teffects = " +
			"append(effects, DeleteSet{})\n\t\t}\n\t\t" +
			"effects = append(effects, NotifyOpen{})\n\t\t" +
			"effects = append(effects,\n\t\t\t" +
			"writtenOutcome(req, s.Next, s.Contract, " +
			"s.Verdict)...)\n\n\t\treturn to(&NoSet{}, " +
			"effects...), nil",
		to: "\t\teffects = append(effects, NotifyOpen{})\n\t\t" +
			"effects = append(effects,\n\t\t\t" +
			"writtenOutcome(req, s.Next, s.Contract, " +
			"s.Verdict)...)\n\n\t\treturn " +
			"to(idle(s.HtlcSet), effects...), nil",
		killer: "row:",
	},
	{
		name: "write fault is answered with a fail",
		from: "\tdefault:\n\t\treturn to(idle(s.HtlcSet),\n\t\t\t" +
			"ReturnError{Key: req.Key, Cause: CauseStore}), nil" +
			"\n\t}\n}\n\n// dropSet",
		to: "\tdefault:\n\t\treturn to(idle(s.HtlcSet),\n\t\t\t" +
			"failCurrent(req.Key, CodeInvoiceNotFound)), nil" +
			"\n\t}\n}\n\n// dropSet",
		killer: "agreement:",
	},
	{
		name: "write fault drops the memory set without outcomes",
		from: "\tdefault:\n\t\treturn to(idle(s.HtlcSet),\n\t\t\t" +
			"ReturnError{Key: req.Key, Cause: CauseStore}), nil" +
			"\n\t}\n}\n\n// dropSet",
		to: "\tdefault:\n\t\tnext, effects := dropSet(Set{Held: " +
			"s.HtlcSet.Held})\n\t\teffects = append(effects, " +
			"ReturnError{Key: req.Key, Cause: CauseStore})\n\n" +
			"\t\treturn to(next, effects...), nil\n\t}\n}\n\n" +
			"// dropSet",
		killer: "live:",
	},
	{
		name: "refused rebuild proceeds",
		from: "\tcase !answer.OK:\n\t\treturn to(idle(s.HtlcSet),",
		to: "\tcase !answer.OK && false:\n\t\treturn " +
			"to(idle(s.HtlcSet),",
		killer: "auth:",
	},
	{
		name: "HTLC without material joins the memory set",
		from: "\tcase inMemory:\n\t\treturn to(idle(set), " +
			"failCurrent(req.Key, CodeInvoiceNotFound))",
		to: "\tcase inMemory:\n\t\treturn to(idle(set), " +
			"Proceed{Key: req.Key, Base: BaseMemory})",
		killer: "auth:",
	},
	{
		name: "timer does not fail its HTLC",
		from: "\t\t\treturn []Effect{failCurrent(req.Key, " +
			"CodeMppTimeout)}",
		to:     "\t\t\treturn nil",
		killer: "live:",
	},
	{
		name: "dropped set does not fail its held HTLCs",
		from: "\teffects := []Effect{DeleteSet{}}\n" +
			"\teffects = append(effects, failHeld(set.Htlcs, " +
			"CodeInvoiceNotFound)...)",
		to:     "\teffects := []Effect{DeleteSet{}}",
		killer: "live:",
	},
	{
		name: "handover to a canceled own row does not fail the " +
			"held HTLCs",
		from: "\t\tif answer.Contract == ContractCanceled {\n" +
			"\t\t\teffects = append(effects,",
		to: "\t\tif false {\n" +
			"\t\t\teffects = append(effects,",
		killer: "live:",
	},
	{
		name:   "registry add may take the hash of a memory set",
		from:   "\tcase AddInvoice:\n\t\tif set.Held {",
		to:     "\tcase AddInvoice:\n\t\tif false {",
		killer: "hold:",
	},
	{
		name: "cancel of a memory set runs on the row",
		from: "\tcase CancelRequested:\n\t\treturn startUpdate(" +
			"set, Request{Op: OpCancel})",
		to: "\tcase CancelRequested:\n\t\treturn to(idle(set), " +
			"UseRow{})",
		killer: "cancel:",
	},
	{
		name: "settle without an acknowledged write",
		from: "\tif answer.Contract == ContractReleased ||\n" +
			"\t\tanswer.Contract == ContractCanceled {",
		to:     "\tif answer.Contract == ContractCanceled {",
		killer: "",
	},
	{
		name: "row lookup does not wait for its answer",
		from: "\treturn to(&AwaitingRow{HtlcSet: set, Req: req}, " +
			"LookupByHash{})",
		to:     "\treturn to(idle(set), LookupByHash{})",
		killer: "protocol:",
	},
	{
		name:   "kept set is the set before the update",
		from:   "\t\t\tKeepSet{Htlcs: CopyHtlcs(answer.Htlcs)})",
		to:     "\t\t\tKeepSet{Htlcs: CopyHtlcs(s.HtlcSet.Htlcs)})",
		killer: "set:",
	},
}

// stepFile is the core source the mutants edit.
const stepFile = "../states.go"

// mutantsEnv runs TestCoreMutantsCaught.
const mutantsEnv = "BOLT12FSM_MUTANTS"

// harnessTests are the generic harness tests a mutant must fail. The exact
// table of the states (TestStatesTable) is left out on purpose.
const harnessTests = "TestCoreInvariants|TestCoreVolume"

// TestCoreMutantsCaught breaks the core one rule at a time, through a go
// build overlay, and requires the generic harness to fail on every mutant
// with the invariant the mutant names (any invariant when killer is empty).
// It runs go test once per mutant, so it needs BOLT12FSM_MUTANTS=1;
// BOLT12FSM_MUTANT selects mutants by a substring of their name.
func TestCoreMutantsCaught(t *testing.T) {
	if os.Getenv(mutantsEnv) == "" {
		t.Skipf("%s is not set", mutantsEnv)
	}

	only := os.Getenv("BOLT12FSM_MUTANT")

	src, err := os.ReadFile(stepFile)
	require.NoError(t, err)

	abs, err := filepath.Abs(stepFile)
	require.NoError(t, err)

	dir := t.TempDir()
	for i, m := range mutants {
		if only != "" && !strings.Contains(m.name, only) {
			continue
		}

		require.Equal(t, 1, strings.Count(string(src), m.from),
			"mutant %q: anchor must occur once", m.name)

		mutated := filepath.Join(dir, "states"+string(rune('a'+i))+
			".go")
		require.NoError(t, os.WriteFile(mutated, []byte(
			strings.Replace(string(src), m.from, m.to, 1)), 0o600))

		overlay := filepath.Join(dir, "overlay.json")
		raw, err := json.Marshal(map[string]map[string]string{
			"Replace": {abs: mutated},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(overlay, raw, 0o600))

		cmd := exec.CommandContext(t.Context(), "go", "test",
			"-overlay", overlay, "-count=1", "-rapid.nofailfile",
			"-run", harnessTests, ".")
		cmd.Env = append(os.Environ(), mutantsEnv+"=",
			volumeEnv+"=20000")

		out, err := cmd.CombinedOutput()
		switch {
		case err == nil:
			t.Errorf("mutant survived: %s", m.name)

		case !strings.Contains(string(out), "--- FAIL: Test"):
			t.Errorf("mutant does not build, so it tests "+
				"nothing: %s\n%s", m.name, out)

		case m.killer != "" &&
			!strings.Contains(string(out), m.killer):

			t.Errorf("mutant %s killed, but not by %q:\n%s",
				m.name, m.killer, out)

		default:
			t.Logf("killed: %s (%s)", m.name, killedBy(string(out)))
		}
	}
}

// killedBy returns the first invariant tag in a harness failure.
func killedBy(out string) string {
	for _, tag := range []string{
		"error:", "settle:", "foreign:", "auth:", "busy:", "protocol:",
		"shape:", "set:", "outcome:", "agreement:", "row:", "hold:",
		"cancel:", "live:",
	} {
		if strings.Contains(out, "\n          "+tag) ||
			strings.Contains(out, " "+tag) {

			return tag
		}
	}

	return "other"
}
