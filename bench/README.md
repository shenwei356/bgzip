# Reproducing the BGZF comparison

Run from the repository root on Linux with Go, Python 3.11+, a C compiler, GNU time, util-linux, pkg-config, and HTSlib's `bgzip`, headers and shared library. The separate Go module here pins biogo/hts v1.4.5 for comparison. The library and CLI do not depend on biogo.

```sh
git clone https://github.com/shenwei356/LexicMap.git /tmp/LexicMap-bgzip-bench
python3 bench/run.py /tmp/LexicMap-bgzip-bench /tmp/bgzip-results
python3 bench/report.py /tmp/bgzip-results/runs.csv
```

Use a fresh results directory. For an HTSlib installation under `/usr/local`, set `PKG_CONFIG_PATH=/usr/local/lib/pkgconfig` and `LD_LIBRARY_PATH=/usr/local/lib` if those directories are outside the system search paths. The harness creates its scratch directory under Python's temporary directory, which can be selected with `TMPDIR`. The recorded run used tmpfs.

## Inputs and checks

- **FASTA.** The full 15 compressed FASTA blobs from LexicMap commit `417a5cd062e78587cdeece5eaec78419fb67fcd9`, decompressed in filename order and concatenated byte for byte.
- **FASTQ.** 32,768 generated 128-base reads with independent quality scores. This input represents a defined sequence and quality distribution. Real instruments produce different quality and duplication patterns.
- **Binary.** Eight MiB of seeded pseudorandom bytes for the full comparison, followed by another 128 MiB from the same generator for sustained decompression at one and four workers.

The harness first checks all nine writer/reader combinations on a 711,111-byte slice of the FASTA corpus. Each engine writes a multiblock stream with level 6 and four workers. All three readers must recover the expected SHA-256, as must Python's gzip reader for Go output. The Go package tests also check ordinary gzip compatibility using the Go standard library. Both Go and C emit a `.gzi`, read ranges using the other's index, and rebuild indexes on the other's stream. The index comparison uses data-block starts and allows a separate terminal record.

## How timing works

Each sequential command reads a regular file on stdin and writes a regular file on stdout. Times include process start, the codec work, writing the entire result and process exit. The wrapper measures wall time with a monotonic clock and records process CPU time and peak RSS with GNU time. Throughput is uncompressed MiB divided by wall seconds for compression and decompression. File sizes are measured in bytes. A warm-cache byte-copy control uses the same timer and output medium on the full FASTA input.

The C compressor uses `--binary` so that text newlines do not change its block boundaries. Numeric compression levels are per-backend settings and can yield different compressed sizes. Compression configurations run at levels 1 and 6 with 1 and 4 workers and the Go processes use matching `GOMAXPROCS`. All decoders read the same file produced by HTSlib at level 6. Each configuration has a warm-up pass and five measured passes, rotating engine order within each pass. A warm-up compressed output must decode to the expected SHA-256. Every measured compression result must match that verified stream for its configuration. Every measured decompression result is hashed against the original input, outside the timed region.

For random access each driver opens the same data and index once, then issues 256 seeded, serial 4 KiB queries with one decoder. Every eighth query starts one byte before a block boundary. Go uses `SeekOffset`, HTSlib uses `bgzf_useek`, and the biogo driver performs a binary search in the index and calls `Reader.Seek` with a virtual offset. The timer includes index lookup, seek, and reading all 4 KiB. Throughput uses the sum of those timed intervals. Setup, writing query output, and logging are excluded. Latency P95 uses the nearest-rank estimate within each pass. The concatenation of the returned slices is verified for every pass.

The index rebuild benchmark times the Go and HTSlib commands on the common FASTA stream, including writing the `.gzi` file. The thread column records the requested setting. HTSlib `1.23-7-g5d03b0ba` runs `bgzip -r` on one thread for both `-@ 1` and `-@ 4`. Throughput uses the uncompressed FASTA size. Every resulting data-block offset is compared with the original index after timing.

The builds and comparisons run locally. A correctness failure or product-source change causes the script to exit with an error. The environment record is written after all checks pass. The full report gives medians with observed minimum and maximum in parentheses. Short runs, especially on the smaller inputs, include appreciable process and filesystem overhead.

[Measurements](results/summary.md) · [Per-run CSV](results/runs.csv) · [Machine, build identities and checks](results/environment.json)
