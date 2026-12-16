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

# Hosts that serve the Maven Central repository, tried in order. The second is
# Google's mirror of it, which does not throttle the shared addresses of hosted
# runners the way Maven Central itself does.
MAVEN_HOSTS=${MAVEN_HOSTS:-"https://repo1.maven.org/maven2 https://maven-central.storage-download.googleapis.com/maven2"}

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

# Pinned sha256 of every os/arch jar this script may fetch. A host that
# serves a bad file can also serve a matching .sha256 next to it, so the
# expected hash must come from here instead of the download. macOS ships
# bash 3.2, which has no associative arrays, hence the case list. After a
# version bump, download the new jars from both MAVEN_HOSTS, confirm the
# two hashes agree with sha256sum, and extend the list below.
pinned_sha256() {
    case "$VERSION/$os/$arch" in
    15.3.0/linux/amd64)
        echo "ecf023809071c1f5b3538445bec0a190a9068ee1e76f2fc12cb5ed3dff032ca2"
        ;;
    15.3.0/linux/arm64v8)
        echo "deed2c47435d0350569b9178b2a3bf858c162cc4ecb4f3d810e3b6e1f95395a7"
        ;;
    15.3.0/darwin/amd64)
        echo "88059150f277ee5003c8ec65548e776d6ed009773ec842895b224c5c4fd14d30"
        ;;
    15.3.0/darwin/arm64v8)
        echo "baa20fdc74f6d142a977aef22976256967c7c9e5df65bd1ea470f23c51677fc0"
        ;;
    *)
        echo "No pinned hash for $VERSION on $os/$arch." >&2
        echo "Extend pinned_sha256 before fetching." >&2
        return 1
        ;;
    esac
}

if ! want=$(pinned_sha256); then
    exit 1
fi

name="embedded-postgres-binaries-$os-$arch"
target="$CACHE_DIR/$name-$VERSION.txz"

if [[ -s "$target" ]]; then
    echo "Embedded Postgres $VERSION is already cached at $target"
    exit 0
fi

path="io/zonky/test/postgres/$name/$VERSION/$name-$VERSION.jar"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Maven Central answers 429 to the shared IP addresses of hosted runners when
# many jobs start at once, and a five minute exponential backoff did not outlast
# it. So each host gets a short backoff (curl doubles the delay from one second
# and honors a Retry-After header) before the next host is tried.
fetch() {
    curl --fail --silent --show-error --location \
        --retry 4 --retry-max-time 60 --retry-all-errors \
        --output "$2" "$1"
}

url=""
for host in $MAVEN_HOSTS; do
    url="$host/$path"
    if fetch "$url" "$tmp/postgres.jar"; then
        break
    fi
    echo "Could not fetch $url, trying the next host." >&2
    url=""
done

if [[ -z "$url" ]]; then
    echo "Could not fetch $path from any of: $MAVEN_HOSTS" >&2
    exit 1
fi

if command -v sha256sum > /dev/null; then
    got=$(sha256sum "$tmp/postgres.jar" | cut -d' ' -f1)
else
    got=$(shasum -a 256 "$tmp/postgres.jar" | cut -d' ' -f1)
fi

if [[ "$want" != "$got" ]]; then
    echo "Checksum mismatch for $url: want pinned $want, got $got" >&2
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
