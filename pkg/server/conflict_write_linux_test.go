package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// conflictWriteServer serves one conflicted run of content on the server's
// own http.Server (its connections reset on a stalled write and wait for
// their send queue to drain), with a write deadline of writeTimeout.
func conflictWriteServer(t *testing.T, writeTimeout string, content []byte) (*Server, string) {
	t.Helper()
	t.Setenv(EnvConflictWriteTimeout, writeTimeout)
	t.Setenv(EnvConflictAdmissionMaxMB, "512")
	t.Setenv(runtime.EnvConflictMaxFileMB, "8")
	t.Setenv(runtime.EnvConflictMaxTotalMB, "16")
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
		DisableAuth:             true,
	}, iterlog.New(iterlog.LevelError, os.Stderr))
	seedConflictedRun(t, srv.cfg.StoreDir, conflictedRunRepo(t, []string{"a.txt"}, content), "run-w", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.server.Serve(ln) }()
	t.Cleanup(func() { _ = srv.server.Close() })
	return srv, ln.Addr().String()
}

// dialWithSockopts dials addr with the client socket's receive buffer and,
// when mss > 0, its maximum segment size set.
func dialWithSockopts(t *testing.T, addr string, rcvbuf, mss int) net.Conn {
	t.Helper()
	d := net.Dialer{Control: func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, rcvbuf)
			if serr == nil && mss > 0 {
				serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG, mss)
			}
		}); err != nil {
			return err
		}
		return serr
	}}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A client that leaves a listing with its tail still queued — closing with
// unread data, or with SO_LINGER 0, both of which reset the connection —
// frees its organization's share at once: a reset socket holds no queue
// the drain waits on, whatever SIOCOUTQ still counts.
func TestConflictListing_AResetClientFreesItsShareAtOnce(t *testing.T) {
	line := strings.Repeat("abcdefghijklmnopqrstuvwxyz012345", 32)[:1023] + "\n"
	srv, addr := conflictWriteServer(t, "5s", []byte(strings.Repeat(line, 200)))
	for _, leave := range []string{"close with unread data", "SO_LINGER 0"} {
		t.Run(leave, func(t *testing.T) {
			conn := dialWithSockopts(t, addr, 4096, 0)
			fmt.Fprintf(conn, "GET /api/runs/run-w/merge/conflicts HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
			head := make([]byte, 16)
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.ReadFull(conn, head); err != nil {
				t.Fatalf("the listing's head: %v", err)
			}
			// The server's writes end; its tail waits in the send queue.
			time.Sleep(300 * time.Millisecond)
			if gateFree(srv.conflictAdmission) {
				t.Fatal("the listing holds no share while its tail is queued")
			}
			if leave == "SO_LINGER 0" {
				_ = conn.(*net.TCPConn).SetLinger(0)
			}
			_ = conn.Close()
			left := time.Now()
			for !gateFree(srv.conflictAdmission) {
				if time.Since(left) > 2*time.Second {
					t.Fatalf("the share is still held %s after the client reset its connection (write deadline 5s)", time.Since(left).Round(time.Millisecond))
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// A client reading a listing just above the minimum rate — 1.05 MiB per
// write deadline, in segments of a common MSS — receives it whole: the rate
// is judged over the whole response, so the windows in which a segment
// boundary or a wakeup leaves it a little short are made up by its lead.
func TestConflictListing_AReaderJustAboveTheMinimumRateReadsItWhole(t *testing.T) {
	_, addr := conflictWriteServer(t, "1s", bytes.Repeat([]byte("abcdefghijklmno\n"), 4<<20/16))
	const rate = 1.05 * (1 << 20) // bytes per second; the minimum is a MiB per 1s
	conn := dialWithSockopts(t, addr, 64<<10, 1448)
	fmt.Fprintf(conn, "GET /api/runs/run-w/merge/conflicts HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
	start := time.Now()
	var got bytes.Buffer
	buf := make([]byte, 16<<10)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		n, err := conn.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			break
		}
		due := time.Duration(float64(got.Len()) / rate * float64(time.Second))
		if wait := due - time.Since(start); wait > 0 {
			time.Sleep(wait)
		}
	}
	resp, err := http.ReadResponse(bufio.NewReader(&got), nil)
	if err != nil {
		t.Fatalf("read the response: %v (%d bytes)", err, got.Len())
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || int64(len(body)) != resp.ContentLength {
		t.Fatalf("after %s the client holds %d of %d bytes (%v): the write was cut", time.Since(start).Round(time.Millisecond), len(body), resp.ContentLength, err)
	}
	t.Logf("%d bytes read whole in %s", len(body), time.Since(start).Round(time.Millisecond))
}

// pausingRead reads conn to its end: lead bytes at once, then nothing for
// pause (or until stop is closed), then the rest; it returns what it read.
func pausingRead(conn net.Conn, lead int, pause time.Duration, stop <-chan struct{}) []byte {
	var got bytes.Buffer
	buf := make([]byte, 16<<10)
	paused := false
	for {
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		n, err := conn.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			return got.Bytes()
		}
		if !paused && got.Len() >= lead {
			paused = true
			select {
			case <-time.After(pause):
			case <-stop:
				return got.Bytes()
			}
		}
	}
}

// The drain judges the whole queue against its end and a stall bound, not
// each MiB against one deadline: a client ahead of the rate that pauses for
// longer than one deadline, but less than the stall bound, drains; one that
// stops reading does not, within the stall bound.
func TestSendQueueDrains_AllowsAPauseShorterThanItsStallBound(t *testing.T) {
	const perMiB = 500 * time.Millisecond
	for _, c := range []struct {
		name  string
		pause time.Duration
		want  bool
	}{{"a pause of 1.3 deadlines", 1300 * perMiB / 1000, true}, {"a client that stops reading", time.Hour, false}} {
		t.Run(c.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			client := dialWithSockopts(t, ln.Addr().String(), 4096, 0)
			sc, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			server := sc.(*net.TCPConn)
			t.Cleanup(func() { _ = server.Close() })
			if err := server.SetWriteBuffer(4 << 20); err != nil {
				t.Fatal(err)
			}
			payload := bytes.Repeat([]byte("x"), 600<<10)
			if _, err := server.Write(payload); err != nil {
				t.Fatal(err)
			}
			if q, ok := socketSendQueue(server); !ok || q < 300<<10 {
				t.Fatalf("send queue %d (%v): the payload is not queued", q, ok)
			}
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			go pausingRead(client, 64<<10, c.pause, stop)
			began := time.Now()
			got := sendQueueDrains(server, began.Add(10*perMiB), conflictStallWindows*perMiB)
			if took := time.Since(began); got != c.want || (!got && took > conflictStallWindows*perMiB+time.Second) {
				t.Fatalf("sendQueueDrains = %v after %s, want %v", got, took.Round(time.Millisecond), c.want)
			}
		})
	}
}

// A client ahead of the minimum rate that pauses for longer than one write
// deadline receives the listing whole: its lead carries over the pause.
func TestConflictListing_AReaderAheadOfTheRateMayPause(t *testing.T) {
	_, addr := conflictWriteServer(t, "1s", bytes.Repeat([]byte("abcdefghijklmno\n"), 6<<20/16))
	conn := dialWithSockopts(t, addr, 64<<10, 1448)
	fmt.Fprintf(conn, "GET /api/runs/run-w/merge/conflicts HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
	start := time.Now()
	got := pausingRead(conn, 3<<20, 1300*time.Millisecond, nil)
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(got)), nil)
	if err != nil {
		t.Fatalf("read the response: %v (%d bytes)", err, len(got))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || int64(len(body)) != resp.ContentLength {
		t.Fatalf("after %s the client holds %d of %d bytes (%v): the write was cut", time.Since(start).Round(time.Millisecond), len(body), resp.ContentLength, err)
	}
}

// A listing whose last flush fails — under a write deadline already past
// when the server's buffered bytes go out — ends there: the failed flush
// reaches the handler through the error writer (errtrack.FlushError), so
// the connection is reset, with nothing drained and no graceful close.
func TestConflictListing_AFailedFinalFlushResetsTheConnection(t *testing.T) {
	_, addr := conflictWriteServer(t, "1ns", []byte("a small conflict\n"))
	conn := dialWithSockopts(t, addr, 64<<10, 0)
	fmt.Fprintf(conn, "GET /api/runs/run-w/merge/conflicts HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, err := io.Copy(io.Discard, conn)
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("the client read %d bytes then %v, want the connection reset", n, err)
	}
}
