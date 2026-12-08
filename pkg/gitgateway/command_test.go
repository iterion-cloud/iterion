package gitgateway

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	oidA  = "1111111111111111111111111111111111111111"
	oidB  = "2222222222222222222222222222222222222222"
	zero  = "0000000000000000000000000000000000000000"
	oid64 = "3333333333333333333333333333333333333333333333333333333333333333"
	zer64 = "0000000000000000000000000000000000000000000000000000000000000000"
)

// pkts frames each line as a pkt-line; "0000" passes through as a flush and
// a line starting with "raw:" is written verbatim.
func pkts(t *testing.T, lines ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	for _, l := range lines {
		switch {
		case l == pktFlush:
			b.WriteString(pktFlush)
		case strings.HasPrefix(l, "raw:"):
			b.WriteString(strings.TrimPrefix(l, "raw:"))
		default:
			p, err := encodePkt([]byte(l))
			if err != nil {
				t.Fatal(err)
			}
			b.Write(p)
		}
	}
	return b.Bytes()
}

func TestParsePushRequest(t *testing.T) {
	type want struct {
		commands    []Command
		caps        []string
		shallow     bool
		pushOptions bool
	}
	for _, tc := range []struct {
		name  string
		wire  []string
		want  *want
		isErr error
	}{
		{
			name: "one creation with capabilities",
			wire: []string{zero + " " + oidA + " refs/heads/f\x00report-status side-band-64k agent=git/2.47\n", pktFlush, "raw:PACK"},
			want: &want{
				commands: []Command{{Old: zero, New: oidA, Ref: "refs/heads/f"}},
				caps:     []string{"report-status", "side-band-64k", "agent=git/2.47"},
			},
		},
		{
			name: "two commands, the second without capabilities",
			wire: []string{oidA + " " + oidB + " refs/heads/f\x00report-status\n", oidB + " " + oidA + " refs/heads/g\n", pktFlush},
			want: &want{
				commands: []Command{{Old: oidA, New: oidB, Ref: "refs/heads/f"}, {Old: oidB, New: oidA, Ref: "refs/heads/g"}},
				caps:     []string{"report-status"},
			},
		},
		{
			name: "sha256 object format",
			wire: []string{zer64 + " " + oid64 + " refs/heads/f\x00report-status object-format=sha256\n", pktFlush},
			want: &want{
				commands: []Command{{Old: zer64, New: oid64, Ref: "refs/heads/f"}},
				caps:     []string{"report-status", "object-format=sha256"},
			},
		},
		{
			name: "shallow lines before the commands",
			wire: []string{"shallow " + oidB + "\n", zero + " " + oidA + " refs/heads/f\x00report-status\n", pktFlush},
			want: &want{
				commands: []Command{{Old: zero, New: oidA, Ref: "refs/heads/f"}},
				caps:     []string{"report-status"},
				shallow:  true,
			},
		},
		{
			name: "push options asked",
			wire: []string{zero + " " + oidA + " refs/heads/f\x00report-status push-options\n", pktFlush, "merge_request.create\n", pktFlush},
			want: &want{
				commands:    []Command{{Old: zero, New: oidA, Ref: "refs/heads/f"}},
				caps:        []string{"report-status", "push-options"},
				pushOptions: true,
			},
		},
		{name: "signed push", wire: []string{"push-cert\x00report-status\n", "certificate version 0.1\n"}, isErr: errPushCert},
		{name: "NUL in a later command", wire: []string{oidA + " " + oidB + " refs/heads/f\x00report-status\n", oidB + " " + oidA + " refs/heads/g\x00x\n", pktFlush}, isErr: errMalformedPkt},
		{name: "upper-case object id", wire: []string{strings.ToUpper("abcdefabcdefabcdefabcdefabcdefabcdefabcd") + " " + oidA + " refs/heads/f\n", pktFlush}, isErr: errMalformedPkt},
		{name: "short object id", wire: []string{"1111 " + oidA + " refs/heads/f\n", pktFlush}, isErr: errMalformedPkt},
		{name: "sha1 ids under sha256", wire: []string{zero + " " + oidA + " refs/heads/f\x00object-format=sha256\n", pktFlush}, isErr: errMalformedPkt},
		{name: "mixed id lengths", wire: []string{zero + " " + oid64 + " refs/heads/f\n", pktFlush}, isErr: errMalformedPkt},
		{name: "no ref", wire: []string{zero + " " + oidA + " \n", pktFlush}, isErr: errMalformedPkt},
		{name: "two fields", wire: []string{zero + " " + oidA + "\n", pktFlush}, isErr: errMalformedPkt},
		{name: "space in the ref", wire: []string{zero + " " + oidA + " refs/heads/a b\n", pktFlush}, isErr: errMalformedPkt},
		{name: "no command", wire: []string{pktFlush}, isErr: errMalformedPkt},
		{name: "length header not hex", wire: []string{"raw:00zz"}, isErr: errMalformedPkt},
		{name: "empty packet 0004", wire: []string{"raw:0004", pktFlush}, isErr: errMalformedPkt},
		{name: "delim packet", wire: []string{"raw:0001"}, isErr: errMalformedPkt},
		{name: "response-end packet", wire: []string{"raw:0002"}, isErr: errMalformedPkt},
		{name: "length over the maximum", wire: []string{"raw:fff1"}, isErr: errMalformedPkt},
		{name: "truncated payload", wire: []string{"raw:0040" + zero}},
		{name: "no flush", wire: []string{zero + " " + oidA + " refs/heads/f\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePushRequest(bytes.NewReader(pkts(t, tc.wire...)))
			if tc.want == nil {
				if err == nil {
					t.Fatalf("parsed %+v, want an error", got)
				}
				if tc.isErr != nil && !errors.Is(err, tc.isErr) {
					t.Fatalf("error %v, want %v", err, tc.isErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !slices.Equal(got.commands, tc.want.commands) {
				t.Errorf("commands = %+v, want %+v", got.commands, tc.want.commands)
			}
			if !slices.Equal(got.caps, tc.want.caps) {
				t.Errorf("caps = %q, want %q", got.caps, tc.want.caps)
			}
			if got.shallow != tc.want.shallow {
				t.Errorf("shallow = %v, want %v", got.shallow, tc.want.shallow)
			}
			if got.pushOptions != tc.want.pushOptions {
				t.Errorf("pushOptions = %v, want %v", got.pushOptions, tc.want.pushOptions)
			}
		})
	}
}

// TestParsePushRequestStopsAtTheFlush proves the parser consumes the command
// section exactly: what follows the flush is the pack, left on the reader.
func TestParsePushRequestStopsAtTheFlush(t *testing.T) {
	r := bytes.NewReader(pkts(t, zero+" "+oidA+" refs/heads/f\x00report-status\n", pktFlush, "raw:PACKDATA"))
	if _, err := parsePushRequest(r); err != nil {
		t.Fatal(err)
	}
	rest := make([]byte, 16)
	n, _ := r.Read(rest)
	if string(rest[:n]) != "PACKDATA" {
		t.Fatalf("after the command section the reader holds %q, want PACKDATA", rest[:n])
	}
}

func TestParsePushRequestBoundsTheCommandCount(t *testing.T) {
	lines := []string{zero + " " + oidA + " refs/heads/f0\x00report-status\n"}
	for i := 1; i <= maxCommands; i++ {
		lines = append(lines, zero+" "+oidA+" refs/heads/f"+strings.Repeat("x", i%7)+"\n")
	}
	lines = append(lines, pktFlush)
	if _, err := parsePushRequest(bytes.NewReader(pkts(t, lines...))); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("a push of %d commands parsed (err=%v), want the bound refused", len(lines)-1, err)
	}
}
