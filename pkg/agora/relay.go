package agora

import (
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	mathrand "math/rand/v2"
	"slices"
	"sync"
	"time"
)

// Limits are the settings a refusal can name, and what a client is told.
type Limits struct {
	EntryBytes        int64
	Wait              time.Duration
	RetentionDays     int64
	RequestsPerMinute int64
	TakesPerMinute    int64
	// WaitsPerDevice bounds the waits one device has open on one server: each
	// of them reads the store every second.
	WaitsPerDevice    int64
	OrganisationBytes int64
	// DirectoryBytes is what one account may add to the directory over the
	// whole life of the log.
	DirectoryBytes int64
}

// The settings a refusal names.
const (
	SettingEntryBytes        = "entry_bytes"
	SettingRequestsPerMinute = "requests_per_minute"
	SettingTakesPerMinute    = "takes_per_minute"
	SettingWaitsPerDevice    = "waits_per_device"
	SettingOrganisationBytes = "organisation_bytes"
	SettingDirectoryBytes    = "directory_bytes"
)

// MaxEntryBytes bounds the entry_bytes setting: an entry fits in a page, and
// in a document of the store.
const MaxEntryBytes = maxPageBytes

// Caller is who a request speaks for, as its token and its membership say now.
type Caller struct {
	Org     string
	Account string
	Device  string
	// Membership identifies the account's membership of the organisation.
	Membership string
	// Administrator is of the organisation.
	Administrator bool
}

// Member is an account's membership of an organisation.
type Member struct {
	ID            string
	Administrator bool
}

// People answers who is in an organisation now.
type People interface {
	// Member answers an account's membership, and false when it has none.
	Member(ctx context.Context, org, account string) (Member, bool, error)
	// Memberships answers the membership identifier of every account of org.
	Memberships(ctx context.Context, org string) (map[string]string, error)
	// DeviceOwner answers the account of a device of org, and false when
	// there is no such device or it is revoked.
	DeviceOwner(ctx context.Context, org, device string) (string, bool, error)
}

// Relay applies the rules of agora.relay/0 over a Store. It judges nothing
// but the staleness of a note: clients decide the rest from the log alone.
type Relay struct {
	store  Store
	people People
	limits Limits
	now    func() time.Time
	// poll is how often a wait reads the store.
	poll time.Duration

	mu      sync.Mutex
	waiting map[string]int64 // the waits open here, by device
}

func NewRelay(store Store, people People, limits Limits) *Relay {
	return &Relay{store: store, people: people, limits: limits, now: time.Now, poll: time.Second, waiting: map[string]int64{}}
}

// writeTimeout bounds a write with its retries. A store that has lost its
// majority never answers one.
const writeTimeout = 20 * time.Second

// Refusals that must not differ from one reason to another.
func unknownLog() error { return refuse(CodeUnknownLog, "there is no such log for this account") }

func notAllowed(text string) error { return refuse(CodeNotAllowed, text) }

func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("agora: draw an identifier: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// digest hashes a list of fields, each after its length.
func digest(fields ...[]byte) string {
	h := sha512.New384()
	for _, f := range fields {
		_ = binary.Write(h, binary.BigEndian, uint64(len(f)))
		h.Write(f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func requestDigest(device, request string) string {
	return digest([]byte("agora request"), []byte(device), []byte(request))
}

func contentDigest(a Append) string {
	return digest([]byte("agora content"), []byte(a.Kind), binary.BigEndian.AppendUint64(nil, a.Cites.Number),
		[]byte(a.Cites.Digest), a.Payload)
}

func (r *Relay) clock() int64 { return r.now().Unix() }

// turns calls step until it is done, for as long as another write comes first.
func turns(ctx context.Context, step func() error) error {
	pause := 2 * time.Millisecond
	for {
		err := step()
		if !errors.Is(err, ErrTaken) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("agora: other writes kept coming first: %w", ctx.Err())
		case <-time.After(mathrand.N(pause)):
		}
		pause = min(2*pause, 200*time.Millisecond)
	}
}

// place answers the place that counts for c, nil for none.
func (l Log) place(c Caller) *Place {
	for i, p := range l.Places {
		if p.Account == c.Account && p.Membership == c.Membership {
			return &l.Places[i]
		}
	}
	return nil
}

// held is the place of the one account that l was read for, dead or not.
func (l Log) held() *Place {
	if len(l.Places) == 0 {
		return nil
	}
	return &l.Places[0]
}

func (l Log) readableBy(c Caller) bool {
	p := l.place(c)
	switch l.Audience {
	case AudienceDirectory:
		return true
	case AudienceOrganisation:
		return p == nil || p.Role != RoleShutOut
	default:
		return p != nil && p.Role != RoleShutOut
	}
}

// administeredBy covers the administrators of the organisation, who manage a
// log without being able to read it.
func (l Log) administeredBy(c Caller) bool {
	p := l.place(c)
	return c.Administrator || p != nil && p.Role == RoleAdministrator
}

// current gives c the membership its account holds now, and reports whether
// it has one.
func (r *Relay) current(ctx context.Context, c *Caller) (bool, error) {
	m, member, err := r.people.Member(ctx, c.Org, c.Account)
	c.Membership, c.Administrator = m.ID, m.Administrator
	return member, err
}

// again judges c on a log as it stands now. An operation calls it last, once
// it has read what it answers or where it writes: nothing that came after a
// removal is shown to the account removed, or put behind by what it posts.
func (r *Relay) again(ctx context.Context, c *Caller, id string, may func(context.Context, Caller, string) (Log, error)) (Log, error) {
	member, err := r.current(ctx, c)
	if err != nil {
		return Log{}, err
	}
	if !member {
		return Log{}, unknownLog()
	}
	return may(ctx, *c, id)
}

func (r *Relay) log(ctx context.Context, c Caller, id string, may func(Log) bool) (Log, error) {
	logs, err := r.store.Logs(ctx, c.Org, c.Account, []string{id})
	if err != nil {
		return Log{}, err
	}
	l, ok := logs[id]
	if !ok || !may(l) {
		return Log{}, unknownLog()
	}
	return l, nil
}

func (r *Relay) readable(ctx context.Context, c Caller, id string) (Log, error) {
	return r.log(ctx, c, id, func(l Log) bool { return l.readableBy(c) })
}

// managed answers a log whose list or end c may ask about. The directory has
// neither.
func (r *Relay) managed(ctx context.Context, c Caller, id string) (Log, error) {
	l, err := r.log(ctx, c, id, func(l Log) bool { return l.readableBy(c) || l.administeredBy(c) })
	if err == nil && l.Audience == AudienceDirectory {
		err = notAllowed("the directory has no access list and is never closed")
	}
	return l, err
}

// Hello answers GET /v0/relay.
func (r *Relay) Hello(ctx context.Context, c Caller) (Hello, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	id, err := newID()
	if err != nil {
		return Hello{}, err
	}
	l, err := r.store.Directory(ctx, Log{ID: id, Org: c.Org, Audience: AudienceDirectory, Created: r.clock()})
	if err != nil {
		return Hello{}, err
	}
	return Hello{Account: c.Account, Device: c.Device, Directory: l.ID, Limits: HelloLimits{
		EntryBytes: r.limits.EntryBytes, WaitSeconds: int64(r.limits.Wait / time.Second), RetentionDays: r.limits.RetentionDays,
	}}, nil
}

// List answers GET /v0/logs.
func (r *Relay) List(ctx context.Context, c Caller, query string) (Logs, error) {
	all, err := ParseAll(query)
	if err != nil {
		return Logs{}, err
	}
	if all && !c.Administrator {
		return Logs{}, notAllowed("only an administrator of the organisation lists every log")
	}
	logs, err := r.store.ListLogs(ctx, c.Org, c.Account)
	if err != nil {
		return Logs{}, err
	}
	if !all {
		logs = slices.DeleteFunc(logs, func(l Log) bool { return !l.readableBy(c) })
	}
	views, err := r.views(ctx, logs)
	if err != nil {
		return Logs{}, err
	}
	member, err := r.current(ctx, &c)
	switch {
	case err != nil:
		return Logs{}, err
	case all && (!member || !c.Administrator):
		return Logs{}, notAllowed("only an administrator of the organisation lists every log")
	case all:
		return Logs{Logs: views}, nil
	}
	ids := make([]string, len(logs))
	for i, l := range logs {
		ids[i] = l.ID
	}
	now, err := r.store.Logs(ctx, c.Org, c.Account, ids)
	return Logs{Logs: slices.DeleteFunc(views, func(v LogView) bool {
		l, ok := now[v.Log]
		return !ok || !member || !l.readableBy(c)
	})}, err
}

func (r *Relay) views(ctx context.Context, logs []Log) ([]LogView, error) {
	ids := make([]string, len(logs))
	for i, l := range logs {
		ids[i] = l.ID
	}
	heads, err := r.store.Heads(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]LogView, len(logs))
	for i, l := range logs {
		h := heads[l.ID]
		out[i] = LogView{Log: l.ID, Audience: l.Audience, Last: uint64(h.Last), Closed: h.Closed}
	}
	return out, nil
}

// Create answers POST /v0/logs. A creator who can no longer read the log it
// made is told what everyone else is.
func (r *Relay) Create(ctx context.Context, c Caller, n CreateLog) (LogView, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	id, err := newID()
	if err != nil {
		return LogView{}, err
	}
	l := Log{
		ID: id, Org: c.Org, Audience: n.Audience, Request: requestDigest(c.Device, n.Request), Created: r.clock(),
		Places: []Place{{Account: c.Account, Membership: c.Membership, Role: RoleAdministrator}},
	}
	v := &volume{relay: r, org: c.Org, bytes: rowBytes}
	err = turns(ctx, func() error {
		made, err := r.store.LogMadeBy(ctx, c.Org, l.Request)
		switch {
		case err == nil && !made.readableBy(c):
			return unknownLog()
		case err == nil && made.Audience != n.Audience:
			return reused()
		case err == nil:
			l = made
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		if err := v.reserve(ctx); err != nil {
			return err
		}
		return v.wrote(r.store.CreateLog(ctx, l))
	})
	if err = v.settle(ctx, err); err != nil {
		return LogView{}, err
	}
	views, err := r.views(ctx, []Log{l})
	if err != nil {
		return LogView{}, err
	}
	if _, err := r.again(ctx, &c, l.ID, r.readable); err != nil {
		return LogView{}, err
	}
	return views[0], nil
}

func reused() error {
	return refuse(CodeRequestReused, "this request identifier came before with another content")
}

// Close answers DELETE /v0/logs/{log}. It is for good. As for an append, its
// author may lose the log between the judgement and the insert.
func (r *Relay) Close(ctx context.Context, c Caller, id string) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return turns(ctx, func() error {
		head, _, err := r.store.Tail(ctx, id, "")
		if err != nil {
			return err
		}
		l, err := r.again(ctx, &c, id, r.managed)
		switch {
		case err != nil:
			return err
		case !l.administeredBy(c):
			return notAllowed("only an administrator closes a log")
		case head.Closed:
			return nil
		}
		return r.store.Insert(ctx, Entry{Org: l.Org, Log: l.ID, Number: head.next(), Change: head.Change, Closing: true})
	})
}

// Append answers POST /v0/logs/{log}/entries. read gives the body. The right
// to read the log comes before every other answer, a refused body included.
//
// One insert appends, and the store refuses it when its number is held. There
// is no counter to raise first, so a crash leaves no hole. The right is judged
// between the read of the last number and the insert: an append under way when
// its account is taken off the list may still get its number, and nothing
// posted after the removal comes before it.
func (r *Relay) Append(ctx context.Context, c Caller, id string, read func() (Append, error)) (Appended, error) {
	a, err := read()
	if err == nil && int64(len(a.Payload)) > r.limits.EntryBytes {
		err = EntryTooLarge()
	}
	if err != nil {
		if _, unknown := r.readable(ctx, c, id); unknown != nil {
			return Appended{}, unknown
		}
		return Appended{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	e := Entry{Org: c.Org, Log: id, Request: requestDigest(c.Device, a.Request), Content: contentDigest(a)}
	v := &volume{relay: r, org: c.Org, bytes: rowBytes + int64(len(a.Payload))}
	var out Appended
	err = turns(ctx, func() error {
		head, known, err := r.store.Tail(ctx, id, e.Request)
		if err != nil {
			return err
		}
		l, err := r.again(ctx, &c, id, r.readable)
		if err != nil {
			return err
		}
		if l.Audience == AudienceDirectory {
			v.directory = &c
		}
		switch {
		case known != nil && known.Content != e.Content:
			return reused()
		case known != nil:
			out = appended(*known)
			return nil
		case head.Closed:
			return refuse(CodeLogClosed, "an administrator closed this log")
		case a.Kind == KindNote && int64(a.Cites.Number) < head.Change:
			return &Refusal{Code: CodeStaleNote, Text: "a group change came first: read it, then write again", LastChange: uint64(head.Change)}
		}
		if err := v.reserve(ctx); err != nil {
			return err
		}
		e.Number, e.Change = head.next(), head.Change
		if a.Kind == KindChange {
			e.Change = e.Number
		}
		e.Body = &Body{
			Device: c.Device, Request: a.Request, Kind: a.Kind, Cites: a.Cites, Time: r.clock(),
			Size: int64(len(a.Payload)), Payload: a.Payload,
		}
		if l.Audience != AudienceDirectory {
			e.Body.Ages = e.Body.Time
		}
		if err := v.wrote(r.store.Insert(ctx, e)); err != nil {
			return err
		}
		out = appended(e)
		return nil
	})
	return out, v.settle(ctx, err)
}

// EntryTooLarge is the refusal of an entry, or of the packages of one request
// together, over the entry_bytes setting.
func EntryTooLarge() error {
	return ceiling(CodeEntryTooLarge, SettingEntryBytes, "this is larger than the relay takes in one request")
}

func appended(e Entry) Appended {
	out := Appended{Number: uint64(e.Number)}
	if e.Body != nil {
		t := uint64(e.Body.Time)
		out.Time = &t
	}
	return out
}

// volume is what one write counts against the ceilings: reserved before it,
// given back when it did not happen.
type volume struct {
	relay *Relay
	org   string
	bytes int64
	// directory is who adds to the directory, which has a ceiling per account.
	directory *Caller
	held      []string // the accounts of the counts raised, "" for the organisation's
	stays     bool
}

func (v *volume) reserve(ctx context.Context) error {
	if v.held != nil {
		return nil
	}
	if err := v.raise(ctx, "", SettingOrganisationBytes, v.relay.limits.OrganisationBytes); err != nil || v.directory == nil {
		return err
	}
	limit := v.relay.limits.DirectoryBytes
	if v.directory.Administrator {
		// After a restore, one of them posts every line again.
		limit = math.MaxInt64
	}
	return v.raise(ctx, v.directory.Account, SettingDirectoryBytes, limit)
}

func (v *volume) raise(ctx context.Context, account, setting string, limit int64) error {
	fits, err := v.relay.store.Reserve(ctx, v.org, account, v.bytes, limit)
	if err != nil {
		return err
	}
	if !fits {
		return ceiling(CodeVolumeExceeded, setting, "the relay holds as much as it may here")
	}
	v.held = append(v.held, account)
	return nil
}

// wrote notes how the write ended. An error other than ErrTaken leaves that
// unknown: the row may be there, so its bytes stay counted.
func (v *volume) wrote(err error) error {
	v.stays = v.stays || !errors.Is(err, ErrTaken)
	return err
}

// settle gives back what was reserved for a write that did not happen.
func (v *volume) settle(ctx context.Context, err error) error {
	if v.stays {
		return err
	}
	for _, account := range v.held {
		if rerr := v.relay.store.Release(ctx, v.org, account, v.bytes); rerr != nil && err == nil {
			err = rerr
		}
	}
	v.held = nil
	return err
}

// Read answers GET /v0/logs/{log}/entries.
func (r *Relay) Read(ctx context.Context, c Caller, id, query string) (Page, error) {
	l, err := r.readable(ctx, c, id)
	if err != nil {
		return Page{}, err
	}
	after, err := ParseAfter(query)
	if err != nil {
		return Page{}, err
	}
	entries, head, err := r.store.Page(ctx, l.ID, int64(after), maxPageEntries, maxPageBytes)
	if err != nil {
		return Page{}, err
	}
	p := Page{Entries: make([]EntryView, len(entries)), Last: uint64(head.Last)}
	for i, e := range entries {
		p.Entries[i] = view(e)
	}
	if _, err := r.again(ctx, &c, l.ID, r.readable); err != nil {
		return Page{}, err
	}
	return p, nil
}

func view(e Entry) EntryView {
	if e.Body == nil {
		return EntryView{Number: uint64(e.Number), Emptied: true}
	}
	t := uint64(e.Body.Time)
	return EntryView{
		Number: uint64(e.Number), Time: &t, Device: e.Body.Device, Request: e.Body.Request,
		Kind: e.Body.Kind, Cites: &e.Body.Cites, Payload: e.Body.Payload,
	}
}

// enter counts a wait of a device. leave ends it, nil when it has too many.
func (r *Relay) enter(device string) (leave func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiting[device] >= r.limits.WaitsPerDevice {
		return nil
	}
	r.waiting[device]++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.waiting[device]--; r.waiting[device] == 0 {
			delete(r.waiting, device)
		}
	}
}

// Wait answers POST /v0/wait: at once when a log of w ends elsewhere than the
// client says or cannot be read, else after the wait_seconds setting, or when
// stop closes. It reads the store again rather than listen to a bus, which
// may drop events: the log is the truth anyway.
func (r *Relay) Wait(ctx context.Context, c Caller, w Wait, stop <-chan struct{}) (Ready, error) {
	none := Ready{Logs: map[string]uint64{}, Unavailable: []string{}}
	select {
	case <-stop:
		return none, refuse(CodeDraining, "this server is about to stop: ask again")
	default:
	}
	leave := r.enter(c.Device)
	if leave == nil {
		full := ceiling(CodeRateExceeded, SettingWaitsPerDevice, "this device has too many waits open")
		full.RetryAfter = r.poll
		return none, full
	}
	defer leave()
	over := time.NewTimer(r.limits.Wait)
	defer over.Stop()
	tick := time.NewTicker(r.poll)
	defer tick.Stop()
	for {
		ready, err := r.look(ctx, c, w)
		if err != nil || len(ready.Logs)+len(ready.Unavailable) > 0 {
			return ready, err
		}
		select {
		case <-tick.C:
		case <-over.C:
			return none, nil
		case <-stop:
			return none, nil
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
}

// look names every log of w that has something to say. The membership and the
// lists are read again each time, after the ends they allow to tell: what
// changes during a wait counts at once.
func (r *Relay) look(ctx context.Context, c Caller, w Wait) (Ready, error) {
	ready := Ready{Logs: map[string]uint64{}, Unavailable: []string{}}
	ids := slices.Sorted(maps.Keys(w.After))
	heads, err := r.store.Heads(ctx, ids)
	if err != nil {
		return ready, err
	}
	member, err := r.current(ctx, &c)
	if err != nil {
		return ready, err
	}
	logs, err := r.store.Logs(ctx, c.Org, c.Account, ids)
	if err != nil {
		return ready, err
	}
	for _, id := range ids {
		if l, ok := logs[id]; !ok || !member || !l.readableBy(c) {
			ready.Unavailable = append(ready.Unavailable, id)
		} else if last := uint64(heads[id].Last); last != w.After[id] {
			ready.Logs[id] = last
		}
	}
	return ready, nil
}

// Access answers GET /v0/logs/{log}/access.
func (r *Relay) Access(ctx context.Context, c Caller, id string) (Access, error) {
	out := Access{Accounts: []AccessPlace{}}
	l, err := r.managed(ctx, c, id)
	if err != nil {
		return out, err
	}
	places, err := r.store.Places(ctx, l.ID)
	if err != nil {
		return out, err
	}
	current, err := r.people.Memberships(ctx, c.Org)
	if err != nil {
		return out, err
	}
	if _, err := r.again(ctx, &c, l.ID, r.managed); err != nil {
		return out, err
	}
	for _, p := range places {
		if current[p.Account] == p.Membership {
			out.Accounts = append(out.Accounts, AccessPlace{Account: p.Account, Role: p.Role})
		}
	}
	return out, nil
}

// Grant answers PUT /v0/logs/{log}/access/{account}. read gives the body, once
// the caller may see the list.
func (r *Relay) Grant(ctx context.Context, c Caller, id, account string, read func() (Role, error)) error {
	l, err := r.managed(ctx, c, id)
	if err != nil {
		return err
	}
	role, err := read()
	if err != nil {
		return err
	}
	if role == RoleShutOut && l.Audience != AudienceOrganisation {
		return malformed(errors.New("shut-out exists only on a log open to the organisation"))
	}
	return r.swap(ctx, c, id, account, func(administers bool, now *Place) (Role, error) {
		plain := role == RoleMember && (now == nil || now.Role == RoleMember)
		if !plain && !administers {
			return "", notAllowed("only an administrator does more than add a member")
		}
		return role, nil
	})
}

// Remove answers DELETE /v0/logs/{log}/access/{account}.
func (r *Relay) Remove(ctx context.Context, c Caller, id, account string) error {
	if _, err := r.managed(ctx, c, id); err != nil {
		return err
	}
	return r.swap(ctx, c, id, account, func(administers bool, _ *Place) (Role, error) {
		if account != c.Account && !administers {
			return "", notAllowed("only an administrator removes someone else")
		}
		return "", nil
	})
}

// swap changes the place of an account of the organisation. decide is told
// whether c administers the log and the place that counts today, and answers
// the role to write, "" for no place. It judges again when that place, or the
// one of c, changed meanwhile.
func (r *Relay) swap(ctx context.Context, c Caller, id, account string, decide func(administers bool, now *Place) (Role, error)) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	m, member, err := r.people.Member(ctx, c.Org, account)
	if err != nil {
		return err
	}
	if !member {
		return notAllowed("this account is not of the organisation")
	}
	var after *Place
	err = turns(ctx, func() error {
		l, err := r.again(ctx, &c, id, r.managed)
		if err != nil {
			return err
		}
		logs, err := r.store.Logs(ctx, c.Org, account, []string{id})
		if err != nil {
			return err
		}
		before := logs[id].held()
		role, err := decide(l.administeredBy(c), logs[id].place(Caller{Account: account, Membership: m.ID}))
		if err != nil {
			return err
		}
		if after = nil; role != "" {
			after = &Place{Account: account, Membership: m.ID, Role: role}
		}
		if before == nil && after == nil || before != nil && after != nil && *before == *after {
			return nil
		}
		return r.store.SwapPlace(ctx, id, before, after, &Holder{Account: c.Account, Place: l.held()})
	})
	if err != nil || after == nil {
		return err
	}
	// The account may have left, or been erased, while its place was being
	// written. The place is dead already; this leaves no row behind.
	now, member, err := r.people.Member(ctx, c.Org, account)
	if err != nil || member && now.ID == m.ID {
		return err
	}
	if err := r.store.SwapPlace(ctx, id, after, nil, nil); err != nil && !errors.Is(err, ErrTaken) {
		return err
	}
	return notAllowed("this account is not of the organisation")
}

// Stock answers GET /v0/key-packages.
func (r *Relay) Stock(ctx context.Context, c Caller) (Stock, error) {
	n, last, err := r.store.PackageStock(ctx, c.Device, c.Membership, r.clock())
	return Stock{Available: uint64(n), LastResort: last}, err
}

// Publish answers POST /v0/key-packages. A package that expired already is
// not kept: nobody could be given it.
func (r *Relay) Publish(ctx context.Context, c Caller, n Publish) (Stock, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var size int64
	for _, p := range n.Packages {
		size += int64(len(p.Package))
	}
	if size > r.limits.EntryBytes {
		return Stock{}, EntryTooLarge()
	}
	now := r.now()
	var fresh []Package
	var ids []string
	for i, p := range n.Packages {
		if int64(p.Expires) <= now.Unix() {
			continue
		}
		id := digest([]byte("agora package"), []byte(c.Device), p.Package)
		ids = append(ids, id)
		fresh = append(fresh, Package{
			ID: id, Org: c.Org, Account: c.Account, Membership: c.Membership, Device: c.Device, Bytes: p.Package,
			Size: int64(len(p.Package)), Expires: int64(p.Expires), LastResort: p.LastResort, Order: now.UnixNano() + int64(i),
		})
	}
	known, err := r.store.KnownPackages(ctx, ids, now.Unix())
	if err != nil {
		return Stock{}, err
	}
	for _, p := range fresh {
		v := &volume{relay: r, org: c.Org, bytes: rowBytes + p.Size}
		if !known[p.ID] {
			if err := v.reserve(ctx); err != nil {
				return Stock{}, err
			}
		} else if !p.LastResort {
			continue
		} // A known last resort may still have to replace the one before it.
		err := v.settle(ctx, v.wrote(r.store.AddPackage(ctx, p, now.Unix())))
		if err != nil && !errors.Is(err, ErrTaken) {
			return Stock{}, err
		}
	}
	return r.Stock(ctx, c)
}

// Take answers POST /v0/key-packages/take.
//
// The handout is the one record of an answer, written before it is given.
// Marking a package first means that a crash between the two writes spends a
// package at worst: it is never handed out twice.
func (r *Relay) Take(ctx context.Context, c Caller, t Take) (Taken, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	request := requestDigest(c.Device, t.Request)
	mark := digest([]byte("agora take"), []byte(request), []byte(t.Device))
	v := &volume{relay: r, org: c.Org, bytes: rowBytes}
	var out Taken
	err := turns(ctx, func() error {
		now := r.clock()
		h, p, err := r.store.HandedOut(ctx, request, now)
		if err != nil {
			return err
		}
		if h != nil && h.Device != t.Device {
			return reused()
		}
		if h == nil {
			membership, err := r.membershipOf(ctx, c.Org, t.Device)
			if err != nil {
				return err
			}
			// Before a package is marked: a refusal must not spend one.
			if err := v.reserve(ctx); err != nil {
				return err
			}
			if p, err = r.store.TakePackage(ctx, t.Device, membership, mark, now); err != nil {
				return err
			}
			if p == nil {
				if p, err = r.store.LastResort(ctx, t.Device, membership, now); err != nil {
					return err
				}
			}
			if p == nil {
				return refuse(CodeNoKeyPackage, "this device has no key package left")
			}
			err = v.wrote(r.store.RecordHandout(ctx, Handout{Request: request, Org: c.Org, Device: t.Device, Package: p.ID, Expires: p.Expires}))
			if err != nil {
				return err
			}
		}
		out = Taken{Account: p.Account, Package: p.Bytes, LastResort: p.LastResort}
		return nil
	})
	return out, v.settle(ctx, err)
}

// membershipOf answers the membership under which a device publishes its key
// packages now.
func (r *Relay) membershipOf(ctx context.Context, org, device string) (string, error) {
	owner, ok, err := r.people.DeviceOwner(ctx, org, device)
	if err != nil {
		return "", err
	}
	var m Member
	if ok {
		if m, ok, err = r.people.Member(ctx, org, owner); err != nil {
			return "", err
		}
	}
	if !ok {
		return "", refuse(CodeUnknownDevice, "there is no such device in this organisation")
	}
	return m.ID, nil
}

// Sweep is one pass of the retention.
func (r *Relay) Sweep(ctx context.Context) (int64, error) {
	now := r.clock()
	return r.store.Sweep(ctx, now-r.limits.RetentionDays*24*60*60, now)
}
