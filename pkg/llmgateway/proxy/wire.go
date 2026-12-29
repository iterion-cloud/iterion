package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// payload is a request on its way to a provider. It gives its memory back as
// soon as the provider answers and the transport is done reading, not at the
// end of a stream that may last half an hour.
type payload struct {
	mu      sync.Mutex
	data    []byte
	readers int
	over    bool
	release func()
}

func (p *payload) reader() io.ReadCloser {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readers++
	return &payloadReader{p: p, r: bytes.NewReader(p.data)}
}

// answered says no other reader will be asked for.
func (p *payload) answered() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	p.free()
}

// drop gives back a payload that was never sent.
func (p *payload) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over, p.readers = true, 0
	p.free()
}

func (p *payload) free() {
	if p.over && p.readers == 0 && p.release != nil {
		p.data = nil
		p.release()
		p.release = nil
	}
}

type payloadReader struct {
	mu sync.Mutex
	p  *payload
	r  *bytes.Reader
}

func (b *payloadReader) Read(out []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.r == nil {
		return 0, errors.New("proxy: read of a closed request")
	}
	return b.r.Read(out)
}

func (b *payloadReader) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.r == nil {
		return nil
	}
	b.r = nil
	b.p.mu.Lock()
	defer b.p.mu.Unlock()
	b.p.readers--
	b.p.free()
	return nil
}

// patientWriter gives each write its own deadline: a client that stops reading
// is gone after writeWithin, however long the answer lasts.
type patientWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (w *patientWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *patientWriter) Write(b []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(writeWithin))
	return w.ResponseWriter.Write(b)
}

func (w *patientWriter) FlushError() error {
	_ = w.rc.SetWriteDeadline(time.Now().Add(writeWithin))
	return w.rc.Flush()
}

// netFailure names a failure to reach a provider without its words: an error
// of net/http can carry a URL, and a TLS one what the peer sent.
func netFailure(err error) string {
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "it took too long"
	case errors.As(err, &dns):
		return "its name does not resolve"
	case errors.As(err, &op):
		return "the network failed (" + op.Op + ")"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "it closed the connection"
	default:
		return "the connection failed"
	}
}
