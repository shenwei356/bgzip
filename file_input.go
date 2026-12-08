package bgzip

import (
	"io"
	"os"
	"sync"
)

// fileInput overlaps reads from a regular file with the caller's writes during
// bulk decoding. Short reads and seeks use the ordinary buffered file path.
type fileInput struct {
	file         *os.File
	active, next []byte // swap only after the background read completes
	unread       []byte
	n            int
	err          error
	done         sync.WaitGroup
}

// prefetchChunk is the size of each of the two sequential read buffers.
const prefetchChunk = 512 << 10

func (f *fileInput) startRead() {
	f.done.Go(func() { f.n, f.err = f.file.Read(f.next) })
}

// enable is called only after several stored blocks in a bulk transfer.
func (f *fileInput) enable() {
	f.active = make([]byte, prefetchChunk)
	f.next = make([]byte, prefetchChunk)
	f.startRead()
}

func (f *fileInput) Read(p []byte) (int, error) {
	if f.next == nil {
		return f.file.Read(p)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(f.unread) == 0 {
		f.done.Wait()
		if f.n == 0 {
			return 0, f.err
		}
		f.active, f.next = f.next, f.active
		f.unread = f.active[:f.n]
		f.n = 0
		if f.err == nil {
			f.startRead()
		}
	}
	n := copy(p, f.unread)
	f.unread = f.unread[n:]
	return n, nil
}

// Seek joins the physical read before moving the shared file cursor.
func (f *fileInput) Seek(offset int64, whence int) (int64, error) {
	f.done.Wait()
	// The BGZF reader uses absolute block addresses and SeekEnd for EOF.
	if whence == io.SeekCurrent && f.next != nil {
		offset -= int64(len(f.unread) + f.n)
	}
	pos, err := f.file.Seek(offset, whence)
	if err == nil {
		f.active, f.next, f.unread = nil, nil, nil
		f.n, f.err = 0, nil
	}
	return pos, err
}
