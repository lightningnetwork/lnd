#!/usr/bin/env bash

set -euo pipefail

mode=${1:?usage: ci-quarantine.sh filter [matrix-leg] | run}
case "$mode" in
    filter|run) ;;
    *) echo "Unknown quarantine mode: $mode" >&2; exit 2 ;;
esac

matrix_leg=${2:-}
filter=
result=0
if [[ "$mode" == run ]]; then
    mkdir -p quarantine-logs
fi

while read -r package test_name target issue; do
    if [[ -z "$package" || "$package" == \#* ]]; then
        continue
    fi
    case "$target" in
        unit|unit-race)
            name_pattern='^Test[A-Za-z0-9_]+(/[A-Za-z0-9_:]+)*$'
            # Anchor each segment to avoid selecting siblings.
            separator='$/^'
            pattern="^${test_name//\//$separator}\$"
            selector=
            pass_pattern="$test_name"
            ;;
        itest)
            name_pattern='^[A-Za-z0-9_-]+$'
            pattern="^TestLightningNetworkDaemon$/^tranche[0-9]+$/^[0-9]+-of-[0-9]+$/^.+$/^$test_name\$"
            selector="$package"
            pass_pattern="TestLightningNetworkDaemon/[^ ]+/$test_name"
            ;;
        *)
            echo "Invalid quarantine target: $target" >&2
            exit 2
            ;;
    esac
    if [[ ! "$test_name" =~ $name_pattern || ! "$issue" =~ ^[0-9]+$ ]]; then
        echo "Invalid quarantine entry for $package: $test_name" >&2
        exit 2
    fi

    if [[ "$mode" == filter ]]; then
        if [[ "$matrix_leg" == "$selector" ]]; then
            filter="${filter:+$filter|}$pattern"
        fi
        continue
    fi

    log="quarantine-logs/${test_name//\//_}.log"
    echo "Running $package/$test_name (issue #$issue)"
    test_status=0
    if [[ "$target" == itest ]]; then
        make itest backend="${package%%-*}" dbbackend="${package#*-}" \
            icase="^$test_name"'$$' timeout=5m 2>&1 | tee "$log" ||
            test_status=$?
        if [[ -d itest/.logs-tranche0 ]]; then
            cp -R itest/.logs-tranche0 "quarantine-logs/$test_name"
        fi
    else
        GOFLAGS="${GOFLAGS:+$GOFLAGS }-count=1 -v -run=$pattern" \
            make "$target" pkg="$package" timeout=3m 2>&1 | tee "$log" ||
            test_status=$?
    fi
    if (( test_status == 0 )) &&
        grep -Eq "^[[:space:]]*--- PASS: $pass_pattern \(" "$log"; then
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
