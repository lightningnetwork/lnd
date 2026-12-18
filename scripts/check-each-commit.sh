#!/bin/bash
if [[ "$1" = "" ]]; then
	echo "USAGE: $0 remote/head_branch"
	echo "eg $0 upstream/master"
	exit 1
fi

set -e
set -x

if ! git merge-base --is-ancestor "$1" HEAD; then
	echo "The current checkout is not based on $1"
	exit 1
fi

# A second rebase here would drop merge resolutions even when the PR
# already contains the base. Check the original non-merge commits in
# dependency order without moving the caller's checkout.
commits=$(git rev-list --reverse --topo-order --no-merges "$1..HEAD")
if [[ -z "$commits" ]]; then
	exit 0
fi

tmp=$(mktemp -d)
cleanup() {
	git worktree remove --force "$tmp/tree" || true
	rm -rf "$tmp"
}
trap cleanup EXIT
git worktree add --quiet --detach --no-checkout "$tmp/tree" HEAD

# Keep the runner's restored build cache in CI.
if [[ -z "${CI:-}" ]]; then
	export GOCACHE="$tmp/gocache"
fi

for commit in $commits; do
	git -C "$tmp/tree" checkout --quiet --detach "$commit"
	(cd "$tmp/tree" && scripts/check-commit.sh)
done
