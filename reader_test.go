package bgzip

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
)

// testMember constructs a BGZF block independently with the standard library.
func testMember(t *testing.T, plain []byte) []byte {
	t.Helper()
	var payload bytes.Buffer
	w, err := flate.NewWriter(&payload, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	// Insert other extra fields on both sides of BC.
	header := []byte{31, 139, 8, 4, 0, 0, 0, 0, 0, 255, 16, 0, 'X', 'Y', 1, 0, 9, 'B', 'C', 2, 0, 0, 0, 'Q', 'R', 1, 0, 9}
	size := len(header) + payload.Len() + 8
	if size > maxBlockSize {
		t.Fatal("test frame too large")
	}
	binary.LittleEndian.PutUint16(header[21:], uint16(size-1))
	frame := append(header, payload.Bytes()...)
	frame = binary.LittleEndian.AppendUint32(frame, crc32.ChecksumIEEE(plain))
	return binary.LittleEndian.AppendUint32(frame, uint32(len(plain)))
}

func TestReaderVirtualOffsets(t *testing.T) {
	plain := bytes.Repeat([]byte("01234567"), 8192)
	a, b := testMember(t, plain), testMember(t, []byte("tail"))
	stream := bytes.Join([][]byte{a, eofBlock, b, eofBlock}, nil)
	for _, threads := range []int{1, 4} {
		r, err := NewReader(bytes.NewReader(stream), threads)
		if err != nil {
			t.Fatal(err)
		}
		if r.Tell() != 0 {
			t.Fatal("initial offset")
		}
		out := make([]byte, len(plain))
		if _, err = io.ReadFull(r, out); err != nil || !bytes.Equal(out, plain) {
			t.Fatalf("read full block: %v", err)
		}
		if r.Tell() != VirtualOffset(len(a))<<16 {
			t.Fatalf("bad boundary offset %v", r.Tell())
		}
		for _, vo := range []VirtualOffset{65535, 2, VirtualOffset(len(a)) << 16, VirtualOffset(len(a)+len(eofBlock))<<16 | 1} {
			if err = r.SeekVirtual(vo); err != nil {
				t.Fatal(err)
			}
			want := []byte("tail")
			if vo < 65536 {
				want = append(append([]byte(nil), plain[int(vo):]...), want...)
			} else if uint16(vo) > 0 {
				want = want[1:]
			}
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("seek/read %v: %d bytes, %v", vo, len(got), err)
			}
		}
		if err = r.SeekVirtual(VirtualOffset(len(stream)+1) << 16); err == nil {
			t.Fatal("accepted out of range seek")
		}
		if err = r.SeekVirtual(0); err != nil {
			t.Fatal(err)
		}
		if err = r.Verify(); err != nil {
			t.Fatal(err)
		}
		if err = r.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err = r.Read(out); err != io.ErrClosedPipe {
			t.Fatalf("read after close: %v", err)
		}
	}
}

func TestReaderIntegrity(t *testing.T) {
	block := testMember(t, []byte("hello"))
	badCRC := append([]byte(nil), block...)
	badCRC[len(badCRC)-8] ^= 1
	badSize := append([]byte(nil), block...)
	badSize[len(badSize)-4]++
	badSubfield := append([]byte(nil), block...)
	badSubfield[19] = 255
	missingBC := append([]byte(nil), block...)
	missingBC[17] = 'X'
	for _, payload := range [][]byte{block[:5], block[:20], block[:len(block)-1], badCRC, badSize, badSubfield, missingBC} {
		r, _ := NewReader(iotest.OneByteReader(bytes.NewReader(payload)), 2)
		if _, err := io.ReadAll(r); err == nil {
			t.Fatal("accepted bad block")
		}
		r.Close()
	}
	r, _ := NewReader(iotest.OneByteReader(bytes.NewReader(block)), 2)
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "hello" {
		t.Fatalf("read without EOF: %q %v", got, err)
	}
	if err = r.Verify(); err == nil {
		t.Fatal("accepted missing EOF marker")
	}
	r.Close()
	if _, err := NewReader(nil, 1); err == nil {
		t.Fatal("accepted nil input")
	}
	if _, err := NewReader(bytes.NewReader(nil), 0); err == nil {
		t.Fatal("accepted zero threads")
	}
}

// Leaving the pipe open must not stop the consumer from reading one frame,
// seeking on seekable sources, or releasing its decoder buffers early.
func TestReaderPipeClose(t *testing.T) {
	block := testMember(t, []byte("ready"))
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	go func() { pw.Write(block) }()
	r, _ := NewReader(pr, 4)
	var p [5]byte
	if _, err := io.ReadFull(r, p[:]); err != nil || string(p[:]) != "ready" {
		t.Fatalf("%q %v", p, err)
	}
	if err := r.SeekVirtual(1); err == nil {
		t.Fatal("pipe accepted seek")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

// storedMember constructs a stored DEFLATE block with optional following blocks.
func storedMember(plain []byte, final bool, suffix []byte, decoded []byte) []byte {
	frame := bytes.Clone(eofBlock[:18])
	n := uint16(len(plain))
	// Stored blocks ignore the high five padding bits.
	header := byte(0xf8)
	if final {
		header |= 1
	}
	frame = append(frame, header, byte(n), byte(n>>8), byte(^n), byte(^n>>8))
	frame = append(frame, plain...)
	frame = append(frame, suffix...)
	frame = binary.LittleEndian.AppendUint32(frame, crc32.ChecksumIEEE(decoded))
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(decoded)))
	binary.LittleEndian.PutUint16(frame[16:18], uint16(len(frame)-1))
	return frame
}

func TestStoredMember(t *testing.T) {
	plain := []byte("literal data")
	prefix := testMember(t, []byte("prefix"))
	for _, tc := range []struct {
		name   string
		final  bool
		suffix []byte
		want   string
	}{
		{"final stored", true, nil, "literal data"},
		{"final empty fixed", false, []byte{3, 0}, "literal data"},
		{"second stored block", false, []byte{1, 1, 0, 254, 255, '!'}, "literal data!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := storedMember(plain, tc.final, tc.suffix, []byte(tc.want))
			flips := []int{-1, 19, 21, 24, len(frame) - 8, len(frame) - 4}
			if !tc.final {
				flips = append(flips, 23+len(plain)) // damage the next block header
			}
			for _, flip := range flips {
				block := bytes.Clone(frame)
				if flip >= 0 {
					block[flip] ^= 1
				}
				// Alternate frame types to exercise slot reuse.
				stream := bytes.Join([][]byte{prefix, block, prefix, eofBlock}, nil)
				for _, workers := range []int{1, 4} {
					r, _ := NewReader(bytes.NewReader(stream), workers)
					var out bytes.Buffer
					count, err := r.WriteTo(&out)
					if flip == -1 {
						if err != nil || out.String() != "prefix"+tc.want+"prefix" {
							t.Fatal(out.String(), err)
						}
					} else if err == nil || out.String() != "prefix" {
						t.Fatalf("corruption at %d: delivered %q, err %v", flip, out.String(), err)
					}
					if count != int64(out.Len()) {
						t.Fatalf("reported %d for %d bytes", count, out.Len())
					}
					r.Close()
				}
			}
		})
	}
}

// limitedSink accepts exactly left bytes, then reports a short write.
type limitedSink struct{ left int }

func (w *limitedSink) Write(p []byte) (int, error) {
	n := min(len(p), w.left)
	w.left -= n
	return n, nil
}

func TestBulkFileReadAfterShortWrite(t *testing.T) {
	var stream, plain bytes.Buffer
	var offsets []VirtualOffset
	for i := 0; i < 40; i++ {
		offsets = append(offsets, VirtualOffset(stream.Len())<<16)
		p := bytes.Repeat([]byte{byte(i), byte(i + 40)}, blockSize/2)
		if i >= 12 && i < 16 {
			// Switch back to parallel inflate while file prefetch is active.
			stream.Write(testMember(t, p))
		} else {
			stream.Write(storedMember(p, false, []byte{3, 0}, p))
		}
		plain.Write(p)
	}
	stream.Write(eofBlock)
	path := filepath.Join(t.TempDir(), "stored.bgz")
	if err := os.WriteFile(path, stream.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := NewReader(f, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	const stop = 19*blockSize + 47
	if n, err := r.WriteTo(&limitedSink{stop}); n != stop || err != io.ErrShortWrite || r.Tell() != offsets[19]|47 {
		t.Fatalf("short write at %v: %d, %v", r.Tell(), n, err)
	}
	got := make([]byte, blockSize)
	if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, plain.Bytes()[stop:stop+len(got)]) {
		t.Fatalf("resuming after short write: %v", err)
	}
	for _, block := range []int{30, 2} {
		if err := r.SeekVirtual(offsets[block] | 11); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, plain.Bytes()[block*blockSize+11:block*blockSize+11+len(got)]) {
			t.Fatalf("seek to block %d: %v", block, err)
		}
	}
	// Close with a background read outstanding, then reuse the caller's file.
	if _, err := r.WriteTo(&limitedSink{stop}); err != io.ErrShortWrite {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(f, got[:18]); err != nil || !bytes.Equal(got[:18], stream.Bytes()[:18]) {
		t.Fatalf("reading file after closing reader: %v", err)
	}
}

// TestReaderResumeAfterShortWrite verifies that direct block writes commit only
// accepted bytes, and that seeking discards prefetched bytes and errors.
func TestReaderResumeAfterShortWrite(t *testing.T) {
	first := testMember(t, []byte("first"))
	second := testMember(t, []byte("second"))
	bad := bytes.Clone(first)
	bad[len(bad)-8] ^= 1
	r, _ := NewReader(bytes.NewReader(bytes.Join([][]byte{first, second, bad, eofBlock}, nil)), 4)
	defer r.Close()
	n, err := r.WriteTo(shortSink{})
	if err != io.ErrShortWrite || n != 4 || r.Tell() != 4 {
		t.Fatal(n, err, r.Tell())
	}
	var last [1]byte
	if n, err := r.Read(last[:]); n != 1 || err != nil || last[0] != 't' {
		t.Fatal(n, err, last)
	}
	if err := r.SeekVirtual(VirtualOffset(len(first))<<16 | 1); err != nil {
		t.Fatal(err)
	}
	var suffix bytes.Buffer
	if _, err := r.WriteTo(&suffix); err == nil || suffix.String() != "econd" {
		t.Fatal(suffix.String(), err)
	}
	if err := r.SeekVirtual(0); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, last[:]); err != nil || last[0] != 'f' {
		t.Fatal(last, err)
	}
}

// Seek while future blocks may still be decoding, then verify a range long
// enough to roll over several slots from the new position.
func TestReaderSeekDuringPrefetch(t *testing.T) {
	var stream, plain bytes.Buffer
	var offsets []VirtualOffset
	for i := 0; i < 12; i++ {
		off := VirtualOffset(stream.Len()) << 16
		offsets = append(offsets, off)
		data := bytes.Repeat([]byte{byte(i)}, blockSize)
		stream.Write(testMember(t, data))
		plain.Write(data)
	}
	stream.Write(eofBlock)
	r, err := NewReader(bytes.NewReader(stream.Bytes()), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := make([]byte, 3*blockSize+2)
	for _, block := range []int{0, 7, 2, 5, 1, 8, 3} {
		if err := r.SeekVirtual(offsets[block] | 17); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(r, got); err != nil {
			t.Fatal(err)
		}
		start := block*blockSize + 17
		if !bytes.Equal(got, plain.Bytes()[start:start+len(got)]) {
			t.Fatalf("stale prefetched block after seeking to block %d", block)
		}
	}
}
