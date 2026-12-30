package catalog

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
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
	t.Run("PutReplacesWhole", func(t *testing.T) { testReplace(t, open(t, false)) })
	t.Run("PutValidates", func(t *testing.T) { testPutValidates(t, open(t, false), open(t, true)) })
	t.Run("ModelsByName", func(t *testing.T) { testModels(t, open(t, false)) })
	t.Run("ASecretHasOneKey", func(t *testing.T) { testSecrets(t, open(t, false)) })
	t.Run("ConcurrentKeysNeverShareASecret", func(t *testing.T) { testSecretRace(t, open(t, false)) })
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
	wantRead(t, got, err, p)

	m := aModel()
	m.Targets[0].Certified, m.Targets[0].CertifiedAt = digest("a"), now
	unpriced := aTarget()
	unpriced.Prices = Prices{Input: price(0)}
	m.Targets = append(m.Targets, unpriced)
	must(t, s.PutModel(ctx, m))
	model, err := s.Model(ctx, m.Name)
	wantRead(t, model, err, m)

	k := aKey("k1", "new", "old")
	k.Digests[1].Until, k.Expires, k.Disabled = now.Add(time.Hour), now.Add(48*time.Hour), true
	must(t, s.PutKey(ctx, k))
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
	_, noModel := s.Model(ctx, "m")
	_, noProvider := s.Provider(ctx, "p")
	for i, err := range []error{noKey, noSum, noModel, noProvider} {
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
	bare := Provider{ID: aProvider().ID, BaseURL: "https://other.example.com"}
	must(t, s.PutProvider(ctx, bare))
	got, err := s.Provider(ctx, bare.ID)
	wantRead(t, got, err, bare)

	// What the caller does with an entry it read or put changes nothing.
	m := aModel()
	must(t, s.PutModel(ctx, m))
	*m.Targets[0].Prices.Input = 77
	read, err := s.Model(ctx, m.Name)
	must(t, err)
	read.Targets[0].Window = 1
	model, err := s.Model(ctx, m.Name)
	wantRead(t, model, err, aModel())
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
		p.BaseURL = url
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
	for _, name := range []string{"b", "a/z", "B", "a"} {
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
	if fmt.Sprint(names) != "[B a a/z b]" {
		t.Errorf("%v", names)
	}
}

func testSecrets(t *testing.T, s Store) {
	ctx := t.Context()
	k1 := aKey("k1", "a", "b")
	must(t, s.PutKey(ctx, k1))
	must(t, s.PutKey(ctx, k1)) // a key does not conflict with itself
	if err := s.PutKey(ctx, aKey("k2", "c", "b")); !errors.Is(err, ErrSecretTaken) {
		t.Fatalf("a second key took a secret: %v", err)
	}
	if _, err := s.KeyByDigest(ctx, digest("c")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the refused key is kept: %v", err)
	}
	// Once rotated out, a secret opens nothing.
	k1 = aKey("k1", "a")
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
	wantRead(t, suspension(t, s, id), nil, first)
	if on, err := s.Suspended(ctx, digest("other")); err != nil || on {
		t.Fatalf("another target: %v %v", on, err)
	}
	must(t, s.Unsuspend(ctx, id))
	must(t, s.Unsuspend(ctx, id))
	if on, err := s.Suspended(ctx, id); err != nil || on {
		t.Fatalf("back in service: %v %v", on, err)
	}
}

// suspension reads the record itself, which the Store does not return.
func suspension(t *testing.T, s Store, id string) Suspension {
	t.Helper()
	var v Suspension
	var err error
	switch s := s.(type) {
	case *Memory:
		v, err = load[Suspension](s, s.suspensions, id)
	case *Mongo:
		v, err = findOne[Suspension](t.Context(), s, s.suspensions, map[string]any{"_id": id})
	}
	must(t, err)
	return v
}
