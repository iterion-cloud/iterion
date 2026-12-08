package store

import (
	"bytes"
	"regexp"
	"strings"
)

// A credential's fingerprint identifies its value: whoever holds a token
// elsewhere computes the same digest and learns that this very token funds
// the run. The texts below are the stored shapes that carry one inside a
// sentence or a label — a run's Error, an event's string — rather than under
// a key a view can drop. Each reader that serves such a text to someone who
// does not administer the credential passes it through these functions first,
// and before any clipping: a clipped sentence can keep the digest and lose
// the words that let it be recognised.

// AmbientSourceFamily opens every ambient-credential routing label, the bare
// "anthropic-env" included (the delegate backend renders and parses it).
const AmbientSourceFamily = "anthropic-env"

// ambientSourcePrefix opens every FINGERPRINTED ambient-credential routing
// label ("anthropic-env:<fingerprint>", extended with ":<base-url>" when an
// inherited base URL routed the session).
const ambientSourcePrefix = AmbientSourceFamily + ":"

// ambientSourceFingerprintPattern matches the credential half of a
// fingerprinted ambient label wherever it appears in a text: the family
// prefix and the hex digest after it.
var ambientSourceFingerprintPattern = regexp.MustCompile(regexp.QuoteMeta(ambientSourcePrefix) + "[0-9a-f]+")

// WithoutAmbientSourceFingerprints returns s with every fingerprinted ambient
// label reduced to its family ("anthropic-env:<fingerprint>[:<base-url>]" →
// "anthropic-env[:<base-url>]"), and whether it changed anything. The digest
// names the deployment's own inherited credential: a reader who does not
// administer the platform reads the family a session rode, never which
// credential it was.
func WithoutAmbientSourceFingerprints(s string) (string, bool) {
	if !strings.Contains(s, ambientSourcePrefix) {
		return s, false
	}
	out := ambientSourceFingerprintPattern.ReplaceAllString(s, AmbientSourceFamily)
	return out, out != s
}

// ContainsAmbientSourceFingerprint reports whether b (a text, an encoded
// document) carries a fingerprinted ambient label anywhere.
func ContainsAmbientSourceFingerprint(b []byte) bool {
	return bytes.Contains(b, []byte(ambientSourcePrefix)) && ambientSourceFingerprintPattern.Match(b)
}

// The sentence a runner wrote into a run's Error when a capacity park lost
// its place, in the form that named the key:
//
//	the capacity place its admission reserved on <fingerprint> was taken while the queue redelivered it
//
// Runners now write parkedCapacityPlaceUnnamed where the fingerprint stood;
// runs parked before that, and documents restored from a backup, still carry
// the key. The sentence is matched whole — its lead, one whitespace-free
// token, its tail — so no other text is touched.
const (
	parkedCapacityPlaceLead    = "the capacity place its admission reserved on "
	parkedCapacityPlaceTail    = " was taken while the queue redelivered it"
	parkedCapacityPlaceUnnamed = "one of its capped credentials"
)

// WithoutParkedCapacityFingerprints returns s with the key of every
// lost-capacity-place sentence replaced by the unnamed wording, except a key
// shows reports as served to the reader (shows nil serves none), and whether
// it changed anything. A sentence cut right after its key (the text ends
// there, or with "…") is judged the same way: the key is still in it.
func WithoutParkedCapacityFingerprints(s string, shows func(fingerprint string) bool) (string, bool) {
	if !strings.Contains(s, parkedCapacityPlaceLead) {
		return s, false
	}
	var b strings.Builder
	rest, changed := s, false
	for {
		i := strings.Index(rest, parkedCapacityPlaceLead)
		if i < 0 {
			break
		}
		start := i + len(parkedCapacityPlaceLead)
		end := start + strings.IndexFunc(rest[start:], isTextSpace)
		if end < start {
			end = len(rest)
		}
		key := rest[start:end]
		after := rest[end:]
		named := key != "" && (strings.HasPrefix(after, parkedCapacityPlaceTail) || after == "")
		b.WriteString(rest[:start])
		if named && (shows == nil || !shows(key)) {
			b.WriteString(parkedCapacityPlaceUnnamed)
			changed = true
		} else {
			b.WriteString(key)
		}
		rest = after
	}
	if !changed {
		return s, false
	}
	b.WriteString(rest)
	return b.String(), true
}

// ContainsParkedCapacityFingerprint reports whether b (a text, an encoded
// document) carries the lead of a lost-capacity-place sentence: the cheap
// test before a document is decoded to be redacted.
func ContainsParkedCapacityFingerprint(b []byte) bool {
	return bytes.Contains(b, []byte(parkedCapacityPlaceLead))
}

// WithoutCredentialIdentities is a text as a reader shown no credential
// identity reads it: every lost-capacity-place key unnamed and every ambient
// label reduced to its family. Readers that leave the server — a forge
// comment, a completion callback, an assistant's prompt, a listing row — read
// a run's Error through it.
func WithoutCredentialIdentities(s string) string {
	s, _ = WithoutParkedCapacityFingerprints(s, nil)
	s, _ = WithoutAmbientSourceFingerprints(s)
	return s
}

func isTextSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}
