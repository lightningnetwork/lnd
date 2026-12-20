#!/usr/bin/env bash
# Run every TLC check listed in expected.txt and fail unless every outcome
# matches exactly.
#
# Usage:
#   formal/tla/bolt12link/check.sh            run every line
#   formal/tla/bolt12link/check.sh REGEX      run the lines matching REGEX
#   formal/tla/bolt12link/check.sh --trace VERSION SCENARIO SPEC KIND PROP
#                                             print a compact TLC trace
#   formal/tla/bolt12link/check.sh --coverage print the coverage table
#
# Each expected.txt line is "version scenario spec kind property expected":
# the run uses <scenario>.cfg, sets the Version constant, the specification
# and exactly one INVARIANT or PROPERTY. The expected outcome is "holds" or
# "violated". A run that errors, holds when a violation is expected, or
# reports a different violation fails the script.
#
# Environment: TLA2TOOLS_JAR (default ~/tools/tla2tools.jar, pinned by
# SHA-256 below), JAVA, TLC_JOBS (parallel runs, default 4), KEEP_STATE=1
# to keep the TLC output.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODULE="Bolt12Link.tla"
EXPECTED="${SCRIPT_DIR}/expected.txt"
README="${SCRIPT_DIR}/README.md"

TLA_SHA256="b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7"
JAR="${TLA2TOOLS_JAR:-${HOME}/tools/tla2tools.jar}"
JAVA="${JAVA:-java}"
TLC_JOBS="${TLC_JOBS:-4}"

# tlc runs TLC on one generated configuration. TLC resolves a configuration
# outside the module's directory only when it runs from that directory with
# a relative module name. A private java.io.tmpdir keeps parallel runs from
# racing on the standard modules TLC extracts.
tlc() {
	local work="$1" config="$2"

	mkdir -p "${work}/tmp"
	(
		cd "$SCRIPT_DIR"
		nice "$JAVA" -Djava.io.tmpdir="${work}/tmp" -XX:+UseParallelGC \
			-cp "$JAR" tlc2.TLC -cleanup -deadlock -noGenerateSpecTE \
			-metadir "${work}/meta" -workers 1 \
			-config "$config" "$MODULE"
	) </dev/null
}

# write_config builds the configuration of one run: the scenario, the
# version, the specification and one property.
write_config() {
	local out="$1" version="$2" scenario="$3" spec="$4" kind="$5"
	local property="$6"

	{
		cat "${SCRIPT_DIR}/${scenario}.cfg"
		echo "CONSTANT Version = \"${version}\""
		echo "SPECIFICATION ${spec}"
		echo "${kind} ${property}"
	} >"$out"
}

# run_one runs a single TLC check. It is invoked through xargs and prints
# one result line.
run_one() {
	local version="$1" scenario="$2" spec="$3" kind="$4" property="$5"
	local expected="$6"
	local name="${version}-${scenario}-${spec}-${property}"
	local work="${TLC_STATE_ROOT}/${name}"
	local output="${work}/tlc.out"
	local status=0

	mkdir -p "$work"
	write_config "${work}/run.cfg" "$version" "$scenario" "$spec" \
		"$kind" "$property"

	local start end
	start="$(date +%s)"
	tlc "$work" "${work}/run.cfg" >"$output" 2>&1 || status=$?
	end="$(date +%s)"

	local pattern="Temporal property ${property} was violated"
	if [ "$kind" = "INVARIANT" ]; then
		pattern="Invariant ${property} is violated"
	fi

	local actual="error"
	if [ "$status" -eq 0 ] &&
		grep -q "Model checking completed. No error has been found" \
			"$output"; then

		actual="holds"
	elif [ "$status" -ne 0 ] && grep -Fq "$pattern" "$output"; then
		actual="violated"
	fi

	local states
	states="$(grep -Eo '[0-9,]+ distinct states found' "$output" |
		tail -n 1 | cut -d' ' -f1 || true)"

	if [ "$actual" = "$expected" ]; then
		echo "OK: ${version} ${scenario} ${spec} ${property} ${actual}" \
			"(${states:-?} states, $((end - start))s)"
		return 0
	fi

	echo "FAIL: ${version} ${scenario} ${spec} ${property}:" \
		"expected ${expected}, got ${actual} (output: ${output})"
}

# compact_trace prints each state of a TLC trace as the variables that
# changed.
compact_trace() {
	awk '
		/^State [0-9]+:/ {
			if (cur != "") flush()
			hdr = $0; cur = "x"; n = 0; next
		}
		/^\/\\ / && cur != "" {
			line = substr($0, 4); eq = index(line, " = ")
			name = substr(line, 1, eq - 1); val = substr(line, eq + 3)
			vals[name] = val; order[++n] = name; next
		}
		/^$/ && cur != "" { flush(); cur = ""; next }
		/Back to state|Stuttering/ { if (cur != "") flush(); cur = ""; print; next }
		/violated/ { print }
		function flush(   i, k, out) {
			out = ""
			for (i = 1; i <= n; i++) {
				k = order[i]
				if (!(k in prev) || prev[k] != vals[k])
					out = out "  " k " = " vals[k] "\n"
				prev[k] = vals[k]
			}
			print hdr; printf "%s", out
		}
		END { if (cur != "") flush() }
	'
}

check_tools() {
	if ! command -v "$JAVA" >/dev/null 2>&1; then
		echo "Error: Java 17 or newer is required (set JAVA)."
		exit 1
	fi

	local java_major
	java_major="$("$JAVA" -version 2>&1 | grep -v '^Picked up' |
		awk -F '[".]' 'NR == 1 {print $2}')"
	if [ "${java_major:-0}" -lt 17 ]; then
		echo "Error: Java 17 or newer is required; found" \
			"${java_major:-unknown}."
		exit 1
	fi

	if [ ! -f "$JAR" ]; then
		echo "Error: ${JAR} does not exist (set TLA2TOOLS_JAR)."
		exit 1
	fi

	local actual
	actual="$(sha256sum "$JAR" | awk '{print $1}')"
	if [ "$actual" != "$TLA_SHA256" ]; then
		echo "Error: unexpected SHA-256 for ${JAR}"
		echo "Expected: ${TLA_SHA256}"
		echo "Actual:   ${actual}"
		exit 1
	fi
}

# coverage prints the scenario table from the cfg files, so the README
# never claims coverage that a cfg does not enable.
coverage() {
	echo "| Scenario | Policy | HTLCs | ForeignWriters | Faults | Mutation |"
	echo "|---|---|---|---|---|---|"
	local cfg
	for cfg in "${SCRIPT_DIR}"/*.cfg; do
		awk -v name="$(basename "$cfg" .cfg)" '
			/Policy =/ { sub(/.*= /, ""); gsub(/"/, ""); pol = $0 }
			/MinParts =/ { sub(/.*= /, ""); lo = $0 }
			/MaxParts =/ { sub(/.*= /, ""); hi = $0 }
			/ForeignWriters =/ { sub(/.*= /, ""); gsub(/[{}"]/, ""); adv = $0 }
			/Faults =/ { sub(/.*= /, ""); gsub(/[{}"]/, ""); f = $0 }
			/Mutation =/ { sub(/.*= /, ""); gsub(/"/, ""); m = $0 }
			END {
				if (adv == "") adv = "-"
				if (f == "") f = "-"
				parts = (lo == hi) ? lo : lo ".." hi
				printf "| %s | %s | %s | %s | %s | %s |\n", name, pol,
					parts, adv, f, m
			}
		' "$cfg"
	done
}

case "${1:-}" in
--run-one)
	shift
	run_one "$@"
	exit 0
	;;

--coverage)
	coverage
	exit 0
	;;

--trace)
	shift
	check_tools
	TLC_STATE_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/bolt12link-tla.XXXXXX")"
	trap 'rm -rf "$TLC_STATE_ROOT"' EXIT
	write_config "${TLC_STATE_ROOT}/run.cfg" "$@"
	tlc "$TLC_STATE_ROOT" "${TLC_STATE_ROOT}/run.cfg" 2>&1 |
		compact_trace || true
	exit 0
	;;
esac

check_tools

# The README coverage table must be the one the cfg files give.
if ! diff -u <(coverage) \
	<(sed -n '/<!-- coverage:begin -->/,/<!-- coverage:end -->/p' \
		"$README" | sed '1d;$d'); then

	echo "Error: the README coverage table is stale; run" \
		"check.sh --coverage and paste it between the markers."
	exit 1
fi

lines="$(grep -Ev '^[[:space:]]*(#|$)' "$EXPECTED" | sed 's/[[:space:]]*#.*//')"
if [ -n "${1:-}" ]; then
	lines="$(echo "$lines" | grep -E "$1" || true)"
fi

want="$(echo "$lines" | grep -c . || true)"
if [ "$want" -eq 0 ]; then
	echo "Error: no runs selected."
	exit 1
fi

# Reject a malformed line instead of silently skipping it.
if ! echo "$lines" | awk '
	NF != 6 || ($1 != "V0" && $1 != "V1" && $1 != "V2" && $1 != "V3") ||
	($3 != "Spec" && $3 != "ExpirySpec") ||
	($4 != "INVARIANT" && $4 != "PROPERTY") ||
	($6 != "holds" && $6 != "violated") {bad = 1; print "bad: " $0}
	END {exit bad}'; then

	echo "Error: ${EXPECTED} has a malformed line."
	exit 1
fi

for scenario in $(echo "$lines" | awk '{print $2}' | sort -u); do
	if [ ! -f "${SCRIPT_DIR}/${scenario}.cfg" ]; then
		echo "Error: ${scenario}.cfg does not exist."
		exit 1
	fi
done

# Every cfg must be checked by some line, so a scenario cannot silently
# drop out of the run.
for cfg in "${SCRIPT_DIR}"/*.cfg; do
	scenario="$(basename "$cfg" .cfg)"
	if ! grep -Eq "^[A-Za-z0-9]+[[:space:]]+${scenario}[[:space:]]" \
		"$EXPECTED"; then

		echo "Error: ${scenario}.cfg is not used by expected.txt."
		exit 1
	fi
done

# TLC checks a state predicate given as a PROPERTY only on the initial
# state, so such a run would pass without checking anything. Require every
# PROPERTY to be defined with a temporal operator, and every INVARIANT
# without one.
definition() {
	awk -v name="$1" '
		$0 ~ "^" name "[[:space:]]*==" {inside = 1}
		inside && /^[[:space:]]*$/ {exit}
		inside {print}
	' "${SCRIPT_DIR}/${MODULE}"
}
for kind_prop in $(echo "$lines" | awk '{print $4 ":" $5}' | sort -u); do
	kind="${kind_prop%%:*}"
	property="${kind_prop#*:}"
	def="$(definition "$property")"
	if [ -z "$def" ]; then
		echo "Error: ${property} is not defined in ${MODULE}."
		exit 1
	fi
	if echo "$def" | grep -Eq '<>|\[\]|~>|[WS]F_'; then
		temporal=1
	else
		temporal=0
	fi
	if [ "$kind" = "PROPERTY" ] && [ "$temporal" -eq 0 ]; then
		echo "Error: PROPERTY ${property} is not temporal; list it" \
			"as an INVARIANT."
		exit 1
	fi
	if [ "$kind" = "INVARIANT" ] && [ "$temporal" -eq 1 ]; then
		echo "Error: INVARIANT ${property} is temporal."
		exit 1
	fi
done

TLC_STATE_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/bolt12link-tla.XXXXXX")"
KEEP_STATE="${KEEP_STATE:-0}"
cleanup() {
	if [ "$KEEP_STATE" != "1" ]; then
		rm -rf "$TLC_STATE_ROOT"
	fi
}
trap cleanup EXIT

export JAR JAVA TLC_STATE_ROOT

results="${TLC_STATE_ROOT}/results.txt"
start="$(date +%s)"

# A run that dies is caught by the result count below, so the xargs status
# alone must not end the script before the summary.
echo "$lines" | awk '{print $1, $2, $3, $4, $5, $6}' |
	xargs -P "$TLC_JOBS" -L 1 "${SCRIPT_DIR}/check.sh" --run-one |
	tee "$results" || true

total="$(grep -c . "$results" || true)"
failed="$(grep -c '^FAIL' "$results" || true)"
echo "=== ${total} runs, ${failed} unexpected, $(($(date +%s) - start))s ==="

if [ "$total" -ne "$want" ]; then
	KEEP_STATE=1
	echo "Error: expected ${want} results, got ${total}."
	exit 1
fi

if [ "$failed" -ne 0 ]; then
	KEEP_STATE=1
	grep '^FAIL' "$results"
	echo "TLC output kept under ${TLC_STATE_ROOT}."
	exit 1
fi
