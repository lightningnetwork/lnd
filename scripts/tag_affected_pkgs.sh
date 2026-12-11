#!/usr/bin/env bash
set -euo pipefail

# Emit every package under <pkg-prefix>/... whose compiled files or transitive
# package/test dependencies differ when <extra-tags> are added to <base-tags>.
if [[ $# -ne 4 || -z "$1" || -z "$2" || -z "$3" || -z "$4" ]]; then
	echo "usage: $0 <go-cmd> <pkg-prefix> <base-tags> <extra-tags>" >&2
	exit 1
fi

go_cmd="$1"
pkg_prefix="$2"
base_tags="$3"
extra_tags="$4"

python3 - "$go_cmd" "$pkg_prefix" "$base_tags" "$extra_tags" <<'PY'
import json
import subprocess
import sys

go_cmd, pkg_prefix, base_tags, extra_tags = sys.argv[1:5]
file_fields = (
    "GoFiles",
    "CgoFiles",
    "TestGoFiles",
    "XTestGoFiles",
    "EmbedFiles",
)


def list_pkgs(tags):
    """Run `go list -json -test` and decode its stream of concatenated JSON
    objects (go list emits back-to-back objects rather than a JSON array)."""
    cmd = [go_cmd, "list", "-json", "-test", f"-tags={tags}", f"{pkg_prefix}/..."]
    res = subprocess.run(cmd, capture_output=True, text=True)
    if res.returncode != 0:
        sys.stderr.write(res.stderr)
        sys.exit(res.returncode)

    dec = json.JSONDecoder()
    raw = res.stdout
    idx = 0
    objs = []
    while idx < len(raw):
        while idx < len(raw) and raw[idx].isspace():
            idx += 1
        if idx >= len(raw):
            break
        obj, idx = dec.raw_decode(raw, idx)
        objs.append(obj)
    return objs


def base_pkg(obj):
    """Map a package or test-variant record (ForTest, `pkg.test`, or
    `pkg [pkg.test]`) back to its owning non-test import path."""
    if obj.get("ForTest"):
        return obj["ForTest"]
    ip = obj.get("ImportPath", "")
    if ip.endswith(".test"):
        return ip[:-5]
    return ip.split(" [", 1)[0]


def sig(obj):
    """Return a sorted file-list signature per package field so tag diffs
    detect selected-file changes independent of go list ordering."""
    return tuple(tuple(sorted(obj.get(f) or ())) for f in file_fields)


base_objs = list_pkgs(base_tags)
tagged_objs = list_pkgs(f"{base_tags} {extra_tags}")

base_map = {obj["ImportPath"]: sig(obj) for obj in base_objs}
tagged_map = {obj["ImportPath"]: sig(obj) for obj in tagged_objs}

# Any package or test variant whose selected files differ is directly changed.
changed = set()
for ip in set(base_map) | set(tagged_map):
    if base_map.get(ip) != tagged_map.get(ip):
        changed.add(ip)
        changed.add(ip.split(" [", 1)[0])

for obj in base_objs + tagged_objs:
    if obj["ImportPath"] in changed:
        changed.add(base_pkg(obj))

# Emit every non-test package whose package or test binary reaches a changed
# package.
real_pkgs = {
    obj["ImportPath"]
    for obj in tagged_objs
    if not obj.get("ForTest") and not obj["ImportPath"].endswith(".test")
}

affected = set()
for obj in tagged_objs:
    owner = base_pkg(obj)
    if owner not in real_pkgs:
        continue
    if obj["ImportPath"] in changed or owner in changed:
        affected.add(owner)
        continue
    for dep in obj.get("Deps") or ():
        if dep in changed or dep.split(" [", 1)[0] in changed:
            affected.add(owner)
            break

if not affected:
    sys.stderr.write(f"no packages affected by extra tags: {extra_tags}\n")
    sys.exit(1)

for pkg in sorted(affected):
    print(pkg)
PY
