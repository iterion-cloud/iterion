package main

import (
	"net"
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
