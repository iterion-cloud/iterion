package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/internal/testfs"
)

// A detached runner can keep preparing its launch after the client stops
// waiting. Keep it alive until the server has drained all in-flight calls:
// merely suppressing the reply without cancelling the wait would hang here.
func TestMCPOperatorCancelLocalRunWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the detached runner fixture is a POSIX shell script")
	}
	srv := newOperatorTestServer(t)
	bin := filepath.Join(srv.WorkDir, "runner")
	testfs.WriteExecutable(t, bin, []byte(`#!/bin/sh
i=0
while [ ! -e "$0.release" ] && [ "$i" -lt 600 ]; do
  sleep 0.1
  i=$((i + 1))
done
`))
	t.Setenv("ITERION_BIN", bin)
	t.Setenv("HOME", srv.WorkDir)
	t.Chdir(srv.WorkDir)
	const bot = `schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow wait_for_birth:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`
	if err := os.WriteFile("wait.bot", []byte(bot), 0o600); err != nil {
		t.Fatal(err)
	}
	in, client := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runOperatorMCPServer(in, &out, srv)
		_ = in.Close()
	}()
	pids := func() int {
		files, err := filepath.Glob(filepath.Join(srv.StoreDir, "runs", "*", ".pid"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	defer func() {
		_ = client.Close()
		if err := os.WriteFile(bin+".release", nil, 0o600); err != nil {
			t.Error(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for pids() > 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if pids() != 0 {
			t.Error("runner was not reaped")
		}
	}()
	const launch = `{"jsonrpc":"2.0","id":"wait","method":"tools/call","params":{"name":"local_run","arguments":{"file_path":"wait.bot","start_timeout":"2m"}}}`
	if _, err := io.WriteString(client, launch+"\n"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for pids() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the detached runner never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	go func() {
		_, _ = io.WriteString(client, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"wa\u0069t"}}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`)
		_ = client.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not end the birth wait")
	}
	if pids() != 1 {
		t.Fatal("cancelling the wait stopped the detached runner")
	}
	dec := json.NewDecoder(&out)
	var resp mcpResponse
	if err := dec.Decode(&resp); err != nil || resp.ID == nil || string(*resp.ID) != "2" || resp.Result == nil {
		t.Fatalf("want only the tools/list reply, got id %v, error %v", resp.ID, err)
	}
	if err := dec.Decode(&resp); err != io.EOF {
		t.Fatal("cancelled call or notification received a response")
	}
}

func TestMCPOperatorIntegerIDs(t *testing.T) {
	for _, pair := range [][2]string{
		{"7", "7.0"}, {"7e0", "70e-1"}, {"-0", "0"},
		{"9007199254740993", "90071992547409930e-1"},
		{"1e1000000000", "10e999999999"},
	} {
		key := mcpIDKey(json.RawMessage(pair[0]))
		if key == "" || key != mcpIDKey(json.RawMessage(pair[1])) {
			t.Errorf("equivalent IDs %v did not match", pair)
		}
	}
	if mcpIDKey(json.RawMessage("7.01")) != "" {
		t.Error("accepted a fractional request ID")
	}
}

func TestMCPOperatorCancelWhileWriting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, client := io.Pipe()
		replies, out := io.Pipe()
		done := make(chan error, 1)
		stopped := make(chan struct{})
		go func() {
			done <- runOperatorLoop(in, out, func(ctx context.Context, req mcpRequest) mcpResponse {
				if req.Method == "tools/call" {
					<-ctx.Done()
					close(stopped)
				}
				return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: true}
			})
		}()
		_, _ = io.WriteString(client, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}
`)
		synctest.Wait()
		_, _ = io.WriteString(client, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`)
		synctest.Wait()
		_, _ = io.WriteString(client, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}
`)
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Error("cancellation stalled behind the tools/list reply")
		}
		_ = replies.Close()
		if err := <-done; err != io.ErrClosedPipe {
			t.Errorf("write error = %v, want closed pipe", err)
		}
		_ = client.Close()
	})
}

// The handlers wait only on their own context. The input pipe stays open
// while we inspect replies, just as a client waits without closing stdin.
func TestMCPOperatorConcurrentCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, client := io.Pipe()
		var out bytes.Buffer
		done := make(chan error, 1)
		started := make(chan string, 3)
		stopped := make(chan string, 3)
		go func() {
			done <- runOperatorLoop(in, &out, func(ctx context.Context, req mcpRequest) mcpResponse {
				id := string(*req.ID)
				if req.Method == "tools/call" && id != "9" {
					started <- id
					<-ctx.Done()
					stopped <- id
				}
				return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: req.Method}
			})
		}()
		send := func(body string) {
			t.Helper()
			if _, err := io.WriteString(client, `{"jsonrpc":"2.0",`+body+"}\n"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		cancel := func(id string) {
			send(`"method":"notifications/cancelled","params":{"requestId":` + id + `}`)
		}
		for _, id := range []string{"7", `"7"`, "9007199254740993"} {
			send(`"method":"tools/call","id":` + id)
			if len(started) != 1 || <-started != id {
				t.Fatalf("call %s did not start while input was open", id)
			}
		}
		cancel("9007199254740992")
		cancel("null")
		send(`"method":"notifications/cancelled","params":{"requestId":7,"reason":false}`)
		send(`"method":"notifications/cancelled","params":{"requestId":7,"reason":null}`)
		send(`"method":"notifications/cancelled","params":{"requestId":7},"id":null`)
		send(`"method":"notifications/cancelled","params":{"requestId":0,"requestID":7}`)
		send(`"method":"notifications/cancelled","params":{"requestId":0},"PARAMS":{"requestId":7}`)
		send(`"method":"notifications/initialized"`)
		if len(stopped) != 0 || out.Len() != 0 {
			t.Fatal("an unrelated or malformed notification cancelled a call or drew a reply")
		}
		send(`"method":"tools/list","id":8`)
		send(`"method":"tools/call","id":9`)
		for _, id := range []string{"8", "9"} {
			var resp mcpResponse
			line, err := out.ReadBytes('\n')
			if err != nil || json.Unmarshal(line, &resp) != nil || resp.ID == nil || string(*resp.ID) != id || resp.Result == nil {
				t.Fatalf("missing concurrent reply %s", id)
			}
		}
		for _, id := range []string{`"7"`, "9007199254740993", "7"} {
			cancel(id)
			if len(stopped) != 1 || <-stopped != id {
				t.Fatalf("cancellation did not stop exactly %s", id)
			}
			cancel(id) // completion has removed the call
		}
		_ = client.Close()
		if err := <-done; err != nil || out.Len() != 0 {
			t.Fatalf("cancelled calls left %d bytes, server error %v", out.Len(), err)
		}
	})
}
