package gitgateway

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxCommands bounds the command list of one push. A push names one command
// per ref it updates; a list longer than this is not a run pushing its work.
const maxCommands = 4096

// Command is one ref update of a push: `<old> <new> <ref>`. An all-zero old
// creates the ref, an all-zero new deletes it.
type Command struct {
	Old string
	New string
	Ref string
}

// IsCreate reports whether the command creates its ref.
func (c Command) IsCreate() bool { return isZeroOID(c.Old) }

// IsDelete reports whether the command deletes its ref.
func (c Command) IsDelete() bool { return isZeroOID(c.New) }

// pushRequest is the command section of a receive-pack request, read up to
// its flush; the pack follows it on the wire.
type pushRequest struct {
	commands []Command
	// caps is the capability list of the first command, one token per
	// capability exactly as receive-pack reads it (see parseCapabilities).
	caps []string
	// shallow is set when the client sent `shallow <oid>` lines: the forge
	// would graft them, and the gateway's ancestry proof reads no graft.
	shallow bool
	// capRefusal is set when caps holds a capability the gateway does not
	// forward (push-options among them: a list of options follows the
	// commands, and a forge acts on some of them — GitLab's
	// merge_request.create opens a merge request). It wraps
	// errRefusedCapability; the push is refused whole.
	capRefusal error
}

// hasCap reports whether the client asked for capability name (an exact
// name, or name=value).
func (p *pushRequest) hasCap(name string) bool {
	for _, c := range p.caps {
		if c == name || strings.HasPrefix(c, name+"=") {
			return true
		}
	}
	return false
}

// sideBand reports whether the client multiplexes the response on side-band 1.
// side-band-64k is the only side-band receive-pack advertises and reads.
func (p *pushRequest) sideBand() bool {
	return p.hasCap("side-band-64k")
}

// reportStatus reports whether the client asked for a per-ref status report,
// the only channel an in-protocol refusal reaches it through and the one the
// gateway reads the forge's verdict on.
func (p *pushRequest) reportStatus() bool {
	return p.hasCap("report-status") || p.hasCap("report-status-v2")
}

// forwardedCaps are the client capabilities the gateway forwards to the
// forge, each mapped to whether it carries a `=<value>`. They are what git's
// send-pack asks of a receive-pack (report-status, report-status-v2,
// side-band-64k, quiet, atomic, object-format, agent, session-id) plus
// ofs-delta, which other clients send; none changes what the forge does with
// the commands beyond how it reports them. Anything else is refused:
// push-options (options a forge acts on), push-cert, and every capability
// receive-pack does not read — the gateway forwards only what it understands.
var forwardedCaps = map[string]bool{
	"report-status":    false,
	"report-status-v2": false,
	"side-band-64k":    false,
	"quiet":            false,
	"atomic":           false,
	"ofs-delta":        false,
	"agent":            true,
	"object-format":    true,
	"session-id":       true,
}

// errRefusedCapability is wrapped by every capabilityRefusal.
var errRefusedCapability = errors.New("capability refused by the gateway")

// capabilityRefusal names the first capability of a push the gateway does
// not forward; its message is the reason the client reads.
type capabilityRefusal struct {
	capability string
	reason     string
}

func (e *capabilityRefusal) Error() string { return e.reason }

func (e *capabilityRefusal) Unwrap() error { return errRefusedCapability }

// parseCapabilities reads the capability segment of the first command — the
// bytes between its first NUL and the end of the packet — the way git's
// receive-pack must be assumed to read it, and refuses every spelling where
// the two readings could differ. receive-pack reads the segment as a C string
// (up to the next NUL) and finds a feature by substring, preceded by the start
// or a space, tab, CR or LF and followed by the end, one of those or `=`
// (parse_feature_value in git's connect.c). The gateway therefore accepts
// only what git's send-pack writes: an optional leading space, then tokens of
// printable ASCII separated by exactly one space, no token repeated. A NUL,
// any other byte or separator, an empty token or a repeated name is
// errMalformedPkt.
func parseCapabilities(segment string) ([]string, error) {
	list := strings.TrimPrefix(segment, " ")
	if list == "" {
		return nil, nil
	}
	for i := 0; i < len(list); i++ {
		if c := list[i]; c != ' ' && (c < 0x21 || c > 0x7e) {
			return nil, fmt.Errorf("%w: the capability list holds byte %#02x, outside printable ASCII", errMalformedPkt, c)
		}
	}
	tokens := strings.Split(list, " ")
	seen := make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		if tok == "" {
			return nil, fmt.Errorf("%w: the capability list %q separates its capabilities with other than one space", errMalformedPkt, segment)
		}
		name, _, _ := strings.Cut(tok, "=")
		if seen[name] {
			return nil, fmt.Errorf("%w: the capability list names %q twice", errMalformedPkt, name)
		}
		seen[name] = true
	}
	return tokens, nil
}

// refuseCapabilities returns a capabilityRefusal for the first token of caps
// the gateway does not forward, or nil when it forwards them all.
func refuseCapabilities(caps []string) error {
	for _, tok := range caps {
		name, value, hasValue := strings.Cut(tok, "=")
		if name == "push-options" {
			return &capabilityRefusal{capability: tok, reason: "push options are refused"}
		}
		takesValue, known := forwardedCaps[name]
		switch {
		case !known:
			return &capabilityRefusal{capability: tok, reason: fmt.Sprintf("capability %q is not forwarded by the gateway", tok)}
		case takesValue != hasValue || (hasValue && value == ""):
			return &capabilityRefusal{capability: tok, reason: fmt.Sprintf("capability %q is not spelled as the gateway forwards it", tok)}
		case name == "object-format" && value != "sha1" && value != "sha256":
			return &capabilityRefusal{capability: tok, reason: fmt.Sprintf("object format %q is not one the gateway reads", value)}
		}
	}
	return nil
}

// errPushCert is returned for a signed push: its commands ride inside a
// certificate block, and the gateway judges commands it can read.
var errPushCert = errors.New("signed pushes (push-cert) are refused")

// errNoCommand is returned for a request whose first packet is the flush.
// Alone in the body it is git's authentication probe (isProbe); with anything
// after it, it is a push the gateway cannot judge.
var errNoCommand = fmt.Errorf("%w: the push names no command", errMalformedPkt)

// parsePushRequest reads the command section of a receive-pack request from
// r, up to and including its flush packet. Anything it cannot read exactly —
// a malformed packet, a command that is not `<old> <new> <ref>`, an object id
// of the wrong length or case, a NUL outside the first command — is an error,
// so the gateway never judges a request the forge would read differently.
func parsePushRequest(r io.Reader) (*pushRequest, error) {
	req := &pushRequest{}
	for {
		payload, flush, err := readPkt(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("read the push command list: %w", err)
		}
		if flush {
			break
		}
		line := string(bytes.TrimSuffix(payload, []byte("\n")))
		if len(req.commands) == 0 {
			if oid, ok := strings.CutPrefix(line, "shallow "); ok {
				if !isHexOID(oid) {
					return nil, fmt.Errorf("%w: shallow line names %q, not an object id", errMalformedPkt, oid)
				}
				req.shallow = true
				continue
			}
			if strings.HasPrefix(line, "push-cert") {
				return nil, errPushCert
			}
		}
		if len(req.commands) == maxCommands {
			return nil, fmt.Errorf("the push names more than %d commands", maxCommands)
		}
		cmdText := line
		if len(req.commands) == 0 {
			var segment string
			cmdText, segment, _ = strings.Cut(line, "\x00")
			if req.caps, err = parseCapabilities(segment); err != nil {
				return nil, err
			}
		} else if strings.Contains(line, "\x00") {
			return nil, fmt.Errorf("%w: a NUL outside the first command", errMalformedPkt)
		}
		cmd, err := parseCommand(cmdText)
		if err != nil {
			return nil, err
		}
		req.commands = append(req.commands, cmd)
	}
	if len(req.commands) == 0 {
		if req.shallow {
			return nil, fmt.Errorf("%w: the push names shallow commits and no command", errMalformedPkt)
		}
		return nil, errNoCommand
	}
	req.capRefusal = refuseCapabilities(req.caps)
	oidLen := 40
	if req.hasCap("object-format=sha256") {
		oidLen = 64
	}
	for _, c := range req.commands {
		if len(c.Old) != oidLen || len(c.New) != oidLen {
			return nil, fmt.Errorf("%w: command for %q carries object ids of %d/%d hex digits, the push's object format takes %d", errMalformedPkt, c.Ref, len(c.Old), len(c.New), oidLen)
		}
	}
	return req, nil
}

// isProbe reports whether the request parsePushRequest answered err for is
// git's authentication probe, rest being what follows the part it read. A
// push larger than http.postBuffer (1 MiB by default) cannot be replayed, so
// git first posts a body of exactly one flush packet and sends the push only
// once that request is accepted (probe_rpc in git's remote-curl.c). A body
// that goes on after the flush, or that fails to be read, is no probe.
func isProbe(err error, rest io.Reader) bool {
	if !errors.Is(err, errNoCommand) {
		return false
	}
	var next [1]byte
	_, readErr := io.ReadFull(rest, next[:])
	return errors.Is(readErr, io.EOF)
}

// parseCommand reads one `<old> SP <new> SP <ref>` command.
func parseCommand(text string) (Command, error) {
	parts := strings.SplitN(text, " ", 3)
	if len(parts) != 3 || parts[2] == "" {
		return Command{}, fmt.Errorf("%w: %q is not `<old> <new> <ref>`", errMalformedPkt, text)
	}
	if !isHexOID(parts[0]) || !isHexOID(parts[1]) {
		return Command{}, fmt.Errorf("%w: %q does not carry two object ids", errMalformedPkt, text)
	}
	if strings.ContainsAny(parts[2], " \x00\n") {
		return Command{}, fmt.Errorf("%w: ref %q holds a space, NUL or newline", errMalformedPkt, parts[2])
	}
	return Command{Old: parts[0], New: parts[1], Ref: parts[2]}, nil
}

// isHexOID reports whether s is a SHA-1 or SHA-256 object id in lower-case
// hex, the only spelling git writes on the wire.
func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isZeroOID reports whether oid is the all-zero object id.
func isZeroOID(oid string) bool {
	return oid != "" && strings.Trim(oid, "0") == ""
}
