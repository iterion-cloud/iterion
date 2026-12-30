package mfa

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// evidencePods are two views of one deployment's link evidence store.
type evidencePods struct {
	a, b  EvidenceStore
	tx    credentialtx.Runner
	erase func(ctx context.Context, user string) error
}

func memoryEvidencePods() evidencePods {
	coord := credentialtx.NewMemory()
	store := NewMemoryStore(coord)
	return evidencePods{a: store, b: store, tx: coord, erase: store.DeleteByUser}
}

func mongoEvidencePods(t *testing.T) evidencePods {
	db := trustMongoDB(t)
	a, b := NewMongoStore(db), NewMongoStore(db)
	return evidencePods{a: a, b: b, tx: credentialtx.NewMongo(db), erase: a.DeleteByUser}
}

func TestLinkEvidenceStoreConformance(t *testing.T) {
	t.Run("Memory", func(t *testing.T) { runLinkEvidenceStore(t, memoryEvidencePods()) })
	t.Run("Mongo", func(t *testing.T) { runLinkEvidenceStore(t, mongoEvidencePods(t)) })
}

// hintRow is a hint row of version 1 whose content is ev, first seen at
// its watermark.
func hintRow(ev IdPEvidence) LinkEvidence {
	return LinkEvidence{Version: 1, Evidence: ev, FirstSeen: ev.VerifiedAt}
}

func recordHint(t *testing.T, p evidencePods, s EvidenceStore, user, cred string, prior *LinkEvidence, next LinkEvidence) error {
	t.Helper()
	var got error
	err := p.tx.Run(t.Context(), func(tx context.Context) error {
		got = s.RecordLinkEvidence(tx, user, cred, prior, next)
		return got
	})
	if err != nil && !errors.Is(err, got) {
		t.Fatalf("transaction: %v (the write answered %v)", err, got)
	}
	return got
}

func readHints(t *testing.T, s EvidenceStore, user string) map[string]LinkEvidence {
	t.Helper()
	rows, err := s.LinkEvidence(t.Context(), user)
	if err != nil {
		t.Fatalf("read the hints of %s: %v", user, err)
	}
	return rows
}

// eraseHint removes a user's rows, as erasure does, in a transaction.
func eraseHint(t *testing.T, p evidencePods, user string) {
	t.Helper()
	if err := p.tx.Run(t.Context(), func(tx context.Context) error { return p.erase(tx, user) }); err != nil {
		t.Fatalf("erase the hints of %s: %v", user, err)
	}
}

func runLinkEvidenceStore(t *testing.T, p evidencePods) {
	t1 := evidenceAt
	t2, t3 := t1.Add(time.Minute), t1.Add(2*time.Minute)
	user := func(name string) string {
		return "hint-" + name + "-" + t.Name()[len("TestLinkEvidenceStoreConformance/"):]
	}
	a1 := hintRow(evidenceVariant(t1, "fido"))
	other := func(at time.Time) LinkEvidence { return hintRow(evidenceVariant(at, "fido", "pwd")) }

	t.Run("Newest", func(t *testing.T) {
		key := OrgKey(user("newest"), "oidc-one")
		at := func(key ProviderKey, at time.Time, amr ...string) LinkEvidence {
			ev := evidenceVariant(at, amr...)
			ev.TrustKey = key
			return hintRow(ev)
		}
		newest := func(want LinkEvidence) {
			t.Helper()
			if got, err := p.b.NewestLinkEvidence(t.Context(), key); err != nil || !linkEvidenceEqual(got, want) {
				t.Fatalf("the newest is %+v, %v, want %+v", got, err, want)
			}
		}
		newest(LinkEvidence{})
		// The first account's content is observed again after the second's
		// was first seen: a watermark never makes content newer.
		first, second := at(key, t1, "fido"), at(key, t2, "pwd")
		for u, row := range map[string]LinkEvidence{"first": Observed(first, t3), "second": second} {
			if err := recordHint(t, p, p.a, user(u), "L", nil, row); err != nil {
				t.Fatal(err)
			}
		}
		if err := recordHint(t, p, p.a, user("other"), "L", nil, at(OrgKey(user("newest"), "oidc-two"), t3, "hwk")); err != nil {
			t.Fatal(err)
		}
		newest(second)
		prior := readHints(t, p.b, user("first"))["L"]
		next := at(key, t3, "hwk")
		if err := recordHint(t, p, p.b, user("first"), "L", &prior, next); err != nil {
			t.Fatal(err)
		}
		newest(next)
	})
	t.Run("Record", func(t *testing.T) {
		t.Run("Insert", func(t *testing.T) {
			u := user("insert")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			rows := readHints(t, p.b, u)
			if len(rows) != 1 || !linkEvidenceEqual(rows["L"], a1) {
				t.Fatalf("rows %+v, want L holding %+v", rows, a1)
			}
		})
		t.Run("Replace", func(t *testing.T) {
			u := user("replace")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			prior := readHints(t, p.b, u)["L"]
			next := other(t3)
			if err := recordHint(t, p, p.b, u, "L", &prior, next); err != nil {
				t.Fatal(err)
			}
			if got := readHints(t, p.a, u)["L"]; !linkEvidenceEqual(got, next) {
				t.Fatalf("row %+v, want %+v", got, next)
			}
		})
		t.Run("ConflictOnARowThatMoved", func(t *testing.T) {
			u := user("moved")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			row := readHints(t, p.b, u)["L"]
			stale := row
			if err := recordHint(t, p, p.a, u, "L", &row, other(t2)); err != nil {
				t.Fatal(err)
			}
			if err := recordHint(t, p, p.b, u, "L", &stale, other(t3)); !errors.Is(err, credentialtx.ErrConflict) {
				t.Fatalf("a write on a row that moved answered %v, want a conflict", err)
			}
			if got := readHints(t, p.a, u)["L"]; !linkEvidenceEqual(got, other(t2)) {
				t.Fatalf("the refused write landed: %+v", got)
			}
		})
		t.Run("ConflictOnASecondInsert", func(t *testing.T) {
			u := user("twice")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			if err := recordHint(t, p, p.b, u, "L", nil, other(t2)); !errors.Is(err, credentialtx.ErrConflict) {
				t.Fatalf("a second insert of the row answered %v, want a conflict", err)
			}
			if got := readHints(t, p.a, u)["L"]; !linkEvidenceEqual(got, a1) {
				t.Fatalf("the second insert landed: %+v", got)
			}
		})
		t.Run("OutsideATransaction", func(t *testing.T) {
			u := user("outside")
			if err := p.a.RecordLinkEvidence(t.Context(), u, "L", nil, a1); !errors.Is(err, ErrTransactionRequired) {
				t.Fatalf("outside a transaction: %v", err)
			}
			if rows := readHints(t, p.b, u); len(rows) != 0 {
				t.Fatalf("a row was written outside a transaction: %+v", rows)
			}
		})
		t.Run("InvalidRow", func(t *testing.T) {
			u := user("invalid")
			unminted := evidenceVariant(t1)
			unminted.KeyClasses = nil
			for name, bad := range map[string]LinkEvidence{
				"NoVersion":      {Version: 0, Evidence: a1.Evidence, FirstSeen: t1},
				"UnmintedShape":  {Version: 1, Evidence: unminted, FirstSeen: t1},
				"NoFirstSeen":    {Version: 1, Evidence: a1.Evidence},
				"FirstSeenLater": {Version: 1, Evidence: a1.Evidence, FirstSeen: t2},
				"NoMintClock":    {Version: 1, Evidence: IdPEvidence{Provider: "p"}, FirstSeen: t1},
			} {
				if err := recordHint(t, p, p.a, u, "L", nil, bad); !errors.Is(err, errInvalidLinkEvidence) {
					t.Errorf("%s: %v, want the invalid-row refusal", name, err)
				}
			}
			if rows := readHints(t, p.b, u); len(rows) != 0 {
				t.Fatalf("an invalid row was written: %+v", rows)
			}
		})
	})

	t.Run("Observe", func(t *testing.T) {
		t.Run("Advances", func(t *testing.T) {
			u := user("advances")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			prior := readHints(t, p.b, u)["L"]
			advanced, err := p.b.ObserveLinkEvidence(t.Context(), u, "L", prior, Observed(prior, t3))
			if err != nil || !advanced {
				t.Fatalf("the advance answered %t, %v", advanced, err)
			}
			got := readHints(t, p.a, u)["L"]
			if !got.Evidence.VerifiedAt.Equal(t3) || !got.FirstSeen.Equal(t1) || got.Version != 1 || !SameEvidenceContent(got.Evidence, a1.Evidence) {
				t.Fatalf("after the advance %+v, want the watermark %v alone moved", got, t3)
			}
		})
		t.Run("RowMovedFalse", func(t *testing.T) {
			u := user("row-moved")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			stale := readHints(t, p.b, u)["L"]
			if err := recordHint(t, p, p.a, u, "L", &stale, other(t2)); err != nil {
				t.Fatal(err)
			}
			advanced, err := p.b.ObserveLinkEvidence(t.Context(), u, "L", stale, Observed(stale, t3))
			if err != nil || advanced {
				t.Fatalf("the advance of a row that moved answered %t, %v", advanced, err)
			}
			if got := readHints(t, p.a, u)["L"]; !linkEvidenceEqual(got, other(t2)) {
				t.Fatalf("the refused advance landed: %+v", got)
			}
		})
		t.Run("ErasedFalseNoUpsert", func(t *testing.T) {
			u := user("erased")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			prior := readHints(t, p.b, u)["L"]
			eraseHint(t, p, u)
			advanced, err := p.b.ObserveLinkEvidence(t.Context(), u, "L", prior, Observed(prior, t3))
			if err != nil || advanced {
				t.Fatalf("the advance of an erased row answered %t, %v", advanced, err)
			}
			if rows := readHints(t, p.a, u); len(rows) != 0 {
				t.Fatalf("the erased row was resurrected: %+v", rows)
			}
		})
		t.Run("RefusesContentChange", func(t *testing.T) {
			u := user("content")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			prior := readHints(t, p.b, u)["L"]
			for name, next := range map[string]LinkEvidence{
				"OtherContent":   hintRow(evidenceVariant(t3, "fido", "pwd")),
				"OtherVersion":   {Version: 2, Evidence: a1.Evidence, FirstSeen: t1},
				"OtherFirstSeen": {Version: 1, Evidence: evidenceVariant(t3, "fido"), FirstSeen: t3},
				"EarlierMark":    Observed(prior, t1.Add(-time.Second)),
				"SameMark":       prior,
			} {
				if advanced, err := p.a.ObserveLinkEvidence(t.Context(), u, "L", prior, next); advanced || !errors.Is(err, ErrNotAnObserve) {
					t.Errorf("%s: %t, %v, want the not-an-observe refusal", name, advanced, err)
				}
			}
			if got := readHints(t, p.b, u)["L"]; !linkEvidenceEqual(got, prior) {
				t.Fatalf("a refused advance wrote %+v", got)
			}
		})
		t.Run("RefusesInTransaction", func(t *testing.T) {
			u := user("in-transaction")
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
			prior := readHints(t, p.b, u)["L"]
			var advanced bool
			var got error
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				advanced, got = p.a.ObserveLinkEvidence(tx, u, "L", prior, Observed(prior, t3))
				return got
			})
			if !errors.Is(err, ErrObserveInTransaction) || advanced {
				t.Fatalf("inside a transaction: %t, %v", advanced, err)
			}
			if row := readHints(t, p.a, u)["L"]; !linkEvidenceEqual(row, prior) {
				t.Fatalf("an advance joined a transaction that ended in %v: %+v", err, row)
			}
		})
	})

	t.Run("ReadByUser", func(t *testing.T) {
		u1, u2 := user("read-1"), user("read-2")
		for cred, ev := range map[string]IdPEvidence{"L1": evidenceVariant(t1, "fido"), "L2": evidenceVariant(t1, "hwk")} {
			if err := recordHint(t, p, p.a, u1, cred, nil, hintRow(ev)); err != nil {
				t.Fatal(err)
			}
		}
		if err := recordHint(t, p, p.a, u2, "L1", nil, other(t2)); err != nil {
			t.Fatal(err)
		}
		if got := readHints(t, p.b, u1); len(got) != 2 || !SameEvidenceContent(got["L2"].Evidence, evidenceVariant(t1, "hwk")) {
			t.Fatalf("u1's rows %+v", got)
		}
		if got := readHints(t, p.b, user("nobody")); got == nil || len(got) != 0 {
			t.Fatalf("a user with no row reads %v", got)
		}
		rows := readHints(t, p.b, u2)
		keys := []string{}
		for k := range rows {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"L1"}) {
			t.Fatalf("u2's rows %v", keys)
		}
		rows["L1"].Evidence.AMR[0] = "x"
		if got := readHints(t, p.a, u2)["L1"].Evidence.AMR[0]; got != "fido" {
			t.Fatal("a read row shares its stored evidence")
		}
	})

	t.Run("Erasure", func(t *testing.T) {
		u1, u2 := user("erase-1"), user("erase-2")
		for _, u := range []string{u1, u2} {
			if err := recordHint(t, p, p.a, u, "L", nil, a1); err != nil {
				t.Fatal(err)
			}
		}
		eraseHint(t, p, u1)
		if rows := readHints(t, p.a, u1); len(rows) != 0 {
			t.Fatalf("the erased user's rows remain: %+v", rows)
		}
		if rows := readHints(t, p.a, u2); len(rows) != 1 {
			t.Fatalf("another user lost its rows: %+v", rows)
		}
	})
}
