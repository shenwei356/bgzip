#!/usr/bin/env python3
"""Reproduce the interoperability checks and warm-cache BGZF benchmarks on Linux."""

import argparse
import csv
import gzip
import hashlib
import json
import math
import os
import platform
import random
import shlex
import shutil
import statistics
import struct
import subprocess
import tempfile
import time
from pathlib import Path

BENCH = Path(__file__).resolve().parent
ROOT = BENCH.parent
COMMIT = "417a5cd062e78587cdeece5eaec78419fb67fcd9"
ENGINES = ["go", "htslib", "biogo"]
REPEATS = 5
MIB = 1 << 20


def run(args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def capture(*args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def prepare(work, lexicmap):
    """Materialize the exact Git blobs and two reproducible synthetic inputs."""
    refs = work / "refs"
    git = ["git", "-C", str(lexicmap)]
    paths = capture(*git, "ls-tree", "-r", "--name-only", COMMIT, "demo/refs").splitlines()
    assert len(paths) == 15
    with refs.open("wb") as dst:
        for path in paths:
            blob = subprocess.check_output([*git, "show", f"{COMMIT}:{path}"])
            dst.write(gzip.decompress(blob))
    fastq = work / "fastq"
    rng = random.Random(20261208)
    bases = bytes(b"ACGT"[i % 4] for i in range(256))
    qualities = bytes(53 + i % 21 for i in range(256))
    with fastq.open("wb") as dst:
        for i in range(32768):
            dst.write(b"@r%d\n" % i + rng.randbytes(128).translate(bases) + b"\n+\n" +
                      rng.randbytes(128).translate(qualities) + b"\n")
    binary = work / "binary"
    rng = random.Random(20261209)
    binary.write_bytes(rng.randbytes(8 * MIB))
    # Keep the original 8 MiB workload and add a longer sequential transfer.
    bulk = work / "binary128"
    with bulk.open("wb") as dst:
        for _ in range(16):
            dst.write(rng.randbytes(8 * MIB))
    return [refs, fastq, binary, bulk]


def source_hashes():
    files = [*ROOT.glob("*.go"), *ROOT.glob("go.*"), *ROOT.glob("cmd/bgzip-go/*.go"),
             *BENCH.glob("driver/*.go"), *BENCH.glob("hts/*.c"), *BENCH.glob("go.*"),
             BENCH / "run.py"]
    return {str(f.relative_to(ROOT)): sha(f) for f in sorted(files) if not f.name.endswith("_test.go")}


def build(work):
    cc = os.getenv("CC", "cc")
    pc = lambda flag: shlex.split(capture("pkg-config", flag, "htslib"))
    run([cc, "-O2", *pc("--cflags"), BENCH / "hts/query.c", "-o", work / "query", *pc("--libs")])
    run(["go", "build", "-trimpath", "-o", work / "bgzip-go", "./cmd/bgzip-go"], cwd=ROOT)
    run(["go", "build", "-trimpath", "-o", work / "driver", "./driver"], cwd=BENCH)


def stream(work, engine, op, level, threads):
    if engine == "biogo":
        return [work / "driver", op, str(level), str(threads)]
    cli = work / "bgzip-go" if engine == "go" else "bgzip"
    mode = ["-d"] if op == "decompress" else ["-l", str(level)]
    if engine == "htslib" and op == "compress":
        mode += ["--binary"]
    return [cli, "-c", "-@", str(threads), *mode]


def execute(cmd, src, dst, threads=1):
    with src.open("rb") as inp, dst.open("wb") as out:
        run(cmd, stdin=inp, stdout=out, env={**os.environ, "GOMAXPROCS": str(threads)})


def entries(index):
    data = index.read_bytes()
    n, = struct.unpack_from("<Q", data)
    assert len(data) == 8 + 16 * n
    return [(0, 0), *struct.iter_unpack("<QQ", data[8:])]


def check(work, src):
    """Run every writer against every reader; also cross-load emitted indexes."""
    index_cmd = [work / "bgzip-go", "bgzip"]
    fixture = work / "interop.input"
    # Check one complete stream with multiple boundary crossings and one partial last block.
    with src.open("rb") as f:
        fixture.write_bytes(f.read(711111))
    expected = sha(fixture)
    for writer in ENGINES:
        bg = work / (writer + ".bgz")
        execute(stream(work, writer, "compress", 6, 4), fixture, bg, 4)
        for reader in ENGINES:
            out = work / "checked"
            execute(stream(work, reader, "decompress", 6, 4), bg, out, 4)
            assert sha(out) == expected
        if writer == "go":
            assert hashlib.sha256(gzip.decompress(bg.read_bytes())).hexdigest() == expected
    checks = 0
    expected_bytes = fixture.read_bytes()
    for writer, cli in enumerate(index_cmd):
        compressed = work / f"indexed-{writer}.bgz"
        idx = compressed.with_suffix(".bgz.gzi")
        binary = [] if writer == 0 else ["--binary"]
        execute([cli, *binary, "-c", "-i", "-I", idx], fixture, compressed)
        alternate = index_cmd[1 - writer]
        rebuilt = work / "rebuilt.gzi"
        if rebuilt.exists():
            rebuilt.unlink()
        run([alternate, "-r", "-@", "4", "-I", rebuilt, compressed])
        # C reindex can include a terminal EOF position: compare only data blocks.
        def data_blocks(path):
            return [pair for pair in entries(path) if pair[1] < len(expected_bytes)]
        assert data_blocks(idx) == data_blocks(rebuilt)
        boundary = data_blocks(idx)[1][1]
        for off, length in [(0, 1), (boundary-1, 4096), (boundary, 1), (boundary+1, 4096),
                            (len(expected_bytes)-1, 1)]:
            out = subprocess.check_output([alternate, "-c", "-d", "-b", str(off),
                                           "-s", str(length), "-I", idx, compressed])
            assert out == expected_bytes[off:off+length]
            checks += 1
    return {"fixture_bytes": fixture.stat().st_size, "fixture_sha256": expected,
            "writer_reader_pairs_passed": 9, "python_gzip_decode_passed": True,
            "cross_index_reads_passed": checks, "cross_rebuilds_passed": 2}


def timed(work, cmd, src, dst, threads):
    # Measure the completed process, with the same wrapper and files for all engines.
    stats = work / "process.stats"
    begin = time.perf_counter()
    execute(["/usr/bin/time", "-f", "%M %U %S", "-o", stats, *cmd], src, dst, threads)
    wall = time.perf_counter() - begin
    rss, user, system = stats.read_text().split()
    return wall, int(rss), round(float(user) + float(system), 2)


def percentile(samples, fraction):
    return sorted(samples)[math.ceil(len(samples) * fraction) - 1]


def benchmark(work, src, writer, outlog):
    """Interleave engines within each repetition and verify every timed output."""
    size = src.stat().st_size
    plain_hash = sha(src)
    common = work / "common.bgz"
    idx = work / "common.bgz.gzi"
    execute(["bgzip", "--binary", "-c", "-i", "-I", idx, "-l", "6"], src, common)
    # Every eighth offset crosses a known block boundary.
    rng = random.Random(417)
    boundaries = [p for _, p in entries(idx)[1:] if p + 4096 < size]
    offsets = [rng.choice(boundaries)-1 if i % 8 == 0 else rng.randrange(size-4096+1)
               for i in range(256)]
    querylist = work / "offsets"
    querylist.write_text("".join(f"{n}\n" for n in offsets))
    digest = hashlib.sha256()
    with src.open("rb") as f:
        for offset in offsets:
            f.seek(offset)
            digest.update(f.read(4096))
    expected_queries = digest.hexdigest()
    out = work / "stream.out"
    log = work / "latencies"
    configs = [
        *(("compress", l, t) for l in [1, 6] for t in [1, 4]),
        *(("decompress", 6, t) for t in [1, 4]), ("query", 6, 1)
    ]
    if src.name == "binary128":
        configs = [("decompress", 6, t) for t in [1, 4]]
    if src.name == "refs":
        configs.extend(("reindex", 6, t) for t in [1, 4])
    data_blocks = [e for e in entries(idx) if e[1] < size]
    for op, level, threads in configs:
        print(src.name, op, level, threads, flush=True)
        hashes = {}
        engines = ["go", "htslib"] if op == "reindex" else ENGINES
        for rep in range(REPEATS+1):
            for i in range(len(engines)):
                engine = engines[(i+rep) % len(engines)]
                artifact = out
                if op == "query":
                    cmd = [work / "query", common, log] if engine == "htslib" else [
                        work / "driver", engine+"-query", common, log]
                    inp = querylist
                elif op == "reindex":
                    cli = work / "bgzip-go" if engine == "go" else "bgzip"
                    artifact = work / "timed.gzi"
                    artifact.unlink(missing_ok=True)
                    cmd = [cli, "-r", "-@", str(threads), "-I", artifact, common]
                    inp = Path(os.devnull)
                else:
                    cmd = stream(work, engine, op, level, threads)
                    inp = src if op == "compress" else common
                wall, rss, cpu = timed(work, cmd, inp, out, threads)
                if op == "compress":
                    checksum = sha(out)
                    if rep == 0:
                        # Restore each configuration independently before collecting timings.
                        restored = work / "restored"
                        execute(stream(work, "htslib", "decompress", 6, 1), out, restored)
                        assert sha(restored) == plain_hash
                        hashes[engine] = checksum
                    assert checksum == hashes[engine]
                elif op == "reindex":
                    assert [e for e in entries(artifact) if e[1] < size] == data_blocks
                else:
                    assert sha(out) == (expected_queries if op == "query" else plain_hash)
                if not rep:
                    continue
                row = [src.name, op, engine, level, threads, rep, size, artifact.stat().st_size,
                       round(wall, 6), rss, cpu]
                if op == "query":
                    ns = list(map(int, log.read_text().split()))
                    assert len(ns) == len(offsets)
                    row += [round(len(ns)*1e9/sum(ns), 2),
                            round(statistics.median(ns)/1e3, 2), round(percentile(ns, .95)/1e3, 2)]
                else:
                    row += ["", "", ""]
                writer.writerow(row)
                outlog.flush()


def main():
    if not __debug__:
        raise SystemExit("run without -O to enable correctness checks")
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("lexicmap", type=Path, help="LexicMap clone containing commit "+COMMIT)
    p.add_argument("results", type=Path, help="new directory for verified reports")
    args = p.parse_args()
    args.results.mkdir(parents=True, exist_ok=False)
    with tempfile.TemporaryDirectory(prefix="bgzip-bench-") as tmp:
        work = Path(tmp)
        inputs = prepare(work, args.lexicmap)
        source = source_hashes()
        build(work)
        metadata = {"cpu": next(l.split(":")[1].strip() for l in
                                Path("/proc/cpuinfo").read_text().splitlines() if l.startswith("model name")),
                    "platform": platform.platform(), "go": capture("go", "version"),
                    "bgzip": capture("bgzip", "--version").splitlines()[0],
                    "htslib_library": capture(work / "query"), "python": platform.python_version(),
                    "go_dependencies": capture("go", "version", "-m", work/"driver").splitlines()[1:],
                    "source_files_sha256": source,
                    "libdeflate_pc": capture("pkg-config", "--modversion", "libdeflate")
                        if subprocess.run(["pkg-config", "--exists", "libdeflate"]).returncode == 0 else None,
                    "working_fs": capture("findmnt", "-n", "-o", "FSTYPE", "-T", work),
                    "cores_available": len(os.sched_getaffinity(0)), "load_start": os.getloadavg(),
                    "lexicmap": COMMIT, "runs": REPEATS,
                    "data": {f.name: {"bytes": f.stat().st_size, "sha256": sha(f)} for f in inputs},
                    "artifacts": {p.name:sha(p) for p in [work/"bgzip-go",work/"driver",work/"query",
                                                          Path(shutil.which("bgzip"))]},
                    "interop": check(work, inputs[0])}
        with (args.results/"runs.csv").open("w") as log:
            writer = csv.writer(log)
            writer.writerow("data op engine level threads rep input_bytes output_bytes wall_s peak_rss_kib cpu_s queries_per_s p50_us p95_us".split())
            for src in inputs:
                benchmark(work, src, writer, log)
        metadata["load_end"] = os.getloadavg()
        # A warm-cache byte-copy control gives a transport ceiling for sequential rates.
        src = inputs[0]
        out = work / "copy"
        copies = []
        for _ in range(REPEATS):
            wall, _, _ = timed(work, ["cat"], src, out, 1)
            assert sha(out) == metadata["data"][src.name]["sha256"]
            copies.append(round(src.stat().st_size / MIB / wall, 2))
        metadata["refs_copy_mib_per_s"] = copies
        if source != source_hashes():
            raise RuntimeError("source changed during timing; repeat with a fixed source tree")
        (args.results/"environment.json").write_text(json.dumps(metadata, indent=2)+"\n")


if __name__ == "__main__":
    main()
