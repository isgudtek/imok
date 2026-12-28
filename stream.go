package main

import (
	"io"
	"sync"
)

// streamReader turns a queue of inbound data chunks into an io.Reader.
// A close lets Read drain the already queued chunks before it returns EOF.
type streamReader struct {
	ch   chan []byte
	done chan struct{}
	once sync.Once
	buf  []byte
}

func newStreamReader() *streamReader {
	return &streamReader{
		ch:   make(chan []byte, streamQueue),
		done: make(chan struct{}),
	}
}

func (s *streamReader) push(data []byte) {
	select {
	case s.ch <- data:
	case <-s.done:
	}
}

func (s *streamReader) close() {
	s.once.Do(func() { close(s.done) })
}

func (s *streamReader) Read(p []byte) (int, error) {
	for {
		if len(s.buf) > 0 {
			n := copy(p, s.buf)
			s.buf = s.buf[n:]
			return n, nil
		}
		select {
		case b := <-s.ch:
			s.buf = b
		case <-s.done:
			// Drain data that was queued before the close signal.
			select {
			case b := <-s.ch:
				s.buf = b
			default:
				return 0, io.EOF
			}
		}
	}
}
