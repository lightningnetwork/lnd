# CI Runs

lnd's CI runs in four tiers. A pull request gets a small, fast job set, the
merge queue runs the full merge-blocking set, and a nightly run on master runs
everything, including the platform itests. New pull requests start out held
and run nothing until a maintainer releases them. This document maps which
jobs run in which tier, how a run turns into the single required check
`CI result`, and which caches the jobs share.

For local test commands, see the [development guidelines](development_guidelines.md).
For commit and release-note conventions, see the [contribution
guidelines](code_contribution_guidelines.md) and [release-note
instructions](release-notes/README.md).

## Quick reference

| I want to... | Do this |
| --- | --- |
| Run CI on a new PR | A maintainer removes the `ci-hold` label. |
| Run the merge-queue job set on a PR before queueing it | Add the `full-ci` label. |
| Skip the itests (they auto-pass) | Add the `no-itest` label. |
| Skip the release-note fragment requirement | Add the `no-changelog` label. |
| Re-run CI after changing a label | Push a commit, or let `ci-hold.yml` re-run it (see [Releasing a held PR](#releasing-a-held-pr)). |
| See why the merge queue rejected a PR | Open the `CI result` job of the queue run; it names each failed or unexpectedly skipped job. |
| Run the nightly job set now | `gh workflow run nightly.yml -R lightningnetwork/lnd --ref master` |
| Find out why nightly is red | Read the open issue labeled `nightly-failure`. |

## Tiers

The `CI gate` job (`ci-gate` in `.github/workflows/main.yml`) selects the tier
at the start of every run, and every other job reads its `tier` output. Labels
are read from the API when the gate job runs, not from the event payload, so
a re-run sees the labels as they are at that moment.

```mermaid
flowchart TD
    Start(["main.yml run starts"]) --> Ev{"Event?"}
    Ev -->|"workflow_call from nightly.yml"| Nightly["nightly"]
    Ev -->|merge_group| Merge["merge"]
    Ev -->|pull_request| Hold{"ci-hold label<br/>present?"}
    Ev -->|"anything else"| Err["gate fails:<br/>Unsupported event"]
    Hold -->|yes| Held["held"]
    Hold -->|no| New{"action == opened,<br/>run attempt 1,<br/>actor not github-actions bot,<br/>label never removed?"}
    New -->|yes| Held
    New -->|no| Full{"full-ci label?"}
    Full -->|yes| Merge
    Full -->|no| PR["pr"]
```

The `opened` branch exists because `ci-hold.yml` adds the label in parallel
with the first CI run, so the label may not be visible yet. Backport PRs,
opened by `github-actions[bot]`, are never held. If the issue events can't be
read, the run stays held.

| Tier | Selected for | Purpose | Runners |
| --- | --- | --- | --- |
| `held` | New PRs, and PRs with `ci-hold` | Use no runners until a maintainer looks at the PR. `CI result` fails. | 2 |
| `pr` | PR pushes, reopen, draft and ready toggles | Fast checks: static checks, lint, commits, cross-compilation, fast unit tests, release notes. | 13 (11 as draft, 6 docs-only; 1 fewer on external PRs) |
| `merge` | Merge-queue entries, and PRs with `full-ci` | The gate for landing: adds the full unit matrix, Linux itests, ARM build, backwards compatibility. | 32 (31 on a member PR, 30 on an external PR) |
| `nightly` | 03:00 UTC daily and manual dispatch, on master | Everything: adds the remaining DB itest variants, Windows and macOS itests, coverage. | 36 (37 scheduled, including `Report nightly result`) |

Runner counts are jobs per run, including `CI gate` and `CI result` (plus
`Report nightly result` in `nightly.yml` on scheduled runs). External PRs skip
`Cache Cleanup`. There is no push-to-master run, so nightly is the only run of
the jobs that the merge queue doesn't run.

## A pull request from open to merge

A PR moves through the tiers as labels change and as it enters the queue. The
diagram shows the states and the event behind each transition.

```mermaid
stateDiagram-v2
    [*] --> Held: PR opened, ci-hold.yml adds ci-hold
    Held --> Held: push (new run, still held)
    Held --> PRTier: maintainer removes ci-hold,<br/>ci-hold.yml re-runs CI
    PRTier --> PRTier: push, reopen, draft toggle
    PRTier --> FullCI: full-ci added,<br/>ci-hold.yml re-runs CI
    FullCI --> FullCI: push
    PRTier --> Queued: CI result passes,<br/>added to merge queue
    FullCI --> Queued: CI result passes,<br/>added to merge queue
    Queued --> PRTier: merge-group CI result fails,<br/>PR removed from queue
    Queued --> Merged: merge-group CI result passes
    Merged --> [*]
```

`CI result` is the only required status check, and it fails in the held tier,
so a held PR can't enter the merge queue. The merge queue always tests the
merge-group commit (the PR on top of master and the PRs ahead of it), so a
`full-ci` pass on the PR doesn't replace the queue run.

## What runs where

Each row is one job in `main.yml`; matrix jobs list their legs. Split jobs
share a display name where indicated. Queue-only race shards have distinct
check names.

| Check name (job) | held | pr | merge | nightly |
| --- | :-: | :-: | :-: | :-: |
| `CI gate` (`ci-gate`) | ✅ | ✅ | ✅ | ✅ |
| `Static Checks` (`static-checks`) | | ✅ | ✅ | ✅ |
| `Lint code` (`lint`) | | ✅ | ✅ | ✅ |
| `Check commits` (`check-commits`) | | ✅ | PR only | |
| `Check pinned dependencies` (`dep-pin`) | | ✅ | ✅ | ✅ |
| `Check release notes updated` (`milestone-check`) | | ✅ | PR only | |
| `Check release notes consistency` (`release-notes-consistency`) | | ✅ | ✅ | |
| `Cross compilation` i386, amd64 (`cross-compile`) | | ✅ not on drafts | ✅ | ✅ |
| `Cross compilation` arm (`cross-compile-arm`) | | | ✅ | ✅ |
| `Run unit tests` unit-cover, unit-module (`unit-test`) | | ✅ | ✅ | ✅ |
| `Run unit tests` DB tags, 5 legs (`unit-test-merge`) | | | ✅ | ✅ |
| `Run unit race tests`, 3 variants (`unit-race-merge`) | | | ✅ 2 shards per variant in the queue | ✅ |
| `Run basic itests`, 5 backends (`basic-integration-test`) | | | ✅ | ✅ |
| `Run itests` etcd, sqlite, postgres (`integration-test`) | | | ✅ | ✅ |
| `Run itests` rpcpolling, native SQL, 5 legs (`integration-test-nightly`) | | | | ✅ |
| `Run windows itest`, `Run macOS itest` | | | | ✅ |
| `Backwards compatibility test` | | | ✅ | ✅ |
| `Send coverage report` (`finish`) | | | | ✅ |
| `Cache Cleanup` (`auto-cleanup-cache`) | | PRs by members | ✅ (member PRs and merge queue) | ✅ |
| `CI result` (`ci-result`) | ✅ fails | ✅ | ✅ | ✅ |

"PR only" in the merge column means the job runs when `full-ci` selects the
merge tier on a PR, but not in the merge queue. Two PR modifiers shrink the
set further:

- **Documentation-only PRs** (every changed file is under `docs/` or ends in
  `.md`, checked under both names of a renamed file) skip static checks,
  lint, cross-compilation, unit tests, basic itests, and the dependency pins.
  Commit and release-note checks still run. An incomplete file listing counts
  as a code change.
- **Draft PRs** skip cross-compilation. Marking a PR ready, or converting it
  back to a draft, starts a replacement run.

Unit-test and itest jobs on PRs rebase the PR onto its current base with
`.github/actions/rebase` before testing, and a conflict fails the job. Static
checks, lint, and cross-compilation test the checkout as is. A failed itest
job uploads its zipped logs for 5 days. Backwards-compatibility logs are kept
for 7 days.

## Quarantined tests

The [quarantine list](../.github/ci-quarantine.txt) records cases temporarily
excluded from PR, merge-queue, and nightly CI. Each entry names the unit package, integration matrix leg, or standalone job, followed by the
test, suite, and tracking issue.

For unit tests, use the exact name printed by `go test -v`, including the
backend segment when applicable. Go applies the skip filter across packages,
so the test path must uniquely identify the case. For integration tests, use
the case name and the affected matrix leg. A standalone job entry skips its
test command and setup steps.

Local runs still include quarantined cases. Remove an entry once the fix
restores reliable coverage.

## Releasing a held PR

Label changes don't start `main.yml` runs: `on: pull_request` can't filter by
label name, so every unrelated label change would start a run and cancel the
one in progress. Instead, `ci-hold.yml` runs on `pull_request_target` and
re-runs the PR's existing CI run when `ci-hold` is removed, or when `full-ci`
is added to a PR that isn't held. The re-run keeps the PR's check
association, and its `CI gate` reads the new labels.

```mermaid
flowchart TD
    Ev(["ci-hold removed, or full-ci added"]) --> State{"PR open?"}
    State -->|no| Done1["exit: nothing to do"]
    State -->|yes| Again{"ci-hold present<br/>again?"}
    Again -->|yes| Done2["exit: held again"]
    Again -->|no| Find["find latest main.yml run<br/>for the current head SHA"]
    Find -->|none| Done3["exit: next push runs CI"]
    Find --> Appr{"awaiting approval<br/>(first-time contributor)?"}
    Appr -->|yes| Done4["exit: approving the run<br/>starts it with current labels"]
    Appr -->|no| Status{"run completed?"}
    Status -->|yes| Rerun["POST .../runs/{id}/rerun"]
    Status -->|no| Gate{"CI gate job<br/>started?"}
    Gate -->|no| Done5["exit: gate will read<br/>the new labels"]
    Gate -->|yes| Cancel["cancel run, wait<br/>up to 300s"]
    Cancel -->|finished| Rerun
    Cancel -->|timeout| Fail["job fails:<br/>re-run manually"]
```

Only the run for the current head SHA matters, because every push starts a
new run that reads the labels itself. `ci-hold.yml` never checks out or runs
PR code. Its label changes are made with `GITHUB_TOKEN`, which doesn't trigger
workflows, so it never triggers itself.

## How a run becomes a result

`CI result` waits for every gating job and compares each result with the job
list of the selected tier. A job passes if it succeeded, or if it was skipped
and isn't expected in this tier. A failed, cancelled, or unexpectedly skipped
job fails the check. A skipped required check counts as passing on GitHub, so
this comparison is what stops a skipped job from letting an untested change
merge.

```mermaid
flowchart TD
    Start(["all gating jobs finished"]) --> H{"tier == held?"}
    H -->|yes| F1["fail: CI is held,<br/>remove the ci-hold label"]
    H -->|no| L["must_succeed = job list of tier<br/>(PR runs add check-commits, milestone-check)"]
    L --> S["may_skip = docs_only_jobs if docs-only,<br/>cross-compile if draft"]
    S --> Each{"for each job in needs"}
    Each -->|success| OK["ok"]
    Each -->|"skipped, not in must_succeed<br/>or in may_skip"| OK
    Each -->|"failure, cancelled,<br/>or unexpected skip"| F2["fail: names the job"]
```

Two rules follow from this design:

1. **A new gating job needs two entries in `ci-result`:** an entry in its
   `needs` list and membership in each tier list it belongs to. A job missing
   from `needs` isn't checked at all.
2. **Cancellation differs by event.** A PR run that a new push cancels doesn't
   run `CI result`, so it can't hold the concurrency group while waiting for
   a runner. Merge-queue and nightly runs report `CI result` even when they
   are cancelled, so a cancelled queue run counts as a failure.

Pushes cancel the earlier run for the same PR. Nightly runs queue behind each
other. `cancel-pr-ci.yml` cancels a PR's unfinished runs when the PR is closed,
except a run created after an immediate reopen.

## Merge queue capacity

Each live merge group has its own temporary branch and CI run. The CI gate
and gating jobs check for the exact queue ref before doing work.
`cancel-obsolete-merge-group-ci.yml` also reconciles active runs on branch
deletion and every ten minutes so it can stop work already in progress.
Both checks require a successful API response confirming the ref is gone.

A gating step failure requests cancellation of the remaining jobs in that
merge group. Itest jobs upload their failure logs before requesting
cancellation. The required `CI result` still reports failures and
cancellations. Use its links to find the job that triggered cancellation.

Route routine changes to `master` through the merge queue. Direct changes to
the base can invalidate work already in flight. When tuning the queue's
**Build concurrency**, compare the time live groups wait for runners with the
time jobs spend running. Compare the longest race shard and total unit-test
runner-minutes before changing the shard count.

## Nightly

`nightly.yml` calls `main.yml` with `tier: nightly`, then reports the result
of scheduled runs in a tracking issue. GitHub only notifies the user who last
changed a workflow's schedule about scheduled failures, so the issue is where
nightly failures are visible.

```mermaid
flowchart LR
    Cron(["schedule 03:00 UTC"]) --> CI["ci: main.yml<br/>tier nightly"]
    Disp(["workflow_dispatch"]) --> CI
    CI --> Rep{"report job<br/>(schedule only)"}
    Rep -->|"success, issue open"| Close["close issue<br/>with comment"]
    Rep -->|"success, no issue"| Noop["nothing"]
    Rep -->|"failure, issue open"| Comment["comment with<br/>failed jobs"]
    Rep -->|"failure, no issue"| Open["create nightly-failure label<br/>and open issue"]
```

Manually dispatched runs never touch the issue. Forks don't run the schedule,
but can dispatch the workflow.

## Setup and caches

Most build jobs check free root disk space (pruning unused runner toolsets only
when available space is below 30 GB), install Go 1.27.5 through
`.github/actions/setup-go`, and set `GOTMPDIR` to a directory under
`$RUNNER_TEMP`, because `/tmp` on the `ubuntu-26.04` image is a small tmpfs.
Nothing on a runner survives the job; reuse comes from Actions caches.

```mermaid
flowchart LR
    subgraph Writers
        NightlyLint["nightly lint job"]
        AnyLinter["any lint job on tools/ miss"]
        NightlyGo["one nightly job per build prefix"]
        AnyMod["any job on a go.sum miss"]
        NightlyPg["nightly unit-module job"]
    end
    subgraph Caches["Actions cache"]
        Bin["native custom-gcl binary<br/>(tools/custom-gcl)"]
        Ana["lint-analysis-* snapshot<br/>(~/.cache/golangci-lint)"]
        Mod["shared Go module cache<br/>(~/go/pkg/mod)"]
        Build["Go build cache snapshots<br/>(per OS and job-family prefix)"]
        Pg["embedded Postgres archive<br/>(~/.embedded-postgres-go)"]
    end
    subgraph Readers
        Lint["every lint job"]
        Jobs["every Go job"]
        PgJobs["kvdb_postgres and unit-module legs"]
    end
    AnyLinter -->|"actions/cache save"| Bin
    NightlyLint -->|"actions/cache/save"| Ana
    AnyMod -->|"actions/cache save"| Mod
    NightlyGo -->|"actions/cache save"| Build
    NightlyPg -->|"actions/cache save"| Pg
    Bin --> Lint
    Ana -->|"actions/cache/restore"| Lint
    Mod --> Jobs
    Build -->|"actions/cache/restore"| Jobs
    Pg -->|"actions/cache/restore"| PgJobs
```

A cache entry saved by a PR run is only readable by that PR and by master, so
the linter analysis cache and Go build-cache snapshots are written only by
nightly runs on master, which every PR can read. That also keeps PR runs from
filling the repository's shared 10 GB cache space.

| Cache | Key | Notes |
| --- | --- | --- |
| Go module cache | OS, Go version, `go.sum` hash | Shared across all Go jobs on the same OS regardless of job prefix (`~/go/pkg/mod`). |
| Go build cache | OS, Go version, job-family prefix (`unit-test`, `integration-test`, `static-checks`, `cross-compile-{i386,amd64,arm}`), `go.sum` hash, run id | Saved by one nightly writer per OS and prefix; all other jobs restore the newest matching snapshot without uploading. Lint and commit checks restore the `unit-test` prefix. |
| Native custom linter | OS, Go version, hash of `tools/` module, config, and custom linters | Caches `tools/custom-gcl` so CI lint runs natively against the host `GOROOT` and restored `GOCACHE`. |
| Embedded Postgres archive | OS, architecture, Postgres version | The archive the kvdb Postgres fixtures start (`~/.embedded-postgres-go`). Saved by the nightly `unit-module` job; every unit-test job restores it, and `scripts/fetch-embedded-postgres.sh` downloads it with retries on a miss. |
| Linter analysis | OS, Go version, hash of the lint config, tools module and custom linters, run id | Saved after both lint steps, even if lint failed; not on cancellation. |

`Cache Cleanup` deletes cache entries unused for 48 hours (preserving 24-hour
nightly snapshots across OSes), and its failure doesn't block CI. Unit tests
also overlay the public `lightninglabs/lnd-fuzz` seed corpus without replacing
existing seeds.

## Troubleshooting

| Symptom | Cause | Action |
| --- | --- | --- |
| `CI result` fails with "CI is held" | The PR has `ci-hold`, or it's the first run of a new PR. | A maintainer removes `ci-hold`. |
| Removing `ci-hold` started nothing | The run awaits approval, or no run exists for the head commit. | Approve the run, or push a commit. Check the `CI hold / Run held CI` job log. |
| `CI result` names a skipped job | A job that the tier expects was skipped. | Look at that job's `if` condition, and at the tier lists in `ci-result`. |
| Check is "Expected, waiting for status" | The PR's last run predates a workflow change. | Push a commit; a re-run reuses the old workflow. |
| `Check commits` fails with "disk quota exceeded" | Go wrote its build directory to the `/tmp` tmpfs. | Confirm the job uses `.github/actions/setup-go`, which sets `GOTMPDIR`. |
| The merge queue removed a PR that passed on the PR | The merge queue runs the larger `merge` tier on the merge-group commit. | Open the queue run's `CI result`; add `full-ci` to reproduce on the PR. |
| An issue labeled `nightly-failure` is open | The last scheduled nightly failed. | Follow the job links in the issue; the next passing nightly closes it. |

## Other workflows

| Workflow | When it runs | Purpose |
| --- | --- | --- |
| `ci-hold.yml` | PR opened, labeled, or unlabeled (`pull_request_target`) | Adds `ci-hold` to new PRs and re-runs CI when it's removed. |
| `cancel-pr-ci.yml` | PR closed (`pull_request_target`) | Cancels the PR's unfinished CI runs. |
| `cancel-obsolete-merge-group-ci.yml` | Queue branch deletion, every ten minutes, or dispatch | Cancels active merge-group runs for deleted refs. |
| `govulncheck.yml` | Relevant Go and dependency changes, merge queue, master, Mondays at 09:00 UTC, or dispatch | Builds release binaries and scans them. Findings are advisory while the existing baseline is remediated; scan errors fail the job. |
| `release.yaml` | Push changing `build/version.go` on `v0.*-branch`, or manual dispatch | Checks release notes and builds a draft release with reproducible binaries. |
| `verify-release.yaml` | Published release or dispatch | Verifies signatures and release binaries. |
| `docker.yml` | `v*` tag push or daily at midnight UTC | Builds and pushes multi-architecture images, and checks signing-key expiry without gating the image build. |
| `backport.yml` | Merged PR with `backport-v*` labels | Opens backport PRs. See the [backport guide](backport-workflow.md). |
| `stats.yml` | PR opened | Publishes PR statistics. |
| `claude.yml`, `claude-dedupe-issues.yml`, `gateway.yml` | Matching issue or comment events | Handles repository assistant and gateway requests. These aren't code-validation gates. |

Release mechanics are covered in the [release guide](release.md) and the
[release-branch guide](release_branch_management.md).
