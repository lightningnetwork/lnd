# WalletKit list RPCs and wallet startup benchmarks

This guide describes how to run the WalletKit list RPC microbenchmarks
(`BenchmarkListAddressesRPC` and `BenchmarkListUnspentRPC` in
`lnrpc/walletrpc`) and the regtest wallet startup benchmark
(`wallet_startup_benchmark` in `itest`).

## Overview

The WalletKit benchmarks send empty `ListAddresses` and `ListUnspent` requests
through a generated `WalletKitClient` to an in-process loopback gRPC server,
measuring wallet reads, response construction, and gRPC serialization together.
Each benchmark warms the wallet store first and verifies that the last timed
reply matches the warm reply in row count, total satoshis, and sorted SHA-256
digest.

| Engine | Legacy wallet | Candidate wallet |
| --- | --- | --- |
| bbolt | Legacy KVDB | Maintained KVDB |
| SQLite | Legacy SQLite KVDB adapter | Native SQLite |
| PostgreSQL | Legacy PostgreSQL KVDB adapter | Native PostgreSQL |

## Upstream fixture and runner docs

Fixture generation, dataset schemas, schema-key calculation, and containerized
PostgreSQL setup are documented in `btcsuite/btcwallet` `master`:

* [Benchmark overview](https://github.com/btcsuite/btcwallet/blob/master/docs/developer/benchmark/README.md)
* [Dataset definitions](https://github.com/btcsuite/btcwallet/blob/master/docs/developer/benchmark/datasets.md)
* [Reproducibility notes](https://github.com/btcsuite/btcwallet/blob/master/docs/developer/benchmark/reproducibility.md)
* [Methodology](https://github.com/btcsuite/btcwallet/blob/master/docs/developer/benchmark/methodology.md)
* [Fixture runner (`scripts/benchmark.sh`)](https://github.com/btcsuite/btcwallet/blob/master/scripts/benchmark.sh)

Use `btcwallet`'s `scripts/benchmark.sh` to prepare saved fixtures, and run the
WalletKit RPC benchmarks directly with `go test` as shown below.

## WalletKit list RPC benchmarks

### Environment variables and build tags

* `BTCWALLET_BENCH_FIXTURE_DIR`: runner-selected backend snapshot root
  (benchmarks skip if unset). On this candidate branch, `btcwallet`'s
  `scripts/benchmark.sh` stores KVDB read snapshots under
  `<volume-root>/lnd-wallet/v2` (`kvdb/<case>.db`) and native SQLite read
  snapshots under `<volume-root>/lnd-wallet/v1/<schema-hash>`
  (`sqlite/<case>.db`); native PostgreSQL reads `BTCWALLET_BENCH_POSTGRES_DSN`
  and requires a non-empty `BTCWALLET_BENCH_FIXTURE_DIR` so the benchmark suite
  does not skip. In a separate legacy baseline checkout, the legacy opener
  always seeds `kvdb`, `sqlite`, and `postgres` from `kvdb/<case>.db`, so point
  `BTCWALLET_BENCH_FIXTURE_DIR` at `<volume-root>/lnd-wallet/v2` for all
  legacy backends.
* `BTCWALLET_BENCH_POSTGRES_DSN`: PostgreSQL connection string for a prepared
  database (required for `postgres` sub-benchmarks).
* `-tags=walletrpc`: enables the RPC benchmark suite for maintained KVDB and
  native SQLite/PostgreSQL wallets on this candidate branch.
* `-tags='walletrpc kvdb_sqlite kvdb_postgres'`: used only in a separate legacy
  `lnd` baseline checkout (such as `6cd23b1728704dad5d400efbd13bb6ad5f1420d7`)
  after copying `lnrpc/walletrpc/listaddresses_bench_test.go` and
  `lnrpc/walletrpc/testdata/listaddresses_legacy_wallet_test.go` into that
  baseline checkout's `lnrpc/walletrpc/` directory. Keep
  `listaddresses_legacy_wallet_test.go` out of the candidate `lnrpc/walletrpc/`
  directory so `openListAddressesWallet` is defined once per checkout.

### Running the RPC benchmarks

Sweep all KVDB leaves on this candidate branch using the `lnd-wallet/v2`
snapshot root:

```bash
KVDB_FIXTURE_ROOT="/path/to/fixtures/lnd-wallet/v2"
BTCWALLET_BENCH_FIXTURE_DIR="$KVDB_FIXTURE_ROOT" \
go test -tags=walletrpc -run=^$ \
    -bench='^BenchmarkList(Addresses|Unspent)RPC$/^.*$/^kvdb$' \
    -benchtime=3s -count=1 ./lnrpc/walletrpc
```

Sweep all native SQLite leaves using the `lnd-wallet/v1` snapshot root
(replace `SCHEMA_HASH` with the schema hash computed per `btcwallet`'s
dataset definitions):

```bash
SQL_FIXTURE_ROOT="/path/to/fixtures/lnd-wallet/v1/SCHEMA_HASH"
BTCWALLET_BENCH_FIXTURE_DIR="$SQL_FIXTURE_ROOT" \
go test -tags=walletrpc -run=^$ \
    -bench='^BenchmarkList(Addresses|Unspent)RPC$/^.*$/^sqlite$' \
    -benchtime=3s -count=1 ./lnrpc/walletrpc
```

Each PostgreSQL workload leaf (`small-node`, `medium-node`, and `large-node`)
asserts a distinct row count (203, 2,030, and 20,300 addresses respectively), so
on this candidate branch run one `postgres` leaf per invocation against a
matching restored native snapshot:

```bash
SQL_FIXTURE_ROOT="/path/to/fixtures/lnd-wallet/v1/SCHEMA_HASH"
BTCWALLET_BENCH_FIXTURE_DIR="$SQL_FIXTURE_ROOT" \
BTCWALLET_BENCH_POSTGRES_DSN='postgres://postgres:postgres@127.0.0.1:5432/small_node?sslmode=disable' \
go test -tags=walletrpc -run=^$ \
    -bench='^BenchmarkListAddressesRPC$/^small-node$/^postgres$' \
    -benchtime=3s -count=1 ./lnrpc/walletrpc
```

In a separate legacy baseline checkout configured as above, pass
`-tags='walletrpc kvdb_sqlite kvdb_postgres'` and point
`BTCWALLET_BENCH_FIXTURE_DIR` at the KVDB snapshot root (`lnd-wallet/v2`) for
all backends (`kvdb`, `sqlite`, and `postgres`), because the legacy opener
always copies `kvdb/<case>.db` before opening or seeding SQL adapters:

```bash
KVDB_FIXTURE_ROOT="/path/to/fixtures/lnd-wallet/v2"
BTCWALLET_BENCH_FIXTURE_DIR="$KVDB_FIXTURE_ROOT" \
go test -tags='walletrpc kvdb_sqlite kvdb_postgres' -run=^$ \
    -bench='^BenchmarkList(Addresses|Unspent)RPC$/^.*$/^(kvdb|sqlite)$' \
    -benchtime=3s -count=1 ./lnrpc/walletrpc
```

For legacy PostgreSQL in that separate baseline checkout, run one workload
leaf per invocation against a fresh empty PostgreSQL database:

```bash
KVDB_FIXTURE_ROOT="/path/to/fixtures/lnd-wallet/v2"
BTCWALLET_BENCH_FIXTURE_DIR="$KVDB_FIXTURE_ROOT" \
BTCWALLET_BENCH_POSTGRES_DSN='postgres://postgres:postgres@127.0.0.1:5432/small_node?sslmode=disable' \
go test -tags='walletrpc kvdb_sqlite kvdb_postgres' -run=^$ \
    -bench='^BenchmarkListAddressesRPC$/^small-node$/^postgres$' \
    -benchtime=3s -count=1 ./lnrpc/walletrpc
```

## Wallet startup benchmark

`wallet_startup_benchmark` measures wall-clock time from process launch through
wallet unlock until `GetInfo` first observes the regtest chain tip. Wallet
creation, chain seeding, and teardown run outside the timed section, and each
sample logs `start_to_synced_ns`.

Build the integration test binary with the `walletstartupbench` tag and run the
benchmark against a local `btcd` or `bitcoind` regtest backend:

```bash
make build-itest backend=bitcoind \
    tags='walletstartupbench kvdb_sqlite kvdb_postgres'

cd itest
./itest.test -test.count=1 -test.v -logoutput \
    -test.run='^TestLightningNetworkDaemon$/^tranche.*/^[0-9]+-of-[0-9]+$/^bitcoind$/^wallet_startup_benchmark$' \
    -lndexec="$PWD/lnd-itest" -btcdexec="$PWD/btcd-itest" \
    -dbbackend=sqlite
```

Use `-dbbackend` (`bbolt`, `sqlite`, or `postgres`) to select the target storage
backend. Native SQL wallet storage defaults to `true` on `sqlite` and
`postgres`; pass `-nativesqlwallet=false` to measure legacy KVDB wallet storage
on SQL backends.

## Verification

Before comparing latency or allocation numbers, verify that all compared runs
report matching `rows`, `balance_sat` / `amount_sat`, and `sha256` digest log
lines for the RPC benchmarks, and matching tip heights for startup samples.
Evaluate `start_to_synced_ns` startup measurements separately from saved-fixture
RPC benchmarks.
