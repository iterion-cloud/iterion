package store

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// attachmentGoldenKey is a fixed 32-byte signing key; the golden MACs below
// were computed from it outside Go (openssl dgst -sha256 -hmac), so they pin
// the plaintext bytes rather than whatever attachmentSignature returns.
const attachmentGoldenKey = "iterion-attachment-golden-key-32"

// attachmentGoldenExp is the expiry every golden row signs: 2100-01-01.
const attachmentGoldenExp = 4102444800

// TestAttachmentSignatureGoldenDomains pins the MAC plaintext of every signing
// domain. A protocol-0 header MACs the historical bytes, with no birth term
// even when the run carries a BirthID, so a URL minted before the protocol-1
// domain existed keeps verifying; a protocol-1 header appends its data
// protocol and birth after the format term.
func TestAttachmentSignatureGoldenDomains(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		header RunDataHeader
		want   string
	}{
		// HMAC("r\ndoc\n4102444800")
		{"protocol 0, format 1", RunDataHeader{RunID: "r", Format: LegacyValueFormat, BirthID: "birth-a"}, "d9dc5311eb2a1e44a36b7d6b845459e6d7a65119eb02228f85a59dfd451f381b"},
		// HMAC("r\ndoc\n4102444800\nvalue-format:2")
		{"protocol 0, format 2", RunDataHeader{RunID: "r", Format: ExactValueFormat, BirthID: "birth-a"}, "e20e3bcd8f84a106383b8f776e20c7685819997cd618b4a2ff68b161747f8ad3"},
		// HMAC("r\ndoc\n4102444800\nvalue-format:2\ndata-protocol:1\nbirth:birth-a")
		{"protocol 1, format 2", RunDataHeader{RunID: "r", Format: ExactValueFormat, Protocol: IncarnationRunData, BirthID: "birth-a"}, "d3c3b98d6e521702af5ee4c83010b26ae63cc903cb02c41bc2eb6c9575aeafdf"},
		// HMAC("r\ndoc\n4102444800\ndata-protocol:1\nbirth:birth-a")
		{"protocol 1, format 1", RunDataHeader{RunID: "r", Format: LegacyValueFormat, Protocol: IncarnationRunData, BirthID: "birth-a"}, "43ebf88961370fc779f53c2356eb6477f6e1a6db513c49323c45f5e5d6d2f451"},
	} {
		got, err := attachmentSignature([]byte(attachmentGoldenKey), "r", "doc", attachmentGoldenExp, row.header)
		if err != nil {
			t.Errorf("%s: %v", row.name, err)
			continue
		}
		if got != row.want {
			t.Errorf("%s: MAC %s, want the golden %s", row.name, got, row.want)
		}
	}
	if _, err := attachmentSignature([]byte(attachmentGoldenKey), "r", "doc", attachmentGoldenExp, RunDataHeader{RunID: "r", Format: ExactValueFormat, Protocol: IncarnationRunData}); err == nil {
		t.Error("a protocol-1 signature without a birth was minted")
	}
}

// TestAttachmentURLInFlightKeepsVerifying serves a protocol-0 run's bytes
// to a URL whose signature is the historical golden MAC: a URL minted before
// the protocol-1 domain existed opens through OpenPresignedAttachment, for
// each value format.
func TestAttachmentURLInFlightKeepsVerifying(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		format ValueFormat
		vf     string
		sig    string
	}{
		{LegacyValueFormat, "", "d9dc5311eb2a1e44a36b7d6b845459e6d7a65119eb02228f85a59dfd451f381b"},
		{ExactValueFormat, "2", "e20e3bcd8f84a106383b8f776e20c7685819997cd618b4a2ff68b161747f8ad3"},
	} {
		s := newTestStore(t)
		if err := os.WriteFile(filepath.Join(s.Root(), attachmentSigningKeyFile), []byte(attachmentGoldenKey), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx := attachmentFormatRun(t, s, "r", row.format)
		attachmentFormatWrite(t, s, ctx, "r", "in flight")
		_, run, err := ObserveRun(context.Background(), s, "r")
		if err != nil {
			t.Fatal(err)
		}
		if run.DataProtocol != HistoricalRunData || run.BirthID == "" {
			t.Fatalf("fixture: run r is protocol %d with birth %q, want a protocol-0 run that carries a birth", run.DataProtocol, run.BirthID)
		}
		rc, _, err := s.OpenPresignedAttachment(context.Background(), "r", "doc", "4102444800", row.sig, row.vf)
		if err != nil {
			t.Errorf("format %d: the historical URL in flight is refused: %v", row.format, err)
			continue
		}
		body, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(body) != "in flight" {
			t.Errorf("format %d: the historical URL served %q, %v", row.format, body, err)
		}
	}
}
