#!/usr/bin/env python3
"""Normalize the P registry table export into a versioned JSON table.

The export test case announces one eTableRow per registry call and then stops
with a sentinel assertion. P serializes enum values as integers, so this
script reads the enum declarations from the model sources and writes names.
The output records a SHA-256 digest of the model sources, so the Go replay
can tell which model revision the table came from.
"""

import argparse
import hashlib
import json
import re
from pathlib import Path

ENUM_RE = re.compile(r"enum\s+(\w+)\s*\{([^}]*)\}", re.S)


def enums(source):
    """Return {EnumName: [member, ...]} in declaration order."""

    out = {}
    for name, body in ENUM_RE.findall(source):
        body = re.sub(r"//[^\n]*", "", body)
        out[name] = [m.strip() for m in body.split(",") if m.strip()]

    return out


def field_types(source, event):
    """Return {field: type} for the event's payload declaration."""

    match = re.search(
        r"event\s+" + re.escape(event) + r"\s*:\s*\(([^;]*)\)\s*;", source,
        re.S,
    )
    if not match:
        raise ValueError(f"event {event} not declared")

    out = {}
    for part in match.group(1).split(","):
        name, typ = (s.strip() for s in part.split(":"))
        out[name] = typ

    return out


def model_sources(model_dir):
    """Return the model files the digest covers, in a fixed order."""

    files = sorted((model_dir / "src").glob("*.p"))
    files.append(model_dir / "test" / "table_export.p")

    return files


def digest(model_dir):
    """Return the SHA-256 of the model sources, file by file in order."""

    h = hashlib.sha256()
    for path in model_sources(model_dir):
        h.update(path.name.encode() + b"\n")
        h.update(path.read_bytes())

    return h.hexdigest()


def render(table):
    """Render the table as JSON with one row per line, which keeps the
    checked-in file short and its diffs readable."""

    head = {k: v for k, v in table.items() if k != "rows"}
    text = json.dumps(head, indent=1)
    rows = ",\n".join("  " + json.dumps(row) for row in table["rows"])

    return text[:-2] + ',\n "rows": [\n' + rows + "\n ]\n}\n"


def main():
    """Write the normalized table."""

    parser = argparse.ArgumentParser()
    parser.add_argument("--trace", type=Path, required=True)
    parser.add_argument("--event", required=True)
    parser.add_argument("--model-dir", type=Path, required=True)
    parser.add_argument("--producer", required=True)
    parser.add_argument("--tool-version", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()

    sources = "\n".join(
        p.read_text() for p in model_sources(args.model_dir)
    )
    enum_names = enums(sources)
    fields = field_types(sources, args.event)

    rows = []
    for record in json.loads(args.trace.read_text()):
        if record.get("type") != "Announce":
            continue
        details = record["details"]
        if details.get("event") != args.event:
            continue
        row = {}
        for key, value in details["payload"].items():
            typ = fields[key]
            if typ in enum_names:
                value = enum_names[typ][value]
            row[key] = value
        rows.append(row)

    if not rows:
        raise SystemExit(f"no {args.event} rows in {args.trace}")

    table = {
        "schema_version": 1,
        "producer": {
            "kind": "p",
            "model": args.model_dir.name,
            "testcase": args.producer,
            "tool_version": args.tool_version,
            "sources": [p.name for p in model_sources(args.model_dir)],
            "model_sha256": digest(args.model_dir),
        },
        "rows": rows,
    }
    args.output.write_text(render(table))


if __name__ == "__main__":
    main()
