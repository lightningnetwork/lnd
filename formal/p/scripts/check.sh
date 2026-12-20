#!/usr/bin/env bash
# Run the bolt12sets P model matrix.
#
# The model has a generated version x scenario x group matrix plus mutation
# cells (bolt12sets/test/matrix.tsv). A "green" cell must find no bug under
# both the random and the PCT scheduler. A "bug" cell must find a bug whose
# first counterexample contains the expected text under at least one
# scheduler; a clean run there fails the script, because a model that no
# longer finds its own counterexample has stopped checking anything. The
# number of results must equal the number of manifest lines.
#
# Environment:
#   SCHEDULES  schedules per scheduler and cell (default 200)
#   SEED       checker seed, fixed so a run is reproducible (default 1)
#   MAX_STEPS  scheduling steps per schedule (default 5000)
#   PCT        PCT priority switch points (default 3)
#   JOBS       cells run in parallel (default 4)
#   CELLS      a grep -E pattern on test case names to run a subset
#   TRACE_DIR  if set, copy every counterexample log there
#   UPDATE_TABLES=1  rewrite the checked-in exported table
#   OLD_TABLES=1     also write the V3, V2 and V0 tables (not checked in)
#   SKIP_MATRIX=1    run only the table export
#   SKIP_GO=1        skip the Go replay of the table

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
P_ROOT="$(dirname "$SCRIPT_DIR")"
REPO_ROOT="$(cd "$P_ROOT/../.." && pwd)"
MODEL="bolt12sets"

SCHEDULES="${SCHEDULES:-200}"
MAX_STEPS="${MAX_STEPS:-5000}"
PCT="${PCT:-3}"
SEED="${SEED:-1}"
JOBS="${JOBS:-4}"
EXPECTED_P_VERSION="3.0.4"

export PATH="$HOME/.dotnet/tools:$HOME/.dotnet:$PATH"
# The SDK may be system-wide (/usr/bin/dotnet); only a set DOTNET_ROOT is kept.

if ! command -v p >/dev/null 2>&1; then
    echo "Error: P compiler not found"
    echo "Install with: dotnet tool install --global P --version 3.0.4"
    exit 1
fi

P_VERSION="$(p --version 2>&1 | awk '/^P version / {v = $NF} END {print v}')"
case "$P_VERSION" in
    "${EXPECTED_P_VERSION}" | "${EXPECTED_P_VERSION}.0") ;;
    *)
        echo "Error: expected P ${EXPECTED_P_VERSION}, got ${P_VERSION:-unknown}"
        exit 1
        ;;
esac

WORK="$(mktemp -d "${TMPDIR:-/tmp}/bolt12sets-p.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

echo "=== ${MODEL} ==="
python3 "$SCRIPT_DIR/gen_matrix.py" --check

build="$WORK/build"
mkdir -p "$build"
(cd "$build" && p compile -pp "$P_ROOT/$MODEL/Bolt12Sets.pproj" \
    >"$build/compile.log" 2>&1) || {
    cat "$build/compile.log"
    exit 1
}
dll="$build/PGenerated/PChecker/net8.0/Bolt12SetsModels.dll"

# check_cell enforces one manifest row and prints one result line per
# scheduler, then one "cell" line.
check_cell() {
    local testcase="$1" expect="$2" text="$3"
    local sched status outdir found_any=0 label failed=0

    for sched in random pct; do
        outdir="$WORK/cells/$testcase-$sched"
        mkdir -p "$outdir"
        status=0
        if [ "$sched" = "pct" ]; then
            nice p check "$dll" --testcase "$testcase" \
                --schedules "$SCHEDULES" --max-steps "$MAX_STEPS" \
                --fail-on-maxsteps --outdir "$outdir" --seed "$SEED" \
                --sch-pct "$PCT" >"$outdir.log" 2>&1 || status="$?"
        else
            nice p check "$dll" --testcase "$testcase" \
                --schedules "$SCHEDULES" --max-steps "$MAX_STEPS" \
                --fail-on-maxsteps --outdir "$outdir" --seed "$SEED" \
                >"$outdir.log" 2>&1 || status="$?"
        fi
        label="${testcase} [${sched}]"

        if [ "$expect" = "green" ]; then
            if [ "$status" -ne 0 ]; then
                echo "FAIL: ${label} expected no bug:" \
                    "$(grep -h "ErrorLog" "$outdir"/BugFinding/*_0_0.txt \
                    2>/dev/null | head -1 || tail -1 "$outdir.log")"
                failed=1
            else
                echo "ok:   ${label} green"
            fi
            continue
        fi

        if [ "$status" -eq 1 ] && grep -Fq "Checker found a bug." \
            "$outdir.log"; then

            if [ -n "$text" ] && ! grep -Fq "$text" \
                "$outdir"/BugFinding/*_0_0.txt; then

                echo "FAIL: ${label} found the wrong bug:" \
                    "$(grep -h "ErrorLog" "$outdir"/BugFinding/*_0_0.txt \
                    | head -1)"
                failed=1
                continue
            fi
            found_any=1
            echo "ok:   ${label} found expected bug" \
                "($(grep -o '[0-9.]*% buggy' "$outdir.log" | head -1))"
            if [ -n "${TRACE_DIR:-}" ]; then
                mkdir -p "$TRACE_DIR"
                cp "$outdir"/BugFinding/*_0_0.txt \
                    "$TRACE_DIR/${testcase}-${sched}.txt"
            fi
        else
            echo "miss: ${label} found no bug"
        fi
    done

    # A counterexample cell passes when either scheduler finds it; the two
    # schedulers sample different interleavings.
    if [ "$expect" = "bug" ] && [ "$found_any" -eq 0 ]; then
        echo "FAIL: ${testcase} expected a bug from at least one scheduler"
        failed=1
    fi
    if [ "$failed" -eq 0 ]; then
        echo "cell-ok: ${testcase}"
    else
        echo "cell-FAIL: ${testcase}"
    fi
}
export -f check_cell
export WORK dll SCHEDULES MAX_STEPS PCT SEED TRACE_DIR

FAILED=0

# export_table runs a sentinel export test and byte-compares the normalized
# table with the checked-in JSON. With a third argument "write" it writes the
# table without a comparison, for the tables that are not checked in.
export_table() {
    local testcase="$1"
    local output="$P_ROOT/$MODEL/traces/$2"
    local mode="${3:-check}"
    local sentinel="REGISTRY_TABLE_EXPORT_COMPLETE"
    local outdir="$WORK/export-$testcase"
    local status=0

    mkdir -p "$outdir"
    p check "$dll" --testcase "$testcase" --schedules 1 \
        --max-steps 1000000 --outdir "$outdir" \
        >"$outdir.log" 2>&1 || status="$?"
    if [ "$status" -ne 1 ] || ! grep -Fq "$sentinel" \
        "$outdir"/BugFinding/*_0_0.txt; then

        echo "FAIL: ${testcase} did not reach ${sentinel}"
        FAILED=1
        return
    fi

    python3 "$SCRIPT_DIR/export_table.py" \
        --trace "$(ls "$outdir"/BugFinding/*_0_0.trace.json)" \
        --event eTableRow --model-dir "$P_ROOT/$MODEL" \
        --producer "$testcase" --tool-version "$EXPECTED_P_VERSION" \
        --output "$outdir/table.json"
    if [ "${UPDATE_TABLES:-0}" = "1" ] || [ "$mode" = "write" ]; then
        cp "$outdir/table.json" "$output"
    fi
    if ! cmp -s "$output" "$outdir/table.json"; then
        diff -u "$output" "$outdir/table.json" | head -40 || true
        echo "FAIL: ${output} is stale"
        FAILED=1
        return
    fi
    echo "ok:   ${testcase} matches $(basename "$output")"
}

# The V4 table is checked in and replayed against the code by the Go test
# below. The older tables are replayed by hand with PMODEL_BOLT12_TABLE: the
# V3 table against the code before #11857 (registry_table_v3.json), the V2
# table against #11848 with c56ab4f and 1882a8c reverted
# (registry_table_v2.json), and the V0 table against the code before
# 38c3899 (registry_table_v0.json).
export_table tcRegistryTableExport registry_table.json
if [ "${OLD_TABLES:-0}" = "1" ]; then
    export_table tcRegistryTableExportV3 registry_table_v3.json write
    export_table tcRegistryTableExportV2 registry_table_v2.json write
    export_table tcRegistryTableExportV0 registry_table_v0.json write
fi

if [ "${SKIP_MATRIX:-0}" != "1" ]; then
manifest="$P_ROOT/$MODEL/test/matrix.tsv"
rows="$WORK/rows.tsv"
while IFS=$'\t' read -r testcase expect text; do
    [ -z "$testcase" ] && continue
    case "$expect" in
        green | bug) ;;
        *)
            echo "Error: malformed manifest line: $testcase $expect"
            exit 1
            ;;
    esac
    if [ -n "${CELLS:-}" ] && ! echo "$testcase" | grep -Eq "$CELLS"; then
        continue
    fi
    printf '%s\t%s\t%s\n' "$testcase" "$expect" "$text"
done <"$manifest" >"$rows"

start="$(date +%s)"
results="$WORK/results.txt"
# Each row becomes one check_cell call; the expected text may contain
# spaces, so pass the fields as separate arguments.
tr '\n' '\0' <"$rows" | xargs -0 -P "$JOBS" -I{} bash -c \
    'IFS=$'"'"'\t'"'"' read -r tc ex tx <<<"$1"; check_cell "$tc" "$ex" "$tx"' \
    _ {} | tee "$results"
end="$(date +%s)"

want="$(wc -l <"$rows")"
got="$(grep -c '^cell-' "$results" || true)"
bad="$(grep -c '^cell-FAIL' "$results" || true)"

echo ""
echo "cells: ${got}/${want}, failed: ${bad}, elapsed: $((end - start)) s"
if [ "$got" -ne "$want" ] || [ "$bad" -ne 0 ]; then
    FAILED=1
fi
fi

if [ "${SKIP_GO:-0}" != "1" ]; then
    echo ""
    echo "=== Go replay of the registry table ==="
    (cd "$REPO_ROOT" && nice go test ./invoices \
        -run 'TestPModelBolt12SetsRegistryTable' -count=1) || FAILED=1
fi

if [ "$FAILED" -ne 0 ]; then
    echo "P model check FAILED"
    exit 1
fi

echo "P model check passed"
