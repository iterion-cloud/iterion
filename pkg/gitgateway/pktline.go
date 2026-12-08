package gitgateway

import (
	"errors"
	"fmt"
	"io"
)

// maxPktLen is the largest pkt-line git writes or accepts, its 4-byte length
// header included (LARGE_PACKET_MAX in git's pkt-line.h).
const maxPktLen = 65520

// pktFlush is the flush packet that ends a section of the protocol.
const pktFlush = "0000"

// errMalformedPkt is wrapped by every pkt-line the codec refuses to read.
var errMalformedPkt = errors.New("malformed pkt-line")

// readPkt reads one pkt-line from r. It returns flush=true for the flush
// packet `0000` and the payload otherwise. The other special packets of
// protocol v2 (`0001` delim, `0002` response-end), a length of 1 to 4 (no
// payload) and a length above maxPktLen are refused: none belongs to the
// sections this package reads, and accepting them would let a peer smuggle a
// section boundary the forge reads differently. An EOF before the first byte
// is io.EOF; an EOF inside a packet is io.ErrUnexpectedEOF.
func readPkt(r io.Reader) (payload []byte, flush bool, err error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, false, err
	}
	n, err := parsePktLen(head)
	if err != nil {
		return nil, false, err
	}
	if n == 0 {
		return nil, true, nil
	}
	if n <= 4 {
		return nil, false, fmt.Errorf("%w: length %04x carries no payload", errMalformedPkt, n)
	}
	if n > maxPktLen {
		return nil, false, fmt.Errorf("%w: length %d exceeds %d", errMalformedPkt, n, maxPktLen)
	}
	payload = make([]byte, n-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, false, err
	}
	return payload, false, nil
}

// parsePktLen decodes the 4 hex digits of a pkt-line header. git accepts
// either case.
func parsePktLen(head [4]byte) (int, error) {
	n := 0
	for _, c := range head {
		var v int
		switch {
		case c >= '0' && c <= '9':
			v = int(c - '0')
		case c >= 'a' && c <= 'f':
			v = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v = int(c-'A') + 10
		default:
			return 0, fmt.Errorf("%w: length header %q is not 4 hex digits", errMalformedPkt, head[:])
		}
		n = n<<4 | v
	}
	return n, nil
}

// encodePkt returns payload framed as one pkt-line. A payload that would not
// fit one packet is an error: the callers write short protocol lines only.
func encodePkt(payload []byte) ([]byte, error) {
	n := len(payload) + 4
	if n > maxPktLen {
		return nil, fmt.Errorf("pkt-line payload of %d bytes exceeds %d", len(payload), maxPktLen-4)
	}
	out := make([]byte, 0, n)
	out = fmt.Appendf(out, "%04x", n)
	return append(out, payload...), nil
}
