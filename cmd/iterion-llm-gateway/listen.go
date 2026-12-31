package main

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// boundConnections accepts n connections at a time; the others wait in the
// system's queue. Without it, one host that opens connections and says nothing
// takes every file descriptor, those of the database and the providers
// included. How many each client may open is the ingress's to say.
func boundConnections(l net.Listener, n int) net.Listener {
	return &bounded{Listener: l, places: make(chan struct{}, n), closed: make(chan struct{})}
}

type bounded struct {
	net.Listener
	places chan struct{}
	once   sync.Once
	closed chan struct{}
}

func (b *bounded) Accept() (net.Conn, error) {
	select {
	case b.places <- struct{}{}:
	case <-b.closed:
		return nil, net.ErrClosed
	}
	c, err := b.Listener.Accept()
	if err != nil {
		<-b.places
		return nil, err
	}
	return &placed{Conn: c, leave: sync.OnceFunc(func() { <-b.places })}, nil
}

func (b *bounded) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.Listener.Close()
}

// placed gives its place back once, however often it is closed.
type placed struct {
	net.Conn
	leave func()
}

func (p *placed) Close() error {
	defer p.leave()
	return p.Conn.Close()
}

// internalServer gives a whole request, and its answer, within: the port has
// few places, and its callers are probes and a scraper.
func internalServer(h http.Handler, within time.Duration) *http.Server {
	return &http.Server{Handler: h, ReadTimeout: within, WriteTimeout: within}
}
