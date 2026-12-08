package bgzip

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"reflect"
	"testing"
)

func TestIndexBuildAndSeek(t *testing.T) {
	full := bytes.Repeat([]byte("A"), maxBlockSize)
	a, b := testMember(t, full), testMember(t, []byte("tail"))
	stream := bytes.Join([][]byte{eofBlock, a, eofBlock, b, eofBlock}, nil)
	idx, err := BuildIndex(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	start := uint64(len(a) + 2*len(eofBlock))
	want := []Entry{{Compressed: start, Uncompressed: maxBlockSize}}
	if !reflect.DeepEqual(idx.Entries, want) {
		t.Fatalf("index %v", idx)
	}
	plain := append(full, []byte("tail")...)
	r, _ := NewReader(bytes.NewReader(stream), 4)
	defer r.Close()
	for _, offset := range []int{3, maxBlockSize - 1, maxBlockSize, maxBlockSize + 1, len(plain), 0} {
		if err = r.SeekOffset(idx, int64(offset)); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, plain[offset:]) {
			t.Fatalf("read at %d: %d bytes %v", offset, len(got), err)
		}
	}
	for _, offset := range []int64{-1, int64(len(plain) + 1), 1 << 40} {
		if err = r.SeekOffset(idx, offset); err == nil {
			t.Fatalf("bad offset %d", offset)
		}
	}
	r2, _ := NewReader(bytes.NewReader(a), 1)
	defer r2.Close()
	if err = r2.SeekOffset(&Index{}, maxBlockSize); err != nil {
		t.Fatal(err)
	}
	if _, err = r2.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("EOF at 65536: %v", err)
	}
}

func TestIndexEncoding(t *testing.T) {
	idx := &Index{Entries: []Entry{{93, 65536}, {128, 65537}}}
	var encoded bytes.Buffer
	bw := bufio.NewWriter(&encoded)
	bw.WriteString("prefix")
	n, err := idx.WriteTo(bw)
	if err != nil || n != 40 {
		t.Fatalf("write: %d, %v", n, err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(encoded.Bytes(), []byte("prefix")) {
		t.Fatal("lost buffered bytes")
	}
	payload := encoded.Bytes()[6:]
	got, err := ReadIndex(bytes.NewReader(payload))
	if err != nil || !reflect.DeepEqual(got, idx) {
		t.Fatalf("load %v %v", got, err)
	}
	var huge [8]byte
	binary.LittleEndian.PutUint64(huge[:], ^uint64(0))
	for _, bad := range [][]byte{payload[:10], append(append([]byte{}, payload...), 1), huge[:], make([]byte, 2)} {
		if _, err := ReadIndex(bytes.NewReader(bad)); err == nil {
			t.Fatalf("accepted malformed .gzi length %d", len(bad))
		}
	}
	if _, err := (&Index{Entries: []Entry{{1, 2}, {2, 2}}}).WriteTo(io.Discard); err == nil {
		t.Fatal("wrote a nonmonotone index")
	}
	idx, err = BuildIndex(bytes.NewReader(eofBlock))
	if err != nil || len(idx.Entries) != 0 {
		t.Fatalf("empty index %v %v", idx, err)
	}
	encoded.Reset()
	if n, err = idx.WriteTo(&encoded); n != 8 || err != nil || !bytes.Equal(encoded.Bytes(), make([]byte, 8)) {
		t.Fatal("bad empty index")
	}
}

func TestBuildIndexWithThreads(t *testing.T) {
	block := testMember(t, bytes.Repeat([]byte("ACGT"), 8192))
	stream := bytes.Join([][]byte{eofBlock, bytes.Repeat(block, 4), eofBlock, block, eofBlock}, nil)
	want, err := BuildIndex(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	got, err := BuildIndexWithThreads(bytes.NewReader(stream), 4)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("parallel index %v, want %v, err %v", got, want, err)
	}
	// Damage the CRC of a later block, after earlier entries are available.
	stream[len(stream)-len(eofBlock)-8] ^= 1
	if got, err := BuildIndexWithThreads(bytes.NewReader(stream), 4); err == nil || got != nil {
		t.Fatalf("returned an index for corrupt data: %v, %v", got, err)
	}
	if _, err := BuildIndexWithThreads(bytes.NewReader(stream), 0); err == nil {
		t.Fatal("accepted zero workers")
	}
}

func TestSeekOffsetCorruptFirstDataBlock(t *testing.T) {
	bad := testMember(t, []byte("data"))
	bad[len(bad)-8] ^= 1
	r, _ := NewReader(bytes.NewReader(bytes.Join([][]byte{eofBlock, bad, eofBlock}, nil)), 4)
	defer r.Close()
	if err := r.SeekOffset(&Index{}, 1); err == nil {
		t.Fatal("accepted corrupt first data block")
	}
	var p [1]byte
	if n, err := r.Read(p[:]); n != 0 || err == nil {
		t.Fatal("delivered data after failed integrity check", n, err)
	}
}
