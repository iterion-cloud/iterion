package gitgateway

import (
	"strings"
	"testing"
)

// sideBandWrap frames report as receive-pack does on side-band-64k, with a
// progress packet on band 2 before it.
func sideBandWrap(t *testing.T, report []byte) []byte {
	t.Helper()
	progress, err := encodePkt(append([]byte{2}, "remote: resolving\n"...))
	if err != nil {
		t.Fatal(err)
	}
	data, err := encodePkt(append([]byte{1}, report...))
	if err != nil {
		t.Fatal(err)
	}
	return append(append(progress, data...), pktFlush...)
}

// TestForgeReportVerdicts feeds forge answers one byte at a time and reads
// the verdict per ref.
func TestForgeReportVerdicts(t *testing.T) {
	okNg := pkts(t, "unpack ok\n", "ok refs/heads/a\n", "option refname refs/heads/a\n", "ng refs/heads/b stale info\n", pktFlush)
	for _, tc := range []struct {
		name     string
		sideBand bool
		wire     []byte
		want     map[string]string
	}{
		{"plain", false, okNg, map[string]string{"refs/heads/a": "", "refs/heads/b": "the forge refused it: stale info", "refs/heads/c": "does not name this ref"}},
		{"side-band-64k", true, sideBandWrap(t, okNg), map[string]string{"refs/heads/a": "", "refs/heads/b": "the forge refused it: stale info"}},
		{"unpack failure", false, pkts(t, "unpack index-pack abnormal exit\n", "ng refs/heads/a unpacker error\n", pktFlush), map[string]string{"refs/heads/a": "failed to unpack"}},
		{"no flush", false, pkts(t, "unpack ok\n", "ok refs/heads/a\n"), map[string]string{"refs/heads/a": "ended early"}},
		{"side-band without its own flush", true, sideBandWrap(t, okNg)[:len(sideBandWrap(t, okNg))-4], map[string]string{"refs/heads/a": "ended early"}},
		{"fatal band", true, append(pkts(t, "\x03boom\n"), pktFlush...), map[string]string{"refs/heads/a": "fatal error: boom"}},
		{"not a report", false, pkts(t, "hello\n", pktFlush), map[string]string{"refs/heads/a": "unreadable"}},
		{"report without side-band framing when side-band was asked", true, okNg, map[string]string{"refs/heads/a": "unreadable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newForgeReport(tc.sideBand)
			for i := range tc.wire {
				if _, err := f.Write(tc.wire[i : i+1]); err != nil {
					t.Fatal(err)
				}
			}
			for ref, want := range tc.want {
				got := f.verdict(ref)
				if (want == "") != (got == "") || !strings.Contains(got, want) {
					t.Errorf("verdict(%s) = %q, want %q", ref, got, want)
				}
			}
		})
	}
}
