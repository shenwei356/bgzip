#!/usr/bin/env python3
"""Render the verified per-process measurements from run.py as Markdown."""

import csv
import statistics
import sys
from pathlib import Path


def span(values, digits):
    fmt = f".{digits}f"
    return "{} ({}–{})".format(*(format(value, fmt) for value in
                                 [statistics.median(values), min(values), max(values)]))


def main():
    with Path(sys.argv[1]).open() as src:
        rows = list(csv.DictReader(src))
    for name, label in [("refs", "LexicMap FASTA"), ("fastq", "Generated FASTQ"),
                        ("binary", "Pseudorandom bytes (8 MiB)"),
                        ("binary128", "Pseudorandom bytes (128 MiB)")]:
        print(f"## {label}\n")
        for query in [False, True]:
            if query and name == "binary128":
                continue
            if query:
                print("| Engine | Queries/s | P50 µs | P95 µs | Peak RSS MiB |")
                print("|---|---:|---:|---:|---:|")
            else:
                print("| Operation | Level | Requested threads | Engine | MiB/s | Output/input | Peak RSS MiB |")
                print("|---|---:|---:|---|---:|---:|---:|")
            groups = {}
            for r in rows:
                if r["data"] == name and (r["op"] == "query") == query:
                    key = (r["op"], r["level"], r["threads"], r["engine"])
                    groups.setdefault(key, []).append(r)
            for (op, level, threads, engine), group in sorted(groups.items()):
                values = lambda key: [float(r[key]) for r in group]
                rss = span([n/1024 for n in values("peak_rss_kib")], 1)
                if query:
                    rate, p50, p95 = [span(values(key), 1) for key in
                                      ["queries_per_s", "p50_us", "p95_us"]]
                    print(f"| {engine} | {rate} | {p50} | {p95} | {rss} |")
                else:
                    speed = span([float(r["input_bytes"])/(1<<20)/float(r["wall_s"])
                                  for r in group], 1)
                    ratio = ("{:.2%}".format(int(group[0]["output_bytes"])/int(group[0]["input_bytes"]))
                             if op == "compress" else "—")
                    print(f"| {op} | {level} | {threads} | {engine} | {speed} | {ratio} | {rss} |")
            print()


if __name__ == "__main__":
    main()
