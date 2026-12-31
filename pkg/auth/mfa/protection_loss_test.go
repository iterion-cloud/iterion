package mfa

import (
	"slices"
	"testing"
	"time"
)

// lossAccount holds a password and a link per id; an id in flagged protects
// the account.
func lossAccount(ids, flagged []string) Account {
	a := Account{Credentials: []Credential{{ID: "P", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}}, IdPTrust: map[string]IdPTrust{}}
	for _, id := range ids {
		a.Credentials = append(a.Credentials, Credential{ID: id, Version: 1, Method: KindLink, Level: AAL1, Provider: id, Anchors: Anchors{}})
		a.IdPTrust[id] = IdPTrust{Flagged: slices.Contains(flagged, id)}
	}
	return a
}

func withFactor(a Account) Account {
	a.Credentials = append(slices.Clone(a.Credentials), Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Anchors: Anchors{}})
	return a
}

func withFlags(a Account, flagged ...string) Account {
	return a.withIdPTrust(func(id string, t IdPTrust) (IdPTrust, bool) {
		t.Flagged = slices.Contains(flagged, id)
		return t, true
	})
}

func TestAfterProtectionLoss(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	clean := Authority{Met: true, Proofs: []Proof{{FactorID: "P", Method: KindPassword, Anchors: Anchors{}}}}
	tainted := Authority{Met: true, Proofs: []Proof{{FactorID: "P", Method: KindPassword, Anchors: Anchors{Mail}}}}
	mailLink := lossAccount([]string{"L"}, []string{"L"})
	mailLink.Credentials[1].Anchors = Anchors{Mail}
	sticky := lossAccount([]string{"L"}, nil)
	sticky.Sticky = true
	marked := lossAccount([]string{"L"}, []string{"L"})
	marked.Marked = true
	mailbox := lossAccount(nil, nil)
	mailbox.Credentials = append(mailbox.Credentials, Credential{ID: MailboxID, Version: 1, Method: KindEmailOTP, Level: AAL1, Anchors: Anchors{Mail}})
	for _, tc := range []struct {
		name                    string
		a                       Account
		loss                    ProtectionLoss
		sticky, path, protected bool
		kept, ended             bool
	}{
		{"UnlinkClean", lossAccount([]string{"L"}, []string{"L"}), ProtectionLoss{Taken: []string{"L"}, Authority: clean, Cause: ProtectionUnlink}, false, false, false, false, true},
		{"UnlinkTainted", lossAccount([]string{"L"}, []string{"L"}), ProtectionLoss{Taken: []string{"L"}, Authority: tainted, Cause: ProtectionUnlink}, true, true, true, true, false},
		{"UnlinkNoProof", lossAccount([]string{"L"}, []string{"L"}), ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, true, true, true, true, false},
		{"AnchoredGrant", lossAccount([]string{"L"}, []string{"L"}), ProtectionLoss{Taken: []string{"L"}, Authority: clean, Grant: Anchors{"org:X/p"}, Cause: ProtectionProviderAct}, true, true, true, true, false},
		{"Void", lossAccount([]string{"L"}, []string{"L"}), ProtectionLoss{Taken: []string{"L"}, Authority: clean, Void: true, Cause: ProtectionVoid}, true, true, true, true, false},
		{"OneOfTwoFlaggedTainted", lossAccount([]string{"L", "M"}, []string{"L", "M"}), ProtectionLoss{Taken: []string{"L"}, Authority: tainted, Cause: ProtectionUnlink}, true, true, true, true, false},
		{"OneOfTwoFlaggedClean", lossAccount([]string{"L", "M"}, []string{"L", "M"}), ProtectionLoss{Taken: []string{"L"}, Authority: clean, Cause: ProtectionUnlink}, false, false, true, false, false},
		{"EnrolledNoResetPath", withFactor(lossAccount([]string{"L"}, []string{"L"})), ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, true, false, true, true, false},
		{"UnflaggedLinkTakesNothing", lossAccount([]string{"L"}, nil), ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, false, false, false, false, false},
		{"MailLinkTakesNothing", mailLink, ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, false, false, false, false, false},
		{"NotHeldTakesNothing", mailbox, ProtectionLoss{Taken: []string{MailboxID}, Cause: ProtectionFactorRemoval}, false, false, false, false, false},
		{"UnflaggedBesideFlagged", lossAccount([]string{"L", "M"}, []string{"M"}), ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, false, false, true, false, false},
		{"StickyOutlivesClean", withFactor(sticky), ProtectionLoss{Taken: []string{"T"}, Authority: clean, Cause: ProtectionFactorRemoval}, true, false, true, true, false},
		{"StickyLosesNothing", sticky, ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, true, false, true, false, false},
		{"MarkedKeepsNoPath", marked, ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, true, false, true, true, false},
		{"LastFactorClean", withFactor(lossAccount(nil, nil)), ProtectionLoss{Taken: []string{"T"}, Authority: clean, Cause: ProtectionFactorRemoval}, false, false, false, false, true},
		{"LastFactorTainted", withFactor(lossAccount(nil, nil)), ProtectionLoss{Taken: []string{"T"}, Authority: tainted, Cause: ProtectionFactorRemoval}, true, false, true, true, false},
		{"FactorBesideFlaggedLinkClean", withFactor(lossAccount([]string{"L"}, []string{"L"})), ProtectionLoss{Taken: []string{"T"}, Authority: clean, Cause: ProtectionFactorRemoval}, false, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.a.IdPTrust["L"].Flagged
			got := tc.a.AfterProtectionLoss(tc.loss, now)
			if got.Account.Sticky != tc.sticky || got.Account.ResetPath() != tc.path || got.Account.Protected() != tc.protected || got.Kept != tc.kept || got.Ended != tc.ended {
				t.Fatalf("sticky=%t path=%t protected=%t kept=%t ended=%t", got.Account.Sticky, got.Account.ResetPath(), got.Account.Protected(), got.Kept, got.Ended)
			}
			if k := got.Account.FlagKept; k != nil && (k.Cause != tc.loss.Cause || k.At.Equal(now) == tc.loss.Void || (len(k.VoidLinks) > 0) != tc.loss.Void) {
				t.Fatalf("recorded %+v", k)
			}
			// A void and a provider's act end a flag, never a credential.
			stays := tc.loss.Cause == ProtectionVoid || tc.loss.Cause == ProtectionProviderAct
			for _, id := range tc.loss.Taken {
				if _, held := got.Account.find(id); held != stays {
					t.Fatalf("credential %s held after %s: %t", id, tc.loss.Cause, held)
				}
			}
			if tc.a.IdPTrust["L"].Flagged != before || tc.a.FlagKept != nil {
				t.Fatal("the judge wrote through its receiver")
			}
		})
	}
}

// A void's obligation lifts when every link that protected the account
// before it protects it again (ADR-191 §4, W259); no other act's does.
func TestAfterProtectionLossLiftedObligation(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	clean := Authority{Met: true, Proofs: []Proof{{FactorID: "P", Method: KindPassword, Anchors: Anchors{}}}}
	void := func(ids ...string) ProtectionLoss {
		return ProtectionLoss{Taken: ids, Void: true, Cause: ProtectionVoid}
	}
	both := []string{"L", "M"}
	voided := lossAccount(both, both).AfterProtectionLoss(void("L"), now).Account
	if !voided.ResetPath() || !slices.Equal(voided.FlagKept.VoidLinks, both) {
		t.Fatalf("a void recorded %+v", voided.FlagKept)
	}
	if withFlags(voided, both...).ResetPath() {
		t.Fatal("the restored flag did not lift the obligation")
	}
	t.Run("PartialRestorationKept", func(t *testing.T) {
		if !withFlags(voided, "L").ResetPath() {
			t.Fatal("one of two links lifted it")
		}
	})
	t.Run("VoidAfterRestorationLiftable", func(t *testing.T) {
		again := withFlags(voided, both...).AfterProtectionLoss(void("M"), now).Account
		if !again.ResetPath() || !slices.Equal(again.FlagKept.VoidLinks, both) || withFlags(again, both...).ResetPath() {
			t.Fatalf("a second void left %+v", again.FlagKept)
		}
	})
	t.Run("VoidBeforeRestorationAddsItsLinks", func(t *testing.T) {
		// N was flagged since the first void: it owes N as well.
		since := voided
		since.Credentials = append(slices.Clone(voided.Credentials), Credential{ID: "N", Version: 1, Method: KindLink, Level: AAL1, Provider: "N", Anchors: Anchors{}})
		since = since.protectedBy([]string{"N"})
		again := since.AfterProtectionLoss(void("N"), now).Account
		if !again.ResetPath() || !slices.Equal(again.FlagKept.VoidLinks, []string{"L", "M", "N"}) || !slices.Equal(voided.FlagKept.VoidLinks, both) {
			t.Fatalf("a void before any restoration left %+v over %+v", again.FlagKept, voided.FlagKept)
		}
		if !withFlags(again, both...).ResetPath() || withFlags(again, "L", "M", "N").ResetPath() {
			t.Fatal("the obligation of two voids lifts once every link either took protects again, never before")
		}
		if !again.FlagKept.At.IsZero() {
			t.Fatalf("a void dated its obligation %v: every pod folds the same value", again.FlagKept.At)
		}
	})
	t.Run("VoidRelaxesNoOtherAct", func(t *testing.T) {
		reused := lossAccount([]string{"K", "L"}, []string{"K", "L"}).AfterProtectionLoss(ProtectionLoss{Taken: []string{"K"}, Cause: ProtectionReuse}, now).Account
		again := reused.AfterProtectionLoss(void("L"), now.Add(time.Hour)).Account
		if k := again.FlagKept; k == nil || k.Cause != ProtectionReuse || !k.At.Equal(now) || len(k.VoidLinks) != 0 || !withFlags(again, "L").ResetPath() {
			t.Fatalf("a void over the obligation of a removal left %+v", k)
		}
	})
	t.Run("TaintedAfterRestorationNotLiftable", func(t *testing.T) {
		again := withFlags(voided, both...).AfterProtectionLoss(ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, now).Account
		if !again.ResetPath() || len(again.FlagKept.VoidLinks) != 0 || !withFlags(again, both...).ResetPath() {
			t.Fatalf("a removal no proof authorized left %+v", again.FlagKept)
		}
	})
	t.Run("CleanAfterRestorationClears", func(t *testing.T) {
		got := withFlags(voided, both...).AfterProtectionLoss(ProtectionLoss{Taken: both, Authority: clean, Cause: ProtectionUnlink}, now)
		// The void's own stickiness outlives the clean act; the reset path
		// does not.
		if got.Account.FlagKept != nil || got.Account.ResetPath() || !got.Kept || got.Ended {
			t.Fatalf("a clean removal left %+v kept=%t ended=%t", got.Account.FlagKept, got.Kept, got.Ended)
		}
	})
	t.Run("CleanReleasesTheLinkItEnds", func(t *testing.T) {
		for name, taken := range map[string][]string{"Unlink": {"M"}, "SignOutEverywhere": both} {
			got := voided.AfterProtectionLoss(ProtectionLoss{Taken: taken, Authority: clean, Cause: ProtectionUnlink}, now).Account
			if !got.ResetPath() || got.FlagKept.Cause != ProtectionVoid || !slices.Equal(got.FlagKept.VoidLinks, []string{"L"}) || !slices.Equal(voided.FlagKept.VoidLinks, both) {
				t.Fatalf("%s: a clean act over a link that still protected left %+v over %+v", name, got.FlagKept, voided.FlagKept)
			}
		}
		got := voided.AfterProtectionLoss(ProtectionLoss{Taken: []string{"M"}, Authority: clean, Cause: ProtectionUnlink}, now).Account
		if withFlags(got, "L").ResetPath() {
			t.Fatal("the voided flag is on again over its link, and the obligation still waits for the one its owner removed")
		}
	})
	t.Run("CleanReleasesOnlyWhatItTakes", func(t *testing.T) {
		three := []string{"L", "M", "N"}
		got := lossAccount(three, three).AfterProtectionLoss(void("L"), now).Account.
			AfterProtectionLoss(ProtectionLoss{Taken: []string{"M"}, Authority: clean, Cause: ProtectionUnlink}, now).Account
		if !slices.Equal(got.FlagKept.VoidLinks, []string{"L", "N"}) || !withFlags(got, "L").ResetPath() || withFlags(got, "L", "N").ResetPath() {
			t.Fatalf("a clean act over one of two standing links left %+v", got.FlagKept)
		}
	})
	t.Run("CleanReleasesNoVoidedLink", func(t *testing.T) {
		got := voided.AfterProtectionLoss(ProtectionLoss{Taken: []string{"L"}, Authority: clean, Cause: ProtectionUnlink}, now).Account
		if !got.ResetPath() || !slices.Equal(got.FlagKept.VoidLinks, both) {
			t.Fatalf("removing the link a void took left %+v", got.FlagKept)
		}
	})
	t.Run("TaintedOrGrantedReleasesNothing", func(t *testing.T) {
		for name, l := range map[string]ProtectionLoss{
			"Tainted": {Taken: []string{"M"}, Authority: Authority{Met: true, Proofs: []Proof{{FactorID: "P", Method: KindPassword, Anchors: Anchors{Mail}}}}, Cause: ProtectionUnlink},
			"Granted": {Taken: []string{"M"}, Authority: clean, Grant: Anchors{"org:X/p"}, Cause: ProtectionProviderAct},
		} {
			if got := voided.AfterProtectionLoss(l, now).Account; !withFlags(got, "L").ResetPath() {
				t.Fatalf("%s: the obligation lifted without the link the act took: %+v", name, got.FlagKept)
			}
			// On an enrolled account the act records no obligation of its own.
			if got := withFactor(voided).AfterProtectionLoss(l, now).Account; !slices.Equal(got.FlagKept.VoidLinks, both) {
				t.Fatalf("%s: on an enrolled account the act left %+v", name, got.FlagKept)
			}
		}
	})
	t.Run("CleanRelaxesNoOtherAct", func(t *testing.T) {
		reused := lossAccount([]string{"K", "L"}, []string{"K", "L"}).AfterProtectionLoss(ProtectionLoss{Taken: []string{"K"}, Cause: ProtectionReuse}, now).Account
		got := reused.AfterProtectionLoss(ProtectionLoss{Taken: []string{"L"}, Authority: clean, Cause: ProtectionUnlink}, now.Add(time.Hour)).Account
		if k := got.FlagKept; !got.ResetPath() || k.Cause != ProtectionReuse || !k.At.Equal(now) || len(k.VoidLinks) != 0 {
			t.Fatalf("a clean removal over the obligation of a reuse left %+v", k)
		}
	})
	t.Run("MarkedNormalizedNotReset", func(t *testing.T) {
		marked := voided
		marked.Marked = true
		if marked.ResetPath() {
			t.Fatal("an administrator's reset left the reset path")
		}
		if got := marked.AfterProtectionLoss(void("M"), now).Account; got.FlagKept == nil || got.ResetPath() {
			t.Fatalf("a marked account's obligation is %+v", got.FlagKept)
		}
	})
}

// Refolding a pending void over what a first fold wrote gives the same
// state.
func TestAfterProtectionLossRefold(t *testing.T) {
	view := lossAccount([]string{"L", "M"}, []string{"L", "M"})
	loss := ProtectionLoss{Taken: []string{"L"}, Void: true, Cause: ProtectionVoid}
	first := view.AfterProtectionLoss(loss, time.Unix(1, 0)).Account
	view.Sticky, view.FlagKept = first.Sticky, first.FlagKept
	second := view.AfterProtectionLoss(loss, time.Unix(2, 0)).Account
	if !second.Sticky || second.FlagKept == nil || !second.FlagKept.At.IsZero() || !slices.Equal(second.FlagKept.VoidLinks, first.FlagKept.VoidLinks) {
		t.Fatalf("first %+v, second %+v", first.FlagKept, second.FlagKept)
	}
}

// The voids of several providers one read judges leave what each leaves
// judged by a read of its own, in either order, and folding them again
// changes nothing.
func TestAfterVoidsOrder(t *testing.T) {
	const first, second = ProviderKey("deployment/a"), ProviderKey("deployment/b")
	links := []string{"L", "M"}
	for _, tc := range []struct {
		name string
		// now are the links that protect the account as the voids are read.
		now []string
	}{{"Pending", nil}, {"FirstRestored", []string{"L"}}, {"BothRestored", links}} {
		for _, kept := range []*KeptFlag{nil, {Cause: ProtectionVoid, VoidLinks: []string{"L"}}, {Cause: ProtectionVoid, VoidLinks: []string{"M"}}} {
			start := lossAccount(links, tc.now)
			start.FlagKept = kept.Clone()
			for name, got := range map[string]Account{
				"Together":      start.AfterVoids(map[ProviderKey][]string{first: {"L"}, second: {"M"}}),
				"TogetherSwap":  start.AfterVoids(map[ProviderKey][]string{first: {"M"}, second: {"L"}}),
				"OneByOne":      start.AfterVoids(map[ProviderKey][]string{first: {"L"}}).AfterVoids(map[ProviderKey][]string{second: {"M"}}),
				"OneByOneSwap":  start.AfterVoids(map[ProviderKey][]string{second: {"M"}}).AfterVoids(map[ProviderKey][]string{first: {"L"}}),
				"TogetherTwice": start.AfterVoids(map[ProviderKey][]string{first: {"L"}, second: {"M"}}).AfterVoids(map[ProviderKey][]string{first: {"L"}, second: {"M"}}),
			} {
				if k := got.FlagKept; !got.Sticky || k == nil || k.Cause != ProtectionVoid || !slices.Equal(k.VoidLinks, links) {
					t.Errorf("%s/%s over %+v: sticky %v, obligation %+v", tc.name, name, kept, got.Sticky, k)
				}
			}
		}
	}
}

func TestVoidTakes(t *testing.T) {
	rec := ProviderTrust{Voids: 2, VoidSeq: 7}
	for _, tc := range []struct {
		name       string
		seen, from int64
		pending    bool
		want       bool
	}{
		{"BornBefore", 1, 6, false, true},
		{"BornInTheVoidTransaction", 1, 7, false, false},
		{"BornAfter", 1, 8, false, false},
		{"Absorbed", 2, 6, false, false},
		{"Pending", 2, 8, true, true},
	} {
		if got := VoidTakes(rec, tc.seen, tc.from, tc.pending); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
}

// TestClearStickyWhileEnrolled (W254): a kept protection ends with the
// owner's untainted account_security step-up, enrolled or not; the removal
// of its factor and codes then ends the last one, and nothing sends the next
// enrolment through a reset. A marking outlives every step-up.
func TestClearStickyWhileEnrolled(t *testing.T) {
	f := gateFixture()
	step := func(marked bool, creds ...Credential) bool {
		r := f.next(t, f.open(creds...), StepUp)
		r.Category = AccountSecurity
		r.Account.Sticky, r.Account.Marked = true, marked
		return expectGate(t, r, Full).ClearSticky
	}
	if !step(false, f.password, f.totp) {
		t.Error("an enrolled account's own step-up kept a protection another act left")
	}
	r := f.open(f.link)
	r.Verified[0].AssertedTime = true
	r = f.next(t, r, StepUp)
	r.Category = AccountSecurity
	r.Account.Sticky = true
	if d := expectGate(t, r, Full); d.ClearSticky || len(ProofAnchors(d.Verdict.Authority().Proofs)) == 0 {
		t.Errorf("a step-up on the provider's word alone cleared a kept protection: %t, proofs %+v", d.ClearSticky, d.Verdict.Authority().Proofs)
	}
	designated := f.password
	designated.Designated = true
	if step(true, designated) {
		t.Error("a step-up ended the protection an administrator's reset left")
	}
	kept := withFactor(lossAccount([]string{"L"}, []string{"L"})).AfterProtectionLoss(ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, time.Unix(1, 0)).Account
	if !kept.Sticky || kept.ResetPath() {
		t.Fatalf("a revocation of an enrolled account's flagged link left sticky=%t path=%t", kept.Sticky, kept.ResetPath())
	}
	kept.Sticky = false // what ClearSticky writes
	clean := Authority{Met: true, Proofs: []Proof{{FactorID: "P", Method: KindPassword, Anchors: Anchors{}}}}
	end := kept.AfterProtectionLoss(ProtectionLoss{Taken: []string{"T"}, Authority: clean, Cause: ProtectionFactorRemoval}, time.Unix(1, 0))
	if !end.Ended || end.Account.Protected() || end.Account.ResetPath() {
		t.Fatalf("the owner's own removals left ended=%t protected=%t path=%t", end.Ended, end.Account.Protected(), end.Account.ResetPath())
	}
}

// TestAfterStickyCleared: a step-up that clears a kept protection ends the
// account's protection only when nothing else gives one.
func TestAfterStickyCleared(t *testing.T) {
	kept := &KeptFlag{Cause: ProtectionReuse}
	for name, tc := range map[string]struct {
		a     Account
		ended bool
	}{
		"Alone":             {lossAccount([]string{"L"}, nil), true},
		"BesideFactor":      {withFactor(lossAccount([]string{"L"}, nil)), false},
		"BesideFlaggedLink": {lossAccount([]string{"L"}, []string{"L"}), false},
	} {
		tc.a.Sticky, tc.a.FlagKept = true, kept
		got := tc.a.AfterStickyCleared()
		if got.Ended != tc.ended || got.Kept || got.Account.Sticky || got.Account.Protected() == tc.ended || got.Account.FlagKept != kept {
			t.Errorf("%s: ended=%t kept=%t account %+v", name, got.Ended, got.Kept, got.Account)
		}
	}
}

// TestClearStickyUnderStandingVoid: a void this read cannot commit is judged
// again by the next one, so no step-up ends what it keeps.
func TestClearStickyUnderStandingVoid(t *testing.T) {
	f := gateFixture()
	for _, stands := range []bool{false, true} {
		r := f.next(t, f.open(f.password), StepUp)
		r.Category = AccountSecurity
		r.Account.Sticky, r.Account.VoidStands = true, stands
		if d := expectGate(t, r, Full); d.ClearSticky == stands {
			t.Errorf("void standing %t: the step-up clears %t", stands, d.ClearSticky)
		}
	}
}

// TestMarkedOutcome: an act that ends the last protection of the account it
// marks ends nothing, and the marking stands in for the reset path.
func TestMarkedOutcome(t *testing.T) {
	clean := Authority{Met: true, Proofs: []Proof{{FactorID: "P", Method: KindPassword, Anchors: Anchors{}}}}
	ended := withFactor(lossAccount(nil, nil)).AfterProtectionLoss(ProtectionLoss{Taken: []string{"T"}, Authority: clean, Cause: ProtectionFactorRemoval}, time.Unix(1, 0))
	if !ended.Ended {
		t.Fatal("premise: the removal ends the protection")
	}
	if got := ended.Marked(); got.Ended || !got.Account.Marked || !got.Account.Protected() {
		t.Errorf("a marking act: ended=%t marked=%t", got.Ended, got.Account.Marked)
	}
	kept := lossAccount([]string{"L"}, []string{"L"}).AfterProtectionLoss(ProtectionLoss{Taken: []string{"L"}, Cause: ProtectionReuse}, time.Unix(1, 0))
	if got := kept.Marked(); !got.Kept || !got.Account.Sticky || got.Account.FlagKept != nil {
		t.Errorf("a marking act on a kept protection: kept=%t account %+v", got.Kept, got.Account)
	}
}

// TestResetPathEnds (ADR-191 §4): the administrator's reset ends the
// obligation, and so does the first enrolment it leads to.
func TestResetPathEnds(t *testing.T) {
	owes := lossAccount([]string{"L"}, nil)
	owes.Sticky, owes.FlagKept = true, &KeptFlag{Cause: ProtectionReuse}
	if got := owes.AfterReset(owes.Credentials[0], true); got.FlagKept != nil || got.Sticky || !got.Marked {
		t.Errorf("after a reset: sticky=%t marked=%t obligation %+v", got.Sticky, got.Marked, got.FlagKept)
	}
	owes.Marked = true
	factor, batch := Credential{ID: "T", Version: 1, Method: KindTOTP}, Credential{ID: "R", Version: 1, Method: KindRecovery}
	if got := owes.AfterEnrollment(factor, batch); got.FlagKept != nil || got.Marked || !got.Enrolled() {
		t.Errorf("after the first enrolment: marked=%t obligation %+v", got.Marked, got.FlagKept)
	}
}

// TestResetPathRefusesFirstEnrolment (ADR-191 §4): the first enrolment of
// an account whose flagged link was taken without ending its protection
// waits for an administrator's reset, whatever its step-up proved; the
// reset's designated password, or the return of what a void took, opens it.
func TestResetPathRefusesFirstEnrolment(t *testing.T) {
	f := gateFixture()
	enrol := func(want Outcome, edit func(*Account)) {
		t.Helper()
		r := f.open(f.password)
		r.Account.Credentials = append(r.Account.Credentials, f.link)
		r = f.next(t, r, Enroll)
		r.Account.Sticky = true
		edit(&r.Account)
		if r.Account.Marked {
			i := slices.IndexFunc(r.Account.Credentials, func(c Credential) bool { return c.ID == f.password.ID })
			r.Account.Credentials[i].Designated = true
		}
		expectGate(t, r, want)
	}
	void := &KeptFlag{Cause: ProtectionVoid, VoidLinks: []string{f.link.ID}}
	flagged := map[string]IdPTrust{f.link.ID: {Flagged: true}}
	enrol(Full, func(*Account) {})
	enrol(Refused, func(a *Account) { a.FlagKept = &KeptFlag{Cause: ProtectionReuse} })
	enrol(Refused, func(a *Account) { a.FlagKept = void })
	enrol(Full, func(a *Account) { a.FlagKept, a.IdPTrust = void, flagged })
	enrol(Refused, func(a *Account) { a.FlagKept, a.IdPTrust = &KeptFlag{Cause: ProtectionReuse}, flagged })
	enrol(Full, func(a *Account) { a.FlagKept, a.Marked = &KeptFlag{Cause: ProtectionReuse}, true })
}

// TestResetPathRestrictionReason: a member a policy restricts whose first
// enrolment waits for an administrator's reset is told to ask for it, never
// to make the enrolment the gate refuses.
func TestResetPathRestrictionReason(t *testing.T) {
	w := newOTPWorld(PolicySpec{}, requireRole("org:member", AAL2))
	link := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "q", Anchors: Anchors{}}
	totp := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{}}
	for _, tc := range []struct {
		name, want string
		creds      []Credential
		edit       func(*Account)
	}{
		{"NoObligation", "enrol", []Credential{w.password}, func(*Account) {}},
		{"OwesReset", "admin_reset", []Credential{w.password}, func(a *Account) { a.FlagKept = &KeptFlag{Cause: ProtectionReuse} }},
		{"VoidLifted", "enrol", []Credential{w.password, link}, func(a *Account) {
			a.FlagKept, a.IdPTrust = &KeptFlag{Cause: ProtectionVoid, VoidLinks: []string{"L"}}, map[string]IdPTrust{"L": {Flagged: true}}
		}},
		{"Enrolled", "enrol", []Credential{w.password, totp}, func(a *Account) { a.FlagKept = &KeptFlag{Cause: ProtectionReuse} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := w.member(tc.creds...)
			tc.edit(&f.Account)
			if got := w.open(f, w.y, w.password).Policy.Restriction(f.Account); got != tc.want {
				t.Fatalf("restriction reason %q, want %q", got, tc.want)
			}
		})
	}
}
