// Package leanvec loads the vectors that the Lean models under formal/lean
// emit and checks the divergences of a Go replay against the pinned list.
//
// A replay test loads the vectors of the kinds it covers with Load, computes
// the outcome of the production function for each vector, and passes the
// outcomes to Check. Check fails the test on any divergence that is not
// pinned with its exact diff, on a pinned divergence whose diff changed, and
// on a pinned divergence that no longer shows.
package leanvec

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Vector is one line of vectors.jsonl.
type Vector struct {
	// Kind names the modelled Go function.
	Kind string `json:"kind"`

	// ID is unique across the file and starts with Kind and a slash.
	ID string `json:"id"`

	// In holds the inputs, in a layout per kind.
	In json.RawMessage `json:"in"`

	// Out is the model outcome.
	Out struct {
		// Ok is the JSON result when the model accepts.
		Ok json.RawMessage `json:"ok"`

		// Err is the Err constructor when the model rejects.
		Err string `json:"err"`
	} `json:"out"`
}

// ModelOutcome renders the model outcome as "ok:<json>" or "err:<ctor>".
func (v *Vector) ModelOutcome() string {
	if v.Out.Err != "" {
		return "err:" + v.Out.Err
	}

	return "ok:" + string(v.Out.Ok)
}

// Matcher recognises the Go error of one Err constructor: errors.Is the
// sentinel, and, if Pattern is set, the message matches it.
type Matcher struct {
	// Ctor is the Err constructor name in the Lean model.
	Ctor string

	// Sentinel is the error that the Go error wraps. It may be nil when
	// Pattern alone identifies the error.
	Sentinel error

	// Pattern, if set, must match the error message.
	Pattern *regexp.Regexp
}

// Classify returns "err:<ctor>" for the first matcher that recognises err,
// or "err:unclassified(<message>)".
func Classify(err error, matchers []Matcher) string {
	for _, m := range matchers {
		if m.Sentinel != nil && !errors.Is(err, m.Sentinel) {
			continue
		}
		if m.Pattern != nil && !m.Pattern.MatchString(err.Error()) {
			continue
		}

		return "err:" + m.Ctor
	}

	return "err:unclassified(" + err.Error() + ")"
}

// OkOutcome renders a Go result as "ok:<json>", in the layout that the Lean
// emitter uses.
func OkOutcome(t *testing.T, v any) string {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %v: %v", v, err)
	}

	return "ok:" + string(b)
}

// Diff returns "" when the outcomes agree, else the diff that a pinned
// divergence must equal.
func Diff(goOutcome, modelOutcome string) string {
	if goOutcome == modelOutcome {
		return ""
	}

	return "go=" + goOutcome + " model=" + modelOutcome
}

// modelDir returns formal/lean/bolt12 relative to this source file.
func modelDir() string {
	_, file, _, _ := runtime.Caller(0)

	return filepath.Join(filepath.Dir(file), "..", "lean", "bolt12")
}

// Load returns the vectors of the given kinds. It fails the test if a kind
// has no vector or a vector has an unknown kind for every caller, so a
// renamed kind cannot pass silently.
func Load(t *testing.T, kinds ...string) []Vector {
	t.Helper()

	f, err := os.Open(filepath.Join(modelDir(), "vectors.jsonl"))
	if err != nil {
		t.Fatalf("open vectors: %v", err)
	}
	defer f.Close()

	want := make(map[string]int, len(kinds))
	for _, k := range kinds {
		want[k] = 0
	}

	var (
		out  []Vector
		ids  = make(map[string]bool)
		scan = bufio.NewScanner(f)
	)
	scan.Buffer(make([]byte, 1<<20), 1<<20)
	for scan.Scan() {
		var v Vector
		if err := json.Unmarshal(scan.Bytes(), &v); err != nil {
			t.Fatalf("decode vector %q: %v", scan.Text(), err)
		}
		if ids[v.ID] {
			t.Fatalf("duplicate vector id %q", v.ID)
		}
		ids[v.ID] = true

		if !strings.HasPrefix(v.ID, v.Kind+"/") {
			t.Fatalf("vector id %q does not start with its "+
				"kind", v.ID)
		}
		if _, ok := want[v.Kind]; !ok {
			continue
		}
		if (v.Out.Err == "") == (len(v.Out.Ok) == 0) {
			t.Fatalf("vector %q needs exactly one of ok and "+
				"err", v.ID)
		}

		want[v.Kind]++
		out = append(out, v)
	}
	if err := scan.Err(); err != nil {
		t.Fatalf("read vectors: %v", err)
	}

	for _, k := range kinds {
		if want[k] == 0 {
			t.Fatalf("no vectors of kind %q", k)
		}
	}

	return out
}

// loadKnown returns the pinned divergences of the given kinds from
// known_divergences.tsv: one "<id>\t<diff>" per line, # starts a comment.
func loadKnown(t *testing.T, kinds []string) map[string]string {
	t.Helper()

	data, err := os.ReadFile(
		filepath.Join(modelDir(), "known_divergences.tsv"),
	)
	if err != nil {
		t.Fatalf("read known divergences: %v", err)
	}

	known := make(map[string]string)
	for n, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		id, diff, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("known_divergences.tsv:%d: no tab", n+1)
		}
		if _, dup := known[id]; dup {
			t.Fatalf("known_divergences.tsv:%d: duplicate %q", n+1,
				id)
		}

		for _, k := range kinds {
			if strings.HasPrefix(id, k+"/") {
				known[id] = diff

				break
			}
		}
	}

	return known
}

// Check compares the observed divergences, id to diff, with the pinned ones
// of the kinds. Any unexpected, changed or vanished entry fails the test.
func Check(t *testing.T, kinds []string, observed map[string]string) {
	t.Helper()

	known := loadKnown(t, kinds)

	// LEANVEC_OBSERVED names a file that receives every observed
	// divergence, sorted, in the layout of known_divergences.tsv. It is a
	// review aid for a model or code change; the pinned file is edited by
	// hand.
	if path := os.Getenv("LEANVEC_OBSERVED"); path != "" {
		lines := make([]string, 0, len(observed))
		for id, diff := range observed {
			lines = append(lines, id+"\t"+diff+"\n")
		}
		sort.Strings(lines)

		// The path is the developer's own review output.
		//
		//nolint:gosec
		f, err := os.OpenFile(
			path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644,
		)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		for _, l := range lines {
			if _, err := f.WriteString(l); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}
	}

	var unexpected, changed, vanished []string
	for id, diff := range observed {
		want, ok := known[id]
		switch {
		case !ok:
			unexpected = append(unexpected, id+"\t"+diff)

		case diff != want:
			changed = append(changed, fmt.Sprintf(
				"%s\n\tgot  %s\n\twant %s", id, diff, want,
			))
		}
	}
	for id := range known {
		if _, ok := observed[id]; !ok {
			vanished = append(vanished, id)
		}
	}

	report := func(name string, list []string) {
		if len(list) == 0 {
			return
		}

		sort.Strings(list)
		shown := list
		if len(shown) > 40 {
			shown = shown[:40]
		}
		t.Errorf("%d %s divergences (first %d):\n%s", len(list), name,
			len(shown), strings.Join(shown, "\n"))
	}
	report("unexpected", unexpected)
	report("changed", changed)
	report("vanished", vanished)

	t.Logf("%d divergences, all pinned: %v", len(observed),
		len(unexpected)+len(changed)+len(vanished) == 0)
}
