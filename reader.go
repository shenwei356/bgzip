package bgzip

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/flate"
)

// VirtualOffset packs a compressed block address in the high 48 bits and a
// byte offset into the uncompressed block in the low 16 bits.
type VirtualOffset uint64

// A readBlock owns its inflater and both buffers for the reader's lifetime.
type readBlock struct {
	next       *readBlock     // next block in the ready queue or free list
	done       sync.WaitGroup // joined before the caller consumes or recycles the block
	compressed []byte
	stored     bool   // plain points into the compressed frame
	plain      []byte // current view, either decoded or stored verbatim
	decoded    []byte // reusable output for compressed DEFLATE blocks
	payload    bytes.Reader
	inflater   io.ReadCloser
	address    uint64
	header     int
	err        error
}

// Reader decompresses BGZF data in stream order. Its methods are for use
// by one caller at a time. Close never closes the underlying input.
type Reader struct {
	file           *fileInput // set for a nonempty regular file and parallel decoding
	source         io.Reader
	input          *bufio.Reader
	workers        int
	head, tail     *readBlock // frames being decoded, in stream order
	free           *readBlock // reusable slots, private to the calling goroutine
	queued         int
	current        *readBlock
	pos            int
	address        uint64        // compressed address after the last fetched frame
	location       VirtualOffset // logical position visible to the caller
	pending        error         // framing error after any successfully fetched frames
	err            error         // error delivered to the caller
	hasEOF, closed bool
}

// NewReader reads a BGZF stream starting at compressed offset zero.
// threads bounds the number of blocks inflated in parallel.
func NewReader(r io.Reader, threads int) (*Reader, error) {
	if r == nil || threads < 1 {
		return nil, errors.New("bgzip: expected an input and a positive thread count")
	}
	// A pipe may deliver just one frame and remain open indefinitely.
	// Restrict speculative refills to nonempty regular files.
	var file *fileInput
	if f, ok := r.(*os.File); ok && threads > 1 {
		info, err := f.Stat()
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			file = &fileInput{file: f}
			r = file
		}
	}
	size := min(threads, 16) * maxBlockSize
	return &Reader{file: file, source: r, input: bufio.NewReaderSize(r, size), workers: threads}, nil
}

// frameSize finds BC among all extra subfields and validates their bounds.
func frameSize(header []byte) (int, error) {
	size := 0
	for extra := header[12:]; len(extra) > 0; {
		if len(extra) < 4 {
			return 0, errors.New("incomplete gzip extra subfield")
		}
		n := int(binary.LittleEndian.Uint16(extra[2:4]))
		if n > len(extra)-4 {
			return 0, errors.New("invalid gzip extra subfield length")
		}
		if extra[0] == 'B' && extra[1] == 'C' {
			if n != 2 || size != 0 {
				return 0, errors.New("invalid BC subfield")
			}
			size = int(binary.LittleEndian.Uint16(extra[4:6])) + 1
		}
		extra = extra[n+4:]
	}
	if size < len(header)+8 {
		return 0, errors.New("missing BC or invalid BGZF block size")
	}
	return size, nil
}

// fetch reads one frame. With bufferedOnly it may return (nil, nil) without
// touching the underlying stream when an entire frame isn't yet available.
func (r *Reader) fetch(bufferedOnly bool) (*readBlock, error) {
	peek := func(n int) ([]byte, error) {
		if bufferedOnly && n > r.input.Buffered() {
			return nil, nil
		}
		p, err := r.input.Peek(n)
		if err == io.EOF && (n != 12 || len(p) > 0) {
			err = io.ErrUnexpectedEOF
		}
		return p, err
	}
	header, err := peek(12)
	if err != nil || header == nil {
		return nil, err
	}
	if header[0] != 31 || header[1] != 139 || header[2] != 8 || header[3] != 4 {
		return nil, errors.New("invalid BGZF header")
	}
	hlen := 12 + int(binary.LittleEndian.Uint16(header[10:]))
	if hlen > maxBlockSize-8 {
		return nil, errors.New("BGZF extra field too large")
	}
	header, err = peek(hlen)
	if err != nil || header == nil {
		return nil, err
	}
	size, err := frameSize(header)
	if err != nil {
		return nil, err
	}
	frame, err := peek(size)
	if err != nil || frame == nil {
		return nil, err
	}
	if r.address+uint64(size) >= 1<<48 {
		return nil, errors.New("compressed address exceeds virtual offset range")
	}
	b := r.free
	if b == nil {
		b = new(readBlock)
	} else {
		r.free = b.next
		b.next = nil
	}
	b.compressed = append(b.compressed[:0], frame...)
	b.address, b.header, b.err = r.address, hlen, nil
	b.plain = storedPayload(b.compressed[hlen : size-8])
	b.stored = b.plain != nil
	r.address += uint64(size)
	// Peek already established that the entire frame is buffered.
	r.input.Discard(size)
	return b, nil
}

// storedPayload recognizes a complete stored DEFLATE block. Go encoders
// sometimes finish it with an empty fixed-Huffman block (03 00). Other
// layouts, including mixed stored and compressed blocks, use the inflater.
func storedPayload(payload []byte) []byte {
	if len(payload) < 5 || payload[0]&6 != 0 {
		return nil
	}
	n := int(binary.LittleEndian.Uint16(payload[1:3]))
	if binary.LittleEndian.Uint16(payload[3:5]) != ^uint16(n) {
		return nil
	}
	if payload[0]&1 != 0 {
		if len(payload) == 5+n {
			return payload[5:]
		}
	} else if len(payload) == 7+n && payload[5+n] == 3 && payload[6+n] == 0 {
		return payload[5 : 5+n]
	}
	return nil
}

// inflate enforces the uncompressed size limit even for malformed input.
func (b *readBlock) inflate() error {
	trailer := b.compressed[len(b.compressed)-8:]
	size := binary.LittleEndian.Uint32(trailer[4:])
	if size > maxBlockSize {
		return errors.New("BGZF ISIZE exceeds 64 KiB")
	}
	if b.stored {
		if uint32(len(b.plain)) != size {
			return errors.New("BGZF ISIZE mismatch")
		}
		return b.checkCRC(trailer)
	}
	payload := b.compressed[b.header : len(b.compressed)-8]
	b.payload.Reset(payload)
	if b.inflater == nil {
		b.inflater = flate.NewReader(&b.payload)
	} else if err := b.inflater.(flate.Resetter).Reset(&b.payload, nil); err != nil {
		return err
	}
	if cap(b.decoded) < int(size)+1 {
		b.decoded = make([]byte, maxBlockSize+1)
	}
	buf := b.decoded[:size+1]
	n := 0
	for {
		m, err := b.inflater.Read(buf[n:])
		n += m
		if n > int(size) {
			return errors.New("BGZF ISIZE mismatch")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	b.plain = buf[:n]
	if n != int(size) || b.payload.Len() != 0 {
		return errors.New("BGZF size mismatch")
	}
	return b.checkCRC(trailer)
}

func (b *readBlock) checkCRC(trailer []byte) error {
	if crc32.ChecksumIEEE(b.plain) != binary.LittleEndian.Uint32(trailer) {
		return errors.New("BGZF CRC32 mismatch")
	}
	return nil
}

// fill keeps up to workers blocks in flight. A regular file can refill
// immediately when a slot opens. Bound speculative reads to the first fetch
// per call; streams may prefetch only frames already buffered.
func (r *Reader) fill() {
	allowRefill := r.queued == 0 || r.file != nil
	for r.pending == nil && r.queued < r.workers {
		b, err := r.fetch(!allowRefill)
		allowRefill = false
		if err != nil {
			if err != io.EOF {
				err = fmt.Errorf("bgzip: compressed offset %d: %w", r.address, err)
			}
			r.pending = err
		}
		if b == nil {
			return
		}
		// Stored payloads need only a length and checksum check.
		inline := r.workers == 1 || b.stored
		if inline {
			b.err = b.inflate()
		} else {
			b.done.Go(func() { b.err = b.inflate() })
		}
		if r.tail == nil {
			r.head = b
		} else {
			r.tail.next = b
		}
		r.tail = b
		r.queued++
		if inline && r.queued == 1 {
			// The head is ready; further synchronous checks can wait for demand.
			return
		}
	}
}

// pop waits only for the oldest frame.
func (r *Reader) pop() *readBlock {
	b := r.head
	r.head = b.next
	if r.head == nil {
		r.tail = nil
	}
	r.queued--
	b.next = nil
	b.done.Wait()
	return b
}

// recycleCurrent releases the last delivered frame for the next fetch.
func (r *Reader) recycleCurrent() {
	if r.current != nil {
		r.current.next = r.free
		r.free = r.current
		r.current = nil
	}
}

// drain joins prefetched frames before seeking or closing.
func (r *Reader) drain() {
	r.recycleCurrent()
	for r.head != nil {
		r.current = r.pop()
		r.recycleCurrent()
	}
}

// advance delivers the next nonempty frame; embedded EOF markers are valid.
func (r *Reader) advance() error {
	for {
		r.recycleCurrent()
		r.fill()
		if r.head == nil {
			return r.pending
		}
		b := r.pop()
		r.current = b
		if b.err != nil {
			return fmt.Errorf("bgzip: compressed offset %d: %w", b.address, b.err)
		}
		r.hasEOF = bytes.Equal(b.compressed, eofBlock)
		r.pos = 0
		r.updateLocation()
		if len(b.plain) > 0 {
			return nil
		}
	}
}

func (r *Reader) updateLocation() {
	b := r.current
	if r.pos == len(b.plain) {
		r.location = VirtualOffset((b.address + uint64(len(b.compressed))) << 16)
	} else {
		r.location = VirtualOffset(b.address<<16 | uint64(r.pos))
	}
}

// Read returns uncompressed bytes and validates each block before delivery.
func (r *Reader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.current == nil || r.pos == len(r.current.plain) {
		if r.err = r.advance(); r.err != nil {
			return 0, r.err
		}
	}
	n := copy(p, r.current.plain[r.pos:])
	r.pos += n
	r.updateLocation()
	return n, nil
}

// WriteTo writes the remaining validated blocks directly to dst. On a
// destination error the reader remains positioned after the bytes accepted.
func (r *Reader) WriteTo(dst io.Writer) (int64, error) {
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	var total int64
	var storedRun int
	for r.err == nil {
		if r.current == nil || r.pos == len(r.current.plain) {
			r.err = r.advance()
			if r.err != nil {
				break
			}
		}
		p := r.current.plain[r.pos:]
		if r.file != nil && r.file.next == nil {
			if r.current.stored {
				storedRun += len(p)
				if storedRun >= prefetchChunk {
					r.file.enable()
				}
			} else {
				storedRun = 0
			}
		}
		// The current block is validated. Start the next inflate before a
		// potentially slow write so the workers stay busy during output.
		if r.file != nil && !r.current.stored {
			r.fill()
		}
		n, err := dst.Write(p)
		if n < 0 || n > len(p) {
			return total, errors.New("bgzip: invalid destination write count")
		}
		total += int64(n)
		r.pos += n
		r.updateLocation()
		if err != nil {
			return total, err
		}
		if n != len(p) {
			return total, io.ErrShortWrite
		}
	}
	if r.err == io.EOF {
		return total, nil
	}
	return total, r.err
}

// Tell returns the virtual offset of the next unread byte. At a block end it
// returns offset zero in the following block, including for full 64 KiB blocks.
func (r *Reader) Tell() VirtualOffset { return r.location }

// Verify consumes the remaining stream and requires the canonical final EOF
// marker. Call it on a fresh reader to verify the entire file.
func (r *Reader) Verify() error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	if !r.hasEOF {
		return errors.New("bgzip: missing final EOF marker")
	}
	return nil
}

// SeekVirtual positions a reader backed by an io.ReadSeeker.
func (r *Reader) SeekVirtual(vo VirtualOffset) error {
	return r.seek(uint64(vo)>>16, int(uint16(vo)))
}

func (r *Reader) seek(address uint64, within int) error {
	if r.closed {
		return io.ErrClosedPipe
	}
	s, ok := r.source.(io.ReadSeeker)
	if !ok {
		return errors.New("bgzip: input does not support seeking")
	}
	if r.current != nil && r.err == nil && r.current.address == address && within <= len(r.current.plain) {
		r.pos = within
		r.updateLocation()
		return nil
	}
	if address >= 1<<48 {
		return errors.New("bgzip: invalid block address")
	}
	if _, err := s.Seek(int64(address), io.SeekStart); err != nil {
		return err
	}
	r.drain()
	r.input.Reset(s)
	r.address = address
	r.pos = 0
	r.pending, r.err = nil, nil
	r.hasEOF = false
	r.location = VirtualOffset(address << 16)
	// A seek usually needs just one block, regardless of the prefetch setting.
	b, err := r.fetch(false)
	if err == io.EOF && within == 0 {
		end, e := s.Seek(0, io.SeekEnd)
		if e != nil {
			err = e
		} else if end == int64(address) {
			r.pending = io.EOF
			return nil
		} else {
			err = errors.New("compressed offset past end of input")
		}
	}
	if b != nil {
		r.current = b
		err = b.inflate()
		if err == nil {
			if within > len(b.plain) {
				err = errors.New("offset past end of BGZF block")
			} else {
				r.hasEOF = bytes.Equal(b.compressed, eofBlock)
				r.pos = within
				r.updateLocation()
				return nil
			}
		}
	}
	r.err = fmt.Errorf("bgzip: seek to compressed offset %d: %w", address, err)
	return r.err
}

// Close releases the decoder buffers. It leaves the underlying stream open.
func (r *Reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.file != nil {
		r.file.done.Wait()
		r.file = nil
	}
	r.drain()
	for b := r.free; b != nil; b = b.next {
		if b.inflater != nil {
			b.inflater.Close()
		}
	}
	r.free = nil
	r.input = nil
	r.source = nil
	return nil
}
