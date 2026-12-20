#!/usr/bin/env bash
# Build the Lean BOLT 12 model, verify its proofs, axioms and vectors, and
# replay the vectors against the Go functions they model.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
SCRATCH="$(mktemp -d)"
trap 'rm -rf "${SCRATCH}"' EXIT

# GO_REPLAYS lists every package with a replay and the replay's test name.
GO_REPLAYS=(
    "./bolt12 TestBolt12LeanVectors"
    "./bolt12handler TestBolt12HandlerLeanVectors"
    "./routing/blindedpath TestBlindedPathLeanVectors"
)

cd "${SCRIPT_DIR}"

if ! command -v lake >/dev/null 2>&1; then
    echo "Error: Lake is required. Install elan from https://lean-lang.org/."
    exit 1
fi

# A box with the 4.21.0 toolchain linked under a local name (no access to
# the release server) uses that name.
if [[ -z "${ELAN_TOOLCHAIN:-}" ]] && command -v elan >/dev/null 2>&1; then
    toolchains="$(elan toolchain list 2>/dev/null || true)"
    if ! grep -q '^leanprover/lean4:v4.21.0' <<<"${toolchains}" &&
        grep -q '^lean-4.21.0' <<<"${toolchains}"; then

        export ELAN_TOOLCHAIN=lean-4.21.0
    fi
fi
if ! lean --version 2>/dev/null | grep -q 'version 4.21.0'; then
    echo "Error: Lean 4.21.0 is required (see lean-toolchain)."
    exit 1
fi

# native_decide trusts the compiler, and sorry is a hole; warningAsError
# already fails a build with sorry.
if grep -nE 'native_decide|\bsorry\b|^axiom |@\[implemented_by' \
    Bolt12/*.lean Main.lean Axioms.lean; then

    echo "Error: banned construct in the Lean sources."
    exit 1
fi

lake build
lake env lean Axioms.lean > "${SCRATCH}/axioms.txt"
if ! cmp -s axioms.txt "${SCRATCH}/axioms.txt"; then
    echo "Error: Lean proof axiom dependencies do not match axioms.txt."
    diff -u axioms.txt "${SCRATCH}/axioms.txt" || true
    exit 1
fi
if grep -vE "does not depend on any axioms|depends on axioms: \[(propext|Classical.choice|Quot.sound)(, (propext|Classical.choice|Quot.sound))*\]$" \
    axioms.txt; then

    echo "Error: a theorem depends on a non-standard axiom."
    exit 1
fi
# Every theorem has an audit line.
for thm in $(sed -n 's/^theorem \([A-Za-z0-9_]*\).*/\1/p' Bolt12/*.lean); do
    if ! grep -q "^'Bolt12.${thm}'" axioms.txt; then
        echo "Error: theorem ${thm} has no line in Axioms.lean."
        exit 1
    fi
done

lake exe bolt12Vectors > "${SCRATCH}/vectors.jsonl"
if ! cmp -s vectors.jsonl "${SCRATCH}/vectors.jsonl"; then
    echo "Error: Lean vectors do not match vectors.jsonl."
    diff -u vectors.jsonl "${SCRATCH}/vectors.jsonl" | head -40 || true
    exit 1
fi

# Every vector kind needs a replay that loads it, or its vectors check
# nothing. The loaded kinds are the leanVectorKinds of each replay.
loaded="$(
    for entry in "${GO_REPLAYS[@]}"; do
        pkg="${entry%% *}"
        sed -n '/^var leanVectorKinds/,/^}/p' \
            "${REPO_ROOT}/${pkg}"/lean_vectors_test.go
    done | grep -oE '"[a-z_]+"' | tr -d '"' | sort -u
)"
for kind in $(sed -n 's/^{"kind":"\([^"]*\)".*/\1/p' vectors.jsonl | sort -u); do
    if ! grep -qx "${kind}" <<<"${loaded}"; then
        echo "Error: no Go replay loads vector kind ${kind}."
        exit 1
    fi
done

cd "${REPO_ROOT}"
for entry in "${GO_REPLAYS[@]}"; do
    pkg="${entry%% *}"
    test="${entry##* }"
    go test "${pkg}" -count=1 -v -run "^${test}\$" \
        > "${SCRATCH}/go-test.txt" 2>&1 || {
        cat "${SCRATCH}/go-test.txt"
        echo "Error: ${test} failed."
        exit 1
    }
    if grep -qE 'no tests to run|no test files' "${SCRATCH}/go-test.txt" ||
        ! grep -q "^--- PASS: ${test} " "${SCRATCH}/go-test.txt"; then

        cat "${SCRATCH}/go-test.txt"
        echo "Error: ${pkg} did not run ${test}."
        exit 1
    fi
    grep -E "divergences, all pinned|^ok" "${SCRATCH}/go-test.txt"
done

echo "Lean BOLT 12 model: OK"
