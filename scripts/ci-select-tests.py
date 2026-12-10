#!/usr/bin/env python3
"""Select shared PR/merge-queue matrices; uncertainty selects all Linux tests."""

import json
import os
import re
import subprocess

BACKENDS = {"bbolt", "etcd", "sqlite", "postgres"}
SQL = {"sqlite", "postgres"}
BASIC = [
    {"name": "btcd", "args": "backend=btcd cover=1"},
    {"name": "bitcoind", "args": "backend=bitcoind cover=1"},
    {"name": "bitcoind-miner", "args": "backend=bitcoind minerbackend=bitcoind cover=1"},
    {"name": "bitcoind-notxindex", "args": 'backend="bitcoind notxindex"'},
    {"name": "neutrino", "args": "backend=neutrino cover=1"},
]
UNITS = {
    "bbolt": ["unit-race"],
    "etcd": ['unit tags="kvdb_etcd"'],
    "sqlite": ['unit tags="kvdb_sqlite"', 'unit tags="test_db_sqlite"',
               'unit-race tags="test_db_sqlite"'],
    "postgres": ['unit tags="kvdb_postgres"', 'unit tags="test_db_postgres"',
                 'unit-race tags="test_db_postgres"'],
}


def classify(paths):
    """Backend-specific files narrow selection; shared storage fans out."""
    selected = set()
    for path in paths:
        if path.startswith("docs/") or path.endswith(".md"):
            continue
        # Backend adapters and their fixtures, including negative build tags.
        if path.startswith(("kvdb/", "sqldb/")):
            name = path.rsplit("/", 1)[-1]
            backend = next((b for b in ("etcd", "sqlite", "postgres")
                            if re.search(r"(?:^|_)" + b + r"(?:_|\.)", name)
                            or path.startswith("kvdb/" + b + "/")), None)
            if backend:
                selected.add(backend)
            elif path.startswith("kvdb/bolt"):
                selected.add("bbolt")
            elif path.startswith(("sqldb/", "kvdb/sqlbase/")):
                selected.update(SQL)
            else:
                selected.update(BACKENDS)
        elif (path.startswith((".github/", "build/", "channeldb/", "discovery/",
                               "graph/", "invoices/", "itest/", "lntest/",
                               "lnwallet/", "scripts/", "sweep/", "watchtower/"))
              or path == "Makefile"
              or re.search(r"(^|/)go\.(mod|sum|work)(\.sum)?$", path)
              or ("/" not in path and path.endswith(".go"))):
            selected.update(BACKENDS)
    return selected


def matrices(backends, expanded=False, docs_only=False):
    units = [unit for backend in UNITS if backend in backends
             for unit in UNITS[backend]]
    integration = []
    for backend in ("etcd", "sqlite", "postgres"):
        if backend not in backends:
            continue
        args = "backend=bitcoind dbbackend=" + backend
        integration.append({"name": "bitcoind-" + backend, "args": args})
        if backend in SQL:
            integration.extend([
                {"name": "bitcoind-" + backend + "-nativesql",
                 "args": args + " nativesql=true"},
                # Preserve the existing SQLite check name.
                {"name": "bitcoind-" + backend +
                 ("=" if backend == "sqlite" else "-") + "nativesql-experiment",
                 "args": args + " nativesql=true tags=test_native_sql"},
            ])
    if expanded or "bbolt" in backends:
        integration.append({"name": "bitcoind-rpcpolling",
                            "args": 'backend="bitcoind rpcpolling"'})
    return {
        "expanded": expanded,
        "docs-only": docs_only,
        "backends": sorted(backends),
        "backend-units": bool(units) and not docs_only,
        "backend-itests": bool(integration) and not docs_only,
        # Empty matrices get an inert placeholder. The job-level condition
        # skips them before expansion; no placeholder is ever executed.
        "unit-matrix": {"unit_type": units or ["unit-race"]},
        "basic-matrix": {"include": BASIC if expanded or "bbolt" in backends else BASIC[:1]},
        "integration-matrix": {"include": integration or [
            {"name": "unused", "args": ""}]},
    }


def api(*args):
    return json.loads(subprocess.check_output(
        ["gh", "api", *args], text=True, timeout=60))


def labels_request_full(labels):
    # The REST labels endpoint is limited to one page here. At the cap we
    # cannot prove completeness, so request the expanded selection.
    if not isinstance(labels, list) or len(labels) >= 100:
        return True
    return any(label["name"] == "full-ci" for label in labels)


def queue_requests_full(event, repo, read_api):
    group = event["merge_group"]
    match = re.search(r"/pr-([0-9]+)-", group["head_ref"])
    if not match or not group["base_ref"].startswith("refs/heads/"):
        return True
    owner, name = repo.split("/")
    response = read_api(
        "graphql", "-f", "owner=" + owner, "-f", "repo=" + name,
        "-f", "branch=" + group["base_ref"][len("refs/heads/"):],
        "-f", "query=" + '''query($owner:String!, $repo:String!, $branch:String!) {
          repository(owner:$owner, name:$repo) {
            mergeQueue(branch:$branch) {
              entries(first:100) {
                pageInfo { hasNextPage }
                nodes { pullRequest {
                  number
                  labels(first:100) {
                    pageInfo { hasNextPage }
                    nodes { name }
                  }
                } }
              }
            }
          }
        }''')
    if response.get("errors"):
        return True
    entries = response["data"]["repository"]["mergeQueue"]["entries"]
    if entries["pageInfo"]["hasNextPage"] is not False:
        return True
    prs = [entry["pullRequest"] for entry in entries["nodes"]]
    if not any(pr["number"] == int(match[1]) for pr in prs):
        return True
    return any(pr["labels"]["pageInfo"]["hasNextPage"] is not False
               or labels_request_full(pr["labels"]["nodes"]) for pr in prs)


def select(event, event_name, tier, repo, read_api=api):
    if tier == "nightly":
        return matrices(BACKENDS, expanded=True)
    try:
        if event_name == "pull_request":
            pr = event["pull_request"]
            base, head = pr["base"]["sha"], pr["head"]["sha"]
            full = tier == "merge" or labels_request_full(read_api(
                f"repos/{repo}/issues/{pr['number']}/labels?per_page=100"))
        elif event_name == "merge_group":
            group = event["merge_group"]
            base, head = group["base_sha"], group["head_sha"]
            full = queue_requests_full(event, repo, read_api)
        else:
            raise ValueError("unsupported event")
        if not all(re.fullmatch(r"[0-9a-f]{40}", sha) for sha in (base, head)):
            raise ValueError("invalid comparison commits")
        comparison = read_api(f"repos/{repo}/compare/{base}...{head}")
        files = comparison["files"]
        if not 0 < len(files) < 300:
            raise ValueError("empty or potentially truncated comparison")
        if comparison["status"] not in ("ahead", "diverged"):
            raise ValueError("unexpected comparison status")
        if event_name == "merge_group" and (
                comparison["status"] != "ahead"
                or comparison["merge_base_commit"]["sha"] != base):
            raise ValueError("comparison is not the combined queue diff")
        paths = []
        for file in files:
            paths.append(file["filename"])
            if file.get("status") == "renamed":
                paths.append(file["previous_filename"])
            elif "previous_filename" in file:
                paths.append(file["previous_filename"])
        if not all(isinstance(path, str) and path for path in paths):
            raise ValueError("invalid changed path")
        docs_only = event_name == "pull_request" and all(
            path.startswith("docs/") or path.endswith(".md") for path in paths)
        return matrices(BACKENDS if full else classify(paths), full, docs_only)
    except (KeyError, TypeError, ValueError, subprocess.SubprocessError, OSError) as err:
        print(f"::warning::Cannot verify CI selection ({err}); running all Linux tests")
        return matrices(BACKENDS, expanded=True)


def main():
    with open(os.environ["GITHUB_EVENT_PATH"]) as source:
        event = json.load(source)
    result = select(event, os.environ["GITHUB_EVENT_NAME"], os.environ["TIER"],
                    os.environ["GITHUB_REPOSITORY"])
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        for name, value in result.items():
            output.write(f"{name}={json.dumps(value, separators=(',', ':'))}\n")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        summary.write("### Selected CI coverage\n\n```json\n" +
                      json.dumps(result, indent=2) + "\n```\n")


if __name__ == "__main__":
    main()
