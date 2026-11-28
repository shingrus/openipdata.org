package main

import (
	"io"
	"sync"
)

const (
	// aheadSize and aheadDepth: the block size and the number of blocks a reader goroutine may
	// have read ahead of its consumer (so at most (aheadDepth+2) blocks per reader are in memory).
	aheadSize  = 256 << 10
	aheadDepth = 4
)

// aheadReader reads its source in a goroutine, one block ahead of the consumer, so that a slow
// source (inflating a gzip or zip stream is the whole cost of reading a layer file or the full
// GeoNames list) and the work on its bytes run on two CPUs at once. It gives exactly the bytes
// and the error of the source, in order; the consumer must call Close, which waits for the
// goroutine, before it closes the source.
type aheadReader struct {
	ready chan aheadBlk
	free  chan []byte
	done  chan struct{}
	wg    sync.WaitGroup
	cur   []byte
	held  []byte // the buffer cur came from, given back when it is used up
	err   error  // the error that follows cur
}

// aheadBlk holds one block read from the source.
type aheadBlk struct {
	buf []byte
	n   int
	err error
}

func newAheadReader(src io.Reader, size, depth int) *aheadReader {
	a := &aheadReader{ready: make(chan aheadBlk, depth), free: make(chan []byte, depth+2), done: make(chan struct{})}
	for i := 0; i < depth+2; i++ {
		a.free <- make([]byte, size)
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer close(a.ready)
		for {
			var buf []byte
			select {
			case buf = <-a.free:
			case <-a.done:
				return
			}
			// Fill the block; the source's own error (io.ErrUnexpectedEOF of a cut archive
			// included) is passed on as it is, after the bytes that came before it.
			n, err := 0, error(nil)
			for n < len(buf) && err == nil {
				var m int
				m, err = src.Read(buf[n:])
				n += m
			}
			select {
			case a.ready <- aheadBlk{buf, n, err}:
			case <-a.done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return a
}

func (a *aheadReader) Read(p []byte) (int, error) {
	for len(a.cur) == 0 {
		if a.err != nil {
			return 0, a.err
		}
		if a.held != nil {
			a.free <- a.held // never blocks: the channel holds every buffer
			a.held = nil
		}
		b, ok := <-a.ready
		if !ok {
			a.err = io.ErrClosedPipe
			continue
		}
		a.cur, a.held, a.err = b.buf[:b.n], b.buf, b.err
	}
	n := copy(p, a.cur)
	a.cur = a.cur[n:]
	return n, nil
}

// Close stops the goroutine and waits for it. It does not close the source.
func (a *aheadReader) Close() {
	close(a.done)
	a.wg.Wait()
}
