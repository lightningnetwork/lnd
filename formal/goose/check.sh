#!/usr/bin/env bash
# Check that the checked-in Goose translation is the translation of the
# current Go code, then build the proofs and the axiom audit.
#
#   UPDATE=1   rewrite the checked-in translation instead of comparing it

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
PERENNIAL="${SCRIPT_DIR}/.lake/packages/perennial"
LND="github.com/lightningnetwork/lnd"
OUT="$(mktemp -d)"
trap 'rm -rf "${OUT}"' EXIT

# PACKAGES lists the translated packages, as go list names them.
PACKAGES=("${LND}/fn/v2" "${LND}/protofsm" "${LND}/invoices/bolt12fsm"
    "${LND}/invoices/invfsm")

cd "${SCRIPT_DIR}"

if ! command -v lake >/dev/null 2>&1; then
    echo "Error: Lake is required. Install elan from https://lean-lang.org/."
    exit 1
fi

# A box with the toolchain linked under a local name (no access to the
# release server) uses that name.
version="$(sed 's/.*:v//' lean-toolchain)"
if [[ -z "${ELAN_TOOLCHAIN:-}" ]] && command -v elan >/dev/null 2>&1; then
    toolchains="$(elan toolchain list 2>/dev/null || true)"
    if ! grep -q "^leanprover/lean4:v${version}" <<<"${toolchains}" &&
        grep -q "^lean-${version}" <<<"${toolchains}"; then

        export ELAN_TOOLCHAIN="lean-${version}"
    fi
fi

# The first Lake command fetches the pinned Perennial, which holds Goose.
lake env true
rev="$(sed -n 's/^rev = "\(.*\)"$/\1/p' lakefile.toml)"
if [[ "$(git -C "${PERENNIAL}" rev-parse HEAD)" != "${rev}" ]] ||
    ! git -C "${PERENNIAL}" diff --quiet HEAD -- .; then

    echo "Error: ${PERENNIAL} is not a clean checkout of ${rev}."
    exit 1
fi

# Goose loads the Go packages, so it is built with the Go version of lnd,
# which is newer than the one Perennial pins.
GOTOOLCHAIN="$(cd "${REPO_ROOT}" && GOWORK=off go env GOVERSION)"
export GOTOOLCHAIN GOWORK=off
(cd "${PERENNIAL}" && go build -o "${OUT}/" ./goose/cmd/goose \
    ./goose/cmd/proofgen)

stale=0
translate() {
    local tool="$1" dir="$2"

    "${OUT}/${tool}" -out "${OUT}/${dir}" -configdir Lnd/Code \
        -dir "${REPO_ROOT}" -lean-root "${LND}=Lnd" \
        -lean-root "${LND}/fn/v2=Lnd" "${PACKAGES[@]}"

    local pkg file
    for pkg in "${PACKAGES[@]}"; do
        file="${dir}/${pkg/github.com/github_com}.lean"
        if [[ "${UPDATE:-0}" == "1" ]]; then
            mkdir -p "$(dirname "Lnd/${file}")"
            cp "${OUT}/${file}" "Lnd/${file}"
        elif ! cmp "Lnd/${file}" "${OUT}/${file}"; then
            stale=1
        fi

        # A large package is split into the files of a directory.
        file="${file%.lean}"
        [[ -d "${OUT}/${file}" || -d "Lnd/${file}" ]] || continue
        if [[ "${UPDATE:-0}" == "1" ]]; then
            rm -rf "Lnd/${file}"
            cp -R "${OUT}/${file}" "Lnd/${file}"
        elif ! diff -r "Lnd/${file}" "${OUT}/${file}"; then
            stale=1
        fi
    done
}
translate goose Code
translate proofgen GeneratedProof
if [[ "${stale}" == "1" ]]; then
    echo "Error: the Go code changed. Rerun with UPDATE=1 and fix the proofs."
    exit 1
fi

# The generated files hold sorry for generic types that are not translated.
# The hand-written ones must not, and Lnd/Audit.lean checks that no headline
# theorem reaches a generated one.
if grep -rnE '\bsorry\b|native_decide|^axiom |implemented_by' \
    Lnd/Spec Lnd/Proof; then

    echo "Error: banned construct in the proofs."
    exit 1
fi

lake build
echo "Goose check passed"
