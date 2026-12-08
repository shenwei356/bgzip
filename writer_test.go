package bgzip

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math/rand"
	"reflect"
	"testing"
)

// TestWriterRoundTrip checks the public write path with an independent gzip decoder.
func TestWriterRoundTrip(t *testing.T) {
	data := make([]byte, 7*blockSize+7)
	rand.New(rand.NewSource(42)).Read(data)
	for _, level := range []int{-1, 0, 1, 6, 9} {
		var serial []byte
		for _, threads := range []int{1, 2, 5} {
			var dst bytes.Buffer
			w, err := NewWriter(&dst, level, threads)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.EnableIndex(); err != nil {
				t.Fatal(err)
			}
			for start := 0; start < len(data); {
				end := min(start+713, len(data))
				n, err := w.Write(data[start:end])
				if err != nil || n != end-start {
					t.Fatal(n, err)
				}
				start = end
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if !bytes.HasSuffix(dst.Bytes(), eofBlock) {
				t.Fatal("missing EOF")
			}
			if serial == nil {
				serial = dst.Bytes()
			} else if !bytes.Equal(serial, dst.Bytes()) {
				t.Fatal("thread count changed block order or content")
			}
			r, err := gzip.NewReader(&dst)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("level %d threads %d: round trip: %v", level, threads, err)
			}
			if n := len(w.Index().Entries); n != 7 {
				t.Fatalf("got %d entries", n)
			}
		}
	}
}

func TestWriterFlushIndex(t *testing.T) {
	var dst bytes.Buffer
	w, _ := NewWriter(&dst, -1, 4)
	if err := w.EnableIndex(); err != nil {
		t.Fatal(err)
	}
	var want []Entry
	var size uint64
	for _, s := range []int{200, 0, 2*blockSize + 7, 3, 4 * blockSize, 1} {
		blockStart := dst.Len()
		if _, err := w.Write(make([]byte, s)); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		// Derive expected offsets from an independent single-member gzip reader.
		input := bytes.NewReader(dst.Bytes()[blockStart:])
		for input.Len() > 0 {
			if size > 0 {
				want = append(want, Entry{Compressed: uint64(dst.Len() - input.Len()), Uncompressed: size})
			}
			r, err := gzip.NewReader(input)
			if err != nil {
				t.Fatal(err)
			}
			r.Multistream(false)
			n, err := io.Copy(io.Discard, r)
			if err != nil {
				t.Fatal(err)
			}
			size += uint64(n)
		}
	}
	if err := w.EnableIndex(); err == nil {
		t.Fatal("late EnableIndex succeeded")
	}
	if w.Index() != nil {
		t.Fatal("index published before close")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, w.Index().Entries) {
		t.Fatal(w.Index().Entries, want)
	}
	if _, err := w.Write(nil); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
}

type shortSink struct{}

func (shortSink) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestWriterDestinationError(t *testing.T) {
	for _, threads := range []int{1, 4} {
		for _, size := range []int{0, 2, 8 * blockSize} {
			w, _ := NewWriter(shortSink{}, -1, threads)
			if err := w.EnableIndex(); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write(make([]byte, size))
			if err := w.Close(); !errors.Is(err, io.ErrShortWrite) {
				t.Fatal(err)
			}
			if w.Index() != nil {
				t.Fatal("index published after short write")
			}
		}
	}
}

func TestEmptyWriter(t *testing.T) {
	var dst bytes.Buffer
	w, _ := NewWriter(&dst, 6, 4)
	if err := w.EnableIndex(); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil || dst.Len() != 0 {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil || !bytes.Equal(dst.Bytes(), eofBlock) || len(w.Index().Entries) != 0 {
		t.Fatal(err)
	}
}

func TestWriterCloseWithError(t *testing.T) {
	cause := errors.New("input interrupted")
	plain := bytes.Repeat([]byte("ACGT"), blockSize+1)
	for _, threads := range []int{1, 4} {
		var dst bytes.Buffer
		w, err := NewWriter(&dst, 1, threads)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.EnableIndex(); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := w.CloseWithError(cause); err != cause {
			t.Fatal(err)
		}
		if err := w.Close(); err != cause || w.Index() != nil {
			t.Fatalf("close after interruption: %v, index %v", err, w.Index())
		}
		if _, err := w.Write(plain); err != io.ErrClosedPipe {
			t.Fatalf("write after close: %v", err)
		}
		// Only complete, already submitted blocks should reach the destination.
		r, err := NewReader(&dst, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, plain[:4*blockSize]) {
			t.Fatalf("read %d bytes after interruption: %v", len(got), err)
		}
		if err := r.Verify(); err == nil {
			t.Fatal("interrupted stream has a final EOF marker")
		}
		r.Close()
	}
}

// failAfterBlock allows one successful write before failing. Any further
// destination calls expose a writer that continued after a failed block.
type failAfterBlock struct{ calls int }

func (dst *failAfterBlock) Write(p []byte) (int, error) {
	dst.calls++
	if dst.calls == 1 {
		return len(p), nil
	}
	return 0, io.ErrClosedPipe
}

func TestOrderedWriterStopsAtError(t *testing.T) {
	dst := new(failAfterBlock)
	w, _ := NewWriter(dst, 1, 4)
	if err := w.EnableIndex(); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(make([]byte, 10*blockSize))
	if err := w.Flush(); err != io.ErrClosedPipe {
		t.Fatal(err)
	}
	if err := w.Close(); err != io.ErrClosedPipe || dst.calls != 2 || w.Index() != nil {
		t.Fatal(err, dst.calls)
	}
}

// finalRead returns the last payload and its terminal error in the same Read.
type finalRead struct {
	data []byte
	err  error
}

func (r *finalRead) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestWriterReadFrom(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789"), blockSize)
	for _, threads := range []int{1, 4} {
		for _, terminal := range []error{io.EOF, io.ErrUnexpectedEOF} {
			var dst bytes.Buffer
			w, _ := NewWriter(&dst, 6, threads)
			if err := w.EnableIndex(); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte("prefix")); err != nil {
				t.Fatal(err)
			}
			n, err := w.ReadFrom(&finalRead{body, terminal})
			if n != int64(len(body)) || (terminal == io.EOF && err != nil) || (terminal != io.EOF && err != terminal) {
				t.Fatal(n, err)
			}
			if _, err := w.Write([]byte("tail")); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := w.ReadFrom(bytes.NewReader(nil)); err != io.ErrClosedPipe {
				t.Fatal(err)
			}
			rebuilt, err := BuildIndex(bytes.NewReader(dst.Bytes()))
			if err != nil || !reflect.DeepEqual(w.Index(), rebuilt) {
				t.Fatal(err)
			}
			dec, err := gzip.NewReader(&dst)
			if err != nil {
				t.Fatal(err)
			}
			p, err := io.ReadAll(dec)
			if err != nil || !bytes.Equal(p, bytes.Join([][]byte{[]byte("prefix"), body, []byte("tail")}, nil)) {
				t.Fatal("incorrect ReadFrom output", err)
			}
		}
	}
}
