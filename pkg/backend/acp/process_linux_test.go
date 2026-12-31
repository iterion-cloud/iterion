package acp

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReviewFastProcessPreservesFinalFrame(t *testing.T) {
	for range 100 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		s, err := StartStdio(ctx, Command{Path: "/bin/sh", Args: []string{"-c", `printf '%s\n' '{"jsonrpc":"2.0","method":"fixture","params":{"ok":true}}'`}, Dir: t.TempDir(), Env: []string{"PATH=/usr/bin:/bin"}})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		b, err := io.ReadAll(s)
		_ = s.Close()
		cancel()
		if err != nil || !strings.Contains(string(b), `"ok":true`) {
			t.Fatalf("final frame lost: length=%d err=%v", len(b), err)
		}
	}
}
func TestReviewExitedParentDoesNotLeaveChildHoldingStdout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, err := StartStdio(ctx, Command{Path: "/bin/sh", Args: []string{"-c", `sleep 60 & echo $!`}, Dir: t.TempDir(), Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(s)
	_ = s.Close()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("drain required timeout")
	}
	// The kernel can close a killed child's last pipe before publishing
	// its zombie state. Keep the same overall deadline for both observations.
	for {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		// Reaping before open removes the entry. Reaping between
		// open and read can instead make procfs report ESRCH.
		if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(stat), ") Z ") {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("grandchild still live")
		case <-time.After(time.Millisecond):
		}
	}
}
func TestReviewCancelClosesProcessGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s, err := StartStdio(ctx, Command{Path: "/bin/sh", Args: []string{"-c", `sleep 60 & wait`}, Dir: t.TempDir(), Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	done := make(chan struct{})
	go func() { _ = s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("close stuck")
	}
}
