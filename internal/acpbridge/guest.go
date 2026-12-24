package acpbridge

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// Run is the private container entrypoint. A new process and network
// namespace are required on every call. EOF ends the guest and its pair.
func Run(parent context.Context, in io.Reader, out io.Writer) error {
	_, raw, err := receive(in, setup, metadata)
	var launch Launch
	if err != nil || json.Unmarshal(raw, &launch) != nil || !launch.valid() {
		return errProtocol
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	for _, dir := range []string{layout.work, layout.home, layout.temp} {
		if os.Mkdir(dir, 0700) != nil {
			return errProtocol
		}
	}
	if launch.Config != "" {
		if os.Mkdir(layout.home+"/.codex", 0700) != nil || os.WriteFile(layout.home+"/.codex/config.toml", []byte(launch.Config), 0600) != nil {
			return errProtocol
		}
	}
	// The work directory is the process cwd and the session cwd: the host
	// profile opens its session there.
	if err := CheckLaunch(launch.CLI, launch.Env, layout.work); err != nil {
		return err
	}
	if !launch.verify(ctx) {
		return errProtocol
	}
	listener, err := net.Listen("tcp4", layout.address)
	if err != nil {
		return errProtocol
	}
	g := &guest{sender: sender{w: out}, ctx: ctx, cancel: cancel, limit: launch.MaxRequestBytes, answer: make(chan []byte)}
	server := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	defer server.Close()
	serving := make(chan error, 1)
	go func() { serving <- server.Serve(listener) }()

	cmd := exec.CommandContext(ctx, layout.node, launch.Script())
	cmd.Env, cmd.Dir, cmd.Stdout = launch.Env, layout.work, &g.sender
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errProtocol
	}
	defer stdin.Close()
	if cmd.Start() != nil {
		return errProtocol
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	go func() { g.read(in, stdin); cancel() }()
	select {
	case <-ctx.Done():
	case <-serving:
	case err := <-exited:
		return err
	}
	cancel()
	// The guest exits as the main process. The runtime tears down any
	// helper descendants in this private PID namespace.
	return errProtocol
}

func (l Launch) verify(ctx context.Context) bool {
	raw, err := os.ReadFile(l.Directory() + "/package.json")
	var pkg struct{ Name, Version string }
	if err != nil || json.Unmarshal(raw, &pkg) != nil || pkg.Name != l.Adapter || pkg.Version != l.AdapterVersion {
		return false
	}
	cmd := exec.CommandContext(ctx, l.Binary(), "--version")
	cmd.Dir, cmd.Env = layout.work, l.Env
	output, err := cmd.Output()
	want := "codex-cli " + l.CLIVersion
	if l.CLI == "claude" {
		want = l.CLIVersion + " (Claude Code)"
	}
	return err == nil && strings.TrimSpace(string(output)) == want
}

type guest struct {
	sender
	ctx    context.Context
	cancel context.CancelFunc
	limit  int64
	begun  atomic.Bool
	answer chan []byte
}

func (g *guest) read(in io.Reader, stdin io.Writer) {
	for {
		// Only the trusted launcher writes this direction. It bounds
		// response bodies before constructing the native stream.
		kind, p, err := receive(in, reply, math.MaxInt64)
		if err != nil {
			return
		}
		if kind == agent {
			if n, err := stdin.Write(p); err != nil || n != len(p) {
				return
			}
			continue
		}
		select {
		case g.answer <- p:
		case <-g.ctx.Done():
			return
		}
	}
}

func (g *guest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || (r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/responses") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// A second attempt invalidates the turn even before its body
	// arrives. Stop the adapter's output as well as the HTTP exchange.
	if !g.begun.CompareAndSwap(false, true) {
		g.stopped.Store(true)
		g.cancel()
		w.WriteHeader(http.StatusForbidden)
		return
	}
	meta, err := json.Marshal(endpoint{Path: r.URL.Path, RawQuery: r.URL.RawQuery})
	if err != nil || len(meta) >= metadata {
		g.cancel()
		return
	}
	if err := g.request(w, r, meta); err != nil {
		g.cancel()
		return
	}
	select {
	case p := <-g.answer:
		if len(p) < 2 {
			g.cancel()
			return
		}
		code := int(binary.BigEndian.Uint16(p[:2]))
		if code < 100 || code > 599 {
			g.cancel()
			return
		}
		if code == http.StatusOK {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(code)
		_, _ = w.Write(p[2:])
	case <-g.ctx.Done():
	case <-r.Context().Done():
		// Never allow a late answer to pair with the next request.
		g.cancel()
	}
}

// Announce the endpoint before reading a possibly stalled request. The
// launcher reserves or refuses the turn while still in its current phase.
func (g *guest) request(w http.ResponseWriter, r *http.Request, meta []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.frame(request, meta); err != nil {
		return err
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.limit))
	if err != nil {
		body = nil
	}
	return g.frame(content, body)
}
