#!/usr/bin/env bash

set -euo pipefail

requested_scope=${1:-}
filter=

while read -r scope test_name target issue; do
    if [[ -z "$scope" || "$scope" == \#* ]]; then
        continue
    fi
    case "$target" in
        unit)
            name_pattern='^Test[A-Za-z0-9_]+(/[A-Za-z0-9_:]+)*$'
            # Anchor each segment to avoid selecting siblings.
            separator='$/^'
            pattern="^${test_name//\//$separator}\$"
            selector=
            ;;
        itest)
            name_pattern='^[A-Za-z0-9_-]+$'
            pattern="^TestLightningNetworkDaemon$/^tranche[0-9]+$/^[0-9]+-of-[0-9]+$/^.+$/^$test_name\$"
            selector="$scope"
            ;;
        job)
            name_pattern='^[A-Za-z0-9_-]+$'
            pattern="$test_name"
            selector="$scope"
            ;;
        *)
            echo "Invalid quarantine target: $target" >&2
            exit 2
            ;;
    esac
    if [[ ! "$test_name" =~ $name_pattern || ! "$issue" =~ ^[0-9]+$ ]]; then
        echo "Invalid quarantine entry for $scope: $test_name" >&2
        exit 2
    fi

    if [[ "$requested_scope" == "$selector" ]]; then
        filter="${filter:+$filter|}$pattern"
    fi
done < .github/ci-quarantine.txt

printf '%s\n' "$filter"
