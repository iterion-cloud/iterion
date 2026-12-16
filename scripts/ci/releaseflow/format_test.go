package main

import (
	"strings"
	"testing"
)

// TestTheIntentIsAPersistedFormat: an intent lives 90 days as its run's
// artifact, and recordedIntent reads it strictly — unknown fields refused,
// the body re-encoded byte for byte — so a field added, renamed, reordered
// or reformatted on main refuses every intent recorded before it, and a
// change to changeDigest every release. Changing either is a migration that
// keeps reading the older form, never an edit of this golden (#4402,
// round 2). The digest's golden is computed from the documented formula
// outside Go.
//
// Mutations seen red: a field renamed; the indentation changed; the digest's
// length prefix dropped.
func TestTheIntentIsAPersistedFormat(t *testing.T) {
	in := intent{Run: "4242", Event: "workflow_dispatch", Input: "minor", Branch: "main", Base: strings.Repeat("b", 40), Version: "1.2.0", Recommended: "1.2.0", Change: strings.Repeat("c", 64)}
	want := "{\n" +
		"  \"run\": \"4242\",\n" +
		"  \"event\": \"workflow_dispatch\",\n" +
		"  \"input\": \"minor\",\n" +
		"  \"branch\": \"main\",\n" +
		"  \"base\": \"" + strings.Repeat("b", 40) + "\",\n" +
		"  \"version\": \"1.2.0\",\n" +
		"  \"recommended\": \"1.2.0\",\n" +
		"  \"change\": \"" + strings.Repeat("c", 64) + "\"\n" +
		"}\n"
	if got := string(in.encode()); got != want {
		t.Errorf("the intent's encoding moved:\n got %q\nwant %q", got, want)
	}
	if got := changeDigest(map[string][]byte{"b/c": []byte("yz"), "a": []byte("x")}); got != "454415ad89219032d2ff198d0f7e6019d4a2a544ddc3e6e010760bbefa7bd351" {
		t.Errorf("changeDigest moved: %s", got)
	}
}
