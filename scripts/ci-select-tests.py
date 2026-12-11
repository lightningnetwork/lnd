#!/usr/bin/env python3
"""Select CI matrices: PRs by changed paths, the queue and nightly by tier."""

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
        elif (path.startswith((".github/", "batch/", "build/", "chainparams/",
                               "channeldb/", "chanstate/", "cluster/",
                               "discovery/", "graph/", "invoices/", "itest/",
                               "lncfg/", "lntest/", "lnwallet/", "make/",
                               "offers/", "payments/", "scripts/", "sweep/",
                               "watchtower/"))
              or path in ("Makefile", "Dockerfile", ".golangci.yml")
              or re.search(r"(^|/)go\.(mod|sum|work)(\.sum)?$", path)
              or ("/" not in path and path.endswith(".go"))):
            selected.update(BACKENDS)
    return selected


# Database integration legs. The last field is true for the legs that gate
# the merge queue today; the others only run in the nightly, or on a PR whose
# changes select their backend.
ITESTS = [
    ("bitcoind-etcd", "backend=bitcoind dbbackend=etcd", "etcd", True),
    ("bitcoind-sqlite", "backend=bitcoind dbbackend=sqlite", "sqlite", True),
    ("bitcoind-sqlite-sqlwallet",
     "backend=bitcoind dbbackend=sqlite nativesqlwallet=true", "sqlite", True),
    ("bitcoind-postgres", "backend=bitcoind dbbackend=postgres", "postgres",
     True),
    ("bitcoind-postgres-sqlwallet",
     "backend=bitcoind dbbackend=postgres nativesqlwallet=true", "postgres",
     True),
    ("bitcoind-sqlite-nativesql-release",
     "backend=bitcoind dbbackend=sqlite nativesql=true DEV_TAGS=kvdb_sqlite "
     "icase=bolt12", "sqlite", True),
    ("bitcoind-rpcpolling", 'backend="bitcoind rpcpolling"', "bbolt", False),
    ("bitcoind-sqlite-nativesql",
     "backend=bitcoind dbbackend=sqlite nativesql=true", "sqlite", False),
    # Preserve the existing SQLite check name.
    ("bitcoind-sqlite=nativesql-experiment",
     "backend=bitcoind dbbackend=sqlite nativesql=true tags=test_native_sql",
     "sqlite", False),
    ("bitcoind-postgres-nativesql",
     "backend=bitcoind dbbackend=postgres nativesql=true", "postgres", False),
    ("bitcoind-postgres-nativesql-experiment",
     "backend=bitcoind dbbackend=postgres nativesql=true tags=test_native_sql",
     "postgres", False),
]


def matrices(backends, expanded=False, docs_only=False, nightly=False):
    """Build the job matrices.

    expanded selects the whole merge-queue set (every unit leg, all basic
    itests, the merge-tier database itests and ARM). nightly adds the
    nightly-only database itests on top. Otherwise the legs of the given
    backends are selected, which is what a PR without full-ci runs.
    """
    if expanded or nightly:
        backends = BACKENDS
    units = [unit for backend in UNITS if backend in backends
             for unit in UNITS[backend]]
    if expanded or nightly:
        integration = [{"name": n, "args": a}
                       for n, a, _, merge in ITESTS if merge or nightly]
    else:
        integration = [{"name": n, "args": a}
                       for n, a, b, _ in ITESTS if b in backends]
    full_basic = expanded or nightly or "bbolt" in backends
    return {
        "expanded": expanded or nightly,
        "docs-only": docs_only,
        "backends": sorted(backends),
        "backend-units": bool(units) and not docs_only,
        "backend-itests": bool(integration) and not docs_only,
        # Empty matrices get an inert placeholder. The job-level condition
        # skips them before expansion; no placeholder is ever executed.
        "unit-matrix": {"unit_type": units or ["unused"]},
        "basic-matrix": {"include": BASIC if full_basic else BASIC[:1]},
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


def select(event, event_name, tier, repo, read_api=api):
    # The nightly and the merge queue never depend on what changed: the
    # nightly runs everything and the queue runs the full merge-tier set,
    # so a change can't reach master without the race detector, every chain
    # backend and every gating database leg having run on it.
    if tier == "nightly":
        return matrices(BACKENDS, nightly=True)
    if event_name == "merge_group" or tier == "merge":
        return matrices(BACKENDS, expanded=True)
    try:
        if event_name != "pull_request":
            raise ValueError("unsupported event")
        pr = event["pull_request"]
        base, head = pr["base"]["sha"], pr["head"]["sha"]
        if labels_request_full(read_api(
                f"repos/{repo}/issues/{pr['number']}/labels?per_page=100")):
            return matrices(BACKENDS, expanded=True)
        if not all(re.fullmatch(r"[0-9a-f]{40}", sha) for sha in (base, head)):
            raise ValueError("invalid comparison commits")
        comparison = read_api(f"repos/{repo}/compare/{base}...{head}")
        files = comparison["files"]
        if not 0 < len(files) < 300:
            raise ValueError("empty or potentially truncated comparison")
        if comparison["status"] not in ("ahead", "diverged"):
            raise ValueError("unexpected comparison status")
        paths = []
        for file in files:
            paths.append(file["filename"])
            if "previous_filename" in file:
                paths.append(file["previous_filename"])
            elif file.get("status") == "renamed":
                raise ValueError("renamed file without previous name")
        if not all(isinstance(path, str) and path for path in paths):
            raise ValueError("invalid changed path")
        docs_only = all(
            path.startswith("docs/") or path.endswith(".md") for path in paths)
        return matrices(classify(paths), docs_only=docs_only)
    except (KeyError, TypeError, ValueError, subprocess.SubprocessError,
            OSError) as err:
        print(f"::warning::Cannot verify CI selection ({err}); "
              "running the merge-queue set")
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
