# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Summarize Go line coverage from Bazel's combined LCOV report."""

import argparse
from collections import defaultdict
from html import escape
from pathlib import Path


def report(lines, output, *, partial=False):
    # The same source line can appear in several tests. Any hit covers it.
    files = defaultdict(dict)
    source = None
    for line in lines:
        line = line.rstrip()
        if line.startswith("SF:"):
            source = line[3:] if line.endswith(".go") else None
        elif line == "end_of_record":
            source = None
        elif source and line.startswith("DA:"):
            number, hits, *_ = line[3:].split(",")
            counts = files[source]
            counts[number] = counts.get(number, False) or int(hits) > 0

    if not files:
        raise ValueError("Bazel reported no Go lines")

    covered = total = 0
    rows = []
    for path, counts in sorted(files.items()):
        hits = sum(counts.values())
        size = len(counts)
        covered += hits
        total += size
        rows.append(
            f"<tr><td>{escape(path)}</td><td>{hits}/{size}</td><td>{hits / size:.1%}</td></tr>"
        )
    summary = f"{covered / total:.1%} ({covered:,} of {total:,} lines)"
    if partial:
        summary += " (partial report because Bazel failed)"

    output.write_text(
        f"""<!doctype html>
<meta charset="utf-8">
<title>Go line coverage</title>
<style>
body {{ font: 16px system-ui; margin: 2rem; }}
table {{ border-collapse: collapse; font-variant-numeric: tabular-nums; }}
th, td {{ padding: .4rem 1rem; text-align: right; }}
tr:nth-child(even) {{ background: #f0f4f8; }}
th:first-child, td:first-child {{ text-align: left; }}
</style>
<h1>Go line coverage</h1>
<p>{summary}</p>
<table>
<tr><th>File</th><th>Lines covered</th><th>Coverage</th></tr>
{"".join(rows)}
</table>
""",
        encoding="utf-8",
    )
    return summary


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("lcov", type=Path)
    parser.add_argument("html", type=Path)
    parser.add_argument("--partial", action="store_true")
    args = parser.parse_args()
    with args.lcov.open(encoding="utf-8") as lcov:
        print(report(lcov, args.html, partial=args.partial))
