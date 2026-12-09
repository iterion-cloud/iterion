package forge

import (
	"errors"
	"testing"
)

// The REST wire value of each merge method is named, and anything else — the
// empty value included — is refused typed, never sent as "merge".
func TestMergeMethodWire_NamesEachMethodAndRefusesTheRest(t *testing.T) {
	for m, want := range map[MergeMethod]string{MergeMerge: "merge", MergeSquash: "squash", MergeRebase: "rebase"} {
		if got, err := MergeMethodWire(m); err != nil || got != want {
			t.Errorf("MergeMethodWire(%q) = (%q, %v), want %q", m, got, err, want)
		}
	}
	for _, m := range []MergeMethod{"", "fast-forward", "Squash"} {
		if got, err := MergeMethodWire(m); !errors.Is(err, ErrUnsupportedMergeMethod) {
			t.Errorf("MergeMethodWire(%q) = (%q, %v), want ErrUnsupportedMergeMethod", m, got, err)
		}
		if got, err := ParseMergeMethod(string(m)); !errors.Is(err, ErrUnsupportedMergeMethod) {
			t.Errorf("ParseMergeMethod(%q) = (%q, %v), want ErrUnsupportedMergeMethod", m, got, err)
		}
	}
}
