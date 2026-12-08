[![Go Reference](https://pkg.go.dev/badge/github.com/shenwei356/bgzip.svg)](https://pkg.go.dev/github.com/shenwei356/bgzip)

# bgzip

A pure Go library and command-line tool for blocked gzip (BGZF). BGZF stores data in a series of small, independently decompressible gzip members. A standard gzip reader can decompress the entire stream. With a virtual offset or a companion `.gzi` index, a BGZF reader can jump directly to a block and read a small range.

The package supports parallel compression and decompression. Set the worker count to control the number of blocks processed at once. The writer splits input by byte count, independently of line boundaries. HTSlib’s `--binary` option uses the same byte-oriented splitting policy. [BGZF specification, SAM §4.1](https://samtools.github.io/hts-specs/SAMv1.pdf) · [HTSlib bgzip](https://www.htslib.org/doc/bgzip.html)

## Installation

With Go 1.25 or later, add the library to a module or install the command.

```sh
go get github.com/shenwei356/bgzip
go install github.com/shenwei356/bgzip/cmd/bgzip-go@latest
```

To build from a local checkout, run `go build ./cmd/bgzip-go` or install with `go install ./cmd/bgzip-go`. Both the library and the CLI support `CGO_ENABLED=0`.

## Command-line usage

```sh
# Compress with four workers and build variants.vcf.gz.gzi in the same pass.
bgzip-go -@ 4 -i variants.vcf

# Verify the blocks, checksums and final EOF marker.
bgzip-go -t variants.vcf.gz

# Read 4 KiB starting at byte 65530 of the original VCF.
bgzip-go -b 65530 -s 4096 variants.vcf.gz > region.txt

# Rebuild an index with four workers.
bgzip-go -r -@ 4 -I rebuilt.gzi variants.vcf.gz

# Read and write standard streams.
cat variants.vcf | bgzip-go -l 1 -c | bgzip-go -dc > restored.vcf
```

File operations keep the input. Use `-o FILE` to name the output and `-f` to replace an existing output. Replacing a regular file preserves its permission bits. If the compressed output already has a default `.gzi` index, use `-fi` to replace both files together. For compressed data on stdout, use `-i -I FILE` to choose an index path. Run `bgzip-go -h` for all options.

## Go usage

This example compresses a short table, builds its index, and reads back a row by its uncompressed byte offset.

```go
package main

import (
	"bytes"
	"fmt"
	"io"

	"github.com/shenwei356/bgzip"
)

func main() {
	var compressed bytes.Buffer
	w, err := bgzip.NewWriter(&compressed, -1, 2)
	check(err)
	check(w.EnableIndex())
	_, err = io.WriteString(w, "sample\tposition\nA\t42\n")
	check(err)
	check(w.Close())

	r, err := bgzip.NewReader(bytes.NewReader(compressed.Bytes()), 1)
	check(err)
	defer r.Close()
	check(r.SeekOffset(w.Index(), 16))
	row, err := io.ReadAll(r)
	check(err)
	fmt.Print(string(row))
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
```

- For streaming copies, use `io.Copy(w, src)` to compress and `io.Copy(dst, r)` to decompress. `Writer.ReadFrom` fills encoder buffers directly, and `Reader.WriteTo` writes verified blocks to the destination. Pass the error from `io.Copy` to `w.CloseWithError(err)` and check its return value. It writes the EOF marker only on success. `Flush` makes buffered data available while keeping the stream open. The caller owns the underlying file.
- When decompressing a regular file with multiple workers, `Reader.WriteTo` can use an extra 1 MiB of buffering after 512 KiB of consecutive stored (uncompressed) blocks. This overlaps file reads with output writes.
- For random access, give the reader an `io.ReadSeeker`, such as an `*os.File`. Use `Reader.Tell` to save a `VirtualOffset` and `Reader.SeekVirtual` to restore it on the same compressed file. A virtual offset encodes a block address and a byte position within that block.
- For offsets measured in the original data, use `Reader.SeekOffset` with an `Index`. Call `Index.WriteTo` to save an index or `ReadIndex` to load it. To rebuild one, use `BuildIndex` for a sequential scan or `BuildIndexWithThreads` to validate blocks in parallel. The index occupies 8 bytes plus 16 bytes for each data block after the first. Recompressing a file can change block addresses and requires a matching index.
- Sequential reading accepts a stream ending after a complete data block and skips embedded empty members. Use `Reader.Verify` on a newly opened stream to also require the standard final EOF marker. Reading a truncated block or a block with a bad checksum returns an error.

### Random reads with a .gzi index

Pass the open BGZF file and its `.gzi` file to `copyRanges`. It loads the index once and copies three 4 KiB ranges in the requested order. Each offset counts bytes from the start of the uncompressed data. The input for this example must contain at least 135,168 uncompressed bytes.

```go
func copyRanges(dst io.Writer, src io.ReadSeeker, gzi io.Reader) error {
	index, err := bgzip.ReadIndex(gzi)
	if err != nil {
		return err
	}
	r, err := bgzip.NewReader(src, 1)
	if err != nil {
		return err
	}
	defer r.Close()

	for _, offset := range []int64{131072, 0, 65000} {
		if err := r.SeekOffset(index, offset); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, r, 4096); err != nil {
			return err
		}
	}
	return nil
}
```

## Compatibility

The test suite covers the BGZF block size limit, cross-block reads, short input and output, and concurrent workers. The interoperability harness compresses a multi-block fixture with each of bgzip-go, HTSlib and biogo, then decodes each artifact with all three readers and compares the recovered bytes with the original. It also checks indexed slices and exchanges rebuilt indexes between Go and HTSlib.

For an empty BGZF stream, bgzip-go writes an eight-byte `.gzi` containing a zero entry count. HTSlib `bgzip 1.23-7-g5d03b0ba` on our test machine wrote the maximum unsigned 64-bit count for this case. Loading that index returns an error. Replace that index with `bgzip-go -f -r empty.bgz` to enable indexed reads.

## Performance

| Workload | Input | bgzip-go | HTSlib | biogo/hts |
|---|---|---:|---:|---:|
| Compress, level 1, four workers (MiB/s) | FASTA | 728.3 | **764.8** | 598.7 |
| Compress, level 1, four workers (MiB/s) | FASTQ | **486.5** | 287.5 | 394.6 |
| Compress, level 6, four workers (MiB/s) | FASTA | **414.9** | 33.7 | 333.7 |
| Compress, level 6, four workers (MiB/s) | FASTQ | **244.7** | 122.3 | 221.9 |
| Level 6 output as a fraction of input | FASTA | 31.26% | **27.26%** | 32.00% |
| Level 6 output as a fraction of input | FASTQ | 49.37% | **48.09%** | 49.99% |
| Level 6 compression peak RSS, four workers (MiB) | FASTA | **9.3** | 11.8 | 11.3 |
| Level 6 compression peak RSS, four workers (MiB) | FASTQ | 10.3 | 12.0 | **9.7** |
| Decompress, one worker (MiB/s) | FASTA | 271.0 | **473.3** | 196.7 |
| Decompress, one worker (MiB/s) | FASTQ | 219.9 | **349.0** | 160.5 |
| Decompress, four workers (MiB/s) | FASTA | 807.9 | **1,454.4** | 536.7 |
| Decompress, four workers (MiB/s) | FASTQ | 564.7 | **655.3** | 391.6 |
| Random 4 KiB reads, one worker (queries/s) | FASTA | 4,057 | **8,691** | 3,018 |
| Random 4 KiB reads, one worker (queries/s) | FASTQ | 3,504 | **8,424** | 2,494 |
| Random read P95 latency (µs) | FASTA | 407.4 | **201.3** | 568.8 |
| Random read P95 latency (µs) | FASTQ | 467.3 | **201.8** | 672.5 |
| Rebuild the .gzi index with `-@ 4` (MiB/s) | FASTA | **917.6** | 618.8 | — |

For the index rebuild, bgzip-go used four workers. The tested HTSlib version runs `bgzip -r` on one thread even with `-@ 4`.

Values are medians of five interleaved runs on an AMD Ryzen 7 PRO 6850U with warm tmpfs files. The inputs were 52.3 MiB of LexicMap reference FASTA and 8.4 MiB of generated FASTQ (32,768 reads of 128 bases each). For each input, all three decoders read the same HTSlib-compressed stream. The Go binaries used Go 1.27.4 and biogo/hts v1.4.5 was the Go baseline. The C command was HTSlib `1.23-7-g5d03b0ba` with libdeflate, while the random-read driver linked the locally installed `1.22.1-15-gf4165e9a-dirty` library.

The full report includes min–max ranges, generated FASTQ, 8 MiB and 128 MiB of incompressible data, and FASTA index rebuilds with `-@ 1` and `-@ 4`. [Full results](bench/results/summary.md) · [Reproduction commands and workloads](bench/README.md) · [Raw measurements](bench/results/runs.csv)

## License

[MIT License](LICENSE)
