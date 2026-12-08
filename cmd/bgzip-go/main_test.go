package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFilesAndPipes(t *testing.T) {
	input := filepath.Join(t.TempDir(), "reads")
	data := bytes.Repeat([]byte("example\n"), 30000)
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-i", "-@2", input}, {"-t", input + ".gz"}} {
		if err := run(args, nil, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if err := run([]string{"-d", input + ".gz"}, nil, io.Discard); err == nil {
		t.Fatal("overwrote existing output")
	}
	rangeRead := []string{"-b", "65276", "-s", "21", input + ".gz"}
	var out bytes.Buffer
	if err := run(rangeRead, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data[65276:65297]) {
		t.Fatalf("incorrect cross-block range %q", &out)
	}
	if err := os.Remove(input + ".gz.gzi"); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-r", "-@", "4", input + ".gz"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(rangeRead, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data[65276:65297]) {
		t.Fatal("incorrect rebuilt index")
	}
	if err := run([]string{"-df", input + ".gz"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(input); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("round trip: %v", err)
	}
	var compressed, plain bytes.Buffer
	if err := run([]string{"--threads", "2", "-"}, bytes.NewReader(data), &compressed); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-dc"}, &compressed, &plain); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain.Bytes(), data) {
		t.Fatal("pipe round trip failed")
	}
}

func TestRejectAliasesAndPreserveOutput(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "src.gz")
	alias := filepath.Join(dir, "hardlink")
	if err := os.WriteFile(input, []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(input, alias); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-fo", alias, input}, nil, io.Discard); err == nil {
		t.Fatal("accepted input alias")
	}
	link := filepath.Join(dir, "symlink")
	if err := os.Symlink(input, link); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-r", "-f", "-I", link, input}, nil, io.Discard); err == nil {
		t.Fatal("accepted input alias as index")
	}
	out := filepath.Join(dir, "prior")
	if err := os.WriteFile(out, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-dfo", out, input}, nil, io.Discard); err == nil {
		t.Fatal("accepted truncated input")
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != "keep" {
		t.Fatalf("existing output changed: %q %v", got, err)
	}
	if err := run([]string{"--test", input}, nil, io.Discard); err == nil {
		t.Fatal("verification accepted invalid data")
	}
	if err := run([]string{"-if", "-I", out, "-o", out, input}, nil, io.Discard); err == nil {
		t.Fatal("accepted output alias")
	}
}

// failReader returns a read error after some bytes have already been processed.
type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("failed input read") }

func TestFailedCompression(t *testing.T) {
	out := filepath.Join(t.TempDir(), "test.gz")
	err := run([]string{"-i", "-o", out}, io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{'X'}, 100000)), failReader{}), io.Discard)
	if err == nil {
		t.Fatal("accepted failed input read")
	}
	for _, name := range []string{out, out + ".gzi"} {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("published %s, stat returned %v", name, err)
		}
	}
}

func TestInterruptedCompressionToStdout(t *testing.T) {
	var out bytes.Buffer
	data := bytes.Repeat([]byte("ACGT"), 40000)
	err := run([]string{"-c", "-@4"}, io.MultiReader(bytes.NewReader(data), failReader{}), &out)
	if err == nil || err.Error() != "failed input read" {
		t.Fatalf("compression returned %v", err)
	}
	if err := run([]string{"-t"}, bytes.NewReader(out.Bytes()), io.Discard); err == nil {
		t.Fatal("verified the output of an interrupted compression")
	}
}

func TestRecompressWithExistingIndex(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "reads.bgz")
	idx := out + ".gzi"
	old := bytes.Repeat([]byte("ACGT"), 50000)
	if err := run([]string{"-i", "-o", out}, bytes.NewReader(old), io.Discard); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("new reads\n"), 25000)
	otherIndex := filepath.Join(dir, "other.gzi")
	// Replacing another hard link to the index would leave the default one stale.
	if err := os.Link(idx, otherIndex); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{{"-f"}, {"-fi", "-I", otherIndex}} {
		err := run(append(flags, "-o", out), bytes.NewReader(data), io.Discard)
		if err == nil || !strings.Contains(err.Error(), idx) {
			t.Fatalf("expected a diagnostic naming the stale index, got %v", err)
		}
	}
	checkRange := func(want []byte) {
		t.Helper()
		var got bytes.Buffer
		if err := run([]string{"-b", "65278", "-s", "8", out}, nil, &got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), want[65278:65286]) {
			t.Fatalf("indexed read returned %q, want %q", got.Bytes(), want[65278:65286])
		}
	}
	checkRange(old)
	// Explicitly naming the same directory entry also updates the default index.
	if err := run([]string{"-fi", "-I", dir + "/./reads.bgz.gzi", "-o", out}, bytes.NewReader(data), io.Discard); err != nil {
		t.Fatal(err)
	}
	checkRange(data)
}

func TestIndexAppearsDuringCompression(t *testing.T) {
	out := filepath.Join(t.TempDir(), "reads.bgz")
	if err := os.WriteFile(out, []byte("prior data"), 0600); err != nil {
		t.Fatal(err)
	}
	src, feed := io.Pipe()
	defer feed.Close()
	done := make(chan error, 1)
	go func() {
		defer src.Close()
		done <- run([]string{"-fo", out}, src, io.Discard)
	}()
	// The first write returns once the CLI has begun reading input.
	if _, err := feed.Write([]byte("new data")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out+".gzi", []byte("new index"), 0600); err != nil {
		t.Fatal(err)
	}
	feed.Close()
	if err := <-done; err == nil {
		t.Fatal("published data with an index created during compression")
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != "prior data" {
		t.Fatalf("prior output: %q, %v", got, err)
	}
}

func TestRollbackOnIndexPublicationFailure(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "data")
	if err := os.WriteFile(name, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := stage(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer data.cleanup()
	if _, err := data.file.WriteString("new"); err != nil {
		t.Fatal(err)
	}
	idx, err := stage(name+".gzi", false)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.cleanup()
	// Another process creates the planned new index during compression.
	if err := os.WriteFile(idx.name, []byte("other index"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := publish([]*stagedFile{data, idx}); err == nil {
		t.Fatal("clobbered the other process's index")
	}
	for path, want := range map[string]string{name: "old", idx.name: "other index"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", path, got, err)
		}
	}
}

func TestRedirectedInputAlias(t *testing.T) {
	name := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(name, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := run([]string{"-fo", name}, f, io.Discard); err == nil {
		t.Fatal("replaced redirected stdin")
	}
	if err := run([]string{"-c", name}, nil, f); err == nil {
		t.Fatal("accepted input aliased to stdout")
	}
}
