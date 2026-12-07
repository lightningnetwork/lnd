#!/usr/bin/env bash

set -euo pipefail

mode=${1:?usage: ci-quarantine.sh filter|run}
case "$mode" in
    filter|run) ;;
    *) echo "Unknown quarantine mode: $mode" >&2; exit 2 ;;
esac

filter=
result=0
if [[ "$mode" == run ]]; then
    mkdir -p quarantine-logs
fi

while read -r package test_name target issue; do
    if [[ -z "$package" || "$package" == \#* ]]; then
        continue
    fi
    if [[ ! "$test_name" =~ ^Test[A-Za-z0-9_]+(/[A-Za-z0-9_:]+)*$ ||
          ! "$issue" =~ ^[0-9]+$ ||
          ( "$target" != unit && "$target" != unit-race ) ]]; then
        echo "Invalid quarantine entry for $package: $test_name" >&2
        exit 2
    fi

    # Go splits slash-delimited filters into separate expressions, so anchor
    # each segment to avoid selecting sibling tests or other wallet backends.
    separator='$/^'
    pattern="^${test_name//\//$separator}\$"
    if [[ "$mode" == filter ]]; then
        filter="${filter:+$filter|}$pattern"
        continue
    fi

    log="quarantine-logs/${test_name//\//_}.log"
    echo "Running $package/$test_name (issue #$issue)"
    if GOFLAGS="${GOFLAGS:+$GOFLAGS }-count=1 -v -run=$pattern" \
        make "$target" pkg="$package" timeout=3m 2>&1 | tee "$log" &&
        grep -Eq "^[[:space:]]*--- PASS: $test_name \(" "$log"; then
        outcome=passed
    else
        outcome=failed
        result=1
    fi
    echo "$test_name: $outcome"
    if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
        printf -- '- `%s/%s` %s, [issue #%s](https://github.com/lightningnetwork/lnd/issues/%s)\n' \
            "$package" "$test_name" "$outcome" "$issue" "$issue" >> "$GITHUB_STEP_SUMMARY"
    fi
done < .github/ci-quarantine.txt

if [[ "$mode" == filter ]]; then
    printf '%s\n' "$filter"
fi
exit "$result"
