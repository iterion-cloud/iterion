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
	caps     []string
	// shallow is set when the client sent `shallow <oid>` lines: the forge
	// would graft them, and the gateway's ancestry proof reads no graft.
	shallow bool
	// pushOptions is set when the client asked for the `push-options`
	// capability: a list of options follows the commands, and a forge acts
	// on some of them (GitLab's merge_request.create opens a merge request).
	pushOptions bool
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
func (p *pushRequest) sideBand() bool {
	return p.hasCap("side-band-64k") || p.hasCap("side-band")
}

// reportStatus reports whether the client asked for a per-ref status report,
// the only channel an in-protocol refusal reaches it through.
func (p *pushRequest) reportStatus() bool {
	return p.hasCap("report-status") || p.hasCap("report-status-v2")
}

// errPushCert is returned for a signed push: its commands ride inside a
// certificate block, and the gateway judges commands it can read.
var errPushCert = errors.New("signed pushes (push-cert) are refused")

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
			var caps string
			cmdText, caps, _ = strings.Cut(line, "\x00")
			req.caps = strings.Fields(caps)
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
		return nil, fmt.Errorf("%w: the push names no command", errMalformedPkt)
	}
	req.pushOptions = req.hasCap("push-options")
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
