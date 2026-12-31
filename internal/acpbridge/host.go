package acpbridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sync"
)

type endpoint struct{ Path, RawQuery string }

type client struct {
	sender
	ctx     context.Context
	cancel  context.CancelFunc
	stream  io.ReadWriteCloser
	handler http.Handler
	limit   int64
	readMu  sync.Mutex
	buffer  []byte
	once    sync.Once
}

// Attach owns stream on every path. The ACP reader serves the guest's
// private endpoint synchronously. An HTTP reply always follows the
// handler's accounting commit, before the next agent byte can be read.
func Attach(ctx context.Context, stream io.ReadWriteCloser, launch Launch, handler http.Handler) (io.ReadWriteCloser, error) {
	if stream == nil {
		return nil, errProtocol
	}
	raw, err := json.Marshal(launch)
	if err != nil || !launch.valid() || len(raw) > metadata || handler == nil {
		_ = stream.Close()
		return nil, errProtocol
	}
	child, cancel := context.WithCancel(ctx)
	c := &client{sender: sender{w: stream}, stream: stream, handler: handler, ctx: child, cancel: cancel, limit: launch.MaxRequestBytes}
	if err := c.send(setup, raw); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *client) Close() error {
	c.once.Do(func() {
		c.cancel()
		_ = c.stream.Close()
		// Join a handler already serving a request. Cancellation or an
		// interrupted stream must never let a late receipt race Report.
		c.readMu.Lock()
		c.buffer, c.handler = nil, nil
		c.readMu.Unlock()
	})
	return nil
}

func (c *client) Read(dst []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for len(c.buffer) == 0 {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		kind, p, err := receive(c.stream, request, metadata)
		if err != nil {
			return 0, err
		}
		if kind == agent {
			c.buffer = p
			break
		}
		if err := c.serve(p); err != nil {
			return 0, err
		}
	}
	n := copy(dst, c.buffer)
	c.buffer = c.buffer[n:]
	return n, nil
}

type response struct {
	Buffer bytes.Buffer
	header http.Header
	status int
}

func (r *response) Header() http.Header { return r.header }
func (r *response) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}
func (r *response) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.Buffer.Write(p)
}

// The handler must see an attempt before the guest has finished
// sending its body. The next frame is exclusively that bounded body.
type requestBody struct {
	stream io.Reader
	limit  int64
	data   *bytes.Reader
	err    error
}

func (b *requestBody) load() error {
	if b.data == nil && b.err == nil {
		_, body, err := receive(b.stream, content, b.limit)
		b.err = err
		b.data = bytes.NewReader(body)
	}
	return b.err
}
func (b *requestBody) Read(p []byte) (int, error) {
	if err := b.load(); err != nil {
		return 0, err
	}
	return b.data.Read(p)
}
func (c *client) serve(meta []byte) error {
	var target endpoint
	if len(meta) >= metadata || json.Unmarshal(meta, &target) != nil {
		return errProtocol
	}
	body := &requestBody{stream: c.stream, limit: c.limit}
	// No headers, authority or destination are accepted from the worker.
	req := (&http.Request{Method: http.MethodPost, URL: &url.URL{Path: target.Path, RawQuery: target.RawQuery},
		Header: make(http.Header), Body: io.NopCloser(body), ContentLength: -1}).WithContext(c.ctx)
	w := &response{header: make(http.Header)}
	w.Buffer.Write([]byte{0, 0})
	c.handler.ServeHTTP(w, req)
	// A declined call may not have read its body. Consume its frame
	// before returning to the multiplexed stream.
	if err := body.load(); err != nil {
		return err
	}
	if w.status < 100 || w.status > 599 {
		return errProtocol
	}
	data := w.Buffer.Bytes()
	binary.BigEndian.PutUint16(data[:2], uint16(w.status))
	return c.send(reply, data)
}
