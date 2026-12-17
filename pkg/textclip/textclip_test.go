package textclip

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClip(t *testing.T) {
	const ell = "…"
	tests := []struct {
		name     string
		s        string
		maxBytes int
		marker   string
		want     string
	}{
		{name: "empty", s: "", maxBytes: 5, marker: ell, want: ""},
		{name: "shorter than the budget", s: "abc", maxBytes: 5, marker: ell, want: "abc"},
		{name: "exact fit", s: "abcde", maxBytes: 5, marker: ell, want: "abcde"},
		{name: "exact fit ending on a multi-byte rune", s: "ab€", maxBytes: 5, marker: ell, want: "ab€"},
		{name: "ascii cut", s: "abcdef", maxBytes: 3, marker: ell, want: "abc…"},
		{name: "two-byte rune straddles the cut", s: "aéb", maxBytes: 2, marker: ell, want: "a…"},
		{name: "three-byte rune, cut after its first byte", s: "ab€cd", maxBytes: 3, marker: ell, want: "ab…"},
		{name: "three-byte rune, cut after its second byte", s: "ab€cd", maxBytes: 4, marker: ell, want: "ab…"},
		{name: "four-byte rune, cut after its third byte", s: "a😀b", maxBytes: 4, marker: ell, want: "a…"},
		{name: "four-byte rune, cut after its first byte", s: "a😀b", maxBytes: 2, marker: ell, want: "a…"},
		{name: "cut right after a multi-byte rune", s: "a😀b", maxBytes: 5, marker: ell, want: "a😀…"},
		{name: "first rune straddles the cut", s: "😀b", maxBytes: 2, marker: ell, want: "…"},
		{name: "zero budget", s: "abc", maxBytes: 0, marker: ell, want: "…"},
		{name: "negative budget", s: "abc", maxBytes: -1, marker: ell, want: "…"},
		{name: "negative budget, empty input", s: "", maxBytes: -1, marker: ell, want: ""},
		{name: "marker longer than the budget", s: "abcdef", maxBytes: 1, marker: "...(truncated)", want: "a...(truncated)"},
		{name: "marker longer than the budget, rune straddles", s: "é€", maxBytes: 3, marker: "...(truncated)", want: "é...(truncated)"},
		{name: "empty marker", s: "a😀", maxBytes: 3, marker: "", want: "a"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Clip(tc.s, tc.maxBytes, tc.marker)
			if !utf8.ValidString(got) {
				t.Fatalf("Clip(%q, %d, %q) = %q: not valid UTF-8", tc.s, tc.maxBytes, tc.marker, got)
			}
			if got != tc.want {
				t.Fatalf("Clip(%q, %d, %q) = %q, want %q", tc.s, tc.maxBytes, tc.marker, got, tc.want)
			}
		})
	}
}

// Malformed input has no rune to keep whole: the cut stays at the budget
// rather than walking back over an unbounded run of continuation bytes.
func TestClipMalformedInputKeepsTheBudget(t *testing.T) {
	s := "ab" + strings.Repeat("\x80", 10)
	if got, want := Clip(s, 7, "…"), "ab"+strings.Repeat("\x80", 5)+"…"; got != want {
		t.Fatalf("Clip(malformed, 7) = %q, want %q", got, want)
	}
}

// A complete rune followed by stray continuation bytes ends on a rune
// boundary: the cut keeps that rune and the strays up to the budget.
func TestClipStrayContinuationKeepsTheRuneBefore(t *testing.T) {
	tests := []struct {
		s        string
		maxBytes int
		want     string
	}{
		{s: "a€\x80tail", maxBytes: 4, want: "a€|"},
		{s: "a€\x80tail", maxBytes: 5, want: "a€\x80|"},
		{s: "a\x80\x80\x80\x80", maxBytes: 3, want: "a\x80\x80|"},
		{s: "a₀a\xff\xff\x80", maxBytes: 7, want: "a₀a\xff\xff|"},
		{s: "\xe2\x82x€", maxBytes: 1, want: "\xe2|"},
		{s: "ab€\x80", maxBytes: 3, want: "ab|"},
	}
	for _, tc := range tests {
		if got := Clip(tc.s, tc.maxBytes, "|"); got != tc.want {
			t.Fatalf("Clip(%q, %d) = %q, want %q", tc.s, tc.maxBytes, got, tc.want)
		}
	}
}

// Over random byte strings, valid or not, Clip keeps the longest prefix
// within the budget that ends where a forward utf8.DecodeRuneInString walk
// of s puts a rune boundary.
func TestClipRandomInputKeepsTheLongestBoundary(t *testing.T) {
	pieces := []string{"a", "z", "é", "€", "😀", "\x80", "\xbf", "\xc3", "\xe2", "\xf0", "\xff", "\xed\xa0\x80"}
	rng := rand.New(rand.NewPCG(3556, 106))
	for range 50000 {
		var b strings.Builder
		for range rng.IntN(10) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		s := b.String()
		maxBytes := rng.IntN(len(s)+2) - 1
		want := s
		if budget := max(maxBytes, 0); len(s) > budget {
			want = s[:decodeBoundaryAtOrBefore(s, budget)] + "|"
		}
		if got := Clip(s, maxBytes, "|"); got != want {
			t.Fatalf("Clip(%q, %d) = %q, want %q", s, maxBytes, got, want)
		}
	}
}

// decodeBoundaryAtOrBefore walks s forward rune by rune, as
// utf8.DecodeRuneInString reads it, and returns the last boundary at or
// before limit.
func decodeBoundaryAtOrBefore(s string, limit int) int {
	i := 0
	for i < len(s) {
		_, size := utf8.DecodeRuneInString(s[i:])
		if i+size > limit {
			break
		}
		i += size
	}
	return i
}

// Every budget over a string mixing one- to four-byte runes: the result is
// valid UTF-8, a prefix of s plus the marker, within the budget, and the
// longest such prefix.
func TestClipEveryBudget(t *testing.T) {
	const s = "a€é😀bc€😀😀éz"
	const marker = "[cut]"
	for maxBytes := -1; maxBytes <= len(s)+1; maxBytes++ {
		got := Clip(s, maxBytes, marker)
		if !utf8.ValidString(got) {
			t.Fatalf("Clip(s, %d) = %q: not valid UTF-8", maxBytes, got)
		}
		if maxBytes >= len(s) {
			if got != s {
				t.Fatalf("Clip(s, %d) = %q, want s unchanged", maxBytes, got)
			}
			continue
		}
		prefix, ok := strings.CutSuffix(got, marker)
		if !ok || !strings.HasPrefix(s, prefix) {
			t.Fatalf("Clip(s, %d) = %q: not a prefix of s followed by the marker", maxBytes, got)
		}
		budget := max(maxBytes, 0)
		if len(prefix) > budget {
			t.Fatalf("Clip(s, %d) kept %d bytes, over the budget", maxBytes, len(prefix))
		}
		if next := len(prefix) + runeLenAt(s, len(prefix)); next <= budget {
			t.Fatalf("Clip(s, %d) kept %d bytes, but the next rune ends at %d, inside the budget", maxBytes, len(prefix), next)
		}
	}
}

func runeLenAt(s string, i int) int {
	_, size := utf8.DecodeRuneInString(s[i:])
	return size
}
