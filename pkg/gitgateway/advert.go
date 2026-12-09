package gitgateway

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
)

// advertisement is the ref advertisement of a smart-HTTP info/refs response
// in protocol v0: the refs the forge holds and the capabilities it offers.
type advertisement struct {
	refs []string
	caps []string
}

// headTarget returns the ref HEAD points at, from the `symref=HEAD:<ref>`
// capability, or "" when the forge did not advertise one (an unborn HEAD).
func (a *advertisement) headTarget() string {
	for _, c := range a.caps {
		if target, ok := strings.CutPrefix(c, "symref=HEAD:"); ok {
			return target
		}
	}
	return ""
}

// readServiceHeader reads the `# service=<service>` packet and the flush that
// open a smart-HTTP info/refs response, returning their bytes verbatim.
func readServiceHeader(r io.Reader, service string) ([]byte, error) {
	payload, flush, err := readPkt(r)
	if err != nil {
		return nil, fmt.Errorf("read the service header: %w", err)
	}
	want := "# service=" + service
	if flush || string(bytes.TrimSuffix(payload, []byte("\n"))) != want {
		return nil, fmt.Errorf("%w: the advertisement does not open with %q", errMalformedPkt, want)
	}
	if _, flush, err = readPkt(r); err != nil || !flush {
		if err == nil {
			err = fmt.Errorf("%w: no flush after the service header", errMalformedPkt)
		}
		return nil, fmt.Errorf("read the service header: %w", err)
	}
	head, err := encodePkt(payload)
	if err != nil {
		return nil, err
	}
	return append(head, pktFlush...), nil
}

// readAdvertisement reads a whole v0 smart-HTTP info/refs response for
// service. A name ending in `^{}` names no ref of its own: a peeled tag line,
// or the `capabilities^{}` placeholder that is all an empty repository
// advertises. `.have` lines name an alternate's objects, not a ref.
func readAdvertisement(r io.Reader, service string) (*advertisement, error) {
	if _, err := readServiceHeader(r, service); err != nil {
		return nil, err
	}
	adv := &advertisement{}
	first := true
	for {
		payload, flush, err := readPkt(r)
		if err != nil {
			return nil, fmt.Errorf("read the ref advertisement: %w", err)
		}
		if flush {
			return adv, nil
		}
		line := string(bytes.TrimSuffix(payload, []byte("\n")))
		if first {
			var caps string
			line, caps, _ = strings.Cut(line, "\x00")
			adv.caps = strings.Fields(caps)
			first = false
		}
		if strings.HasPrefix(line, "shallow ") {
			continue
		}
		_, name, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("%w: advertisement line %q names no ref", errMalformedPkt, line)
		}
		if name == ".have" || strings.HasSuffix(name, "^{}") {
			continue
		}
		adv.refs = append(adv.refs, name)
	}
}

// unadvertisedCaps are the forge capabilities the gateway removes from the
// receive-pack advertisement it relays: it refuses every push that uses them,
// so the agent's git is never offered them (git's send-pack then refuses
// `git push -o` and never signs a push itself).
var unadvertisedCaps = []string{"push-options", "push-cert"}

// noThinPrefix reads a receive-pack info/refs response up to its first ref
// line and returns those bytes with `no-thin` added to the capabilities that
// line carries, and unadvertisedCaps removed from them; the rest of the response follows unchanged on r. no-thin makes
// the client send every delta base its pack needs, so the gateway can index the
// pack against its mirror without --fix-thin. A first ref line that carries no
// capability list is refused: the gateway would forward an advertisement whose
// capabilities it did not set.
func noThinPrefix(r io.Reader) ([]byte, error) {
	out, err := readServiceHeader(r, "git-receive-pack")
	if err != nil {
		return nil, err
	}
	payload, flush, err := readPkt(r)
	if err != nil {
		return nil, fmt.Errorf("read the first advertised ref: %w", err)
	}
	if flush {
		return nil, fmt.Errorf("%w: the receive-pack advertisement carries no ref line", errMalformedPkt)
	}
	line := string(bytes.TrimSuffix(payload, []byte("\n")))
	ref, caps, ok := strings.Cut(line, "\x00")
	if !ok {
		return nil, fmt.Errorf("%w: the first advertised ref carries no capability list", errMalformedPkt)
	}
	var fields []string
	for _, c := range strings.Fields(caps) {
		name, _, _ := strings.Cut(c, "=")
		if !slices.Contains(unadvertisedCaps, name) {
			fields = append(fields, c)
		}
	}
	if !slices.Contains(fields, "no-thin") {
		fields = append(fields, "no-thin")
	}
	pkt, err := encodePkt([]byte(ref + "\x00" + strings.Join(fields, " ") + "\n"))
	if err != nil {
		return nil, err
	}
	return append(out, pkt...), nil
}
