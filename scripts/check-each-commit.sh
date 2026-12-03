#!/bin/bash
if [[ "$1" = "" ]]; then
	echo "USAGE: $0 remote/head_branch"
	echo "eg $0 upstream/master"
	exit 1
fi

set -e
set -x

if [[ "$(git log --pretty="%H %D" | grep "^[0-9a-f]*.* $1")" = "" ]]; then
	echo "It seems like the current checked-out commit is not based on $1"
	exit 1
fi

# Locally, keep the build cache ephemeral to avoid long-term disk growth. In CI
# runs, preserve the runner's restored GOCACHE so the first checked commit does
# not recompile the entire dependency graph from scratch.
if [[ -z "${CI:-}" ]]; then
	TMP_GOCACHE=$(mktemp -d -t lnd-check-commit-gocache.XXXXXX)
	cleanup() {
		rm -rf "$TMP_GOCACHE"
	}
	trap cleanup EXIT
	export GOCACHE="$TMP_GOCACHE"
fi

git rebase --exec scripts/check-commit.sh $1
