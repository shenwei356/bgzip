package bgzip

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
)

// Entry gives the starting offsets of one BGZF data block in both streams.
type Entry struct {
	Compressed   uint64
	Uncompressed uint64
}

// Index is an HTSlib .gzi index. Entries must increase in both coordinates.
// The initial (0,0) entry is implicit.
type Index struct{ Entries []Entry }

func validEntry(prev, e Entry) bool {
	return prev.Compressed < e.Compressed && e.Compressed < 1<<48 && prev.Uncompressed < e.Uncompressed
}

// ReadIndex reads a complete little-endian .gzi stream. Storage is allocated
// as entries arrive, so a forged count cannot force a large upfront allocation.
func ReadIndex(r io.Reader) (*Index, error) {
	in := bufio.NewReader(r)
	var buf [16]byte
	if _, err := io.ReadFull(in, buf[:8]); err != nil {
		return nil, err
	}
	count := binary.LittleEndian.Uint64(buf[:8])
	if count >= 1<<48 {
		return nil, errors.New("bgzip: impossible .gzi entry count")
	}
	idx := new(Index)
	var prev Entry
	for i := uint64(0); i < count; i++ {
		if _, err := io.ReadFull(in, buf[:]); err != nil {
			return nil, fmt.Errorf("bgzip: .gzi entry %d: %w", i, err)
		}
		e := Entry{binary.LittleEndian.Uint64(buf[:8]), binary.LittleEndian.Uint64(buf[8:])}
		if !validEntry(prev, e) {
			return nil, fmt.Errorf("bgzip: invalid .gzi entry %d", i)
		}
		idx.Entries = append(idx.Entries, e)
		prev = e
	}
	if _, err := in.ReadByte(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("bgzip: trailing .gzi data")
	}
	return idx, nil
}

// WriteTo serializes the index without the implicit first block.
func (idx *Index) WriteTo(w io.Writer) (int64, error) {
	var buf [16]byte
	var prev Entry
	for i, e := range idx.Entries {
		if !validEntry(prev, e) {
			return 0, fmt.Errorf("bgzip: invalid .gzi entry %d", i)
		}
		prev = e
	}
	// Track bytes accepted by the underlying writer, even on a failed flush.
	counter := &indexCounter{w: w}
	out := bufio.NewWriter(counter)
	binary.LittleEndian.PutUint64(buf[:8], uint64(len(idx.Entries)))
	if _, err := out.Write(buf[:8]); err != nil {
		return counter.n, err
	}
	for _, e := range idx.Entries {
		binary.LittleEndian.PutUint64(buf[:8], e.Compressed)
		binary.LittleEndian.PutUint64(buf[8:], e.Uncompressed)
		if _, err := out.Write(buf[:]); err != nil {
			return counter.n, err
		}
	}
	err := out.Flush()
	return counter.n, err
}

// indexCounter tracks index bytes delivered to the caller.
type indexCounter struct {
	w io.Writer
	n int64
}

func (c *indexCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// BuildIndex scans and validates all data blocks and records their starts.
// The final EOF marker and empty blocks carry no uncompressed positions.
func BuildIndex(input io.Reader) (*Index, error) {
	return BuildIndexWithThreads(input, 1)
}

// BuildIndexWithThreads builds the same index as BuildIndex, using up to
// threads workers to decompress and validate blocks in parallel.
func BuildIndexWithThreads(input io.Reader, threads int) (*Index, error) {
	r, err := NewReader(input, threads)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	idx := new(Index)
	var offset uint64
	for {
		err = r.advance()
		if err == io.EOF {
			return idx, nil
		}
		if err != nil {
			return nil, err
		}
		if offset > 0 {
			idx.Entries = append(idx.Entries, Entry{r.current.address, offset})
		}
		offset += uint64(len(r.current.plain))
	}
}

// SeekOffset uses idx to position at an absolute uncompressed byte offset.
// Seeking exactly to the end is valid; reading there returns io.EOF.
func (r *Reader) SeekOffset(idx *Index, offset int64) error {
	if idx == nil || offset < 0 {
		return errors.New("bgzip: expected an index and a nonnegative offset")
	}
	i := sort.Search(len(idx.Entries), func(i int) bool { return idx.Entries[i].Uncompressed > uint64(offset) })
	var e Entry
	if i > 0 {
		e = idx.Entries[i-1]
	}
	delta := uint64(offset) - e.Uncompressed
	if delta > maxBlockSize {
		return errors.New("bgzip: uncompressed offset outside indexed block")
	}
	if err := r.seek(e.Compressed, 0); err != nil || delta == 0 {
		return err
	}
	// The implicit origin may point at an empty member before the first
	// data block. HTSlib omits this first data block from its index too.
	if r.current == nil || len(r.current.plain) == 0 {
		if r.err = r.advance(); r.err != nil {
			if r.err == io.EOF {
				return errors.New("bgzip: uncompressed offset past end of input")
			}
			return r.err
		}
	}
	if int(delta) > len(r.current.plain) {
		return errors.New("bgzip: offset past end of indexed block")
	}
	r.pos = int(delta)
	r.updateLocation()
	return nil
}
