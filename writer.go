// Package bgzip reads and writes blocked gzip (BGZF) streams and HTSlib .gzi indexes.
package bgzip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"sync"

	"github.com/klauspost/compress/flate"
)

const (
	// blockSize leaves room for DEFLATE overhead on incompressible input.
	blockSize = 0xff00
	// maxBlockSize includes the complete gzip header, payload and trailer.
	maxBlockSize = 1 << 16
)

// eofBlock is the canonical empty member from the SAM specification.
var eofBlock = []byte{
	31, 139, 8, 4, 0, 0, 0, 0, 0, 255, 6, 0, 'B', 'C',
	2, 0, 27, 0, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0,
}

// Writer compresses independent blocks and emits them in input order.
// Call Close to finish the stream. Methods are for use by one caller at a time.
type Writer struct {
	dst            io.Writer
	level, threads int
	// slots form a ring. The oldest of pending complete blocks is at head.
	output                   chan *encoder // consumes submitted encoders in stream order
	slots                    []*encoder
	head, pending            int
	partial                  int    // input bytes in the next unsubmitted slot
	compressed, uncompressed uint64 // bytes committed to dst
	index                    *Index
	closed                   bool
	err                      error
}

// An encoder owns all memory used to encode one in-flight block.
type encoder struct {
	raw      [blockSize]byte
	buf      bytes.Buffer
	deflater *flate.Writer
	done     sync.WaitGroup // encoding complete
	written  sync.WaitGroup // ordered write complete
	size     int
	err      error
}

// NewWriter creates a BGZF encoder. Level is -1 (backend default) or 0 through 9.
// Threads must be positive. Buffers are allocated as input arrives.
func NewWriter(dst io.Writer, level, threads int) (*Writer, error) {
	if dst == nil || level < -1 || level > 9 || threads < 1 {
		return nil, errors.New("bgzip: invalid writer, compression level or thread count")
	}
	return &Writer{dst: dst, level: level, threads: threads}, nil
}

// EnableIndex enables .gzi construction. Call it before writing any data.
func (w *Writer) EnableIndex() error {
	if w.closed || w.partial != 0 || w.pending != 0 || w.uncompressed != 0 || w.err != nil {
		return errors.New("bgzip: index must be enabled before writing")
	}
	if w.index == nil {
		w.index = &Index{}
	}
	return nil
}

// Index returns the complete index after a successful Close when indexing was enabled.
func (w *Writer) Index() *Index {
	if !w.closed || w.err != nil {
		return nil
	}
	return w.index
}

// encode constructs a complete gzip member with the required BC extra field.
func (e *encoder) encode(level int) {
	e.buf.Reset()
	e.buf.Write(eofBlock[:18])
	if e.deflater == nil {
		e.deflater, e.err = flate.NewWriter(&e.buf, level)
		if e.err != nil {
			return
		}
	} else {
		e.deflater.Reset(&e.buf)
	}
	raw := e.raw[:e.size]
	if _, e.err = e.deflater.Write(raw); e.err != nil {
		return
	}
	if e.err = e.deflater.Close(); e.err != nil {
		return
	}
	if e.buf.Len()+8 > maxBlockSize {
		// A single stored DEFLATE block always fits for our chosen input size.
		e.buf.Truncate(18)
		length := uint16(e.size)
		e.buf.Write([]byte{1, byte(length), byte(length >> 8), byte(^length), byte(^length >> 8)})
		e.buf.Write(raw)
	}
	var trailer [8]byte
	binary.LittleEndian.PutUint32(trailer[:4], crc32.ChecksumIEEE(raw))
	binary.LittleEndian.PutUint32(trailer[4:], uint32(e.size))
	e.buf.Write(trailer[:])
	binary.LittleEndian.PutUint16(e.buf.Bytes()[16:18], uint16(e.buf.Len()-1))
}

// submit starts work on the current partial slot.
func (w *Writer) submit() {
	e := w.slots[(w.head+w.pending)%w.threads]
	e.size = w.partial
	w.partial = 0
	w.pending++
	if w.threads == 1 {
		e.encode(w.level)
		w.retire()
		return
	}
	if w.output == nil {
		// Only a bounded hand-off queue is needed even if threads is large.
		w.output = make(chan *encoder, min(w.threads, 64))
		go w.writeBlocks()
	}
	e.written.Add(1)
	e.done.Go(func() { e.encode(w.level) })
	w.output <- e
}

// writeBlocks owns the destination until Flush has joined all submitted
// slots. After an error it still joins every encoder and releases its slot.
func (w *Writer) writeBlocks() {
	var err error
	for e := range w.output {
		e.done.Wait()
		if err == nil {
			err = e.writeTo(w.dst)
		}
		e.err = err
		e.written.Done()
	}
}

func (e *encoder) writeTo(dst io.Writer) error {
	if e.err != nil {
		return e.err
	}
	return writeFull(dst, e.buf.Bytes())
}

// retire waits for the oldest slot before reusing its input and output, and
// records the byte offsets of successfully written blocks on the caller.
func (w *Writer) retire() {
	e := w.slots[w.head]
	if w.threads == 1 {
		w.err = e.writeTo(w.dst)
	} else {
		e.written.Wait()
		w.err = e.err
	}
	if w.err == nil {
		if w.index != nil && w.uncompressed > 0 {
			w.index.Entries = append(w.index.Entries, Entry{Compressed: w.compressed, Uncompressed: w.uncompressed})
		}
		w.compressed += uint64(e.buf.Len())
		w.uncompressed += uint64(e.size)
	}
	w.head = (w.head + 1) % w.threads
	w.pending--
	if w.pending == 0 {
		w.head = 0
	}
}

// writeFull enforces the io.Writer contract even for a broken destination.
func writeFull(dst io.Writer, p []byte) error {
	n, err := dst.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

// inputSlot returns a reusable slot after its preceding write has finished.
func (w *Writer) inputSlot() *encoder {
	if w.pending == w.threads {
		w.retire()
		if w.err != nil {
			return nil
		}
	}
	i := (w.head + w.pending) % w.threads
	if i == len(w.slots) {
		w.slots = append(w.slots, new(encoder))
	}
	return w.slots[i]
}

// accept records new input and schedules a full block.
func (w *Writer) accept(n int) {
	w.partial += n
	if w.partial == blockSize {
		w.submit()
	}
}

// Write buffers p for compression. A destination error may surface at Flush or Close.
func (w *Writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	n := 0
	for len(p) > 0 && w.err == nil {
		e := w.inputSlot()
		if e == nil {
			break
		}
		k := copy(e.raw[w.partial:], p)
		p = p[k:]
		n += k
		w.accept(k)
	}
	return n, w.err
}

// ReadFrom reads directly into the encoder slots. As with Write, call Flush or
// Close to emit any final partial block and observe pending destination errors.
func (w *Writer) ReadFrom(src io.Reader) (int64, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	var total int64
	var emptyReads int
	for w.err == nil {
		e := w.inputSlot()
		if e == nil {
			break
		}
		p := e.raw[w.partial:]
		n, err := src.Read(p)
		if n < 0 || n > len(p) {
			return total, errors.New("bgzip: invalid source read count")
		}
		total += int64(n)
		w.accept(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return total, err
		}
		if n == 0 {
			emptyReads++
			if emptyReads == 100 {
				return total, io.ErrNoProgress
			}
		} else {
			emptyReads = 0
		}
	}
	return total, w.err
}

// Flush finishes the partial block and writes all queued blocks to the destination.
func (w *Writer) Flush() error {
	if w.closed {
		return io.ErrClosedPipe
	}
	if w.partial > 0 {
		w.submit()
	}
	for w.pending > 0 {
		w.retire()
	}
	return w.err
}

// Close finishes the stream and writes its EOF marker. It leaves the destination open.
func (w *Writer) Close() error {
	return w.CloseWithError(nil)
}

// CloseWithError finishes the stream like Close if cause is nil. Otherwise it
// discards the partial block and index, waits for submitted writes, and returns
// cause without writing the EOF marker. Repeated closes return the first result.
func (w *Writer) CloseWithError(cause error) error {
	if w.closed {
		return w.err
	}
	if cause != nil {
		w.partial = 0
		w.index = nil
	}
	if err := w.Flush(); cause == nil {
		cause = err
	}
	if cause == nil {
		cause = writeFull(w.dst, eofBlock)
	}
	if w.output != nil {
		close(w.output)
	}
	w.err = cause
	w.closed = true
	w.slots = nil
	return w.err
}
