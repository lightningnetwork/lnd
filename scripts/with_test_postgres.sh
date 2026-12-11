#!/usr/bin/env bash
set -euo pipefail

# Run a command with a single shared tmpfs-backed Postgres 11 container
# exported via LND_TEST_POSTGRES_DSN so sqldb tests across packages reuse one
# server and one migrated template database instead of starting a container
# per test.

if [ "$#" -eq 0 ]; then
    echo "usage: $0 <command> [args...]" >&2
    exit 2
fi

# Preserve caller-provided Postgres servers and fall back transparently when
# Docker is unavailable.
if [ -n "${LND_TEST_POSTGRES_DSN:-}" ] || \
    ! command -v docker >/dev/null 2>&1 || \
    ! docker info >/dev/null 2>&1; then
    exec "$@"
fi

cid=""
cleanup() {
    if [ -n "$cid" ]; then
        docker rm -f "$cid" >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Start one ephemeral Postgres 11 instance on tmpfs with non-durable settings
# matching sqldb.NewTestPgFixture.
cid="$(docker run -d --rm \
    --tmpfs /var/lib/postgresql/data:rw,noexec,nosuid,size=4g \
    -e POSTGRES_USER=test \
    -e POSTGRES_PASSWORD=test \
    -e POSTGRES_DB=postgres \
    -p 127.0.0.1::5432 \
    postgres:11 \
    postgres \
    -c log_destination=stderr \
    -c max_connections=5000 \
    -c fsync=off \
    -c synchronous_commit=off \
    -c full_page_writes=off \
    -c wal_level=minimal \
    -c max_wal_senders=0)"

# Wait until Postgres accepts connections before running the wrapped command.
ready=0
for _ in $(seq 1 120); do
    if docker exec "$cid" pg_isready -U test -d postgres >/dev/null 2>&1; then
        ready=1
        break
    fi
    sleep 0.25
done
if [ "$ready" -ne 1 ]; then
    echo "shared postgres container failed to become ready" >&2
    exit 1
fi

port="$(docker port "$cid" 5432/tcp | head -n1 | awk -F: '{print $NF}')"
if [ -z "$port" ]; then
    echo "failed to determine published postgres port" >&2
    exit 1
fi

export LND_TEST_POSTGRES_DSN="postgres://test:test@127.0.0.1:${port}/postgres?sslmode=disable"

# Run without exec so the EXIT trap removes the container when the command
# finishes.
status=0
"$@" || status=$?
exit "$status"
