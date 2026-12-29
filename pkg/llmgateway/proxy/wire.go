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

// payload is the body of a request on its way to a provider, read once. The
// transport closes it when it is done with it; it then gives its memory back,
// not at the end of a stream that may last half an hour.
type payload struct {
	mu      sync.Mutex
	r       *bytes.Reader
	release func()
}

func (p *payload) Read(out []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.r == nil {
		return 0, errors.New("proxy: read of a closed request")
	}
	return p.r.Read(out)
}

func (p *payload) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.r = nil
	if p.release != nil {
		p.release()
		p.release = nil
	}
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
