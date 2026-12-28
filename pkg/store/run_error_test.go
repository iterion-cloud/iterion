package store

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestClipRunError: a run's Error bounded for a reader keeps its remedy —
// the clip falls on the failure's text — and never exceeds the bound.
func TestClipRunError(t *testing.T) {
	const limit = 100
	remedy := RunErrorHintSeparator + "resume (--accept-scratch-loss)"
	for _, tc := range []struct {
		name, in, want string
	}{
		{"within the bound", "short — hint: do this", "short — hint: do this"},
		{"a long failure keeps its remedy whole", strings.Repeat("f", 300) + remedy,
			strings.Repeat("f", limit-utf8.RuneCountInString(remedy)-1) + "…" + remedy},
		{"a remedy past half the bound leaves the failure half", strings.Repeat("f", 300) + RunErrorHintSeparator + strings.Repeat("r", 300),
			strings.Repeat("f", limit/2-1) + "…" + RunErrorHintSeparator + strings.Repeat("r", limit/2-utf8.RuneCountInString(RunErrorHintSeparator)-1) + "…"},
		{"a short failure leaves its room to the remedy", "boom" + RunErrorHintSeparator + strings.Repeat("r", 300),
			"boom" + RunErrorHintSeparator + strings.Repeat("r", limit-4-utf8.RuneCountInString(RunErrorHintSeparator)-1) + "…"},
		{"the remedy is the last one", strings.Repeat("f", 50) + RunErrorHintSeparator + "inner" + strings.Repeat("g", 200) + RunErrorHintSeparator + "do this",
			strings.Repeat("f", 50) + RunErrorHintSeparator + "inner" + strings.Repeat("g", limit-50-2*utf8.RuneCountInString(RunErrorHintSeparator)-5-7-1) + "…" + RunErrorHintSeparator + "do this"},
		{"no remedy: the end is clipped", strings.Repeat("é", 300), strings.Repeat("é", limit-1) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ClipRunError(tc.in, limit)
			if got != tc.want {
				t.Fatalf("ClipRunError =\n %q\nwant\n %q", got, tc.want)
			}
			if n := utf8.RuneCountInString(got); n > limit || !utf8.ValidString(got) {
				t.Fatalf("ClipRunError gives %d runes (valid UTF-8: %v), want at most %d", n, utf8.ValidString(got), limit)
			}
		})
	}
}

// TestClipRunError_keepsARemedyThatFitsTheLimitWhole: a remedy is kept
// whole whenever it fits the limit at all — past half the bound too, the
// failure keeping what is left. Only a remedy that cannot fit even alone
// is clipped in turn, and then the failure keeps half.
func TestClipRunError_keepsARemedyThatFitsTheLimitWhole(t *testing.T) {
	const limit = 2000
	for _, tc := range []struct {
		name      string
		headRunes int
		hintRunes int
		whole     bool
	}{
		{"a small hint", 1900, 100, true},
		{"a hint just over half the bound", 600, 1500, true},
		{"a hint just under half the bound", 1049, 1050, true},
		{"a hint at half the bound", 1000, 1000, true},
		{"a hint the limit cannot hold", 3000, 2100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remedy := RunErrorHintSeparator + strings.Repeat("h", tc.hintRunes)
			got := ClipRunError(strings.Repeat("a", tc.headRunes)+remedy, limit)
			if tc.whole && !strings.HasSuffix(got, remedy) {
				t.Fatalf("a remedy of %d runes fits the limit %d but was cut: lost tail %q", utf8.RuneCountInString(remedy), limit, got[max(0, len(got)-60):])
			}
			if !tc.whole && strings.HasSuffix(got, remedy) {
				t.Fatalf("a remedy of %d runes cannot fit the limit %d but was kept whole", tc.hintRunes, limit)
			}
			if n := utf8.RuneCountInString(got); n > limit {
				t.Fatalf("the clip gives %d runes, want at most %d", n, limit)
			}
			if !strings.HasPrefix(got, "a") {
				t.Fatalf("the clip does not keep the failure's start: %q", got[:40])
			}
		})
	}
}

// TestPublishAt_neverInsideTheInstantItFollows: a publication carries a
// millisecond strictly later than the identity instant it follows — the
// run's marker, or the lease its grant opened — so the comparisons that
// read the pair never meet a tie, in a store that keeps milliseconds.
func TestPublishAt_neverInsideTheInstantItFollows(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 1005*int(time.Microsecond), time.UTC)
	notBefore := now.Truncate(time.Millisecond) // .100 of the same second
	got := PublishAt(now, notBefore)
	if !got.Truncate(time.Millisecond).After(notBefore) {
		t.Fatalf("the publication (%v) sits inside the instant it follows (%v): the identity comparisons meet a tie", got, notBefore)
	}
	if got != notBefore.Add(time.Millisecond) {
		t.Fatalf("PublishAt = %v, want the instant's next millisecond when now is inside it", got)
	}
	// A publication after the instant: now, unchanged.
	later := notBefore.Add(2 * time.Millisecond)
	if got = PublishAt(later, notBefore); got != later {
		t.Fatalf("PublishAt = %v, want now (%v) when it is already past the instant", got, later)
	}
	// An instant past now, at an exact millisecond: the publication lands
	// in its next millisecond, strictly after it.
	future := now.Add(time.Hour).Truncate(time.Millisecond)
	if got = PublishAt(now, future); !got.Truncate(time.Millisecond).After(future) {
		t.Fatalf("PublishAt = %v, want it strictly after the instant it follows (%v)", got, future)
	}
}

// TestRetiringQueuedAt_retiresEveryEarlierPublicationAndNotItsOwn: a
// completion's marker is strictly later than every delivery the earlier
// attempt published up to the completion's now — one PublishAt floored to
// the millisecond after that attempt's marker or after the lease its grant
// opened, one stamped earlier in the completion's own millisecond, one of a
// chained completion whose own marker is ahead of the clock — while the
// completion's own delivery, published after it, stays at or after it.
// The first shapes are the ones a NextQueuedAt(now, prior) mint lost (a tie
// on the floored millisecond, a truncation below a publication of the same
// millisecond); the others are the ones a one-millisecond floor past now
// still tied.
func TestRetiringQueuedAt_retiresEveryEarlierPublicationAndNotItsOwn(t *testing.T) {
	base := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	us := func(n int) time.Duration { return time.Duration(n) * time.Microsecond }
	check := func(t *testing.T, prior, published, now time.Time) {
		t.Helper()
		m := RetiringQueuedAt(now, &prior)
		if !m.Equal(QueuedFlipAt(m)) {
			t.Fatalf("marker %v is not at the millisecond every store keeps", m)
		}
		if !m.After(prior.Truncate(time.Millisecond).Add(time.Millisecond - 1)) {
			t.Fatalf("marker %v sits in or before the millisecond of the marker it replaces (%v)", m, prior)
		}
		if !m.After(published) {
			t.Fatalf("marker %v does not retire the earlier attempt's delivery published at %v (prior marker %v, now %v)", m, published, prior, now)
		}
		own := PublishAt(now, m)
		if own.Before(m) {
			t.Fatalf("the completion's own delivery (%v) is published before its marker (%v): it could never claim the run", own, m)
		}
	}
	prior := base.Add(100 * time.Millisecond)
	t.Run("tie on the floored millisecond", func(t *testing.T) {
		published := PublishAt(prior.Add(us(300)), prior) // floored to .101
		check(t, prior, published, published.Add(us(400)))
	})
	t.Run("an earlier publication of the same millisecond", func(t *testing.T) {
		published := base.Add(105*time.Millisecond + us(300))
		check(t, prior, published, published.Add(us(400)))
	})
	t.Run("a completion in the prior marker's millisecond", func(t *testing.T) {
		p := base.Add(100*time.Millisecond + us(300))
		published := PublishAt(base.Add(100*time.Millisecond+us(500)), p) // .101
		check(t, p, published, base.Add(100*time.Millisecond+us(700)))
	})
	t.Run("a chained completion", func(t *testing.T) {
		nowB := base.Add(105*time.Millisecond + us(400))
		mB := RetiringQueuedAt(nowB, &prior) // ahead of the clock
		published := PublishAt(nowB.Add(us(100)), mB)
		check(t, mB, published, nowB.Add(us(700)))
	})
	t.Run("a publication floored after its grant's lease", func(t *testing.T) {
		acquired := base.Add(105*time.Millisecond + us(100))
		published := PublishAt(PublishAt(base.Add(105*time.Millisecond+us(300)), prior), acquired) // .106
		check(t, prior, published, base.Add(105*time.Millisecond+us(600)))
	})
	t.Run("every microsecond offset", func(t *testing.T) {
		for pub := 0; pub < 3000; pub += 37 {
			for lease := 0; lease <= pub; lease += 211 {
				for gap := 0; gap < 2000; gap += 53 {
					wall := prior.Add(us(pub))
					p := PublishAt(PublishAt(wall, prior), prior.Add(us(lease)))
					check(t, prior, p, wall.Add(us(gap)))
				}
			}
		}
	})
}
