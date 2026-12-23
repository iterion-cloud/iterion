//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func requireSetsid(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("setsid"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("setsid is missing: %v", err)
		}
		t.Skipf("setsid is missing: %v", err)
	}
}

// The command leads its own session and process group, as an exec'd command
// does: its `kill 0` and `kill -- -$$` reach its own processes only.
func TestCompletionCommandLeadsItsOwnSession(t *testing.T) {
	requireSetsid(t)
	c := NewCompletion("t")
	stdout, _ := runWrapped(t, c, "", "sh", "-c", `read -r pid comm state ppid pgrp sid rest < /proc/self/stat; printf '%s %s %s' "$pid" "$pgrp" "$sid"`)
	clean, _, ended := c.Settle(stdout)
	if !ended {
		t.Fatalf("no completion line in %q", stdout)
	}
	f := strings.Fields(string(clean))
	if len(f) != 3 || f[0] != f[1] || f[0] != f[2] {
		t.Fatalf("pid, process group, session = %v: the command does not lead its own session", f)
	}
}

// A TERM sent to the wrapper — by the command's own cleanup, by a pattern
// kill — does not end it before it reports the command's end.
func TestCompletionOutlivesASignalToTheWrapper(t *testing.T) {
	requireSetsid(t)
	c := NewCompletion("t")
	stdout, code := runWrapped(t, c, "", "sh", "-c", `kill -TERM "$PPID"; sleep 0.2; printf done`)
	clean, status, ended := c.Settle(stdout)
	if !ended {
		t.Fatalf("a TERM to the wrapper lost the completion line: %q (exit %d)", stdout, code)
	}
	if status != 0 || string(clean) != "done" {
		t.Fatalf("status %d, stdout %q: want 0 and the command's own output", status, clean)
	}
}

// TestCompletionHelperFillsANonBlockingStdout is not a test: run as the
// command of TestCompletionRetriesALineOnAFullStdout, it makes the shared
// stdout non-blocking, fills the pipe and exits — the way a program using
// asyncio's write pipe leaves it.
func TestCompletionHelperFillsANonBlockingStdout(t *testing.T) {
	if os.Getenv("ITERION_COMPLETION_HELPER") != "fill" {
		t.Skip("the helper runs only as the command of TestCompletionRetriesALineOnAFullStdout")
	}
	if err := syscall.SetNonblock(1, true); err != nil {
		os.Exit(2)
	}
	buf := bytes.Repeat([]byte("x"), 65536)
	for len(buf) > 0 {
		n, err := syscall.Write(1, buf)
		if n > 0 {
			buf = buf[n:]
		}
		if err == syscall.EAGAIN {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			os.Exit(3)
		}
	}
	os.Exit(0)
}

// A command that leaves stdout non-blocking and full does not lose the
// completion line: the wrapper retries it until the reader drains the pipe.
func TestCompletionRetriesALineOnAFullStdout(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := NewCompletion("t")
	wrapped := c.Wrap([]string{self, "-test.run=^TestCompletionHelperFillsANonBlockingStdout$"})
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Env = append(os.Environ(), "ITERION_COMPLETION_HELPER=fill")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// A slow reader: the pipe is full when the command exits.
	time.Sleep(time.Second)
	stdout, rerr := io.ReadAll(out)
	if werr := cmd.Wait(); werr != nil || rerr != nil {
		t.Fatalf("the wrapped helper failed: wait %v, read %v", werr, rerr)
	}
	clean, status, ended := c.Settle(stdout)
	if !ended {
		t.Fatalf("a full non-blocking stdout lost the completion line (%d bytes arrived)", len(stdout))
	}
	if status != 0 || len(clean) != 65536 || strings.Trim(string(clean), "x") != "" {
		t.Fatalf("status %d, %d bytes of output: want 0 and the helper's 65536 bytes", status, len(clean))
	}
}

// bashAsSh returns a directory whose `sh` is bash — the shell of images whose
// /bin/sh is bash, which reads SHELLOPTS from the environment — and a PATH
// that finds it first.
func bashAsSh(t *testing.T) (sh, path string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("bash is missing: %v", err)
		}
		t.Skipf("bash is missing: %v", err)
	}
	dir := t.TempDir()
	sh = filepath.Join(dir, "sh")
	if err := os.Symlink(bash, sh); err != nil {
		t.Fatal(err)
	}
	return sh, dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

// Shell options the environment hands a bash that is sh keep the command's
// own status: errexit would end the wrapper on the failing command before its
// line, and job control would make setsid fork and return 0 at once.
func TestCompletionSurvivesInheritedShellOptions(t *testing.T) {
	requireSetsid(t)
	for _, opts := range []string{"errexit", "monitor"} {
		t.Run(opts, func(t *testing.T) {
			sh, path := bashAsSh(t)
			c := NewCompletion("t")
			wrapped := c.Wrap([]string{"sh", "-c", "sleep 0.2; exit 5"})
			cmd := exec.Command(sh, wrapped[1:]...)
			key, value := c.SessionEnv()
			cmd.Env = append(os.Environ(), key+"="+value, "PATH="+path, "SHELLOPTS="+opts)
			out, _ := cmd.Output()
			_, status, ended := c.Settle(out)
			if !ended || status != 5 {
				t.Fatalf("SHELLOPTS=%s: ended=%v status=%d, want the command's own 5 (%q)", opts, ended, status, out)
			}
		})
	}
}

// laggingStdoutRun runs the real sweep program here, at once, and hands its
// whole stdout — its running line first — to the client lag late: a driver
// whose stream trails a program that has already signalled.
type laggingStdoutRun struct{ lag time.Duration }

func (r *laggingStdoutRun) Driver() string { return "lagging-stdout" }
func (r *laggingStdoutRun) Command(ctx context.Context, argv []string, _ ExecOpts) *exec.Cmd {
	lagging := `"$@" | { sleep ` + strconv.FormatFloat(r.lag.Seconds(), 'f', -1, 64) + `; cat; }`
	return exec.CommandContext(ctx, "sh", append([]string{"-c", lagging, "sweep"}, argv...)...)
}
func (r *laggingStdoutRun) Exec(context.Context, []string, ExecOpts) (ExecResult, error) {
	return ExecResult{}, nil
}
func (r *laggingStdoutRun) Cleanup(context.Context) error { return nil }

// A sweep whose program signals the command's session within its budget, and
// whose stdout reaches the client after that budget but within the line's
// grace, proves the command stopped: the late line lifts the cut, and the
// program's report arrives whole (#4321).
func TestSweepWithALaggingStdoutProvesTheCommandStopped(t *testing.T) {
	t.Setenv(SweepAttemptTimeoutEnv, "")
	requireSetsid(t)
	c := NewCompletion("t")
	wrapped := c.Wrap([]string{"sleep", "30"})
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	key, value := c.SessionEnv()
	cmd.Env = append(os.Environ(), key+"="+value)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(ended)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-ended
	})
	// The command's session runs: its wrapper has dated it.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(c.sinceFile()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the wrapped command did not date its session within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	const budget, lag = 500 * time.Millisecond, time.Second
	o := c.Sweep(&laggingStdoutRun{lag: lag}, budget)
	if !o.Stopped() || len(o.Report.Stopped) == 0 {
		t.Fatalf("a sweep whose stdout lagged %s past a %s budget: ran=%v stopped=%v report=%+v err=%v, want the command's session proven stopped", lag, budget, o.Ran, o.Stopped(), o.Report, o.Err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the command the sweep proved stopped still runs 5s later")
	}
}
