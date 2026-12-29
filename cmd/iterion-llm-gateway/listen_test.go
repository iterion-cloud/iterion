package main

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestConnectionsAreBounded(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := boundConnections(inner, 2)
	defer l.Close()
	accepted := make(chan net.Conn)
	go func() {
		defer close(accepted)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	next := func(within time.Duration) net.Conn {
		select {
		case c := <-accepted:
			return c
		case <-time.After(within):
			return nil
		}
	}
	for range 3 {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	first, second := next(5*time.Second), next(5*time.Second)
	if first == nil || second == nil {
		t.Fatal("two connections are not accepted")
	}
	defer second.Close()
	if c := next(100 * time.Millisecond); c != nil {
		t.Error("a third connection is accepted beside two")
	}
	first.Close()
	first.Close() // twice gives one place back
	third := next(5 * time.Second)
	if third == nil {
		t.Fatal("a connection that ended gives no place back")
	}
	defer third.Close()
	c, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c := next(100 * time.Millisecond); c != nil {
		t.Error("closing a connection twice gave two places back")
	}
}

// The internal port has few places: a request that never ends must not keep
// one.
func TestTheInternalPortWaitsForNobody(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := internalServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), 300*time.Millisecond)
	defer s.Close()
	go func() { _ = s.Serve(l) }()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "GET /livez HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, c); err != nil {
		t.Errorf("the connection is still open: %v", err)
	}
}
