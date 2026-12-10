#!/usr/bin/env python3
"""Selection and required-result regression tests; no GitHub credentials needed."""

import copy
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location("selection", ROOT / "scripts/ci-select-tests.py")
ci = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ci)
BASE, HEAD = "a" * 40, "b" * 40
PR = {"pull_request": {"number": 42, "base": {"sha": BASE}, "head": {"sha": HEAD}}}
QUEUE = {"merge_group": {"base_sha": BASE, "head_sha": HEAD,
                         "head_ref": "refs/heads/gh-readonly-queue/master/pr-42-test",
                         "base_ref": "refs/heads/master"}}


class Selection(unittest.TestCase):
    def setUp(self):
        self.comparison = {"status": "ahead", "merge_base_commit": {"sha": BASE},
                           "files": [{"filename": "htlcswitch/link.go"}]}
        self.labels = []
        self.entries = {"pageInfo": {"hasNextPage": False}, "nodes": [
            {"pullRequest": {"number": number, "labels": {
                "pageInfo": {"hasNextPage": False}, "nodes": []}}}
            for number in (41, 42)]}

    def api(self, endpoint, *args):
        if endpoint == "graphql":
            return {"data": {"repository": {"mergeQueue": {"entries": self.entries}}}}
        if "/labels?" in endpoint:
            return self.labels
        self.assertEqual(endpoint, f"repos/owner/repo/compare/{BASE}...{HEAD}")
        return self.comparison

    def select(self, queue=False, tier=None):
        return ci.select(QUEUE if queue else PR, "merge_group" if queue else "pull_request",
                         tier or ("merge" if queue else "pr"), "owner/repo", self.api)

    def test_pr_and_queue_share_baseline(self):
        self.assertEqual(self.select(), self.select(queue=True))
        self.assertEqual(self.select()["basic-matrix"]["include"], ci.BASIC[:1])
        self.assertFalse(self.select()["backend-units"])
        self.assertFalse(self.select()["backend-itests"])

    def test_backend_paths(self):
        cases = {
            "kvdb/sqlite/db.go": {"sqlite"},
            "kvdb/kvdb_no_sqlite.go": {"sqlite"},
            "sqldb/postgres_fixture.go": {"postgres"},
            "kvdb/etcd_test.go": {"etcd"},
            "kvdb/bolt_compact.go": {"bbolt"},
            "sqldb/migrations/000001.sql": ci.SQL,
            "kvdb/sqlbase/schema.go": ci.SQL,
            "kvdb/interface.go": ci.BACKENDS,
            "discovery/gossiper_test.go": ci.BACKENDS,
            "channeldb/migration42/migration.go": ci.BACKENDS,
            "invoices/sql_store.go": ci.BACKENDS,
            "itest/lnd_test.go": ci.BACKENDS,
            ".github/workflows/main.yml": ci.BACKENDS,
            "go.mod": ci.BACKENDS,
            "routing/go.sum": ci.BACKENDS,
            "server.go": ci.BACKENDS,
            "routing/pathfind.go": set(),
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                self.assertEqual(ci.classify([path]), expected)
                self.comparison["files"] = [{"filename": path}]
                self.assertEqual(self.select(), self.select(queue=True))

    def test_sql_backend_includes_native_variants_and_race(self):
        for backend in ci.SQL:
            result = ci.matrices({backend})
            self.assertEqual(len(result["integration-matrix"]["include"]), 3)
            self.assertEqual(len(result["unit-matrix"]["unit_type"]), 3)
            self.assertTrue(any("unit-race" in unit for unit in result["unit-matrix"]["unit_type"]))
            self.assertTrue(all("dbbackend=" + backend in leg["args"]
                                for leg in result["integration-matrix"]["include"]))

    def test_bbolt_keeps_all_default_database_itests(self):
        result = ci.matrices({"bbolt"})
        self.assertEqual(result["basic-matrix"]["include"], ci.BASIC)
        self.assertEqual(result["unit-matrix"]["unit_type"], ["unit-race"])
        self.assertEqual(result["integration-matrix"]["include"][0]["name"], "bitcoind-rpcpolling")

    def test_combined_changes_and_renames(self):
        self.comparison["files"] = [
            {"filename": "docs/removed.md", "status": "renamed",
             "previous_filename": "kvdb/etcd/db.go"},
            {"filename": "sqldb/sqlite.go"}]
        self.assertEqual(self.select(queue=True)["backends"], ["etcd", "sqlite"])
        self.assertFalse(self.select()["docs-only"])

    def test_docs_only(self):
        self.comparison["files"] = [{"filename": "docs/ci.md"}]
        self.assertTrue(self.select()["docs-only"])
        self.assertFalse(self.select(queue=True)["docs-only"])

    def test_full_ci_on_pr_and_earlier_queue_entry(self):
        self.labels = [{"name": "full-ci"}]
        self.entries["nodes"][0]["pullRequest"]["labels"]["nodes"] = self.labels
        self.assertEqual(self.select(), ci.matrices(ci.BACKENDS, True))
        self.assertEqual(self.select(queue=True), self.select())

    def test_incomplete_comparisons_expand(self):
        for files in ([], [{"filename": "routing/x.go"}] * 300,
                      [{"filename": "docs/x.md", "status": "renamed"}],
                      [{"filename": None}]):
            self.comparison["files"] = files
            self.assertTrue(self.select()["expanded"])
            self.assertFalse(self.select()["docs-only"])
        self.comparison["files"] = [{"filename": "routing/x.go"}]
        self.comparison["merge_base_commit"]["sha"] = "c" * 40
        self.assertTrue(self.select(queue=True)["expanded"])

    def test_incomplete_queue_expands(self):
        original = copy.deepcopy(self.entries)
        self.entries["pageInfo"]["hasNextPage"] = True
        self.assertTrue(self.select(queue=True)["expanded"])
        self.entries = copy.deepcopy(original)
        self.entries["nodes"][0]["pullRequest"]["labels"]["pageInfo"]["hasNextPage"] = True
        self.assertTrue(self.select(queue=True)["expanded"])
        self.entries = copy.deepcopy(original)
        self.entries["nodes"].pop()
        self.assertTrue(self.select(queue=True)["expanded"])

    def test_api_failure_expands_and_nightly_needs_no_api(self):
        def unavailable(*args):
            raise subprocess.CalledProcessError(1, "gh")
        for event, name, tier in ((PR, "pull_request", "pr"), (QUEUE, "merge_group", "merge")):
            self.assertTrue(ci.select(event, name, tier, "owner/repo", unavailable)["expanded"])
        self.assertEqual(ci.select({}, "push", "nightly", "owner/repo", unavailable),
                         ci.matrices(ci.BACKENDS, True))

    def test_label_caps_and_invalid_queue_ref_expand(self):
        self.labels = [{"name": "unrelated"}] * 100
        self.assertTrue(self.select()["expanded"])
        event = copy.deepcopy(QUEUE)
        event["merge_group"]["head_ref"] = "unknown-format"
        self.assertTrue(ci.select(event, "merge_group", "merge", "owner/repo", self.api)["expanded"])

    def test_full_matrix_retains_all_maintained_legs(self):
        result = ci.matrices(ci.BACKENDS, True)
        self.assertEqual(len(result["basic-matrix"]["include"]), 5)
        self.assertEqual(len(result["unit-matrix"]["unit_type"]), 8)
        self.assertEqual(len(result["integration-matrix"]["include"]), 8)


class WorkflowResult(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.workflow = json.loads(subprocess.check_output([
            "ruby", "-ryaml", "-rjson", "-e",
            "puts JSON.generate(YAML.respond_to?(:unsafe_load_file) ? "
            "YAML.unsafe_load_file(ARGV[0]) : YAML.load_file(ARGV[0]))",
            str(ROOT / ".github/workflows/main.yml")], text=True))
        cls.job = cls.workflow["jobs"]["ci-result"]
        cls.script = next(step["run"] for step in cls.job["steps"] if "run" in step)

    def result(self, tier="pr", selection=None, override=None, draft=False):
        selection = selection or ci.matrices(set())
        required = {"ci-gate", "static-checks", "lint", "cross-compile", "unit-test",
                    "basic-integration-test", "dep-pin"}
        if tier == "nightly":
            required.update(("windows-integration-test", "macos-integration-test"))
        else:
            required.add("release-notes-consistency")
        if tier == "pr":
            required.update(("check-commits", "milestone-check"))
        for output, job in (("expanded", "cross-compile-arm"),
                            ("backend-units", "unit-test-merge"),
                            ("backend-itests", "integration-test")):
            if selection[output]:
                required.add(job)
        results = {job: {"result": "success" if job in required else "skipped"}
                   for job in self.job["needs"]}
        if override:
            for job, state in override.items():
                results[job]["result"] = state
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "gh").write_text("#!/bin/sh\nexit 1\n")
            Path(tmp, "gh").chmod(0o755)
            env = dict(os.environ, PATH=tmp + ":" + os.environ["PATH"],
                       NEEDS=json.dumps(results), TIER=tier,
                       EXPANDED=str(selection["expanded"]).lower(),
                       BACKEND_UNITS=str(selection["backend-units"]).lower(),
                       BACKEND_ITESTS=str(selection["backend-itests"]).lower(),
                       DOCS_ONLY=str(selection["docs-only"]).lower(),
                       EVENT_NAME="pull_request" if tier == "pr" else "merge_group",
                       DRAFT=str(draft).lower(), GITHUB_STEP_SUMMARY=tmp + "/summary",
                       GITHUB_REPOSITORY="owner/repo", GITHUB_RUN_ID="1")
            return subprocess.run(["bash", "-eo", "pipefail", "-c", self.script],
                                  env=env, capture_output=True, text=True).returncode

    def test_baseline_and_selected_matrices_pass(self):
        for tier in ("pr", "merge"):
            for backends in (set(), {"etcd"}, {"sqlite"}, {"postgres"}, {"bbolt"}, ci.BACKENDS):
                self.assertEqual(self.result(tier, ci.matrices(backends)), 0)
        self.assertEqual(self.result("nightly", ci.matrices(ci.BACKENDS, True)), 0)

    def test_selected_jobs_cannot_skip_fail_or_cancel(self):
        for tier in ("pr", "merge", "nightly"):
            for job in ("ci-gate", "basic-integration-test", "unit-test-merge", "integration-test"):
                for state in ("skipped", "failure", "cancelled"):
                    self.assertNotEqual(self.result(tier, ci.matrices(ci.BACKENDS, True),
                                                   {job: state}), 0)

    def test_advisory_jobs_are_not_required(self):
        self.assertNotIn("backwards-compatibility-test", self.job["needs"])
        self.assertNotIn("finish", self.job["needs"])

    def test_held_fails_and_draft_exception_is_preserved(self):
        self.assertNotEqual(self.result("held"), 0)
        self.assertEqual(self.result(override={"cross-compile": "skipped"}, draft=True), 0)
        self.assertNotEqual(self.result(override={"cross-compile": "skipped"}), 0)

    def test_docs_only_exception(self):
        skips = {job: "skipped" for job in ("static-checks", "lint", "cross-compile",
                                           "unit-test", "basic-integration-test", "dep-pin")}
        self.assertEqual(self.result(selection=ci.matrices(set(), docs_only=True), override=skips), 0)


if __name__ == "__main__":
    unittest.main()
