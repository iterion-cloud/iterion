package gitgateway

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestNoThinPrefixAddsTheCapability(t *testing.T) {
	wire := pkts(t, "# service=git-receive-pack\n", pktFlush,
		oidA+" refs/heads/main\x00report-status delete-refs side-band-64k\n",
		oidB+" refs/heads/feature\n", pktFlush)
	r := bytes.NewReader(wire)
	prefix, err := noThinPrefix(r)
	if err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(r)
	got := append(prefix, rest...)
	want := pkts(t, "# service=git-receive-pack\n", pktFlush,
		oidA+" refs/heads/main\x00report-status delete-refs side-band-64k no-thin\n",
		oidB+" refs/heads/feature\n", pktFlush)
	if !bytes.Equal(got, want) {
		t.Fatalf("rewritten advertisement\n got %q\nwant %q", got, want)
	}
}

// TestNoThinPrefixStripsTheCapabilitiesTheGatewayRefuses: push-options and
// push-cert (with its nonce) never reach the agent's git.
func TestNoThinPrefixStripsTheCapabilitiesTheGatewayRefuses(t *testing.T) {
	wire := pkts(t, "# service=git-receive-pack\n", pktFlush,
		oidA+" refs/heads/main\x00report-status push-cert=1700000000-abc side-band-64k push-options atomic agent=git/2.55.0\n", pktFlush)
	prefix, err := noThinPrefix(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	want := pkts(t, "# service=git-receive-pack\n", pktFlush,
		oidA+" refs/heads/main\x00report-status side-band-64k atomic agent=git/2.55.0 no-thin\n")
	if !bytes.Equal(prefix, want) {
		t.Fatalf("rewritten advertisement\n got %q\nwant %q", prefix, want)
	}
}

func TestNoThinPrefixKeepsAnExistingNoThin(t *testing.T) {
	line := zero + " capabilities^{}\x00report-status no-thin\n"
	r := bytes.NewReader(pkts(t, "# service=git-receive-pack\n", pktFlush, line, pktFlush))
	prefix, err := noThinPrefix(r)
	if err != nil {
		t.Fatal(err)
	}
	if want := pkts(t, "# service=git-receive-pack\n", pktFlush, line); !bytes.Equal(prefix, want) {
		t.Fatalf("prefix %q, want %q", prefix, want)
	}
}

func TestNoThinPrefixRefusesWhatItCannotRewrite(t *testing.T) {
	for name, wire := range map[string][]byte{
		"no service header":   pkts(t, oidA+" refs/heads/main\x00report-status\n", pktFlush),
		"other service":       pkts(t, "# service=git-upload-pack\n", pktFlush, oidA+" refs/heads/main\x00report-status\n", pktFlush),
		"no capability list":  pkts(t, "# service=git-receive-pack\n", pktFlush, oidA+" refs/heads/main\n", pktFlush),
		"protocol v1 version": pkts(t, "# service=git-receive-pack\n", pktFlush, "version 1\n", oidA+" refs/heads/main\x00report-status\n", pktFlush),
		"no ref line":         pkts(t, "# service=git-receive-pack\n", pktFlush, pktFlush),
		"truncated":           pkts(t, "# service=git-receive-pack\n", pktFlush, "raw:0050abc"),
	} {
		if _, err := noThinPrefix(bytes.NewReader(wire)); err == nil {
			t.Errorf("%s: rewritten, want refused", name)
		}
	}
}

func TestReadAdvertisement(t *testing.T) {
	t.Run("refs and HEAD", func(t *testing.T) {
		adv, err := readAdvertisement(bytes.NewReader(pkts(t, "# service=git-upload-pack\n", pktFlush,
			oidA+" HEAD\x00multi_ack symref=HEAD:refs/heads/trunk agent=git/2\n",
			oidA+" refs/heads/trunk\n",
			oidB+" refs/tags/v1\n",
			oidA+" refs/tags/v1^{}\n",
			pktFlush)), "git-upload-pack")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"HEAD", "refs/heads/trunk", "refs/tags/v1"}; !slices.Equal(adv.refs, want) {
			t.Errorf("refs = %q, want %q", adv.refs, want)
		}
		if got := adv.headTarget(); got != "refs/heads/trunk" {
			t.Errorf("headTarget = %q, want refs/heads/trunk", got)
		}
	})
	t.Run("empty repository", func(t *testing.T) {
		adv, err := readAdvertisement(bytes.NewReader(pkts(t, "# service=git-upload-pack\n", pktFlush,
			zero+" capabilities^{}\x00multi_ack agent=git/2\n", pktFlush)), "git-upload-pack")
		if err != nil {
			t.Fatal(err)
		}
		if len(adv.refs) != 0 || adv.headTarget() != "" {
			t.Errorf("an empty repository's advertisement read as refs %q, head %q", adv.refs, adv.headTarget())
		}
	})
	t.Run("no ref line at all", func(t *testing.T) {
		adv, err := readAdvertisement(bytes.NewReader(pkts(t, "# service=git-upload-pack\n", pktFlush, pktFlush)), "git-upload-pack")
		if err != nil {
			t.Fatal(err)
		}
		if len(adv.refs) != 0 {
			t.Errorf("refs = %q, want none", adv.refs)
		}
	})
	t.Run("unterminated", func(t *testing.T) {
		if _, err := readAdvertisement(bytes.NewReader(pkts(t, "# service=git-upload-pack\n", pktFlush,
			oidA+" HEAD\x00caps\n")), "git-upload-pack"); err == nil {
			t.Error("an advertisement without its closing flush was read")
		}
	})
}

// readReport decodes a receive-pack result into its lines, undoing side-band
// framing when sideBand is set.
func readReport(t *testing.T, wire []byte, sideBand bool) []string {
	t.Helper()
	r := io.Reader(bytes.NewReader(wire))
	if sideBand {
		var inner bytes.Buffer
		for {
			payload, flush, err := readPkt(r)
			if err != nil {
				t.Fatalf("read the side-band framing: %v", err)
			}
			if flush {
				break
			}
			if payload[0] != 1 {
				t.Fatalf("report on band %d, want 1", payload[0])
			}
			inner.Write(payload[1:])
		}
		r = &inner
	}
	var lines []string
	for {
		payload, flush, err := readPkt(r)
		if err != nil {
			t.Fatalf("read the report: %v", err)
		}
		if flush {
			return lines
		}
		lines = append(lines, string(payload))
	}
}

func TestRefusalReport(t *testing.T) {
	commands := []Command{
		{Old: zero, New: oidA, Ref: "refs/heads/main"},
		{Old: zero, New: oidA, Ref: "refs/heads/feature"},
	}
	want := []string{
		"unpack ok\n",
		"ng refs/heads/main iterion gateway: the default branch is never pushed\n",
		"ng refs/heads/feature iterion gateway: " + siblingRefused + "\n",
	}
	for _, caps := range [][]string{{"report-status"}, {"report-status", "side-band-64k"}, {"report-status-v2", "side-band-64k"}, {"report-status", "side-band"}} {
		req := &pushRequest{commands: commands, caps: caps}
		wire, err := refusalReport(req, []string{"the default branch\nis never pushed", ""})
		if err != nil {
			t.Fatal(err)
		}
		if got := readReport(t, wire, req.sideBand()); !slices.Equal(got, want) {
			t.Errorf("caps %v: report\n got %q\nwant %q", caps, got, want)
		}
	}
}

// TestRefusalReportSplitsLongSideBandPayloads proves a report larger than a
// side-band-64k packet is framed as git's send_sideband frames it: every
// packet but the last fills maxPktLen, none exceeds it.
func TestRefusalReportSplitsLongSideBandPayloads(t *testing.T) {
	var commands []Command
	for i := range 600 {
		commands = append(commands, Command{Old: zero, New: oidA, Ref: fmt.Sprintf("refs/heads/%s-%03d", strings.Repeat("b", 200), i)})
	}
	req := &pushRequest{commands: commands, caps: []string{"report-status", "side-band-64k"}}
	wire, err := refusalReport(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := readReport(t, wire, true)
	if len(lines) != len(commands)+1 {
		t.Fatalf("report holds %d lines, want %d", len(lines), len(commands)+1)
	}
	var sizes []int
	r := bytes.NewReader(wire)
	for {
		payload, flush, err := readPkt(r)
		if err != nil {
			t.Fatal(err)
		}
		if flush {
			break
		}
		sizes = append(sizes, len(payload)+4)
	}
	if len(sizes) < 2 {
		t.Fatalf("a report of %d bytes travelled in %d side-band packet(s), want it split", len(wire), len(sizes))
	}
	for i, n := range sizes {
		if n > maxPktLen || (i < len(sizes)-1 && n != maxPktLen) {
			t.Fatalf("side-band packet %d of %d spans %d bytes, want %d for every packet but the last (sizes %v)", i+1, len(sizes), n, maxPktLen, sizes)
		}
	}
}
