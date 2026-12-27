package agora

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// people is who is in the organisations of a test.
type people struct {
	mu      sync.Mutex
	members map[string]Member // by organisation and account
	devices map[string]Caller
	joined  int
}

func newPeople() *people { return &people{members: map[string]Member{}, devices: map[string]Caller{}} }

// join makes a new membership, and answers the caller of a new device.
func (p *people) join(org, account string, administrator bool) Caller {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.joined++
	m := Member{ID: "membership-" + strconv.Itoa(p.joined), Administrator: administrator}
	p.members[org+"/"+account] = m
	c := Caller{Org: org, Account: account, Device: id(), Membership: m.ID, Administrator: administrator}
	p.devices[c.Device] = c
	return c
}

// demote leaves c its membership, and no more.
func (p *people) demote(c Caller) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.members[c.Org+"/"+c.Account] = Member{ID: c.Membership}
}

func (p *people) leave(c Caller) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.members, c.Org+"/"+c.Account)
}

func (p *people) Member(_ context.Context, org, account string) (Member, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.members[org+"/"+account]
	return m, ok, nil
}

func (p *people) Memberships(_ context.Context, org string) (map[string]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]string{}
	for key, m := range p.members {
		if account, ok := cutOrg(key, org); ok {
			out[account] = m.ID
		}
	}
	return out, nil
}

func cutOrg(key, org string) (string, bool) {
	if len(key) > len(org) && key[:len(org)+1] == org+"/" {
		return key[len(org)+1:], true
	}
	return "", false
}

func (p *people) DeviceOwner(_ context.Context, org, device string) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.devices[device]
	return c.Account, ok && c.Org == org, nil
}

func id() string {
	s, err := newID()
	if err != nil {
		panic(err)
	}
	return s
}

// bench is a relay over the store under test, with its own organisation: the
// tests of a suite share a store.
type bench struct {
	*testing.T
	*people
	relay                       *Relay
	org                         string
	admin, first, second, third Caller
	mu                          sync.Mutex
	at                          time.Time
}

var testLimits = Limits{
	EntryBytes: 1 << 20, Wait: 30 * time.Second, RetentionDays: 45, WaitsPerDevice: 3,
	OrganisationBytes: 1 << 30, DirectoryBytes: 1 << 20,
}

func newBench(t *testing.T, s Store) *bench {
	t.Helper()
	b := &bench{T: t, people: newPeople(), org: "org-" + id()[:8], at: time.Unix(1_798_300_000, 0)}
	b.relay = b.over(s)
	b.admin = b.join(b.org, "admin", true)
	b.first, b.second, b.third = b.join(b.org, "first", false), b.join(b.org, "second", false), b.join(b.org, "third", false)
	return b
}

// over answers another relay of the same people, as a second server is.
func (b *bench) over(s Store) *Relay {
	r := NewRelay(s, b.people, testLimits)
	r.now = func() time.Time { b.mu.Lock(); defer b.mu.Unlock(); return b.at }
	r.poll = 20 * time.Millisecond
	return r
}

func (b *bench) later(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.at = b.at.Add(d)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return c
}

func must[T any](t *testing.T, v T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func done(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, err error, code Code) *Refusal {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("got %v, want the refusal %s", err, code)
	}
	return r
}

func same[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("%s: got %+v, want %+v", what, got, want)
	}
}

func (b *bench) log(c Caller, a Audience) string {
	b.Helper()
	l, err := b.relay.Create(ctx(b.T), c, CreateLog{Request: id(), Audience: a})
	return must(b.T, l, err).Log
}

// an is a new entry of a kind that cites a number.
func an(kind Kind, cites uint64) Append {
	return Append{Request: id(), Kind: kind, Cites: Position{Number: cites, Digest: zeroDigest}, Payload: []byte("ciphertext " + id())}
}

var zeroDigest = string(bytes.Repeat([]byte("0"), 96))

func (b *bench) add(c Caller, log string, a Append) (Appended, error) {
	return b.relay.Append(ctx(b.T), c, log, func() (Append, error) { return a, nil })
}

func (b *bench) added(c Caller, log string, a Append) Appended {
	b.Helper()
	got, err := b.add(c, log, a)
	return must(b.T, got, err)
}

func (b *bench) grant(by Caller, log string, to Caller, role Role) error {
	return b.relay.Grant(ctx(b.T), by, log, to.Account, func() (Role, error) { return role, nil })
}

func (b *bench) page(c Caller, log string, after uint64) Page {
	b.Helper()
	p, err := b.relay.Read(ctx(b.T), c, log, "after="+strconv.FormatUint(after, 10))
	return must(b.T, p, err)
}

// whole reads a log to its end, and checks every page as a client does.
func (b *bench) whole(c Caller, log string) []EntryView {
	b.Helper()
	var out []EntryView
	for {
		p := b.page(c, log, uint64(len(out)))
		for _, e := range p.Entries {
			if e.Number != uint64(len(out))+1 {
				b.Fatalf("number %d comes after %d", e.Number, len(out))
			}
			out = append(out, e)
		}
		switch {
		case p.Last < uint64(len(out)):
			b.Fatalf("a page shows %d entries and ends at %d", len(out), p.Last)
		case p.Last == uint64(len(out)):
			return out
		case len(p.Entries) == 0:
			b.Fatalf("a page shows nothing after %d and ends at %d", len(out), p.Last)
		}
	}
}

func (b *bench) unreadable(c Caller, log string) {
	b.Helper()
	_, err := b.relay.Read(ctx(b.T), c, log, "")
	refused(b.T, err, CodeUnknownLog)
	_, err = b.add(c, log, an(KindCheckpoint, 0))
	refused(b.T, err, CodeUnknownLog)
}

func (b *bench) places(by Caller, log string) map[string]Role {
	b.Helper()
	a, err := b.relay.Access(ctx(b.T), by, log)
	out := map[string]Role{}
	for _, p := range must(b.T, a, err).Accounts {
		out[p.Account] = p.Role
	}
	return out
}

func (b *bench) publish(c Caller, lasts time.Duration, lastResort ...bool) [][]byte {
	b.Helper()
	var n Publish
	var out [][]byte
	for _, last := range lastResort {
		p := make([]byte, 40)
		_, _ = rand.Read(p)
		out = append(out, p)
		n.Packages = append(n.Packages, NewPackage{Package: p, Expires: uint64(b.relay.now().Add(lasts).Unix()), LastResort: last})
	}
	_, err := b.relay.Publish(ctx(b.T), c, n)
	done(b.T, err)
	return out
}

func (b *bench) take(by Caller, request string, of Caller) (Taken, error) {
	return b.relay.Take(ctx(b.T), by, Take{Request: request, Device: of.Device})
}

func (b *bench) sweep() int64 {
	b.Helper()
	n, err := b.relay.Sweep(ctx(b.T))
	return must(b.T, n, err)
}

// volume answers what is counted for an account, "" for the organisation:
// the least limit under which nothing more fits.
func (b *bench) volume(account string) int64 {
	b.Helper()
	low, high := int64(0), int64(1<<40)
	for low < high {
		if mid := (low + high) / 2; b.fits(account, mid) {
			high = mid
		} else {
			low = mid + 1
		}
	}
	return low - 1
}

// weighs checks the volume of the organisation, without measuring it.
func (b *bench) weighs(when string, want int64) {
	b.Helper()
	if b.fits("", want) || !b.fits("", want+1) {
		b.Fatalf("the volume after %s: got %d, want %d", when, b.volume(""), want)
	}
}

// fits reports whether one more byte fits under a limit.
func (b *bench) fits(account string, limit int64) bool {
	b.Helper()
	fits, err := b.relay.store.Reserve(ctx(b.T), b.org, account, 1, limit)
	if must(b.T, fits, err) {
		done(b.T, b.relay.store.Release(ctx(b.T), b.org, account, 1))
	}
	return fits
}

// runSuite holds every store to the same rules. again answers a second store
// over the same rows, as another server has.
func runSuite(t *testing.T, s Store, again func(*testing.T) Store) {
	for name, run := range map[string]func(*bench, Store){
		"guards":             testGuards,
		"numbers":            testNumbers,
		"at once":            testAtOnce,
		"stale":              testStale,
		"stale at once":      testStaleAtOnce,
		"close":              testClose,
		"close at once":      testCloseAtOnce,
		"create":             testCreate,
		"list":               testList,
		"pages":              testPages,
		"access":             testAccess,
		"shut out":           testShutOut,
		"a return":           testReturn,
		"a grant and a loss": testGrantAndDeparture,
		"a loss under way":   testLossUnderWay,
		"removals":           testRemovals,
		"erased":             testErased,
		"directory":          testDirectory,
		"directory ceiling":  testDirectoryCeiling,
		"emptied":            testEmptied,
		"volume":             testVolume,
		"counted":            testCounted,
		"wait":               testWait,
		"packages":           testPackages,
		"packages at once":   testPackagesAtOnce,
		"last resort":        testLastResort,
		"packages expire":    testPackagesExpire,
		"packages too large": testPackagesTooLarge,
		"take over ceiling":  testTakeOverTheCeiling,
		"a mark expires":     testMarkExpires,
		"crashes":            testCrashes,
	} {
		t.Run(name, func(t *testing.T) { run(newBench(t, s), again(t)) })
	}
}

// Each step of a store refuses what another write made first, whatever the
// rules above it checked before.
func testGuards(b *bench, s Store) {
	taken := func(what string, err error) {
		b.Helper()
		if !errors.Is(err, ErrTaken) {
			b.Fatalf("%s: got %v, want ErrTaken", what, err)
		}
	}
	c := ctx(b.T)
	log, other := id(), id()
	entry := func(log string, number int64, request string) Entry {
		return Entry{Org: b.org, Log: log, Number: number, Request: request, Content: "c", Body: &Body{Kind: KindNote, Payload: []byte("x"), Size: 1}}
	}
	done(b.T, s.Insert(c, entry(log, 1, "one")))
	taken("a number that is held", s.Insert(c, entry(log, 1, "two")))
	taken("a request that is known", s.Insert(c, entry(log, 2, "one")))
	done(b.T, s.Insert(c, entry(other, 1, "one")))
	done(b.T, s.Insert(c, Entry{Org: b.org, Log: log, Number: 2, Closing: true}))
	done(b.T, s.Insert(c, Entry{Org: b.org, Log: other, Number: 2, Closing: true}))
	taken("an entry in the place of the closing", s.Insert(c, entry(log, 2, "three")))

	made := Log{ID: log, Org: b.org, Audience: AudienceMembers, Request: "one"}
	done(b.T, s.CreateLog(c, made))
	made.ID = other
	taken("a request that made a log", s.CreateLog(c, made))
	made.Request = "two"
	done(b.T, s.CreateLog(c, made))
	made.ID, made.Org = id(), "elsewhere-"+b.org
	done(b.T, s.CreateLog(c, made))

	ada, ben := Place{"ada", "m1", RoleMember}, Place{"ben", "m2", RoleMember}
	former := ada
	former.Role = RoleAdministrator
	done(b.T, s.SwapPlace(c, log, nil, &ada, nil))
	done(b.T, s.SwapPlace(c, log, nil, &ben, nil))
	taken("a place that is there", s.SwapPlace(c, log, nil, &former, nil))
	taken("a change of what is no longer so", s.SwapPlace(c, log, &former, &ada, nil))
	taken("a removal of what is no longer so", s.SwapPlace(c, log, &former, nil, nil))
	done(b.T, s.SwapPlace(c, log, &ada, &former, nil))
	done(b.T, s.SwapPlace(c, log, &ben, nil, nil))
	taken("a change of what is gone", s.SwapPlace(c, log, &ben, &ben, nil))
	taken("a change by who has no place any more", s.SwapPlace(c, log, nil, &ben, &Holder{"ada", &ada}))
	taken("a change by who had none", s.SwapPlace(c, log, nil, &ben, &Holder{"ada", nil}))
	taken("a removal by who has another place", s.SwapPlace(c, log, &former, nil, &Holder{"ada", &ada}))
	done(b.T, s.SwapPlace(c, log, nil, &ben, &Holder{"ada", &former}))
	taken("a change by a place that moved", s.SwapPlace(c, log, &ben, &Place{"ben", "m2", RoleAdministrator}, &Holder{"ada", &ada}))
	done(b.T, s.SwapPlace(c, log, &ben, &Place{"ben", "m2", RoleAdministrator}, &Holder{"cid", nil}))
	done(b.T, s.SwapPlace(c, log, &Place{"ben", "m2", RoleAdministrator}, nil, &Holder{"ben", &Place{"ben", "m2", RoleAdministrator}}))
	places, err := s.Places(c, log)
	same(b.T, "the list", must(b.T, places, err), []Place{former})

	now := b.relay.clock()
	for _, lastResort := range []bool{false, true} {
		p := Package{ID: id(), Org: b.org, Account: "ada", Membership: "m1", Device: b.first.Device, Bytes: []byte("p"), Expires: now + 1, LastResort: lastResort}
		done(b.T, s.AddPackage(c, p, now))
		taken("a package that is known", s.AddPackage(c, p, now))
		done(b.T, s.AddPackage(c, p, now+1))
	}
	h := Handout{Request: id(), Org: b.org, Package: "p", Expires: now + 1}
	done(b.T, s.RecordHandout(c, h))
	taken("a request that has its answer", s.RecordHandout(c, h))

	fresh := "fresh-" + b.org
	for i, want := range []bool{false, true, false} {
		fits, err := s.Reserve(c, fresh, "", 10, int64(9+i))
		same(b.T, fmt.Sprintf("the volume %d under its ceiling", i), must(b.T, fits, err), want)
	}
}

func testNumbers(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	same(b.T, "an empty log", b.page(b.first, log, 0), Page{Entries: []EntryView{}})
	var sent []Append
	for i, kind := range []Kind{KindNote, KindChange, KindWelcome, KindRevocation, KindCheckpoint, KindStatement, KindJoin} {
		a := an(kind, uint64(i))
		sent = append(sent, a)
		same(b.T, "the number", b.added(b.first, log, a).Number, uint64(i+1))
	}
	for i, e := range b.whole(b.first, log) {
		a := sent[i]
		same(b.T, "an entry", Append{e.Request, e.Kind, *e.Cites, e.Payload}, a)
		same(b.T, "its device", e.Device, b.first.Device)
	}
	first := b.added(b.first, log, an(KindCheckpoint, 0))
	a := an(KindNote, 7)
	got := b.added(b.first, log, a)
	b.added(b.first, log, an(KindChange, 9))
	b.later(time.Hour)
	retry := b.added(b.first, log, a)
	same(b.T, "a retry after a change", []uint64{retry.Number, *retry.Time}, []uint64{got.Number, *got.Time})
	for name, other := range map[string]Append{
		"kind":    {a.Request, KindJoin, a.Cites, a.Payload},
		"number":  {a.Request, a.Kind, Position{8, a.Cites.Digest}, a.Payload},
		"digest":  {a.Request, a.Kind, Position{7, "1" + zeroDigest[1:]}, a.Payload},
		"payload": {a.Request, a.Kind, a.Cites, []byte("other")},
	} {
		b.Run("another "+name, func(t *testing.T) {
			_, err := b.add(b.first, log, other)
			refused(t, err, CodeRequestReused)
		})
	}
	// The identifier is the device's own.
	done(b.T, b.grant(b.first, log, b.second, RoleMember))
	other := b.added(b.second, log, Append{a.Request, KindCheckpoint, a.Cites, a.Payload})
	if other.Number <= got.Number || got.Number <= first.Number {
		b.Fatalf("another device got %d after %d", other.Number, got.Number)
	}
	large := an(KindNote, 10)
	large.Payload = make([]byte, testLimits.EntryBytes+1)
	_, err := b.add(b.first, log, large)
	same(b.T, "the setting", refused(b.T, err, CodeEntryTooLarge).Setting, SettingEntryBytes)
	large.Payload = large.Payload[:testLimits.EntryBytes]
	b.added(b.first, log, large)
}

// Two servers take the same requests, each sent twice at the same moment.
func testAtOnce(b *bench, other Store) {
	log := b.log(b.first, AudienceOrganisation)
	relays := []*Relay{b.relay, b.over(other)}
	const requests = 40
	answers := make([][2]Appended, requests)
	sent := make([]Append, requests)
	var all sync.WaitGroup
	for i := range requests {
		kind := KindCheckpoint
		if i%5 == 0 {
			kind = KindChange
		}
		sent[i] = an(kind, 0)
		for try := range 2 {
			all.Go(func() {
				got, err := relays[(i+try)%2].Append(ctx(b.T), b.first, log, func() (Append, error) { return sent[i], nil })
				if err != nil {
					b.Errorf("request %d: %v", i, err)
				}
				answers[i][try] = got
			})
		}
	}
	all.Wait()
	if b.Failed() {
		return
	}
	read := b.whole(b.second, log)
	same(b.T, "the entries in all", len(read), requests)
	for i, two := range answers {
		same(b.T, "the two answers", []uint64{two[0].Number, *two[0].Time}, []uint64{two[1].Number, *two[1].Time})
		same(b.T, "the entry at that number", read[two[0].Number-1].Request, sent[i].Request)
	}
	// Every change mark is the last change at or before its entry.
	var change int64
	for after := int64(0); after < requests; {
		page, _, err := b.relay.store.Page(ctx(b.T), log, after, maxPageEntries, maxPageBytes)
		for _, e := range must(b.T, page, err) {
			if e.Body.Kind == KindChange {
				change = e.Number
			}
			same(b.T, fmt.Sprintf("the change mark of %d", e.Number), e.Change, change)
			after = e.Number
		}
	}
}

func testStale(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	b.added(b.first, log, an(KindNote, 0))
	b.added(b.first, log, an(KindChange, 1))
	b.added(b.first, log, an(KindCheckpoint, 0))
	for cited := range uint64(2) {
		_, err := b.add(b.first, log, an(KindNote, cited))
		same(b.T, "the last change", refused(b.T, err, CodeStaleNote).LastChange, 2)
	}
	b.added(b.first, log, an(KindNote, 2))
	b.added(b.first, log, an(KindWelcome, 0))
	// The change is emptied, and still counts.
	b.later(46 * 24 * time.Hour)
	b.sweep()
	same(b.T, "the change", b.page(b.first, log, 1).Entries[0], EntryView{Number: 2, Emptied: true})
	_, err := b.add(b.first, log, an(KindNote, 1))
	same(b.T, "the last change, emptied", refused(b.T, err, CodeStaleNote).LastChange, 2)
	b.added(b.first, log, an(KindNote, 5))
}

// A note and a change race. Whichever is first, no note stands after a change
// it does not know.
func testStaleAtOnce(b *bench, other Store) {
	second := b.over(other)
	orders := map[bool]int{}
	for range 30 {
		log := b.log(b.first, AudienceMembers)
		var note, change error
		var both sync.WaitGroup
		both.Go(func() {
			_, note = b.relay.Append(ctx(b.T), b.first, log, func() (Append, error) { return an(KindNote, 0), nil })
		})
		both.Go(func() {
			_, change = second.Append(ctx(b.T), b.first, log, func() (Append, error) { return an(KindChange, 0), nil })
		})
		both.Wait()
		done(b.T, change)
		read := b.whole(b.first, log)
		if note == nil {
			same(b.T, "the entries", []Kind{read[0].Kind, read[1].Kind}, []Kind{KindNote, KindChange})
		} else {
			same(b.T, "the last change", refused(b.T, note, CodeStaleNote).LastChange, 1)
			same(b.T, "the entries in all", len(read), 1)
		}
		orders[note == nil]++
	}
	b.Logf("the note came first %d times, the change %d times", orders[true], orders[false])
}

func testClose(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	done(b.T, b.grant(b.first, log, b.second, RoleMember))
	a := an(KindNote, 0)
	got := b.added(b.second, log, a)
	refused(b.T, b.relay.Close(ctx(b.T), b.second, log), CodeNotAllowed)
	refused(b.T, b.relay.Close(ctx(b.T), b.third, log), CodeUnknownLog)
	for range 2 {
		done(b.T, b.relay.Close(ctx(b.T), b.first, log))
	}
	_, err := b.add(b.first, log, an(KindChange, 1))
	refused(b.T, err, CodeLogClosed)
	same(b.T, "a retry", b.added(b.second, log, a).Number, got.Number)
	same(b.T, "the last number", b.page(b.first, log, 0).Last, 1)
	same(b.T, "the entries in all", len(b.whole(b.first, log)), 1)
	logs, err := b.relay.List(ctx(b.T), b.first, "")
	same(b.T, "the log", must(b.T, logs, err).Logs, []LogView{{log, AudienceMembers, 1, true}})
	// Its list still changes.
	done(b.T, b.grant(b.first, log, b.third, RoleMember))
	same(b.T, "the entries, for a new member", len(b.whole(b.third, log)), 1)
	// An administrator of the organisation closes what they cannot read.
	other := b.log(b.first, AudienceMembers)
	done(b.T, b.relay.Close(ctx(b.T), b.admin, other))
	b.unreadable(b.admin, other)
	_, err = b.add(b.first, other, an(KindNote, 0))
	refused(b.T, err, CodeLogClosed)
}

// Once a closing has answered, the last number moves no more.
func testCloseAtOnce(b *bench, other Store) {
	second := b.over(other)
	for range 10 {
		log := b.log(b.first, AudienceMembers)
		var all sync.WaitGroup
		for range 6 {
			all.Go(func() {
				_, err := second.Append(ctx(b.T), b.first, log, func() (Append, error) { return an(KindNote, 0), nil })
				if err != nil && !isRefusal(err, CodeLogClosed) {
					b.Errorf("an append: %v", err)
				}
			})
		}
		done(b.T, b.relay.Close(ctx(b.T), b.first, log))
		last := b.page(b.first, log, 0).Last
		all.Wait()
		same(b.T, "the last number after the closing", b.page(b.first, log, 0).Last, last)
	}
}

func testCreate(b *bench, other Store) {
	n := CreateLog{Request: id(), Audience: AudienceOrganisation}
	made := make([]LogView, 8)
	var all sync.WaitGroup
	for i, r := range []*Relay{b.relay, b.over(other), b.relay, b.over(other), b.relay, b.over(other), b.relay, b.over(other)} {
		all.Go(func() {
			l, err := r.Create(ctx(b.T), b.first, n)
			if err != nil {
				b.Errorf("a creation: %v", err)
			}
			made[i] = l
		})
	}
	all.Wait()
	if b.Failed() {
		return
	}
	for _, l := range made {
		same(b.T, "the log", l, LogView{made[0].Log, AudienceOrganisation, 0, false})
	}
	b.added(b.first, made[0].Log, an(KindNote, 0))
	l, err := b.relay.Create(ctx(b.T), b.first, n)
	same(b.T, "the log later", must(b.T, l, err).Last, 1)
	_, err = b.relay.Create(ctx(b.T), b.first, CreateLog{n.Request, AudienceMembers})
	refused(b.T, err, CodeRequestReused)
	l, err = b.relay.Create(ctx(b.T), b.second, n)
	if must(b.T, l, err).Log == made[0].Log {
		b.Fatal("another device got the same log for its own request")
	}
	// A creator who was shut out learns nothing from the retry.
	done(b.T, b.grant(b.first, made[0].Log, b.second, RoleAdministrator))
	done(b.T, b.grant(b.second, made[0].Log, b.first, RoleShutOut))
	_, err = b.relay.Create(ctx(b.T), b.first, n)
	refused(b.T, err, CodeUnknownLog)
}

func testList(b *bench, s Store) {
	stranger := b.join("elsewhere-"+b.org, "stranger", true)
	hello, err := b.relay.Hello(ctx(b.T), b.first)
	directory := must(b.T, hello, err).Directory
	own, open := b.log(b.first, AudienceMembers), b.log(b.second, AudienceOrganisation)
	list := func(c Caller, query string) []string {
		logs, err := b.relay.List(ctx(b.T), c, query)
		ids := []string{}
		for _, l := range must(b.T, logs, err).Logs {
			ids = append(ids, l.Log)
		}
		return ids
	}
	sorted := []string{own, open}
	slices.Sort(sorted)
	same(b.T, "the logs of a member", list(b.first, ""), sorted)
	same(b.T, "the logs of a colleague", list(b.second, ""), []string{open})
	same(b.T, "the logs an administrator reads", list(b.admin, ""), []string{open})
	same(b.T, "every log", list(b.admin, "all=true"), sorted)
	same(b.T, "another organisation", list(stranger, "all=true"), []string{})
	_, err = b.relay.List(ctx(b.T), b.first, "all=true")
	refused(b.T, err, CodeNotAllowed)
	for _, log := range []string{own, open, directory, id(), "x"} {
		b.unreadable(stranger, log)
		_, err := b.relay.Access(ctx(b.T), stranger, log)
		refused(b.T, err, CodeUnknownLog)
		refused(b.T, b.relay.Close(ctx(b.T), stranger, log), CodeUnknownLog)
	}
	for _, falls := range []func(Caller){b.demote, b.leave} {
		chief := b.join(b.org, "chief", true)
		m := &moment{Store: s, People: b.people, left: 2, act: func() { falls(chief) }}
		r := b.over(m)
		r.people = m
		_, err := r.List(ctx(b.T), chief, "all=true")
		refused(b.T, err, CodeNotAllowed)
	}
}

func testPages(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	var sent []Append
	for range 258 {
		a := an(KindCheckpoint, 0)
		sent = append(sent, a)
		b.added(b.first, log, a)
	}
	p := b.page(b.first, log, 0)
	same(b.T, "the first page", []uint64{uint64(len(p.Entries)), p.Last}, []uint64{maxPageEntries, 258})
	for i, e := range b.whole(b.first, log) {
		same(b.T, "an entry", e.Request, sent[i].Request)
	}
	for _, after := range []uint64{258, 259, maxNumber} {
		same(b.T, "a page beyond the end", b.page(b.first, log, after), Page{Entries: []EntryView{}, Last: 258})
	}
	_, err := b.relay.Read(ctx(b.T), b.first, log, "after=x")
	refused(b.T, err, CodeMalformed)
	// The right to read comes before the query.
	_, err = b.relay.Read(ctx(b.T), b.third, log, "after=x")
	refused(b.T, err, CodeUnknownLog)

	large := b.log(b.first, AudienceMembers)
	for range 9 {
		a := an(KindCheckpoint, 0)
		a.Payload = make([]byte, 1<<20)
		b.added(b.first, large, a)
	}
	p = b.page(b.first, large, 0)
	same(b.T, "a page of large entries", []uint64{uint64(len(p.Entries)), p.Last}, []uint64{8, 9})
	same(b.T, "the large entries in all", len(b.whole(b.first, large)), 9)
	alone, _, err := b.relay.store.Page(ctx(b.T), large, 3, maxPageEntries, 1000)
	same(b.T, "an entry larger than a page", len(must(b.T, alone, err)), 1)
	// What does not fit ends the page, though a smaller entry follows.
	mixed := b.log(b.first, AudienceMembers)
	for _, size := range []int{500, 600, 100} {
		a := an(KindCheckpoint, 0)
		a.Payload = make([]byte, size)
		b.added(b.first, mixed, a)
	}
	one, _, err := b.relay.store.Page(ctx(b.T), mixed, 0, maxPageEntries, 1000)
	same(b.T, "a page before an entry that does not fit", len(must(b.T, one, err)), 1)
}

func testAccess(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	b.unreadable(b.second, log)
	refused(b.T, b.grant(b.second, log, b.second, RoleMember), CodeUnknownLog)
	done(b.T, b.grant(b.first, log, b.second, RoleMember))
	for range 2 {
		done(b.T, b.grant(b.second, log, b.third, RoleMember))
	}
	want := map[string]Role{"first": RoleAdministrator, "second": RoleMember, "third": RoleMember}
	same(b.T, "the list", b.places(b.third, log), want)
	refused(b.T, b.grant(b.second, log, b.third, RoleAdministrator), CodeNotAllowed)
	refused(b.T, b.grant(b.second, log, b.first, RoleMember), CodeNotAllowed)
	refused(b.T, b.relay.Remove(ctx(b.T), b.second, log, "third"), CodeNotAllowed)
	refused(b.T, b.grant(b.first, log, b.second, RoleShutOut), CodeMalformed)
	stranger := b.join("elsewhere-"+b.org, "stranger", false)
	refused(b.T, b.grant(b.first, log, stranger, RoleMember), CodeNotAllowed)
	refused(b.T, b.relay.Remove(ctx(b.T), b.first, log, "nobody"), CodeNotAllowed)
	same(b.T, "the list, unchanged", b.places(b.first, log), want)

	done(b.T, b.grant(b.first, log, b.second, RoleAdministrator))
	done(b.T, b.relay.Remove(ctx(b.T), b.second, log, "first"))
	done(b.T, b.relay.Remove(ctx(b.T), b.second, log, "first"))
	b.unreadable(b.first, log)
	done(b.T, b.relay.Remove(ctx(b.T), b.third, log, "third"))
	b.unreadable(b.third, log)
	// An administrator of the organisation manages the list and reads nothing.
	done(b.T, b.grant(b.admin, log, b.third, RoleAdministrator))
	done(b.T, b.relay.Remove(ctx(b.T), b.admin, log, "second"))
	same(b.T, "the list, for an administrator", b.places(b.admin, log), map[string]Role{"third": RoleAdministrator})
	b.unreadable(b.admin, log)
	// The body is not read for who may not see the list.
	err := b.relay.Grant(ctx(b.T), b.first, log, "first", func() (Role, error) { b.Error("the body was read"); return "", nil })
	refused(b.T, err, CodeUnknownLog)
	// Nor is a wrong one told from a right one.
	for _, a := range []Append{{Payload: make([]byte, testLimits.EntryBytes+1)}, {}, an(KindNote, 0)} {
		_, err = b.relay.Append(ctx(b.T), b.first, log, func() (Append, error) {
			if a.Payload == nil {
				return a, malformed(errors.New("a wrong body"))
			}
			return a, nil
		})
		refused(b.T, err, CodeUnknownLog)
	}
}

func testShutOut(b *bench, _ Store) {
	log := b.log(b.first, AudienceOrganisation)
	b.added(b.second, log, an(KindNote, 0))
	refused(b.T, b.grant(b.second, log, b.third, RoleShutOut), CodeNotAllowed)
	for _, lift := range []func() error{
		func() error { return b.relay.Remove(ctx(b.T), b.first, log, "second") },
		func() error { return b.grant(b.first, log, b.second, RoleMember) },
	} {
		done(b.T, b.grant(b.first, log, b.second, RoleShutOut))
		b.unreadable(b.second, log)
		refused(b.T, b.relay.Remove(ctx(b.T), b.second, log, "second"), CodeUnknownLog)
		refused(b.T, b.grant(b.second, log, b.second, RoleMember), CodeUnknownLog)
		refused(b.T, b.grant(b.third, log, b.second, RoleMember), CodeNotAllowed)
		done(b.T, lift())
		b.added(b.second, log, an(KindNote, 0))
	}
}

// A place and a key package belong to a membership. What a departure left
// behind does not come back with the account.
func testReturn(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	done(b.T, b.grant(b.first, log, b.second, RoleAdministrator))
	b.publish(b.second, time.Hour, false, true)
	b.leave(b.second)
	same(b.T, "the list after a departure", b.places(b.first, log), map[string]Role{"first": RoleAdministrator})
	_, err := b.take(b.first, id(), b.second)
	refused(b.T, err, CodeUnknownDevice)

	back := b.join(b.org, "second", false)
	b.unreadable(back, log)
	same(b.T, "the list after a return", b.places(b.first, log), map[string]Role{"first": RoleAdministrator})
	// The former device would not open a session again; were it to, nothing
	// published under the former membership is handed out.
	old := b.second
	_, err = b.take(b.first, id(), old)
	refused(b.T, err, CodeNoKeyPackage)
	old.Membership = back.Membership
	stock, err := b.relay.Stock(ctx(b.T), old)
	same(b.T, "the stock after a return", must(b.T, stock, err), Stock{})
	done(b.T, b.grant(b.first, log, back, RoleMember))
	b.added(back, log, an(KindNote, 0))
	same(b.T, "the list with the new place", b.places(back, log), map[string]Role{"first": RoleAdministrator, "second": RoleMember})
}

// departing is a store during whose change of an access list an account
// leaves.
type departing struct {
	Store
	depart func()
}

func (d departing) SwapPlace(c context.Context, log string, before, after *Place, by *Holder) error {
	err := d.Store.SwapPlace(c, log, before, after, by)
	d.depart()
	return err
}

func testGrantAndDeparture(b *bench, s Store) {
	log := b.log(b.first, AudienceMembers)
	r := b.over(departing{s, func() { b.leave(b.second) }})
	err := r.Grant(ctx(b.T), b.first, log, "second", func() (Role, error) { return RoleMember, nil })
	refused(b.T, err, CodeNotAllowed)
	places, err := s.Places(ctx(b.T), log)
	same(b.T, "the rows of the list", len(must(b.T, places, err)), 1)
	b.unreadable(b.join(b.org, "second", false), log)
}

// moment is what the relay asks for, one step after the other. act happens
// right before one of them.
type moment struct {
	Store
	People
	left  int
	act   func()
	steps []string
}

func (m *moment) before(step string) {
	m.steps = append(m.steps, step)
	if m.left--; m.left == 0 {
		m.act()
	}
}

func (m *moment) LogMadeBy(c context.Context, org, request string) (Log, error) {
	m.before("LogMadeBy")
	return m.Store.LogMadeBy(c, org, request)
}

func (m *moment) Logs(c context.Context, org, account string, ids []string) (map[string]Log, error) {
	m.before("Logs")
	return m.Store.Logs(c, org, account, ids)
}

func (m *moment) ListLogs(c context.Context, org, account string) ([]Log, error) {
	m.before("ListLogs")
	return m.Store.ListLogs(c, org, account)
}

func (m *moment) Places(c context.Context, log string) ([]Place, error) {
	m.before("Places")
	return m.Store.Places(c, log)
}

func (m *moment) SwapPlace(c context.Context, log string, before, after *Place, by *Holder) error {
	m.before("SwapPlace")
	return m.Store.SwapPlace(c, log, before, after, by)
}

func (m *moment) Heads(c context.Context, logs []string) (map[string]Head, error) {
	m.before("Heads")
	return m.Store.Heads(c, logs)
}

func (m *moment) Tail(c context.Context, log, request string) (Head, *Entry, error) {
	m.before("Tail")
	return m.Store.Tail(c, log, request)
}

func (m *moment) Insert(c context.Context, e Entry) error {
	m.before("Insert")
	return m.Store.Insert(c, e)
}

func (m *moment) Page(c context.Context, log string, after int64, count int, bytes int64) ([]Entry, Head, error) {
	m.before("Page")
	return m.Store.Page(c, log, after, count, bytes)
}

func (m *moment) Reserve(c context.Context, org, account string, bytes, limit int64) (bool, error) {
	m.before("Reserve")
	return m.Store.Reserve(c, org, account, bytes, limit)
}

func (m *moment) Member(c context.Context, org, account string) (Member, bool, error) {
	m.before("Member")
	return m.People.Member(c, org, account)
}

func (m *moment) Memberships(c context.Context, org string) (map[string]string, error) {
	m.before("Memberships")
	return m.People.Memberships(c, org)
}

// An account loses a log right before each step of each thing it asks: by the
// list, or by leaving. Someone posts and someone joins at once. What it is told
// holds nothing of that, and what it does comes to nothing.
func testLossUnderWay(b *bench, s Store) {
	if m, ok := s.(*MemoryStore); ok && m.journal != nil {
		b.Skip("the memory store runs it, and the journal changes nothing to it")
	}
	b.join(b.org, "fourth", false)
	member := func() (Role, error) { return RoleMember, nil }
	last := func(l LogView) bool { return l.Last > 1 }
	ways := []struct {
		name     string
		audience Audience
		creator  bool
		loses    func(c Caller, log string) error
	}{
		{"taken off its own log", AudienceMembers, true, func(c Caller, log string) error { return b.relay.Remove(ctx(b.T), b.admin, log, c.Account) }},
		{"shut out of its own log", AudienceOrganisation, true, func(c Caller, log string) error { return b.grant(b.admin, log, c, RoleShutOut) }},
		{"shut out", AudienceOrganisation, false, func(c Caller, log string) error { return b.grant(b.admin, log, c, RoleShutOut) }},
		{"gone, with a log of its own", AudienceMembers, true, nil},
		{"gone, with a public log of its own", AudienceOrganisation, true, nil},
		{"gone", AudienceOrganisation, false, nil},
	}
	for _, way := range ways {
		// Each answers whether something of after the loss shows, or was done.
		asks := map[string]func(r *Relay, c Caller, log, request string) (bool, error){
			"read": func(r *Relay, c Caller, log, _ string) (bool, error) {
				p, err := r.Read(ctx(b.T), c, log, "")
				return len(p.Entries) > 1 || p.Last > 1, err
			},
			"list": func(r *Relay, c Caller, log, _ string) (bool, error) {
				l, err := r.List(ctx(b.T), c, "")
				l.Logs = slices.DeleteFunc(l.Logs, func(v LogView) bool { return v.Log != log })
				if err == nil && len(l.Logs) == 0 {
					err = unknownLog()
				}
				return slices.ContainsFunc(l.Logs, last), err
			},
			"wait": func(r *Relay, c Caller, log, _ string) (bool, error) {
				ready, err := r.Wait(ctx(b.T), c, Wait{map[string]uint64{log: 1}}, make(chan struct{}))
				if err == nil && len(ready.Unavailable) > 0 {
					err = unknownLog()
				}
				return len(ready.Logs) > 0, err
			},
			"access": func(r *Relay, c Caller, log, _ string) (bool, error) {
				a, err := r.Access(ctx(b.T), c, log)
				return slices.ContainsFunc(a.Accounts, func(p AccessPlace) bool { return p.Account == "third" }), err
			},
			"append": func(r *Relay, c Caller, log, _ string) (bool, error) {
				a, err := r.Append(ctx(b.T), c, log, func() (Append, error) { return an(KindCheckpoint, 0), nil })
				return a.Number > 2, err
			},
			"grant": func(r *Relay, c Caller, log, _ string) (bool, error) {
				err := r.Grant(ctx(b.T), c, log, "fourth", member)
				return b.places(b.admin, log)["fourth"] != "", err
			},
		}
		if way.creator {
			asks["create again"] = func(r *Relay, c Caller, _, request string) (bool, error) {
				l, err := r.Create(ctx(b.T), c, CreateLog{request, way.audience})
				return last(l), err
			}
			asks["remove"] = func(r *Relay, c Caller, log, _ string) (bool, error) {
				err := r.Remove(ctx(b.T), c, log, "first")
				return b.places(b.admin, log)["first"] == "", err
			}
			asks["close"] = func(r *Relay, c Caller, log, _ string) (bool, error) {
				err := r.Close(ctx(b.T), c, log)
				l, lerr := b.relay.List(ctx(b.T), b.admin, "all=true")
				done(b.T, lerr)
				return slices.ContainsFunc(l.Logs, func(v LogView) bool { return v.Log == log && v.Closed }), err
			}
		}
		for ask, act := range asks {
			for step := 1; ; step++ {
				c, request := b.join(b.org, "loser-"+id()[:8], false), id()
				by := c
				if !way.creator {
					by = b.first
				}
				l, err := b.relay.Create(ctx(b.T), by, CreateLog{request, way.audience})
				log := must(b.T, l, err).Log
				if way.creator {
					done(b.T, b.grant(c, log, b.first, RoleMember))
				}
				b.added(b.first, log, an(KindCheckpoint, 0))
				lost := false
				m := &moment{Store: s, People: b.people, left: step, act: func() {
					lost = true
					if way.loses != nil {
						done(b.T, way.loses(c, log))
					} else {
						b.leave(c)
						done(b.T, s.RemoveMember(ctx(b.T), b.org, c.Account))
					}
					b.added(b.first, log, an(KindCheckpoint, 0))
					done(b.T, b.grant(b.admin, log, b.third, RoleMember))
				}}
				r := b.over(m)
				r.people, r.limits.Wait = m, time.Millisecond
				late, err := act(r, c, log, request)
				if !lost {
					if err != nil || late != slices.Contains([]string{"grant", "remove", "close"}, ask) {
						b.Fatalf("%s, nothing lost: late %v, %v", ask, late, err)
					}
					break
				}
				where := fmt.Sprintf("%s, %s before step %d of %v", ask, way.name, step, m.steps)
				done := slices.Contains(m.steps[:step-1], "SwapPlace")
				// The list of a public log does not say that someone left. Who
				// leaves at that moment adds someone who reads the log already.
				harmless := ask == "grant" && way.audience == AudienceOrganisation && way.loses == nil
				if late && !done && !harmless {
					b.Errorf("%s: it goes on", where)
				}
				if err != nil && !isRefusal(err, CodeUnknownLog) && !isRefusal(err, CodeNotAllowed) || err == nil && step == 1 {
					b.Errorf("%s: got %v, want %s", where, err, CodeUnknownLog)
				}
			}
		}
	}
}

func testRemovals(b *bench, s Store) {
	log := b.log(b.first, AudienceMembers)
	elsewhere := b.join("elsewhere-"+b.org, "second", false)
	far := b.log(elsewhere, AudienceMembers)
	done(b.T, b.grant(b.first, log, b.second, RoleMember))
	done(b.T, b.grant(b.first, log, b.third, RoleMember))
	phone := b.second
	phone.Device = id()
	b.devices[phone.Device] = phone
	for _, c := range []Caller{b.second, phone, b.third, elsewhere} {
		b.publish(c, time.Hour, false)
	}
	stock := func(c Caller) uint64 {
		n, err := b.relay.Stock(ctx(b.T), c)
		return must(b.T, n, err).Available
	}
	all := func() []uint64 { return []uint64{stock(b.second), stock(phone), stock(b.third), stock(elsewhere)} }
	done(b.T, s.RemovePackages(ctx(b.T), "second", phone.Device))
	same(b.T, "the stocks without a device", all(), []uint64{1, 0, 1, 1})
	b.publish(phone, time.Hour, false)
	done(b.T, s.RemoveMember(ctx(b.T), b.org, "second"))
	same(b.T, "the stocks after a departure", all(), []uint64{0, 0, 1, 1})
	places, err := s.Places(ctx(b.T), log)
	same(b.T, "the rows of the list", len(must(b.T, places, err)), 2)
	b.added(elsewhere, far, an(KindNote, 0))
	b.added(b.third, log, an(KindNote, 0))
	done(b.T, s.RemovePackages(ctx(b.T), "second", ""))
	same(b.T, "the stocks after a sign-out", all(), []uint64{0, 0, 1, 0})
	done(b.T, s.RemoveAccount(ctx(b.T), "second"))
	places, err = s.Places(ctx(b.T), far)
	same(b.T, "the rows of the list elsewhere", len(must(b.T, places, err)), 0)
}

// An erasure forgets the account in every organisation, what it was counted
// for in the directories included, and nobody else.
func testErased(b *bench, s Store) {
	hello, err := b.relay.Hello(ctx(b.T), b.first)
	directory := must(b.T, hello, err).Directory
	log := b.log(b.first, AudienceMembers)
	for _, c := range []Caller{b.second, b.third} {
		done(b.T, b.grant(b.first, log, c, RoleMember))
		b.publish(c, time.Hour, false)
		b.added(c, directory, an(KindStatement, 0))
	}
	counted := b.volume("third")
	if counted == 0 || b.volume("second") != counted {
		b.Fatalf("the two accounts are counted for %d and %d", b.volume("second"), counted)
	}
	done(b.T, s.RemoveAccount(ctx(b.T), "second"))
	same(b.T, "the list", b.places(b.first, log), map[string]Role{"first": RoleAdministrator, "third": RoleMember})
	same(b.T, "the volumes", []int64{b.volume("second"), b.volume("third")}, []int64{0, counted})
	for i, c := range []Caller{b.second, b.third} {
		stock, err := b.relay.Stock(ctx(b.T), c)
		same(b.T, "the stock of "+c.Account, must(b.T, stock, err).Available, uint64(i))
	}
	same(b.T, "the lines of the directory", len(b.whole(b.first, directory)), 2)
}

func testDirectory(b *bench, other Store) {
	ids := make([]string, 8)
	var all sync.WaitGroup
	for i := range ids {
		all.Go(func() {
			r := b.relay
			if i%2 == 1 {
				r = b.over(other)
			}
			h, err := r.Hello(ctx(b.T), b.first)
			if err != nil {
				b.Errorf("hello: %v", err)
			}
			ids[i] = h.Directory
		})
	}
	all.Wait()
	for _, d := range ids {
		same(b.T, "the directory", d, ids[0])
	}
	directory := ids[0]
	b.added(b.first, directory, an(KindStatement, 0))
	b.added(b.second, directory, an(KindNote, maxNumber))
	same(b.T, "the lines", len(b.whole(b.third, directory)), 2)
	for _, by := range []Caller{b.first, b.admin} {
		refused(b.T, b.relay.Close(ctx(b.T), by, directory), CodeNotAllowed)
		refused(b.T, b.grant(by, directory, b.second, RoleMember), CodeNotAllowed)
		refused(b.T, b.relay.Remove(ctx(b.T), by, directory, "second"), CodeNotAllowed)
		_, err := b.relay.Access(ctx(b.T), by, directory)
		refused(b.T, err, CodeNotAllowed)
	}
	b.later(1000 * 24 * time.Hour)
	b.sweep()
	for _, e := range b.whole(b.third, directory) {
		if e.Emptied {
			b.Fatalf("the line %d of the directory was emptied", e.Number)
		}
	}
	elsewhere, err := b.relay.Hello(ctx(b.T), b.join("elsewhere-"+b.org, "first", false))
	if must(b.T, elsewhere, err).Directory == directory {
		b.Fatal("two organisations share a directory")
	}
}

func testDirectoryCeiling(b *bench, _ Store) {
	h, err := b.relay.Hello(ctx(b.T), b.first)
	directory := must(b.T, h, err).Directory
	b.relay.limits.DirectoryBytes = 3 * (rowBytes + 100)
	line := func() Append {
		a := an(KindStatement, 0)
		a.Payload = make([]byte, 100)
		return a
	}
	first := line()
	b.added(b.first, directory, first)
	b.added(b.first, directory, line())
	b.added(b.first, directory, line())
	_, err = b.add(b.first, directory, line())
	same(b.T, "the setting", refused(b.T, err, CodeVolumeExceeded).Setting, SettingDirectoryBytes)
	same(b.T, "a retry", b.added(b.first, directory, first).Number, 1)
	// Of the account, whatever its device, and for the whole life of the log.
	phone := b.first
	phone.Device = id()
	counted := b.volume("first")
	b.added(b.second, directory, line())
	b.later(1000 * 24 * time.Hour)
	b.sweep()
	same(b.T, "what the account is counted for after a pass", b.volume("first"), counted)
	_, err = b.add(phone, directory, line())
	refused(b.T, err, CodeVolumeExceeded)
	for range 5 {
		b.added(b.admin, directory, line())
	}
	// It is the directory's: a channel has none.
	b.added(b.first, b.log(b.first, AudienceMembers), line())
	same(b.T, "what a refusal leaves counted", b.volume(""), 9*(rowBytes+100)+rowBytes+rowBytes+100)
}

func testEmptied(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	old := an(KindNote, 0)
	got := b.added(b.first, log, old)
	b.added(b.first, log, an(KindChange, 1))
	b.later(45 * 24 * time.Hour)
	b.added(b.first, log, an(KindNote, 2))
	same(b.T, "entries emptied too soon", b.sweep(), int64(0))
	first := b.page(b.first, log, 0)
	b.later(time.Second)
	// The pass runs between two pages of a late reader.
	if n := b.sweep(); n < 2 {
		b.Fatalf("%d entries emptied, want 2 at least", n)
	}
	same(b.T, "a page read before", len(first.Entries), 3)
	read := b.whole(b.first, log)
	same(b.T, "the first two", read[:2], []EntryView{{Number: 1, Emptied: true}, {Number: 2, Emptied: true}})
	same(b.T, "the third", read[2].Kind, KindNote)
	again := b.added(b.first, log, old)
	same(b.T, "a late retry", []any{again.Number, again.Time == nil}, []any{got.Number, true})
	old.Payload = []byte("other")
	_, err := b.add(b.first, log, old)
	refused(b.T, err, CodeRequestReused)
	b.later(100 * 24 * time.Hour)
	b.sweep()
	same(b.T, "the number after every entry was emptied", b.added(b.first, log, an(KindNote, 3)).Number, 4)
}

func testVolume(b *bench, _ Store) {
	log := b.log(b.first, AudienceMembers)
	stranger := b.join("elsewhere-"+b.org, "stranger", false)
	b.added(stranger, b.log(stranger, AudienceMembers), an(KindNote, 0))
	sized := func(n int) Append {
		a := an(KindCheckpoint, 0)
		a.Payload = make([]byte, n)
		return a
	}
	kept := sized(1000)
	b.added(b.first, log, kept)
	packages := b.publish(b.first, time.Hour, false, true)
	_, err := b.take(b.second, id(), b.first)
	done(b.T, err)
	want := int64(rowBytes + rowBytes + 1000 + 2*(rowBytes+40) + rowBytes)
	same(b.T, "the volume", b.volume(""), want)
	b.sweep()
	same(b.T, "the volume counted again", b.volume(""), want)

	b.relay.limits.OrganisationBytes = want + rowBytes + 99
	_, err = b.add(b.first, log, sized(100))
	same(b.T, "the setting", refused(b.T, err, CodeVolumeExceeded).Setting, SettingOrganisationBytes)
	b.added(b.first, log, sized(99))
	_, err = b.relay.Create(ctx(b.T), b.first, CreateLog{id(), AudienceMembers})
	refused(b.T, err, CodeVolumeExceeded)
	_, err = b.relay.Publish(ctx(b.T), b.first, Publish{[]NewPackage{{[]byte("x"), uint64(b.relay.clock() + 60), false}}})
	refused(b.T, err, CodeVolumeExceeded)
	// A retry adds nothing, so it is answered.
	b.added(b.first, log, kept)
	_, err = b.relay.Publish(ctx(b.T), b.first, Publish{[]NewPackage{{packages[0], uint64(b.relay.clock() + 60), false}}})
	done(b.T, err)
	// A count that a crash left wrong is right again after a pass, and what is
	// emptied gives its bytes back, not its row.
	fits, err := b.relay.store.Reserve(ctx(b.T), b.org, "", 5000, 1<<40)
	same(b.T, "a count that nothing backs", must(b.T, fits, err), true)
	b.later(46 * 24 * time.Hour)
	b.sweep()
	same(b.T, "the volume of what stays", b.volume(""), 3*rowBytes)
}

// echo is a store that says something else than what its writes did: that
// another server made the same write first, or that the answer was lost.
type echo struct {
	Store
	says error
}

func (s echo) say(err error) error {
	if err == nil {
		err = s.says
	}
	return err
}

func (s echo) CreateLog(c context.Context, l Log) error { return s.say(s.Store.CreateLog(c, l)) }

func (s echo) Insert(c context.Context, e Entry) error { return s.say(s.Store.Insert(c, e)) }

func (s echo) AddPackage(c context.Context, p Package, now int64) error {
	return s.say(s.Store.AddPackage(c, p, now))
}

func (s echo) RecordHandout(c context.Context, h Handout) error {
	return s.say(s.Store.RecordHandout(c, h))
}

// What a write weighs is given back when another server made it, and stays
// counted when nobody knows how it ended.
func testCounted(b *bench, s Store) {
	log := b.log(b.first, AudienceMembers)
	b.publish(b.second, time.Hour, false, false)
	want := b.volume("")
	for says, stays := range map[error]int64{ErrTaken: 0, errCrash: 1} {
		r := b.over(echo{s, says})
		for _, write := range []struct {
			what  string
			bytes int64
			act   func() error
		}{
			{"a log", 0, func() error { _, err := r.Create(ctx(b.T), b.first, CreateLog{id(), AudienceMembers}); return err }},
			{"an entry", 43, func() error {
				_, err := r.Append(ctx(b.T), b.first, log, func() (Append, error) { return an(KindNote, 0), nil })
				return err
			}},
			{"a package", 40, func() error {
				_, err := r.Publish(ctx(b.T), b.first, Publish{[]NewPackage{{[]byte("package " + id()), uint64(r.clock() + 60), false}}})
				return err
			}},
			{"a handout", 0, func() error { _, err := r.Take(ctx(b.T), b.first, Take{id(), b.second.Device}); return err }},
		} {
			if err := write.act(); stays == 0 && err != nil || stays == 1 && !errors.Is(err, errCrash) {
				b.Fatalf("%s when the store says %v: %v", write.what, says, err)
			}
			want += stays * (rowBytes + write.bytes)
			b.weighs(fmt.Sprintf("%s when the store says %v", write.what, says), want)
		}
	}
}

func testWait(b *bench, other Store) {
	log, quiet := b.log(b.first, AudienceMembers), b.log(b.first, AudienceMembers)
	b.added(b.first, log, an(KindCheckpoint, 0))
	never := make(chan struct{})
	gone := id()
	ready, err := b.relay.Wait(ctx(b.T), b.first, Wait{map[string]uint64{log: 0, quiet: 0, gone: 3}}, never)
	same(b.T, "a wait that is behind", must(b.T, ready, err), Ready{map[string]uint64{log: 1}, []string{gone}})
	ready, err = b.relay.Wait(ctx(b.T), b.first, Wait{map[string]uint64{log: 2}}, never)
	same(b.T, "a wait that is ahead", must(b.T, ready, err).Logs, map[string]uint64{log: 1})

	// during runs act while a wait of c is in progress.
	during := func(c Caller, after uint64, stop <-chan struct{}, act func()) (Ready, error) {
		b.Helper()
		timer := time.AfterFunc(100*time.Millisecond, act)
		defer timer.Stop()
		return b.relay.Wait(ctx(b.T), c, Wait{map[string]uint64{log: after}}, stop)
	}
	second := b.over(other)
	ready, err = during(b.first, 1, never, func() {
		_, err := second.Append(ctx(b.T), b.first, log, func() (Append, error) { return an(KindNote, 0), nil })
		if err != nil {
			b.Errorf("the append of another server: %v", err)
		}
	})
	same(b.T, "an entry during the wait", must(b.T, ready, err).Logs, map[string]uint64{log: 2})
	done(b.T, b.grant(b.first, log, b.second, RoleMember))
	ready, err = during(b.second, 2, never, func() {
		if err := b.relay.Remove(ctx(b.T), b.first, log, "second"); err != nil {
			b.Errorf("the removal: %v", err)
		}
	})
	same(b.T, "a removal during the wait", must(b.T, ready, err).Unavailable, []string{log})
	open := b.log(b.first, AudienceOrganisation)
	timer := time.AfterFunc(100*time.Millisecond, func() { b.leave(b.third) })
	defer timer.Stop()
	ready, err = b.relay.Wait(ctx(b.T), b.third, Wait{map[string]uint64{open: 0}}, never)
	same(b.T, "a departure during the wait", must(b.T, ready, err).Unavailable, []string{open})

	empty := Ready{map[string]uint64{}, []string{}}
	stop := make(chan struct{})
	b.relay.limits.Wait = time.Hour
	ready, err = during(b.first, 2, stop, func() { close(stop) })
	same(b.T, "a wait when the server stops", must(b.T, ready, err), empty)
	_, err = b.relay.Wait(ctx(b.T), b.first, Wait{map[string]uint64{log: 0}}, stop)
	refused(b.T, err, CodeDraining)
	b.relay.limits.Wait = 50 * time.Millisecond
	ready, err = b.relay.Wait(ctx(b.T), b.first, Wait{map[string]uint64{log: 2, quiet: 0}}, never)
	same(b.T, "a quiet wait", must(b.T, ready, err), empty)

	b.relay.limits.Wait = time.Minute
	left, end := context.WithCancel(b.Context())
	defer end()
	var waits sync.WaitGroup
	for range testLimits.WaitsPerDevice {
		waits.Go(func() {
			if _, err := b.relay.Wait(left, b.first, Wait{map[string]uint64{log: 2}}, never); !errors.Is(err, context.Canceled) {
				b.Errorf("a wait its client left: %v", err)
			}
		})
	}
	waiting := func() int64 {
		b.relay.mu.Lock()
		defer b.relay.mu.Unlock()
		return b.relay.waiting[b.first.Device]
	}
	for waiting() < testLimits.WaitsPerDevice {
		time.Sleep(time.Millisecond)
	}
	_, err = b.relay.Wait(ctx(b.T), b.first, Wait{map[string]uint64{log: 0}}, never)
	same(b.T, "the ceiling of the waits", refused(b.T, err, CodeRateExceeded).Setting, SettingWaitsPerDevice)
	_, err = b.relay.Wait(ctx(b.T), b.second, Wait{map[string]uint64{log: 0}}, never)
	done(b.T, err)
	end()
	waits.Wait()
	ready, err = b.relay.Wait(ctx(b.T), b.first, Wait{map[string]uint64{log: 0}}, never)
	same(b.T, "a wait once the others ended", must(b.T, ready, err).Logs, map[string]uint64{log: 2})
	same(b.T, "the waits still counted", len(b.relay.waiting), 0)
}

func testPackages(b *bench, _ Store) {
	packages := b.publish(b.second, time.Hour, false, false, true)
	stock := func(available uint64) {
		b.Helper()
		s, err := b.relay.Stock(ctx(b.T), b.second)
		same(b.T, "the stock", must(b.T, s, err), Stock{available, true})
	}
	stock(2)
	request := id()
	one, err := b.take(b.first, request, b.second)
	same(b.T, "the first package", must(b.T, one, err), Taken{"second", packages[0], false})
	again, err := b.take(b.first, request, b.second)
	same(b.T, "the same request", must(b.T, again, err), one)
	_, err = b.take(b.first, request, b.third)
	refused(b.T, err, CodeRequestReused)
	stock(1)
	// Published again, the package handed out does not come back.
	n := Publish{}
	for i, p := range packages {
		n.Packages = append(n.Packages, NewPackage{p, uint64(b.relay.clock() + 3600), i == 2})
	}
	_, err = b.relay.Publish(ctx(b.T), b.second, n)
	done(b.T, err)
	stock(1)
	two, err := b.take(b.third, request, b.second)
	same(b.T, "the same identifier from another device", must(b.T, two, err).Package, packages[1])
	stranger := b.join("elsewhere-"+b.org, "stranger", false)
	_, err = b.take(stranger, id(), b.second)
	refused(b.T, err, CodeUnknownDevice)
	_, err = b.take(b.first, request, stranger)
	refused(b.T, err, CodeRequestReused)
	_, err = b.take(b.second, id(), b.first)
	refused(b.T, err, CodeNoKeyPackage)
	// A server died between marking a package for a request and noting it. The
	// request comes back for another device, and gets a package of that one.
	b.publish(b.third, time.Hour, false)
	spent := id()
	_, err = b.over(&mortal{Store: b.relay.store, left: 3}).Take(ctx(b.T), b.second, Take{spent, b.third.Device})
	same(b.T, "the death before the handout", errors.Is(err, errCrash), true)
	other, err := b.take(b.second, spent, b.second)
	same(b.T, "the request for another device", must(b.T, other, err).Account, "second")
	// A request that got nothing is not remembered.
	free := id()
	_, err = b.take(b.second, free, b.first)
	refused(b.T, err, CodeNoKeyPackage)
	_, err = b.take(b.second, free, b.second)
	done(b.T, err)
}

// Two servers hand out one stock: no package twice, and one answer per
// request.
func testPackagesAtOnce(b *bench, other Store) {
	const stock, requests = 12, 20
	kinds := make([]bool, stock+1)
	kinds[stock] = true
	packages := b.publish(b.second, time.Hour, kinds...)
	relays := []*Relay{b.relay, b.over(other)}
	got := make([][2]Taken, requests)
	var all sync.WaitGroup
	for i := range requests {
		request := id()
		for try := range 2 {
			all.Go(func() {
				t, err := relays[(i+try)%2].Take(ctx(b.T), b.first, Take{request, b.second.Device})
				if err != nil {
					b.Errorf("a take: %v", err)
				}
				got[i][try] = t
			})
		}
	}
	all.Wait()
	if b.Failed() {
		return
	}
	given := map[string]int{}
	for _, two := range got {
		same(b.T, "the two answers", two[0], two[1])
		if !two[0].LastResort {
			given[string(two[0].Package)]++
		} else {
			same(b.T, "the last resort", two[0].Package, packages[stock])
		}
	}
	for _, n := range given {
		same(b.T, "how many requests got one package", n, 1)
	}
	if len(given) > stock || len(given) == 0 {
		b.Fatalf("%d packages handed out of %d", len(given), stock)
	}

	// One request marks one package, however many servers mark for it at once.
	stores := []Store{b.relay.store, other}
	for round := range 10 {
		b.publish(b.third, time.Hour, make([]bool, 8)...)
		for i := range 8 {
			all.Go(func() {
				_, err := stores[i%2].TakePackage(ctx(b.T), b.third.Device, b.third.Membership, fmt.Sprint(b.org, round), b.relay.clock())
				if err != nil && !errors.Is(err, ErrTaken) {
					b.Errorf("a mark among others: %v", err)
				}
			})
		}
		all.Wait()
		left, err := b.relay.Stock(ctx(b.T), b.third)
		same(b.T, "the stock after one request", must(b.T, left, err).Available, uint64(7*(round+1)))
	}
}

func testLastResort(b *bench, other Store) {
	first := b.publish(b.second, 2*time.Hour, true)[0]
	late := id()
	got, err := b.take(b.first, late, b.second)
	same(b.T, "the last resort", must(b.T, got, err), Taken{"second", first, true})
	next := b.publish(b.second, time.Hour, true)[0]
	got, err = b.take(b.first, id(), b.second)
	same(b.T, "the one that replaced it", must(b.T, got, err).Package, next)
	got, err = b.take(b.first, late, b.second)
	same(b.T, "a request that got the one before", must(b.T, got, err).Package, first)
	b.publish(b.third, time.Hour, true)
	got, err = b.take(b.first, id(), b.second)
	same(b.T, "the last resort once another device has one", must(b.T, got, err).Package, next)
	// The replaced one does not come back when the other expires, or is
	// forgotten.
	b.later(90 * time.Minute)
	for range 2 {
		_, err = b.take(b.first, id(), b.second)
		refused(b.T, err, CodeNoKeyPackage)
		b.sweep()
	}

	// Published at once by two servers, one of them is left.
	var wg sync.WaitGroup
	for i := range 8 {
		relay := []*Relay{b.relay, b.over(other)}[i%2]
		wg.Go(func() {
			n := Publish{[]NewPackage{{[]byte("last " + id()), uint64(relay.clock() + 3600), true}}}
			if s, err := relay.Publish(ctx(b.T), b.second, n); err != nil || !s.LastResort {
				b.Errorf("a last resort published among others: %+v, %v", s, err)
			}
		})
	}
	wg.Wait()
	got, err = b.take(b.first, id(), b.second)
	again, err2 := b.take(b.first, id(), b.second)
	same(b.T, "the last resort twice", must(b.T, again, err2), must(b.T, got, err))
}

func testPackagesExpire(b *bench, _ Store) {
	short := b.publish(b.second, time.Minute, false)[0]
	request := id()
	_, err := b.take(b.first, request, b.second)
	done(b.T, err)
	b.publish(b.second, time.Minute, false, true)
	b.later(2 * time.Minute)
	s, err := b.relay.Stock(ctx(b.T), b.second)
	same(b.T, "a stock that expired", must(b.T, s, err), Stock{})
	_, err = b.take(b.first, id(), b.second)
	refused(b.T, err, CodeNoKeyPackage)
	// The bytes and the request are both forgotten.
	n := Publish{[]NewPackage{{short, uint64(b.relay.clock() + 60), false}}}
	s, err = b.relay.Publish(ctx(b.T), b.second, n)
	same(b.T, "the bytes that expired, published again", must(b.T, s, err).Available, 1)
	got, err := b.take(b.first, request, b.second)
	same(b.T, "the same request later", must(b.T, got, err).Package, short)
	last := b.publish(b.second, time.Hour, true)[0]
	before := b.volume("")
	n = Publish{}
	for _, lastResort := range []bool{false, true} {
		n.Packages = append(n.Packages, NewPackage{[]byte("past " + id()), uint64(b.relay.clock()), lastResort})
	}
	s, err = b.relay.Publish(ctx(b.T), b.second, n)
	same(b.T, "packages published too late", must(b.T, s, err), Stock{LastResort: true})
	same(b.T, "their volume", b.volume(""), before)
	got, err = b.take(b.first, id(), b.second)
	same(b.T, "the last resort they did not replace", must(b.T, got, err).Package, last)
	b.sweep()
	got, err = b.take(b.first, request, b.second)
	same(b.T, "the request after a pass", must(b.T, got, err).Package, short)
}

// The packages of one request have together the ceiling of an entry.
// A take that the ceiling refuses costs its device nothing.
func testTakeOverTheCeiling(b *bench, _ Store) {
	b.publish(b.second, time.Hour, false, true)
	b.relay.limits.OrganisationBytes = b.volume("") + rowBytes - 1
	for range 2 {
		_, err := b.take(b.first, id(), b.second)
		same(b.T, "the ceiling", refused(b.T, err, CodeVolumeExceeded).Setting, SettingOrganisationBytes)
	}
	left, err := b.relay.Stock(ctx(b.T), b.second)
	same(b.T, "the stock after the refusals", must(b.T, left, err), Stock{1, true})
	b.relay.limits.OrganisationBytes++
	got, err := b.take(b.first, id(), b.second)
	same(b.T, "a take that fits is the last resort", must(b.T, got, err).LastResort, false)
}

func testPackagesTooLarge(b *bench, _ Store) {
	of := func(size int64) NewPackage {
		p := make([]byte, size)
		_, _ = rand.Read(p)
		return NewPackage{p, uint64(b.relay.clock() + 60), false}
	}
	half := testLimits.EntryBytes / 2
	s, err := b.relay.Publish(ctx(b.T), b.second, Publish{[]NewPackage{of(half), of(testLimits.EntryBytes - half)}})
	same(b.T, "the largest request", must(b.T, s, err), Stock{Available: 2})
	_, err = b.relay.Publish(ctx(b.T), b.second, Publish{[]NewPackage{of(half), of(testLimits.EntryBytes - half + 1)}})
	same(b.T, "the setting", refused(b.T, err, CodeEntryTooLarge).Setting, SettingEntryBytes)
	s, err = b.relay.Stock(ctx(b.T), b.second)
	same(b.T, "the stock after the refusal", must(b.T, s, err), Stock{Available: 2})
}

// A server died after marking a package, and the request comes back once the
// package has expired: it gets a live one.
func testMarkExpires(b *bench, s Store) {
	b.publish(b.second, time.Minute, false)
	take := func() *Package {
		p, err := s.TakePackage(ctx(b.T), b.second.Device, b.second.Membership, "mark-"+b.org, b.relay.clock())
		return must(b.T, p, err)
	}
	marked := take()
	same(b.T, "the mark found again", take().ID, marked.ID)
	b.later(2 * time.Minute)
	live := b.publish(b.second, time.Minute, false)[0]
	same(b.T, "the package of the same mark later", take().Bytes, live)
	same(b.T, "the new mark found again", take().Bytes, live)
}

var errCrash = errors.New("the server died")

// mortal is the store of a server that dies at its nth write: before it
// reaches the disk, or after, when only the answer is lost.
type mortal struct {
	Store
	left  int
	after bool
	dead  bool
	at    string
}

func (m *mortal) write(name string, act func() error) error {
	if m.dead {
		return errCrash
	}
	m.left--
	if m.left > 0 {
		return act()
	}
	m.dead, m.at = true, name
	if m.after {
		if err := act(); err != nil {
			m.at += " (which had failed)"
		}
	}
	return errCrash
}

func written[T any](m *mortal, name string, act func() (T, error)) (T, error) {
	var out T
	err := m.write(name, func() (err error) { out, err = act(); return err })
	return out, err
}

func (m *mortal) CreateLog(c context.Context, l Log) error {
	return m.write("CreateLog", func() error { return m.Store.CreateLog(c, l) })
}

func (m *mortal) Directory(c context.Context, l Log) (Log, error) {
	return written(m, "Directory", func() (Log, error) { return m.Store.Directory(c, l) })
}

func (m *mortal) SwapPlace(c context.Context, log string, before, after *Place, by *Holder) error {
	return m.write("SwapPlace", func() error { return m.Store.SwapPlace(c, log, before, after, by) })
}

func (m *mortal) Insert(c context.Context, e Entry) error {
	return m.write("Insert", func() error { return m.Store.Insert(c, e) })
}

func (m *mortal) AddPackage(c context.Context, p Package, now int64) error {
	return m.write("AddPackage", func() error { return m.Store.AddPackage(c, p, now) })
}

func (m *mortal) TakePackage(c context.Context, device, membership, mark string, now int64) (*Package, error) {
	return written(m, "TakePackage", func() (*Package, error) { return m.Store.TakePackage(c, device, membership, mark, now) })
}

func (m *mortal) RecordHandout(c context.Context, h Handout) error {
	return m.write("RecordHandout", func() error { return m.Store.RecordHandout(c, h) })
}

func (m *mortal) Reserve(c context.Context, org, account string, bytes, limit int64) (bool, error) {
	return written(m, "Reserve", func() (bool, error) { return m.Store.Reserve(c, org, account, bytes, limit) })
}

func (m *mortal) Sweep(c context.Context, cutoff, now int64) (int64, error) {
	return written(m, "Sweep", func() (int64, error) { return m.Store.Sweep(c, cutoff, now) })
}

// The server dies at each of its writes, before it and after it. Its clients
// ask the next one everything again, and find what a server that never died
// would have left.
func testCrashes(b *bench, s Store) {
	died := map[string]int{}
	for _, after := range []bool{false, true} {
		for n := 1; ; n++ {
			b := newBench(b.T, s)
			m := &mortal{Store: s, left: n, after: after}
			what := conversation(b)
			answers, err := what(b.over(m))
			if err == nil {
				if n < 15 {
					b.Fatalf("the conversation has %d writes only", n-1)
				}
				break
			}
			if !errors.Is(err, errCrash) {
				b.Fatalf("write %d: %v", n, err)
			}
			died[m.at]++
			again, err := what(b.over(s))
			if err != nil {
				b.Fatalf("after a death at write %d, %s: %v", n, m.at, err)
			}
			for step, answer := range answers {
				same(b.T, fmt.Sprintf("the answer of %q given before a death at write %d, %s", step, n, m.at), again[step], answer)
			}
			b.intact(fmt.Sprintf("a death at write %d, %s", n, m.at), again)
		}
	}
	names := slices.Sorted(maps.Keys(died))
	same(b.T, "the writes a server died at", names, []string{
		"AddPackage", "CreateLog", "Directory", "Insert", "RecordHandout", "Reserve", "SwapPlace", "Sweep", "TakePackage",
	})
}

// conversation is a fixed list of requests, that a client sends again whole
// when an answer is missing. It answers what each step got.
func conversation(b *bench) func(*Relay) (map[string]any, error) {
	create := CreateLog{Request: id(), Audience: AudienceMembers}
	change, note, line := an(KindChange, 0), an(KindNote, 1), an(KindStatement, 0)
	takes := []string{id(), id(), id()}
	var n Publish
	for i := range 3 {
		n.Packages = append(n.Packages, NewPackage{[]byte("package " + id()), uint64(b.relay.clock() + 3600), i == 2})
	}
	return func(r *Relay) (map[string]any, error) {
		c, out := ctx(b.T), map[string]any{}
		var err error
		step := func(name string, act func() (any, error)) any {
			if err != nil {
				return nil
			}
			var got any
			if got, err = act(); err == nil {
				out[name] = got
			}
			return got
		}
		hello, _ := step("hello", func() (any, error) { return r.Hello(c, b.first) }).(Hello)
		log := ""
		step("create", func() (any, error) {
			l, err := r.Create(c, b.first, create)
			log = l.Log
			return log, err
		})
		append := func(name, log string, a Append) {
			step(name, func() (any, error) {
				got, err := r.Append(c, b.first, log, func() (Append, error) { return a, nil })
				return got.Number, err
			})
		}
		append("line", hello.Directory, line)
		append("change", log, change)
		append("note", log, note)
		step("grant", func() (any, error) {
			return nil, r.Grant(c, b.first, log, "second", func() (Role, error) { return RoleMember, nil })
		})
		step("publish", func() (any, error) { _, err := r.Publish(c, b.second, n); return nil, err })
		for i, request := range takes {
			step(fmt.Sprint("take ", i), func() (any, error) { return r.Take(c, b.first, Take{request, b.second.Device}) })
		}
		step("close", func() (any, error) { return nil, r.Close(c, b.first, log) })
		step("sweep", func() (any, error) { _, err := r.Sweep(c); return nil, err })
		return out, err
	}
}

// intact checks what a conversation leaves behind.
func (b *bench) intact(when string, answers map[string]any) {
	b.Helper()
	logs, err := b.relay.List(ctx(b.T), b.first, "")
	log := answers["create"].(string)
	same(b.T, "the logs after "+when, must(b.T, logs, err).Logs, []LogView{{log, AudienceMembers, 2, true}})
	read := b.whole(b.second, log)
	same(b.T, "the entries after "+when, []Kind{read[0].Kind, read[1].Kind}, []Kind{KindChange, KindNote})
	same(b.T, "the directory after "+when, len(b.whole(b.first, answers["hello"].(Hello).Directory)), 1)
	given := map[string]int{}
	for i := range 3 {
		if t := answers[fmt.Sprint("take ", i)].(Taken); !t.LastResort {
			given[string(t.Package)]++
		}
	}
	for _, n := range given {
		same(b.T, "how many requests got one package after "+when, n, 1)
	}
	weight := func(a any) int64 { return rowBytes + int64(len(a.(EntryView).Payload)) }
	want := int64(rowBytes) + weight(read[0]) + weight(read[1]) + weight(b.whole(b.first, answers["hello"].(Hello).Directory)[0])
	want += rowBytes // the row that closes the log
	want += 3 * (rowBytes + 40)
	want += 3 * rowBytes // the handouts
	b.weighs(when, want)
}
