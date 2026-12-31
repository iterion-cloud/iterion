package store

import (
	"strings"
	"testing"
)

// legacyParkedError is a run Error as runners wrote it when a capacity park
// lost its place, before they stopped naming the key.
const legacyParkedError = "parked: the capacity place its admission reserved on fp-legacy-1a2b was taken while the queue redelivered it — the run resumes by itself once a slot frees (checked every 1m0s, up to the run's max_wait)"

func TestWithoutParkedCapacityFingerprints_UnnamesTheLegacyKey(t *testing.T) {
	got, changed := WithoutParkedCapacityFingerprints(legacyParkedError, nil)
	if !changed {
		t.Fatalf("changed = false on a legacy park sentence")
	}
	if strings.Contains(got, "fp-legacy-1a2b") {
		t.Errorf("masked text %q still carries the key", got)
	}
	want := "parked: the capacity place its admission reserved on one of its capped credentials was taken while the queue redelivered it — the run resumes"
	if !strings.HasPrefix(got, want) {
		t.Errorf("masked text = %q, want the prefix %q", got, want)
	}
}

func TestWithoutParkedCapacityFingerprints_ShowsAKeyItsReaderIsServed(t *testing.T) {
	shows := func(fp string) bool { return fp == "fp-legacy-1a2b" }
	got, changed := WithoutParkedCapacityFingerprints(legacyParkedError, shows)
	if changed || got != legacyParkedError {
		t.Errorf("= (%q, %v), want the text untouched for a reader shown its key", got, changed)
	}
	other := func(fp string) bool { return fp == "fp-other" }
	if got, _ := WithoutParkedCapacityFingerprints(legacyParkedError, other); strings.Contains(got, "fp-legacy-1a2b") {
		t.Errorf("a reader shown another key reads %q", got)
	}
}

// The sentence is matched whole: today's wording, a sentence whose tail is
// another text, and prose that merely mentions a capacity place stay as they
// are.
func TestWithoutParkedCapacityFingerprints_LeavesOtherTextAlone(t *testing.T) {
	for _, s := range []string{
		"parked: the capacity place its admission reserved on one of its capped credentials was taken while the queue redelivered it — the run resumes by itself",
		"the capacity place its admission reserved on fp-x is still held",
		"its capacity places could not be proven on its last delivery",
		"provider error: 429 too many requests",
		"",
	} {
		if got, changed := WithoutParkedCapacityFingerprints(s, nil); changed || got != s {
			t.Errorf("WithoutParkedCapacityFingerprints(%q) = (%q, %v), want it untouched", s, got, changed)
		}
	}
}

// A copy of the sentence cut right after its key still carries the key.
func TestWithoutParkedCapacityFingerprints_CutAfterTheKey(t *testing.T) {
	for _, s := range []string{
		"auto-retry abandoned: run is cancelled (parked: the capacity place its admission reserved on fp-legacy-1a2b",
		"parked: the capacity place its admission reserved on fp-legacy-1a…",
	} {
		got, _ := WithoutParkedCapacityFingerprints(s, nil)
		if strings.Contains(got, "fp-legacy-1a") {
			t.Errorf("WithoutParkedCapacityFingerprints(%q) = %q, still carries the key", s, got)
		}
	}
}

func TestWithoutParkedCapacityFingerprints_EverySentenceOfAText(t *testing.T) {
	s := "cancelled by operator (was failed_resumable): " + legacyParkedError + "; earlier: the capacity place its admission reserved on fp-second was taken while the queue redelivered it"
	got, _ := WithoutParkedCapacityFingerprints(s, nil)
	if strings.Contains(got, "fp-legacy-1a2b") || strings.Contains(got, "fp-second") {
		t.Errorf("masked text %q still carries a key", got)
	}
	if !ContainsParkedCapacityFingerprint([]byte(s)) {
		t.Errorf("ContainsParkedCapacityFingerprint = false on a text carrying the sentence")
	}
}

func TestWithoutCredentialIdentities_UnnamesParkedKeysAndAmbientLabels(t *testing.T) {
	s := legacyParkedError + " (session anthropic-env:0123abcd:https://api.example)"
	got := WithoutCredentialIdentities(s)
	for _, leaked := range []string{"fp-legacy-1a2b", "0123abcd"} {
		if strings.Contains(got, leaked) {
			t.Errorf("WithoutCredentialIdentities = %q, still carries %q", got, leaked)
		}
	}
	if !strings.Contains(got, "anthropic-env:https://api.example") {
		t.Errorf("WithoutCredentialIdentities = %q, want the ambient label reduced to its family", got)
	}
}
