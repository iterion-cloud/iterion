package catalog

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

func TestMemory(t *testing.T) {
	runSuite(t, func(_ *testing.T, privateHTTP bool) Store {
		m := NewMemory()
		m.AllowPrivateHTTP = privateHTTP
		return m
	})
}

// runSuite is what every Store owes. open returns an empty one.
func runSuite(t *testing.T, open func(t *testing.T, privateHTTP bool) Store) {
	t.Run("WhatWasPutIsRead", func(t *testing.T) { testRoundTrip(t, open(t, false)) })
	t.Run("AbsentIsNotFound", func(t *testing.T) { testAbsent(t, open(t, false)) })
	t.Run("AnEditOfWhatChangedSinceIsAConflict", func(t *testing.T) { testConflicts(t, open(t, false)) })
	t.Run("AnEditNeverUndoesAStop", func(t *testing.T) { testStopRace(t, open(t, false)) })
	t.Run("ARevokedKeyStaysRevoked", func(t *testing.T) { testRevoked(t, open(t, false)) })
	t.Run("ARequestCreatesOneKey", func(t *testing.T) { testRequests(t, open(t, false)) })
	t.Run("KeysByOwner", func(t *testing.T) { testKeys(t, open(t, false)) })
	t.Run("PutReplacesWhole", func(t *testing.T) { testReplace(t, open(t, false)) })
	t.Run("PutValidates", func(t *testing.T) { testPutValidates(t, open(t, false), open(t, true)) })
	t.Run("ModelsByName", func(t *testing.T) { testModels(t, open(t, false)) })
	t.Run("ASecretHasOneKey", func(t *testing.T) { testSecrets(t, open(t, false)) })
	t.Run("ConcurrentKeysNeverShareASecret", func(t *testing.T) { testSecretRace(t, open(t, false)) })
	t.Run("TheRateIsOne", func(t *testing.T) { testRate(t, open(t, false)) })
	t.Run("ACertificationIsTheLastOfItsModel", func(t *testing.T) { testCertifications(t, open(t, false)) })
	t.Run("ASuspensionKeepsTheFirst", func(t *testing.T) { testSuspend(t, open(t, false)) })
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantRead[T any](t *testing.T, got T, err error, want T) {
	t.Helper()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read %+v (%v)\nwant %+v", got, err, want)
	}
}

func testRoundTrip(t *testing.T, s Store) {
	ctx := t.Context()
	p := aProvider()
	p.FailuresUnbilled = true
	must(t, s.PutProvider(ctx, p))
	got, err := s.Provider(ctx, p.ID)
	p.Rev = 1
	wantRead(t, got, err, p)
	providers, err := s.Providers(ctx)
	wantRead(t, providers, err, []Provider{p})

	m := aModel()
	m.Targets[0].Certified, m.Targets[0].CertifiedAt = digest("a"), now
	unpriced := aTarget()
	unpriced.Prices = Prices{Input: price(0)}
	m.Targets = append(m.Targets, unpriced)
	must(t, s.PutModel(ctx, m))
	model, err := s.Model(ctx, m.Name)
	m.Rev = 1
	wantRead(t, model, err, m)

	k := aKey("k1", "new", "old")
	k.Digests[1].Until, k.Expires, k.By = now.Add(time.Hour), now.Add(48*time.Hour), "root"
	k.Disabled = &ledger.Mark{At: now, By: "root"}
	must(t, s.PutKey(ctx, k))
	k.Rev = 1
	same, err := s.Key(ctx, k.ID)
	wantRead(t, same, err, k)
	for _, secret := range []string{"new", "old"} {
		key, err := s.KeyByDigest(ctx, digest(secret))
		wantRead(t, key, err, k)
	}
}

func testAbsent(t *testing.T, s Store) {
	ctx := t.Context()
	must(t, s.PutKey(ctx, aKey("k1", "a")))
	_, noKey := s.KeyByDigest(ctx, digest("b"))
	_, noSum := s.KeyByDigest(ctx, "")
	_, noID := s.Key(ctx, "k2")
	noStop := s.StopKey(ctx, "k2", ledger.Mark{At: now}, true)
	_, noModel := s.Model(ctx, "m")
	_, noProvider := s.Provider(ctx, "p")
	for i, err := range []error{noKey, noSum, noID, noStop, noModel, noProvider} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("read %d: %v", i, err)
		}
	}
	if models, err := s.Models(ctx); err != nil || len(models) != 0 {
		t.Errorf("%v %v", models, err)
	}
	if on, err := s.Suspended(ctx, digest("t")); err != nil || on {
		t.Errorf("suspended: %v %v", on, err)
	}
}

func testReplace(t *testing.T, s Store) {
	ctx := t.Context()
	must(t, s.PutProvider(ctx, aProvider()))
	bare := Provider{ID: aProvider().ID, Rev: 1, BaseURL: "https://other.example.com"}
	must(t, s.PutProvider(ctx, bare))
	got, err := s.Provider(ctx, bare.ID)
	bare.Rev = 2
	wantRead(t, got, err, bare)

	// What the caller does with an entry it read or put changes nothing.
	m := aModel()
	must(t, s.PutModel(ctx, m))
	*m.Targets[0].Prices.Input = 77
	read, err := s.Model(ctx, m.Name)
	must(t, err)
	read.Targets[0].Window = 1
	model, err := s.Model(ctx, m.Name)
	want := aModel()
	want.Rev = 1
	wantRead(t, model, err, want)
}

func testPutValidates(t *testing.T, strict, private Store) {
	ctx := t.Context()
	p := aProvider()
	p.ID = "a/b"
	m := aModel()
	m.Targets[0].Window = 0
	k := aKey("k1", "a")
	k.Team = ""
	s := Suspension{ID: "short", Model: "m", At: now}
	for i, err := range []error{strict.PutProvider(ctx, p), strict.PutModel(ctx, m), strict.PutKey(ctx, k), strict.Suspend(ctx, s)} {
		if err == nil {
			t.Errorf("write %d: accepted", i)
		}
	}
	if _, err := strict.Model(ctx, m.Name); !errors.Is(err, ErrNotFound) {
		t.Errorf("a refused model is kept: %v", err)
	}
	for url, private_ := range map[string]bool{
		"http://10.0.0.5:8000": true, "http://vllm.models.svc": true, "http://vllm": true, "http://[fd00::1]/v1": true,
		"http://api.example.com": false, "http://8.8.8.8": false, "http://169.254.169.254": false,
	} {
		p := aProvider()
		p.ID, p.BaseURL = digest(url), url
		if err := strict.PutProvider(ctx, p); err == nil {
			t.Errorf("%s: accepted without the option", url)
		}
		if err := private.PutProvider(ctx, p); (err == nil) != private_ {
			t.Errorf("%s: with the option: %v", url, err)
		}
	}
}

func testModels(t *testing.T, s Store) {
	ctx := t.Context()
	for _, name := range []string{"b", "a/z", "0", "a"} {
		m := aModel()
		m.Name = name
		must(t, s.PutModel(ctx, m))
	}
	models, err := s.Models(ctx)
	must(t, err)
	var names []string
	for _, m := range models {
		names = append(names, m.Name)
	}
	if fmt.Sprint(names) != "[0 a a/z b]" {
		t.Errorf("%v", names)
	}
}

func testSecrets(t *testing.T, s Store) {
	ctx := t.Context()
	k1 := aKey("k1", "a", "b")
	must(t, s.PutKey(ctx, k1))
	k1.Rev = 1
	must(t, s.PutKey(ctx, k1)) // a key does not take its own secret
	if err := s.PutKey(ctx, aKey("k2", "c", "b")); !errors.Is(err, ErrSecretTaken) {
		t.Fatalf("a second key took a secret: %v", err)
	}
	if _, err := s.KeyByDigest(ctx, digest("c")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the refused key is kept: %v", err)
	}
	// Once rotated out, a secret opens nothing.
	k1 = aKey("k1", "a")
	k1.Rev = 2
	must(t, s.PutKey(ctx, k1))
	if _, err := s.KeyByDigest(ctx, digest("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a former secret still finds its key: %v", err)
	}
}

func testSecretRace(t *testing.T, s Store) {
	const keys = 8
	errs := make([]error, keys)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Go(func() { errs[i] = s.PutKey(t.Context(), aKey(fmt.Sprintf("k%d", i), "shared", fmt.Sprint(i))) })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrSecretTaken) {
			t.Errorf("%v", err)
		}
	}
	if won != 1 {
		t.Errorf("%d keys have the same secret", won)
	}
}

func testSuspend(t *testing.T, s Store) {
	ctx := t.Context()
	id := digest("target")
	first := Suspension{ID: id, Model: "m", Attempt: "a1", At: now}
	must(t, s.Suspend(ctx, first))
	must(t, s.Suspend(ctx, Suspension{ID: id, Model: "m", Attempt: "a2", At: now.Add(time.Hour)}))
	if on, err := s.Suspended(ctx, id); err != nil || !on {
		t.Fatalf("suspended: %v %v", on, err)
	}
	all, err := s.Suspensions(ctx)
	first.Writes = 2
	wantRead(t, all, err, []Suspension{first})
	if on, err := s.Suspended(ctx, digest("other")); err != nil || on {
		t.Fatalf("another target: %v %v", on, err)
	}
	// Who saw the first call only does not lift what the second put, nor who saw
	// another suspension.
	for _, seen := range []Suspension{{ID: id, Attempt: "a1", Writes: 1}, {ID: id, Attempt: "a2", Writes: 2}, {ID: id}} {
		if err := s.Unsuspend(ctx, seen); !errors.Is(err, ErrConflict) {
			t.Errorf("lifted for %+v: %v", seen, err)
		}
	}
	must(t, s.Unsuspend(ctx, first))
	if err := s.Unsuspend(ctx, first); !errors.Is(err, ErrConflict) {
		t.Errorf("lifted twice: %v", err)
	}
	if on, err := s.Suspended(ctx, id); err != nil || on {
		t.Fatalf("back in service: %v %v", on, err)
	}
}

func testConflicts(t *testing.T, s Store) {
	ctx := t.Context()
	provider, model, key := aProvider(), aModel(), aKey("k1", "a")
	for name, put := range map[string]func(rev int64) error{
		"provider": func(rev int64) error { provider.Rev = rev; return s.PutProvider(ctx, provider) },
		"model":    func(rev int64) error { model.Rev = rev; return s.PutModel(ctx, model) },
		"key":      func(rev int64) error { key.Rev = rev; return s.PutKey(ctx, key) },
	} {
		for i, step := range []struct {
			rev int64
			ok  bool
		}{{1, false}, {0, true}, {0, false}, {2, false}, {1, true}, {1, false}, {2, true}} {
			if err := put(step.rev); step.ok != (err == nil) || !step.ok && !errors.Is(err, ErrConflict) {
				t.Errorf("%s, step %d at revision %d: %v", name, i, step.rev, err)
			}
		}
	}
}

// An administrator edits a key while another one stops it.
func testStopRace(t *testing.T, s Store) {
	ctx := t.Context()
	for i := range 40 {
		id, forGood := fmt.Sprintf("k%d", i), i%2 == 0
		must(t, s.PutKey(ctx, aKey(id, id)))
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 5 {
				k, err := s.Key(ctx, id)
				if err != nil {
					t.Error(err)
					return
				}
				k.Name += "x"
				if err := s.PutKey(ctx, k); err != nil && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrRevoked) {
					t.Error(err)
				}
			}
		})
		wg.Go(func() {
			if err := s.StopKey(ctx, id, ledger.Mark{At: now, By: "root"}, forGood); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		k, err := s.Key(ctx, id)
		must(t, err)
		if stop := map[bool]*ledger.Mark{false: k.Disabled, true: k.Revoked}[forGood]; stop == nil || stop.By != "root" || k.Refuses(digest(id), now) == "" {
			t.Fatalf("an edit erased the stop (for good: %v): %+v", forGood, k)
		}
	}
}

func testRevoked(t *testing.T, s Store) {
	ctx := t.Context()
	must(t, s.PutKey(ctx, aKey("k1", "a")))
	must(t, s.StopKey(ctx, "k1", ledger.Mark{At: now}, false))
	k, err := s.Key(ctx, "k1")
	must(t, err)
	k.Disabled = nil
	must(t, s.PutKey(ctx, k)) // disabled is not for good
	must(t, s.StopKey(ctx, "k1", ledger.Mark{At: now}, true))
	k, err = s.Key(ctx, "k1")
	must(t, err)
	for _, rev := range []int64{0, k.Rev - 1, k.Rev, k.Rev + 1} {
		back := k
		back.Rev, back.Revoked = rev, nil
		if err := s.PutKey(ctx, back); !errors.Is(err, ErrRevoked) {
			t.Errorf("a revoked key was written at revision %d of %d: %v", rev, k.Rev, err)
		}
	}
}

func testRequests(t *testing.T, s Store) {
	ctx := t.Context()
	of := func(id, team, request string) Key {
		k := aKey(id, id)
		k.Team, k.Request = team, request
		return k
	}
	first := of("k1", "t1", "r1")
	must(t, s.PutKey(ctx, first))
	if err := s.PutKey(ctx, of("k2", "t1", "r1")); !errors.Is(err, ErrRepeated) {
		t.Errorf("a second key for one request: %v", err)
	}
	// Another team draws its own, and most keys name none.
	must(t, s.PutKey(ctx, of("k3", "t2", "r1")))
	must(t, s.PutKey(ctx, of("k4", "t1", "")))
	must(t, s.PutKey(ctx, of("k5", "t1", "")))
	first.Rev = 1
	must(t, s.PutKey(ctx, first)) // an edit is no second key
	for _, c := range [][3]string{{"t1", "r1", "k1"}, {"t2", "r1", "k3"}, {"t3", "r1", ""}, {"t1", "r2", ""}, {"t1", "", ""}} {
		if k, err := s.KeyByRequest(ctx, c[0], c[1]); k.ID != c[2] || (c[2] == "") != errors.Is(err, ErrNotFound) {
			t.Errorf("request %q of %s: %s, %v; want %q", c[1], c[0], k.ID, err, c[2])
		}
	}
	// Two at once.
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = s.PutKey(ctx, of(fmt.Sprint("c", i), "t1", "at-once")) })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrRepeated) {
			t.Error(err)
		}
	}
	if won != 1 {
		t.Errorf("one request created %d keys", won)
	}
}

func testKeys(t *testing.T, s Store) {
	ctx := t.Context()
	for _, k := range []Key{
		{ID: "k1", Org: "o1", Team: "t1", Member: "u1"}, {ID: "k2", Org: "o1", Team: "t1", Member: "u2"},
		{ID: "k3", Org: "o1", Team: "t1", Bot: "b1"}, {ID: "k4", Org: "o1", Team: "t2", Member: "u1"},
		{ID: "k5", Org: "o2", Team: "t3"},
	} {
		k.Digests, k.Created = []Digest{{Sum: digest(k.ID)}}, now
		must(t, s.PutKey(ctx, k))
	}
	list := func(o Owner, after string, limit int) string {
		t.Helper()
		keys, err := s.Keys(ctx, o, after, limit)
		must(t, err)
		var ids []string
		for _, k := range keys {
			ids = append(ids, k.ID)
		}
		return fmt.Sprint(ids)
	}
	for _, c := range []struct {
		owner Owner
		after string
		limit int
		want  string
	}{
		{Owner{}, "", 0, "[k1 k2 k3 k4 k5]"}, {Owner{}, "k2", 2, "[k3 k4]"}, {Owner{Org: "o1"}, "", 0, "[k1 k2 k3 k4]"},
		{Owner{Team: "t1"}, "k1", 1, "[k2]"}, {Owner{Team: "t1", Member: "u1"}, "", 0, "[k1]"},
		{Owner{Team: "t1", Bot: "b1"}, "", 0, "[k3]"}, {Owner{Org: "o2", Team: "t1"}, "", 0, "[]"},
	} {
		if got := list(c.owner, c.after, c.limit); got != c.want {
			t.Errorf("%+v after %q, %d at most: %s, want %s", c.owner, c.after, c.limit, got, c.want)
		}
	}
	if found, err := s.KeysByID(ctx, []string{"k5", "k1", "none", "k1"}); err != nil || len(found) != 2 || found["k1"].Member != "u1" || found["k5"].Org != "o2" {
		t.Errorf("by id: %+v, %v", found, err)
	}
	if found, err := s.KeysByID(ctx, nil); err != nil || len(found) != 0 {
		t.Errorf("by no id: %+v, %v", found, err)
	}
	if err := s.DropKeys(ctx, ""); err == nil {
		t.Error("the keys of no organization were dropped")
	}
	must(t, s.DropKeys(ctx, "o1"))
	must(t, s.DropKeys(ctx, "o1"))
	if got := list(Owner{}, "", 0); got != "[k5]" {
		t.Errorf("after o1 is gone: %s", got)
	}
}

func testRate(t *testing.T, s Store) {
	ctx := t.Context()
	none, err := s.Rate(ctx)
	wantRead(t, none, err, Rate{})
	r := Rate{USD: 1_170_000, At: now, By: "root"}
	must(t, s.PutRate(ctx, r))
	if err := s.PutRate(ctx, r); !errors.Is(err, ErrConflict) {
		t.Errorf("a second first rate: %v", err)
	}
	got, err := s.Rate(ctx)
	r.Rev = 1
	wantRead(t, got, err, r)
	r.USD = MaxRate
	must(t, s.PutRate(ctx, r))
	if err := s.PutRate(ctx, r); !errors.Is(err, ErrConflict) {
		t.Errorf("an edit of the former rate: %v", err)
	}
	for _, bad := range []Rate{{Rev: 2, USD: MinRate - 1, At: now}, {Rev: 2, USD: MaxRate + 1, At: now}, {Rev: 2, USD: MinRate}} {
		if err := s.PutRate(ctx, bad); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	got, err = s.Rate(ctx)
	r.Rev = 2
	wantRead(t, got, err, r)
}

func testCertifications(t *testing.T, s Store) {
	ctx := t.Context()
	if _, err := s.Certification(ctx, "m"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a model nobody certified: %v", err)
	}
	c := Certification{
		Model: "m", Token: "one", Digest: digest("t"), State: CertificationRuns, Lease: now.Add(time.Minute),
		Done: 3, Calls: 500, Spent: 7, Most: 90, Started: now, By: "root",
	}
	other := c
	other.Model = "a"
	must(t, s.PutCertification(ctx, c))
	must(t, s.PutCertification(ctx, other))
	if err := s.PutCertification(ctx, c); !errors.Is(err, ErrConflict) {
		t.Errorf("two begin at once: %v", err)
	}
	c.Rev, other.Rev = 1, 1
	got, err := s.Certification(ctx, "m")
	wantRead(t, got, err, c)
	all, err := s.Certifications(ctx)
	wantRead(t, all, err, []Certification{other, c})

	c.State, c.Why, c.Ended = CertificationFailed, "it answered 500", now.Add(time.Second)
	must(t, s.PutCertification(ctx, c))
	c.Rev = 2
	got, err = s.Certification(ctx, "m")
	wantRead(t, got, err, c)

	for name, spoil := range map[string]func(*Certification){
		"model": func(c *Certification) { c.Model = "M" }, "digest": func(c *Certification) { c.Digest = "x" }, "state": func(c *Certification) { c.State = "" },
		"token": func(c *Certification) { c.Token = "" }, "lease": func(c *Certification) { c.Lease = time.Time{} }, "start": func(c *Certification) { c.Started = time.Time{} },
	} {
		bad := c
		spoil(&bad)
		if err := s.PutCertification(ctx, bad); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("without its %s: %v", name, err)
		}
	}
}

func TestACertificationWhoseLeaseIsOverWasInterrupted(t *testing.T) {
	runs := Certification{State: CertificationRuns, Lease: now}
	ended := Certification{State: CertificationPassed, Lease: now}
	for _, c := range []struct {
		c    Certification
		at   time.Time
		want string
	}{
		{runs, now.Add(-1), CertificationRuns}, {runs, now, CertificationInterrupted},
		{ended, now.Add(-1), CertificationPassed}, {ended, now, CertificationPassed},
	} {
		if got := c.c.StateAt(c.at); got != c.want {
			t.Errorf("%s at %s: %s, want %s", c.c.State, c.at, got, c.want)
		}
	}
}
