package gitgateway

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
)

// reasonPrefix opens every refusal reason the client sees, so a refused
// push names the gateway, not the forge, in git's ` ! [remote rejected]`.
const reasonPrefix = "iterion gateway: "

// siblingRefused is the reason given to a command the policy let through,
// when another command of the same push was refused: one refusal refuses the
// request, nothing of it reaches the forge.
const siblingRefused = "another command of this push was refused"

// sideBandChunk is the data a side-band-64k packet carries at most: the
// packet, its 4-byte header and band byte included, fills maxPktLen, as git's
// send_sideband frames it (sideband.c, packet_max - 5).
const sideBandChunk = maxPktLen - 5

// refusalReport renders the receive-pack result that refuses every command of
// req: `unpack ok`, then one `ng <ref> iterion gateway: <reason>` per command
// in the order the client sent them, then a flush. reasons[i] is command i's
// own reason; an empty one becomes siblingRefused. When the client asked for
// side-band, the report travels on band 1 and the response ends with a flush
// of its own, as receive-pack writes it.
func refusalReport(req *pushRequest, reasons []string) ([]byte, error) {
	var report bytes.Buffer
	lines := []string{"unpack ok\n"}
	for i, c := range req.commands {
		reason := siblingRefused
		if i < len(reasons) && reasons[i] != "" {
			reason = reasons[i]
		}
		lines = append(lines, "ng "+c.Ref+" "+reasonPrefix+oneLine(reason)+"\n")
	}
	for _, l := range lines {
		pkt, err := encodePkt([]byte(l))
		if err != nil {
			return nil, err
		}
		report.Write(pkt)
	}
	report.WriteString(pktFlush)
	if !req.sideBand() {
		return report.Bytes(), nil
	}
	var out bytes.Buffer
	data := report.Bytes()
	for len(data) > 0 {
		n := min(len(data), sideBandChunk)
		pkt, err := encodePkt(append([]byte{1}, data[:n]...))
		if err != nil {
			return nil, err
		}
		out.Write(pkt)
		data = data[n:]
	}
	out.WriteString(pktFlush)
	return out.Bytes(), nil
}

// oneLine keeps a reason on the one line a status report gives it.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// maxReportRefs bounds the per-ref lines the gateway keeps of a forge's
// status report: one per command of the push, which maxCommands bounds.
const maxReportRefs = maxCommands

// forgeReport reads, as it streams past, the status report a forge answers a
// forwarded push with: `unpack <status>`, then `ok <ref>` or `ng <ref>
// <reason>` per command (report-status-v2 adds `option` lines), then a
// flush — on side-band 1 when the client asked side-band-64k. It holds at
// most one partial packet per framing level and never fails the relay: a
// report it cannot read is recorded in err.
type forgeReport struct {
	sideBand bool

	outer []byte // unread bytes of the side-band framing
	inner []byte // unread bytes of the report itself
	// outerDone is set once the side-band framing's flush is read.
	outerDone bool
	// done is set once the report's own flush is read.
	done bool
	err  error

	// unpack is the text after `unpack `: "ok" when the forge stored the pack.
	unpack string
	// refs maps each reported ref to "" (ok) or the forge's reason (ng).
	refs map[string]string
}

func newForgeReport(sideBand bool) *forgeReport {
	return &forgeReport{sideBand: sideBand, refs: map[string]string{}}
}

// Write feeds the next bytes of the forge's response.
func (f *forgeReport) Write(p []byte) (int, error) {
	if f.err != nil {
		return len(p), nil
	}
	if !f.sideBand {
		f.inner = append(f.inner, p...)
		f.readReport()
		return len(p), nil
	}
	f.outer = append(f.outer, p...)
	for f.err == nil && !f.outerDone {
		payload, flush, n, err := nextPkt(f.outer)
		if err != nil {
			f.err = fmt.Errorf("side-band framing: %w", err)
			break
		}
		if n == 0 {
			break
		}
		f.outer = f.outer[n:]
		if flush {
			f.outerDone = true
			break
		}
		switch payload[0] {
		case 1:
			f.inner = append(f.inner, payload[1:]...)
			f.readReport()
		case 2:
			// Progress, for the client's terminal.
		case 3:
			f.err = fmt.Errorf("the forge sent a fatal error: %s", oneLine(string(payload[1:])))
		default:
			f.err = fmt.Errorf("side-band packet on band %d", payload[0])
		}
	}
	return len(p), nil
}

// readReport consumes the complete report lines buffered in inner.
func (f *forgeReport) readReport() {
	for f.err == nil {
		payload, flush, n, err := nextPkt(f.inner)
		if err != nil {
			f.err = fmt.Errorf("status report: %w", err)
			return
		}
		if n == 0 {
			return
		}
		f.inner = f.inner[n:]
		if f.done {
			f.err = errors.New("status report: data after its flush")
			return
		}
		if flush {
			f.done = true
			continue
		}
		line := strings.TrimSuffix(string(payload), "\n")
		if f.unpack == "" {
			status, ok := strings.CutPrefix(line, "unpack ")
			if !ok || status == "" {
				f.err = fmt.Errorf("status report opens with %q, not `unpack <status>`", line)
				return
			}
			f.unpack = status
			continue
		}
		verb, rest, _ := strings.Cut(line, " ")
		switch verb {
		case "ok", "ng":
			ref, reason, _ := strings.Cut(rest, " ")
			if ref == "" {
				f.err = fmt.Errorf("status report line %q names no ref", line)
				return
			}
			if _, seen := f.refs[ref]; !seen && len(f.refs) == maxReportRefs {
				f.err = fmt.Errorf("status report names more than %d refs", maxReportRefs)
				return
			}
			if verb == "ng" && reason == "" {
				reason = "refused without a reason"
			}
			f.refs[ref] = reason
		case "option":
			// report-status-v2 detail of the preceding `ok`.
		default:
			f.err = fmt.Errorf("status report line %q is not ok/ng/option", line)
			return
		}
	}
}

// verdict returns why the forge did not confirm ref, or "" when it answered
// `ok <ref>` in a report it unpacked and ended.
func (f *forgeReport) verdict(ref string) string {
	switch {
	case f.err != nil:
		return "the forge's status report is unreadable (" + f.err.Error() + "); whether it applied the push is unknown"
	case !f.done || (f.sideBand && !f.outerDone):
		return "the forge's status report ended early; whether it applied the push is unknown"
	case f.unpack != "ok":
		return "the forge failed to unpack the push: " + f.unpack
	}
	reason, reported := f.refs[ref]
	switch {
	case !reported:
		return "the forge's status report does not name this ref"
	case reason != "":
		return "the forge refused it: " + oneLine(reason)
	}
	return ""
}

// nextPkt frames the first pkt-line of buf: n is the bytes it spans, 0 when
// buf does not hold it whole yet.
func nextPkt(buf []byte) (payload []byte, flush bool, n int, err error) {
	if len(buf) < 4 {
		return nil, false, 0, nil
	}
	size, err := parsePktLen([4]byte(buf[:4]))
	if err != nil {
		return nil, false, 0, err
	}
	switch {
	case size == 0:
		return nil, true, 4, nil
	case size <= 4:
		return nil, false, 0, fmt.Errorf("%w: length %04x carries no payload", errMalformedPkt, size)
	case size > maxPktLen:
		return nil, false, 0, fmt.Errorf("%w: length %d exceeds %d", errMalformedPkt, size, maxPktLen)
	case len(buf) < size:
		return nil, false, 0, nil
	}
	return buf[4:size], false, size, nil
}
