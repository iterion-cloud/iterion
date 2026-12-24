// Package acpbridge connects a launcher's ACP stream and private HTTP
// handler to one networkless guest over the container's attached stdio.
// The guest executable links only the standard library and this package.
package acpbridge

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
)

const (
	Node    = "/usr/local/bin/node"
	Work    = "/tmp/work"
	Home    = "/tmp/home"
	Temp    = "/tmp/scratch"
	Address = "127.0.0.1:38088"
	Guest   = "/usr/local/bin/iterion-acp-guest"

	setup    byte = 1
	agent    byte = 2
	request  byte = 3
	reply    byte = 4
	content  byte = 5
	chunk         = 32 << 10
	metadata      = 64 << 10
)

var errProtocol = errors.New("acp: invalid worker exchange")

// layout is where the guest creates its directories, finds its programs and
// listens, and where the launch check finds the CLIs' managed directories
// and ends its walk above the session cwd: the image contract's fixed paths.
// Only this package's tests relocate it, into a scratch root.
var layout = struct{ node, work, home, temp, address, opt, etc, root string }{
	node: Node, work: Work, home: Home, temp: Temp, address: Address, opt: "/opt/iterion", etc: "/etc", root: "/",
}

// Launch contains only the pinned profile's synthetic environment and
// configuration. Paths inside the guest are fixed by the image contract.
type Launch struct {
	CLI, CLIVersion, Adapter, AdapterVersion string
	Env                                      []string
	Config                                   string
	MaxRequestBytes                          int64
}

func (l Launch) Directory() string { return layout.opt + "/" + l.CLI }
func (l Launch) Script() string    { return l.Directory() + "/dist/index.js" }
func (l Launch) Binary() string    { return l.Directory() + "/bin/" + l.CLI }

func (l Launch) valid() bool {
	return (l.CLI == "claude" || l.CLI == "codex") && l.CLIVersion != "" && l.Adapter != "" && l.AdapterVersion != "" &&
		len(l.Env) > 0 && (l.CLI == "codex") == (l.Config != "") && l.MaxRequestBytes > 0 && l.MaxRequestBytes <= math.MaxInt64-metadata
}

type sender struct {
	mu      sync.Mutex
	stopped atomic.Bool
	w       io.Writer
}

func (s *sender) send(kind byte, p []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame(kind, p)
}

// frame writes with mu held. A guest writes an endpoint and body under
// one lock, so no ACP completion can overtake an incoming POST.
func (s *sender) frame(kind byte, p []byte) error {
	if s.stopped.Load() {
		return errProtocol
	}
	var header [9]byte
	header[0] = kind
	binary.BigEndian.PutUint64(header[1:], uint64(len(p)))
	for _, part := range [][]byte{header[:], p} {
		if len(part) == 0 {
			continue
		}
		n, err := s.w.Write(part)
		if err != nil {
			return err
		}
		if n != len(part) {
			return io.ErrShortWrite
		}
	}
	return nil
}

// Write chunks opaque ACP bytes independently of either side's line cap.
func (s *sender) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		size := min(len(p), chunk)
		if err := s.send(agent, p[:size]); err != nil {
			return n, err
		}
		n += size
		p = p[size:]
	}
	return n, nil
}

func receive(r io.Reader, expected byte, limit int64) (byte, []byte, error) {
	var header [9]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	kind := header[0]
	size := binary.BigEndian.Uint64(header[1:])
	if kind == agent && expected != setup && expected != content {
		limit = chunk
	} else if kind != expected {
		return 0, nil, errProtocol
	}
	if (size == 0 && kind != content) || size > uint64(limit) || size > math.MaxInt {
		return 0, nil, errProtocol
	}
	// Avoid allocating an advertised size before any data has arrived.
	p, err := io.ReadAll(io.LimitReader(r, int64(size)))
	if err != nil || uint64(len(p)) != size {
		return 0, nil, errProtocol
	}
	return kind, p, nil
}
