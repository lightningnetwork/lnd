#!/usr/bin/env bash

# Downloads the Postgres archive that the kvdb test fixtures start through
# github.com/fergusstrange/embedded-postgres, and places it where that library
# looks for a cached copy. The library otherwise downloads the archive from
# Maven Central the first time a test binary starts Postgres, makes a single
# attempt, and reports any response other than 200 as "no version found
# matching <version>", which fails every Postgres test in the package.
#
# The version must match the library's default (V15 in its config.go). If the
# two drift apart the library ignores this copy and downloads its own.

set -euo pipefail

VERSION=${1:-15.3.0}
CACHE_DIR=${EMBEDDED_POSTGRES_CACHE_DIR:-$HOME/.embedded-postgres-go}
MAVEN_HOST=https://repo1.maven.org/maven2

case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *)
        echo "Unsupported operating system: $(uname -s)" >&2
        exit 1
        ;;
esac

case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64v8 ;;
    *)
        echo "Unsupported architecture: $(uname -m)" >&2
        exit 1
        ;;
esac

name="embedded-postgres-binaries-$os-$arch"
target="$CACHE_DIR/$name-$VERSION.txz"

if [[ -s "$target" ]]; then
    echo "Embedded Postgres $VERSION is already cached at $target"
    exit 0
fi

url="$MAVEN_HOST/io/zonky/test/postgres/$name/$VERSION/$name-$VERSION.jar"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch() {
    curl --fail --silent --show-error --location \
        --retry 5 --retry-delay 5 --retry-all-errors \
        --output "$2" "$1"
}

fetch "$url" "$tmp/postgres.jar"
fetch "$url.sha256" "$tmp/postgres.jar.sha256"

want=$(tr -d '[:space:]' < "$tmp/postgres.jar.sha256")
if command -v sha256sum > /dev/null; then
    got=$(sha256sum "$tmp/postgres.jar" | cut -d' ' -f1)
else
    got=$(shasum -a 256 "$tmp/postgres.jar" | cut -d' ' -f1)
fi

if [[ "$want" != "$got" ]]; then
    echo "Checksum mismatch for $url: want $want, got $got" >&2
    exit 1
fi

# The jar holds a single .txz archive, which is the file the library caches.
unzip -p "$tmp/postgres.jar" '*.txz' > "$tmp/postgres.txz"
if [[ ! -s "$tmp/postgres.txz" ]]; then
    echo "No .txz archive found in $url" >&2
    exit 1
fi

mkdir -p "$CACHE_DIR"
mv "$tmp/postgres.txz" "$target"

echo "Cached embedded Postgres $VERSION at $target"
