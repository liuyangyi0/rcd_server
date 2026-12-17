"""Summarize JSONL from the standalone serial parity probe (standard library only)."""
import argparse
import collections
import json
from pathlib import Path
import sys


def summarize(path):
    counts = collections.Counter()
    devices = collections.defaultdict(collections.Counter)
    elapsed = []
    marks = 0
    mark_queries = 0
    latest = None
    start = None
    icount = []
    samples = []
    malformed = 0
    positions = collections.Counter()
    pending = 0
    for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
        if not line.strip():
            continue
        try:
            row = json.loads(line)
        except json.JSONDecodeError:
            malformed += 1
            continue
        if not isinstance(row, dict) or "type" not in row:
            malformed += 1
            continue
        kind = row["type"]
        if kind == "start":
            start = row
        elif kind == "end":
            latest = row
        elif kind == "icount":
            icount.append(row)
        elif kind == "query":
            try:
                result = row["result"]
                dev_key = (row["id"], row["requested_len"])
                elapsed_us = row["elapsed_us"]
                error_marks = row["error_marks"]
            except KeyError:
                malformed += 1
                continue
            counts[result] += 1
            devices[dev_key][result] += 1
            elapsed.append(elapsed_us)
            marks += error_marks
            mark_queries += bool(error_marks)
            positions.update(row.get("error_positions", []))
            pending += row.get("pending_before", 0) > 0
            if (result not in ("valid", "timeout") or error_marks) and len(samples) < 3:
                samples.append(row)
    if malformed:
        print(
            f"WARNING: {path.name}: skipped {malformed} malformed JSONL line(s)",
            file=sys.stderr,
        )
    total = sum(counts.values())
    elapsed.sort()
    print(path.name, "DONE" if latest else "RUNNING", dict(counts))
    if start:
        print("  port", start.get("port"), "mode", start.get("mode"), start.get("rx_mode"),
              "iflag", start.get("iflag"), "baud", start.get("ospeed"))
    print("  queries", total, "error_marks", marks, "marked_queries", mark_queries,
          "malformed_lines", malformed)
    print("  marked_byte_positions", dict(positions), "queries_with_pending_input", pending)
    if latest:
        print("  seconds", round(latest.get("duration_us", 0) / 1e6, 2),
              "failed", latest.get("failed"), "interrupted", latest.get("interrupted"))
    if elapsed:
        print("  query_ms min/p50/p95/max", *(round(elapsed[i] / 1000, 2)
              for i in (0, len(elapsed) // 2, min(len(elapsed) - 1, int(len(elapsed) * .95)), -1)))
    responding = []
    for (device, length), results in sorted(devices.items()):
        if results["valid"]:
            responding.append(f"{device}:{length}={results['valid']}/{sum(results.values())}")
    print("  responders", " ".join(responding) or "none")
    if len(icount) == 2 and all(x.get("supported") for x in icount):
        print("  icount_delta", {k: icount[1][k] - icount[0][k]
              for k in ("rx", "tx", "parity", "frame", "overrun", "brk", "buf_overrun")})
    elif icount:
        print("  icount_UNSUPPORTED", [x.get("errno") for x in icount])
    for sample in samples:
        print("  anomaly", json.dumps(sample))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("paths", nargs="+")
    args = parser.parse_args()
    for name in args.paths:
        summarize(Path(name))


if __name__ == "__main__":
    main()
