// Command driver supplies biogo stream operations and comparable 4 KiB range queries.
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/biogo/hts/bgzf"
	bgzip "github.com/shenwei356/bgzip"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 4 {
		return errors.New("usage: driver {compress|decompress} level threads, or {go-query|biogo-query} bgzf timings")
	}
	switch op := os.Args[1]; op {
	case "compress", "decompress":
		level, err := strconv.Atoi(os.Args[2])
		if err != nil {
			return err
		}
		threads, err := strconv.Atoi(os.Args[3])
		if err != nil {
			return err
		}
		if op == "compress" {
			w, err := bgzf.NewWriterLevel(os.Stdout, level, threads)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, os.Stdin)
			return errors.Join(err, w.Close())
		}
		r, err := bgzf.NewReader(os.Stdin, threads)
		if err != nil {
			return err
		}
		_, err = io.Copy(os.Stdout, r)
		return errors.Join(err, r.Close())
	case "go-query", "biogo-query":
		return queries(op, os.Args[2], os.Args[3])
	default:
		return fmt.Errorf("unknown operation %q", op)
	}
}

// loadOffsets reads the HTSlib index used to translate raw offsets for biogo.Seek.
func loadOffsets(r io.Reader) ([][2]uint64, error) {
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	// The benchmark produces this file itself. Read entries incrementally.
	entries := [][2]uint64{{0, 0}}
	for i := uint64(0); i < n; i++ {
		var pair [2]uint64
		if err := binary.Read(r, binary.LittleEndian, &pair); err != nil {
			return nil, err
		}
		entries = append(entries, pair)
	}
	return entries, nil
}

// queries times the lookup, seek and complete read, excluding output and setup.
func queries(op, path, log string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	idx, err := os.Open(path + ".gzi")
	if err != nil {
		return err
	}
	defer idx.Close()
	var seek func(int64) error
	var r io.ReadCloser
	if op == "go-query" {
		index, err := bgzip.ReadIndex(idx)
		if err != nil {
			return err
		}
		reader, err := bgzip.NewReader(f, 1)
		if err != nil {
			return err
		}
		r = reader
		seek = func(offset int64) error { return reader.SeekOffset(index, offset) }
	} else {
		entries, err := loadOffsets(bufio.NewReader(idx))
		if err != nil {
			return err
		}
		reader, err := bgzf.NewReader(f, 1)
		if err != nil {
			return err
		}
		r = reader
		seek = func(offset int64) error {
			i := sort.Search(len(entries), func(i int) bool { return entries[i][1] > uint64(offset) }) - 1
			block := entries[i]
			return reader.Seek(bgzf.Offset{File: int64(block[0]), Block: uint16(uint64(offset) - block[1])})
		}
	}
	defer r.Close()
	timings, err := os.Create(log)
	if err != nil {
		return err
	}
	defer timings.Close()
	out := bufio.NewWriter(timings)
	var data [4096]byte
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		offset, err := strconv.ParseInt(input.Text(), 10, 64)
		if err != nil || offset < 0 {
			return fmt.Errorf("invalid query %q", input.Text())
		}
		start := time.Now()
		if err = seek(offset); err != nil {
			return err
		}
		if _, err = io.ReadFull(r, data[:]); err != nil {
			return err
		}
		elapsed := time.Since(start)
		if _, err = fmt.Fprintln(out, elapsed.Nanoseconds()); err != nil {
			return err
		}
		if _, err = os.Stdout.Write(data[:]); err != nil {
			return err
		}
	}
	return errors.Join(input.Err(), out.Flush())
}
