#!/bin/bash

# Exercise the composite action and per-commit walk with local refs only.
set -euo pipefail
dir=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GIT_CONFIG_GLOBAL="$tmp/gitconfig" GIT_CONFIG_NOSYSTEM=1
export GIT_ALLOW_PROTOCOL=file GITHUB_REPOSITORY=example/lnd BASE_REF=master
git config --global user.email ci@example.com
git config --global user.name CI
git config --global url."$tmp/base".insteadOf "https://github.com/$GITHUB_REPOSITORY"
ruby -ryaml -e 'puts YAML.load_file(ARGV[0]).fetch("runs").fetch("steps").first.fetch("run")' \
	"$dir/../.github/actions/rebase/action.yml" > "$tmp/action"

git init -q -b master "$tmp/base"
cd "$tmp/base"
mkdir scripts
cat > scripts/check-commit.sh <<'CHECK'
#!/bin/bash
git rev-parse HEAD >> "$CHECKED"
test ! -e fail
CHECK
chmod +x scripts/check-commit.sh
echo original > file
git add .
git commit -qm initial
git clone -q . "$tmp/pr"
echo upstream > file
git commit -qam upstream
base=$(git rev-parse HEAD)

cd "$tmp/pr"
echo topic > file
git commit -qam topic
topic=$(git rev-parse HEAD)
git fetch -q origin
if git merge -q --no-edit origin/master; then
	echo 'Expected fixture conflict'
	exit 1
fi
echo resolved > file
git commit -qam resolution
git commit -q --allow-empty -m last
export PR_HEAD=$(git rev-parse HEAD)
export CHECKED="$tmp/checked"
bash -eo pipefail "$tmp/action"
bash "$dir/check-each-commit.sh" upstream/master
test "$(git rev-parse HEAD)" = "$PR_HEAD"
test "$(cat file)" = resolved
printf '%s\n' "$topic" "$PR_HEAD" | diff - "$CHECKED"

# A broken commit must fail even if the next one repairs it.
touch fail
git add fail
git commit -qm broken
git rm -q fail
git commit -qm fixed
if bash "$dir/check-each-commit.sh" upstream/master; then
	echo 'Expected per-commit failure'
	exit 1
fi
test "$(git worktree list --porcelain | grep -c '^worktree ')" = 1

# An outdated PR still needs a rebase, even when GitHub supplies a
# synthetic merge containing the base.
git remote remove upstream
git checkout -qb outdated "$base^"
touch unrelated
git add unrelated
git commit -qm unrelated
PR_HEAD=$(git rev-parse HEAD)
git checkout -q --detach "$base"
git merge -q --no-ff -m synthetic "$PR_HEAD"
bash -eo pipefail "$tmp/action"
test "$(git rev-parse HEAD^)" = "$base"
test "$(git rev-list --count "$base..HEAD")" = 1
test -f unrelated
