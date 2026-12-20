#!/usr/bin/env bash
# Apply each guard mutation of mutations.tsv alone, run the replay that
# covers the mutated function, and restore the file. A "killed" mutant must
# make the replay fail; an "equivalent" one must leave it passing. Any other
# result fails the script. Refuses to run on a dirty production file.
#
# Usage: mutate.sh [mutant-id ...]   (default: all)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
SCRATCH="$(mktemp -d)"
BACKUP=""
TARGET=""

restore() {
    if [[ -n "${BACKUP}" ]]; then
        cp "${BACKUP}" "${TARGET}"
    fi
    rm -rf "${SCRATCH}"
}
trap restore EXIT

cd "${REPO_ROOT}"

failed=0
while IFS=$'\t' read -r id loc old new pkg test expect; do
    [[ -z "${id}" || "${id}" == \#* ]] && continue
    if [[ $# -gt 0 ]] && [[ ! " $* " == *" ${id} "* ]]; then
        continue
    fi

    if [[ "${new}" == "<empty>" ]]; then
        new=""
    fi

    file="${loc%%:*}"
    line="${loc##*:}"
    if ! git diff --quiet -- "${file}"; then
        echo "Error: ${file} has uncommitted changes."
        exit 1
    fi

    TARGET="${file}"
    BACKUP="${SCRATCH}/backup"
    cp "${file}" "${BACKUP}"

    # Replace the first occurrence of old on the pinned line, and fail if
    # the line no longer holds it: the code moved and the table is stale.
    if ! OLD="${old}" NEW="${new}" LINE="${line}" perl -i -pe '
        if ($. == $ENV{LINE}) {
            my $i = index($_, $ENV{OLD});
            die "stale\n" if $i < 0;
            substr($_, $i, length($ENV{OLD})) = $ENV{NEW};
        }' "${file}" 2>"${SCRATCH}/perl.err"; then
        echo "Error: ${id}: ${loc} does not contain '${old}'."
        cp "${BACKUP}" "${file}"
        BACKUP=""
        exit 1
    fi
    if cmp -s "${file}" "${BACKUP}"; then
        echo "Error: ${id}: mutation changed nothing."
        exit 1
    fi

    if nice go test "${pkg}" -count=1 -run "^${test}\$" \
        >"${SCRATCH}/out.txt" 2>&1; then
        result="survived"
    elif grep -q "${test}" "${SCRATCH}/out.txt" &&
        grep -q '^FAIL' "${SCRATCH}/out.txt"; then

        # A build failure is not a kill.
        if grep -qE '\[build failed\]|setup failed' "${SCRATCH}/out.txt"; then
            result="build-failed"
        else
            result="killed"
        fi
    else
        result="build-failed"
    fi

    cp "${BACKUP}" "${file}"
    BACKUP=""

    first="$(grep -m1 -E 'divergences \(first|unclassified|Fatal|panic' \
        "${SCRATCH}/out.txt" | sed 's/^ *//' || true)"
    if { [[ "${expect}" == "killed" ]] && [[ "${result}" == "killed" ]]; } ||
        { [[ "${expect}" == "equivalent" ]] && [[ "${result}" == "survived" ]]; }; then
        printf '%s\tok\t%s\t%s\n' "${id}" "${result}" "${first}"
    else
        printf '%s\tFAIL\t%s (expected %s)\n' "${id}" "${result}" "${expect}"
        sed -n '1,30p' "${SCRATCH}/out.txt"
        failed=1
    fi
done <"${SCRIPT_DIR}/mutations.tsv"

if ! git diff --quiet; then
    echo "Error: the worktree is not clean after the mutation run."
    exit 1
fi

exit "${failed}"
