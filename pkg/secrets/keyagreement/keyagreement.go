// Package keyagreement lets a process that writes under the secrets key
// ring check, before it writes, that the ring it holds is the one every
// live server holds. Each server records at boot, and again every
// RecordInterval, the check value of every key of its ring
// (secrets.KeyCheckValue: an HMAC under the key, never the key), the id of
// its current key, its host name, and the time — stamped by the database's
// clock, so the servers' clocks do not move it. Agree compares a ring's
// current key with every record seen within the window; Divergent finds a
// key id two live servers hold with different keys. A writer sealing under
// a key the servers do not hold would write hashes no server can open.
//
// Liveness is the record's age, not the fleet registry: the tools that read
// these records (`iterion migrate`) open the database only, not the queue
// the fleet registry lives on.
//
// A key id names one key forever: the first check value seen for an id is
// pinned (secrets_key_pins, insert-only, never windowed, never updated),
// and CheckPins refuses a ring that holds another key under a pinned id —
// a mistyped key fails a server's boot instead of sealing under it, and
// the tools refuse it, whether or not another server is live to compare
// with.
package keyagreement

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

const (
	// RecordInterval is how often a server records its ring again.
	RecordInterval = time.Minute
	// LiveWindow is how recent a server's record must be for it to count
	// as live: five intervals, so a server that missed a few records is
	// still compared.
	LiveWindow = 5 * RecordInterval
	// collection holds one record per server process.
	collection = "secrets_key_checks"
	// pinsCollection holds one pin per key id: durable truth, restored
	// with the backups.
	pinsCollection = "secrets_key_pins"
)

// Ring is what a process tells of its key ring: the current key's id and
// the check value of every key (secrets.KeyRingSealer).
type Ring interface {
	CurrentKeyID() string
	KeyChecks() map[string]string
}

// Record is one server process's ring as it last recorded it.
type Record struct {
	// ID names the process: its host name and a nonce drawn at boot, so a
	// restarted pod is a new record and the old one ages out.
	ID string `bson:"_id" json:"id"`
	// Host is the process's host name, for the operator.
	Host    string            `bson:"host" json:"host"`
	Current string            `bson:"current" json:"current"`
	Checks  map[string]string `bson:"checks" json:"checks"`
	// SeenAt is the store's clock when the record was last written.
	SeenAt time.Time `bson:"seen_at" json:"seen_at"`
	// Capabilities are the migrate capabilities the process compiles in
	// (pkg/migrate/epoch): a tool that lacks one of a live server's knows
	// the store has moved past it. A record written before the field reads
	// as the empty set.
	Capabilities []string `bson:"capabilities,omitempty" json:"capabilities,omitempty"`
}

// Store holds the records.
type Store interface {
	// Put writes r, its SeenAt stamped by the store's clock.
	Put(ctx context.Context, r Record) error
	// Live returns the records seen within window of the store's clock,
	// none dated in its future (an invalid record).
	Live(ctx context.Context, window time.Duration) ([]Record, error)
	// Delete removes the record id.
	Delete(ctx context.Context, id string) error
	// PinAbsent reads the pins of every id of checks and, in the same
	// atomic step, when none is pinned to another value than checks holds,
	// pins every id not pinned yet to its value; when one differs it writes
	// nothing. It returns the pins as they stand after it. An existing pin
	// is never updated.
	PinAbsent(ctx context.Context, checks map[string]string) (map[string]string, error)
	// Pins returns the pinned check value of each of ids that is pinned.
	Pins(ctx context.Context, ids []string) (map[string]string, error)
}

// Errors of the comparisons.
var (
	// ErrDisagree: a live server does not hold the ring's current key as
	// the ring does, or none recorded.
	ErrDisagree = errors.New("keyagreement: the secrets key ring is not the servers'")
	// ErrDivergent: a live server holds another key under an id this ring
	// holds.
	ErrDivergent = errors.New("keyagreement: another server holds another key under the same id")
	// ErrPinMismatch: the ring holds another key under an id pinned to a
	// key before.
	ErrPinMismatch = errors.New("keyagreement: the secrets key ring holds another key under an id already pinned to a key")
)

// CheckPins compares every key id of ring with its pin (Store.Pins) and
// returns ErrPinMismatch naming each id whose check value differs from the
// one pinned: a refused ring pins nothing. With pin set — what a server
// does at boot — a ring that matches every pin pins its ids not pinned yet
// in the same atomic step (Store.PinAbsent), so two rings booting at once
// never pin one id each; the tools only compare. A ring id without a check value is a mismatch too:
// nothing tells which key it names.
func CheckPins(ctx context.Context, store Store, ring Ring, pin bool) error {
	checks := ring.KeyChecks()
	ids := sortedIDs(checks)
	var differ []string
	for _, id := range ids {
		if checks[id] == "" {
			differ = append(differ, fmt.Sprintf("%q (no check value)", id))
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("%w: %s", ErrPinMismatch, strings.Join(differ, ", "))
	}
	var pins map[string]string
	var err error
	if pin {
		// One atomic step (Store.PinAbsent): a ring that matches every pin
		// pins its new ids, one that does not pins nothing — also when two
		// rings boot at once.
		pins, err = store.PinAbsent(ctx, checks)
		if err != nil {
			return fmt.Errorf("keyagreement: pin the key ids: %w", err)
		}
	} else if pins, err = store.Pins(ctx, ids); err != nil {
		return fmt.Errorf("keyagreement: read the key pins: %w", err)
	}
	return comparePins(pins, ids, checks)
}

// comparePins returns ErrPinMismatch naming each of ids pinned to another
// check value than checks holds.
func comparePins(pins map[string]string, ids []string, checks map[string]string) error {
	var differ []string
	for _, id := range ids {
		if pinned, ok := pins[id]; ok && pinned != checks[id] {
			differ = append(differ, fmt.Sprintf("%q", id))
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("%w: key id %s: a key id names one key forever — put the key it was pinned to back under it, or give the new key a new id", ErrPinMismatch, strings.Join(differ, ", "))
	}
	return nil
}

// pinsDiffer reports whether a pin of pins differs from checks.
func pinsDiffer(pins, checks map[string]string) bool {
	for id, v := range pins {
		if want, ok := checks[id]; ok && want != v {
			return true
		}
	}
	return false
}

// Agree returns nil when every live server (Store.Live within window)
// holds ring's current key with the same check value and has it current
// too, and holds no key under an id ring lacks or holds differently; and
// ErrDisagree naming the keys and the servers that do not otherwise: one
// holding another key under the current id, one not holding it, one still
// sealing under another key, one holding a key the ring lacks or holds
// differently. No live server is a refusal too: nothing tells the ring is
// theirs.
func Agree(ctx context.Context, store Store, ring Ring, window time.Duration) error {
	kid := ring.CurrentKeyID()
	mine, ok := ring.KeyChecks()[kid]
	if !ok || mine == "" {
		return fmt.Errorf("%w: this process holds no check value for its current key %q", ErrDisagree, kid)
	}
	records, err := store.Live(ctx, window)
	if err != nil {
		return fmt.Errorf("keyagreement: read the servers' key checks: %w", err)
	}
	if len(records) == 0 {
		return fmt.Errorf("%w: no server recorded its key ring in the last %s, so nothing tells key %q is theirs; start the servers first", ErrDisagree, window, kid)
	}
	held := ring.KeyChecks()
	var differ []string
	servers := 0
	for _, r := range records {
		var why []string
		switch theirs, has := r.Checks[kid]; {
		case !has:
			why = append(why, "does not hold it")
		case theirs != mine:
			why = append(why, "another key under that id")
		case r.Current != kid:
			why = append(why, "current key "+r.Current)
		}
		for _, id := range sortedIDs(r.Checks) {
			if id == kid {
				continue
			}
			switch v, has := held[id]; {
			case !has:
				why = append(why, fmt.Sprintf("holds %q, which this ring lacks", id))
			case v != r.Checks[id]:
				why = append(why, fmt.Sprintf("another key under %q", id))
			}
		}
		if len(why) > 0 {
			servers++
			differ = append(differ, r.label()+" ("+strings.Join(why, "; ")+")")
		}
	}
	if len(differ) > 0 {
		sort.Strings(differ)
		return fmt.Errorf("%w: key %q: %d of %d live servers differ: %s", ErrDisagree, kid, servers, len(records), strings.Join(differ, ", "))
	}
	return nil
}

// HoldsCurrent returns nil when every live server other than self holds
// ring's current key with the same check value — what a server must know
// before it arms sealing under that key: any other server can then open
// what it seals. ErrDisagree names the servers that do not.
func HoldsCurrent(ctx context.Context, store Store, ring Ring, self string, window time.Duration) error {
	kid := ring.CurrentKeyID()
	mine := ring.KeyChecks()[kid]
	records, err := store.Live(ctx, window)
	if err != nil {
		return fmt.Errorf("keyagreement: read the servers' key checks: %w", err)
	}
	var differ []string
	for _, r := range records {
		if r.ID == self {
			continue
		}
		switch theirs, has := r.Checks[kid]; {
		case !has:
			differ = append(differ, r.label()+" (does not hold it)")
		case theirs != mine:
			differ = append(differ, r.label()+" (another key under that id)")
		}
	}
	if len(differ) > 0 {
		sort.Strings(differ)
		return fmt.Errorf("%w: current key %q: %s", ErrDisagree, kid, strings.Join(differ, ", "))
	}
	return nil
}

func sortedIDs(m map[string]string) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Divergent returns ErrDivergent naming the key ids and the live servers
// other than self that hold, under an id ring holds, another key — the
// one disagreement a rotation never produces (a key being added, or a
// switch of the current key, are not divergences). nil otherwise.
func Divergent(ctx context.Context, store Store, ring Ring, self string, window time.Duration) error {
	records, err := store.Live(ctx, window)
	if err != nil {
		return fmt.Errorf("keyagreement: read the servers' key checks: %w", err)
	}
	mine := ring.KeyChecks()
	var differ []string
	for _, r := range records {
		if r.ID == self {
			continue
		}
		for kid, v := range mine {
			if theirs, held := r.Checks[kid]; held && theirs != v {
				differ = append(differ, fmt.Sprintf("%s holds another key under %q", r.label(), kid))
			}
		}
	}
	if len(differ) > 0 {
		sort.Strings(differ)
		return fmt.Errorf("%w: %s", ErrDivergent, strings.Join(differ, ", "))
	}
	return nil
}

func (r Record) label() string {
	if r.Host != "" && r.Host != r.ID {
		return r.ID + " on " + r.Host
	}
	return r.ID
}

// Recorder keeps one server process's record and the verdict of the
// agreement on its current key.
type Recorder struct {
	store  Store
	id     string
	host   string
	ring   Ring
	logger *iterlog.Logger
	// capabilities are recorded with every record (Record.Capabilities).
	capabilities []string
	agreed       atomic.Bool
	// pinned is the verdict of the last CheckPins that answered: a read
	// that fails keeps it, since pins only ever gain ids.
	pinned atomic.Bool
}

// WithCapabilities sets the migrate capabilities the process compiles in,
// recorded with every record; call it before Start.
func (r *Recorder) WithCapabilities(names []string) *Recorder {
	r.capabilities = slices.Clone(names)
	return r
}

// NewRecorder returns the recorder of host's process: its record id is the
// host name and a nonce drawn now. An empty host is refused — a record
// nobody can attribute.
func NewRecorder(store Store, host string, ring Ring, logger *iterlog.Logger) (*Recorder, error) {
	if host == "" {
		return nil, errors.New("keyagreement: no host name to record the key ring under")
	}
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("keyagreement: draw a record nonce: %w", err)
	}
	rec := &Recorder{store: store, id: host + "/" + hex.EncodeToString(nonce), host: host, ring: ring, logger: logger}
	rec.pinned.Store(true)
	return rec, nil
}

// ID is the record id.
func (r *Recorder) ID() string { return r.id }

// Pinned reports whether the ring matched the key pins at the last check
// that could read them (CheckPins). It starts true: a server checks the
// pins before it starts recording (and refuses to boot on a mismatch).
func (r *Recorder) Pinned() bool { return r.pinned.Load() }

// Agreed reports the verdict of the last cycle: true while every live
// server holds the current key, the same, and current (Agree), and the
// ring matches the key pins (Pinned).
func (r *Recorder) Agreed() bool { return r.agreed.Load() && r.pinned.Load() }

// AgreesNow reads the agreement afresh: the ring matches the key pins (the
// last verdict) and every live server holds the current key, the same, and
// current (Agree, read now). A read that fails answers false. It is what a
// write under the current key asks, at the write: the per-cycle verdict
// (Agreed) can be a minute old — a pod of the fleet a rollout is replacing
// would seal under a key the new fleet does not hold.
func (r *Recorder) AgreesNow(ctx context.Context) bool {
	if !r.pinned.Load() {
		return false
	}
	return Agree(ctx, r.store, r.ring, LiveWindow) == nil
}

// Record writes the record once and takes the verdicts of the key pins and
// of the agreement.
func (r *Recorder) Record(ctx context.Context) error {
	switch perr := CheckPins(ctx, r.store, r.ring, false); {
	case errors.Is(perr, ErrPinMismatch):
		if r.pinned.Swap(false) && r.logger != nil {
			r.logger.Error("server: %v; nothing is sealed under this ring until it matches the pins", perr)
		}
	case perr == nil:
		r.pinned.Store(true)
	case r.logger != nil:
		r.logger.Error("server: %v; the last verdict stands", perr)
	}
	if err := r.store.Put(ctx, Record{ID: r.id, Host: r.host, Current: r.ring.CurrentKeyID(), Checks: r.ring.KeyChecks(), Capabilities: r.capabilities}); err != nil {
		r.agreed.Store(false)
		return err
	}
	err := Agree(ctx, r.store, r.ring, LiveWindow)
	was := r.agreed.Swap(err == nil)
	if err != nil && was && r.logger != nil {
		r.logger.Warn("server: the live servers do not agree on the secrets key ring: %v; behind password hashes are not sealed again until they do", err)
	}
	return nil
}

// Start writes the record now, then every interval until ctx ends; a write
// that fails is logged at error and tried again at the next interval — the
// server keeps serving; until another write lands, its record ages out of
// the window and is ignored like any stale one. stop removes the record
// (a graceful shutdown), bounded by ctx.
func (r *Recorder) Start(ctx context.Context, interval time.Duration) (stop func(context.Context)) {
	record := func() {
		if err := r.Record(ctx); err != nil && r.logger != nil {
			r.logger.Error("server: record the secrets key checks of %s: %v; retried in %s", r.id, err, interval)
		}
	}
	record()
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-t.C:
				record()
			}
		}
	}()
	var once sync.Once
	return func(sctx context.Context) {
		once.Do(func() {
			close(done)
			if err := r.store.Delete(sctx, r.id); err != nil && r.logger != nil {
				r.logger.Error("server: remove the secrets key checks of %s: %v (the record ages out of the window)", r.id, err)
			}
		})
	}
}

// MongoStore keeps the records in the secrets_key_checks collection,
// stamped and read against the database's clock ($$NOW), and the pins in
// secrets_key_pins.
type MongoStore struct{ coll, pins, pinsLocal *mongo.Collection }

// opTimeout bounds every operation of the key agreement on the database —
// the boot's pin check, the records, the arming's and the tools' reads, the
// index — so a degraded replica set fails a boot with a named error
// instead of hanging it. The one write that needs a majority, a new key
// id's pin, has its own bound (pinWriteTimeout).
var opTimeout = 30 * time.Second

// SetTimeouts sets the bounds of the key agreement's database operations
// (opTimeout) and of a new key id's pin transaction (pinWriteTimeout): the
// operator's override (ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT,
// ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT), set once at process start. A
// bound that is not positive is refused.
func SetTimeouts(op, pinWrite time.Duration) error {
	if op <= 0 || pinWrite <= 0 {
		return fmt.Errorf("keyagreement: timeouts %s / %s invalid (want > 0)", op, pinWrite)
	}
	opTimeout, pinWriteTimeout = op, pinWrite
	return nil
}

// Timeouts returns the bounds SetTimeouts set: the database operations'
// and a new key id's pin transaction's.
func Timeouts() (op, pinWrite time.Duration) {
	return opTimeout, pinWriteTimeout
}

// bounded is ctx under opTimeout.
func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, opTimeout)
}

// timedOut reports a deadline or a driver timeout in err.
func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err)
}

// unanswered names a failed operation, and a timeout as one.
func unanswered(what string, err error) error {
	if timedOut(err) {
		return fmt.Errorf("keyagreement: %s did not answer in time (at most %s) — is the replica set degraded? A set that answers slower raises the bound (ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT) (%w)", what, opTimeout, err)
	}
	return fmt.Errorf("keyagreement: %s: %w", what, err)
}

// NewMongoStore returns the store over db.
func NewMongoStore(db *mongo.Database) *MongoStore {
	// The pins are read from the primary under a MAJORITY read concern,
	// whatever the connection string asks for: a pin a failover could roll
	// back is not read as pinned. A majority read blocks on a primary
	// elected while the set cannot commit at majority (a
	// primary-secondary-arbiter set with its secondary down, the primary
	// restarted): past pinMajorityRead it falls back to a LOCAL read, so
	// such a boot answers. Only that fallback can read a pin not yet
	// majority-committed — one a later failover may roll back; a pin it
	// misses sends the boot to the bounded majority transaction.
	pins := db.Collection(pinsCollection, options.Collection().
		SetReadPreference(readpref.Primary()).
		SetReadConcern(readconcern.Majority()))
	pinsLocal := db.Collection(pinsCollection, options.Collection().
		SetReadPreference(readpref.Primary()).
		SetReadConcern(readconcern.Local()))
	// The records are a liveness signal: written and read at w:1 / local
	// on the primary, never waiting for a majority.
	records := db.Collection(collection, options.Collection().
		SetReadPreference(readpref.Primary()).
		SetReadConcern(readconcern.Local()).
		SetWriteConcern(writeconcern.W1()))
	return &MongoStore{coll: records, pins: pins, pinsLocal: pinsLocal}
}

// RecordTTL is how long a record outlives its last write before the
// database removes it: far above LiveWindow, so only records no server
// writes any more (a pod killed without a graceful shutdown) go.
const RecordTTL = 24 * time.Hour

// EnsureSchema creates the TTL index on the records' seen_at, so the
// records of processes gone without a graceful shutdown do not pile up —
// hygiene, never what a boot depends on (the server warns on its failure
// and boots). The index is built with a commit quorum of one member, so a
// replica set missing a member still builds it. The TTL of an existing
// seen_at_ttl index (an earlier RecordTTL) is changed in place (collMod),
// which builds nothing; only an index on seen_at under another name, or
// another index named seen_at_ttl, is dropped — right before the create
// that replaces it.
func (s *MongoStore) EnsureSchema(ctx context.Context) error {
	ctx, cancel := bounded(ctx)
	defer cancel()
	ttl := int32(RecordTTL / time.Second)
	model := mongo.IndexModel{
		Keys:    bson.D{{Key: "seen_at", Value: 1}},
		Options: options.Index().SetName("seen_at_ttl").SetExpireAfterSeconds(ttl),
	}
	create := func() error {
		_, err := s.coll.Indexes().CreateOne(ctx, model, options.CreateIndexes().SetCommitQuorumInt(1))
		return err
	}
	err := create()
	var se mongo.ServerError
	if err == nil || !errors.As(err, &se) || (!se.HasErrorCode(85) && !se.HasErrorCode(86)) { // IndexOptionsConflict, IndexKeySpecsConflict
		if err != nil {
			return unanswered("ensure the "+collection+" TTL index", err)
		}
		return nil
	}
	specs, lerr := s.seenAtIndexes(ctx)
	if lerr != nil {
		return lerr
	}
	for _, sp := range specs {
		if sp.Name == "seen_at_ttl" && sp.onSeenAt && sp.ttl {
			// Only the TTL differs: change it in place.
			cmd := bson.D{{Key: "collMod", Value: collection}, {Key: "index", Value: bson.D{{Key: "name", Value: "seen_at_ttl"}, {Key: "expireAfterSeconds", Value: ttl}}}}
			if err := s.coll.Database().RunCommand(ctx, cmd).Err(); err != nil {
				return unanswered("change the TTL of the "+collection+" index", err)
			}
			return nil
		}
	}
	for _, sp := range specs {
		if err := s.coll.Indexes().DropOne(ctx, sp.Name); err != nil {
			return unanswered("drop the "+collection+" index "+sp.Name, err)
		}
	}
	if err := create(); err != nil {
		return unanswered("ensure the "+collection+" TTL index", err)
	}
	return nil
}

// seenAtIndex is an index of the records on seen_at, or named seen_at_ttl.
type seenAtIndex struct {
	Name          string
	onSeenAt, ttl bool
}

// seenAtIndexes lists the records' indexes on seen_at, or named
// seen_at_ttl, whatever their options.
func (s *MongoStore) seenAtIndexes(ctx context.Context) ([]seenAtIndex, error) {
	cur, err := s.coll.Indexes().List(ctx)
	if err != nil {
		return nil, unanswered("list the "+collection+" indexes", err)
	}
	var specs []struct {
		Name string         `bson:"name"`
		Key  bson.D         `bson:"key"`
		TTL  *bson.RawValue `bson:"expireAfterSeconds"`
	}
	if err := cur.All(ctx, &specs); err != nil {
		return nil, unanswered("read the "+collection+" indexes", err)
	}
	var out []seenAtIndex
	for _, sp := range specs {
		onSeenAt := len(sp.Key) == 1 && sp.Key[0].Key == "seen_at"
		if !onSeenAt && sp.Name != "seen_at_ttl" {
			continue
		}
		out = append(out, seenAtIndex{Name: sp.Name, onSeenAt: onSeenAt, ttl: sp.TTL != nil})
	}
	return out, nil
}

// pinDoc is one pin.
type pinDoc struct {
	ID    string `bson:"_id"`
	Check string `bson:"check"`
}

// pinTransaction reads the primary under a majority read concern and writes
// under a majority write concern, whatever the connection string asks for
// (a secondary read preference, an "available" read concern, w=0): a pin
// read stale, or written unacknowledged, would decide a boot on nothing.
var pinTransaction = options.Transaction().
	SetReadPreference(readpref.Primary()).
	SetReadConcern(readconcern.Majority()).
	SetWriteConcern(writeconcern.Majority())

// replicaSetRequired reports a transaction refused by a standalone server.
func replicaSetRequired(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(20) // IllegalOperation
}

// pinBackoff is the wait before PinAbsent's attempt n+1 after a conflict
// with another boot's pin of the same id (a write conflict while that
// transaction is in flight, a duplicate key once it committed): doubling
// from 50ms to 2s, retried until pinWriteTimeout ends.
func pinBackoff(attempt int) time.Duration {
	d := 50 * time.Millisecond << min(attempt-1, 6)
	return min(d, 2*time.Second)
}

// pinWriteTimeout bounds the transaction that inserts missing pins: its
// majority write concern waits for the replica set to acknowledge, which a
// set missing a data-bearing member (primary, secondary, arbiter with the
// secondary down) never does.
var pinWriteTimeout = 30 * time.Second

// PinAbsent implements Store. The ring's pins are read first, outside any
// transaction: when one differs, or when every id is pinned already — every
// restart of an unchanged fleet — it answers from that read, with no write
// and no majority to wait for. Only a ring with an id not pinned yet opens
// the transaction that reads, compares and inserts again, atomically: a
// concurrent boot's insert of the same id is a write conflict the
// transaction retries — reading the other's pin, and refusing when it
// differs — or, once committed, a duplicate key retried here. That write
// waits for a majority of the replica set, at most pinWriteTimeout, and
// the abort of one that failed as long again. A
// replica set is required (transactions), as everywhere the cloud runs.
func (s *MongoStore) PinAbsent(ctx context.Context, checks map[string]string) (map[string]string, error) {
	ids := sortedIDs(checks)
	pins, err := s.Pins(ctx, ids)
	if err != nil {
		return nil, err
	}
	if pinsDiffer(pins, checks) || len(pins) == len(ids) {
		return pins, nil
	}
	ctx, cancel := context.WithTimeout(ctx, pinWriteTimeout)
	defer cancel()
	session, err := s.pins.Database().Client().StartSession()
	if err != nil {
		return nil, fmt.Errorf("keyagreement: start the pin transaction: %w", err)
	}
	// A commit that timed out leaves the transaction in progress, and
	// EndSession aborts it with the transaction's majority write concern:
	// unbounded, that abort waits for the very majority that is missing. An
	// abort has the pin write's own bound (pinWriteTimeout), so a refusal
	// answers within twice it.
	defer func() {
		ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pinWriteTimeout)
		defer cancel()
		session.EndSession(ectx)
	}()
	pins, err = retryPin(ctx, func() (map[string]string, error) { return s.pinOnce(ctx, session, ids, checks) })
	switch {
	case err == nil:
		return pins, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || timedOut(err):
		return nil, fmt.Errorf("keyagreement: a new key id's pin, a write a majority of the replica set acknowledges, did not answer within %s — a replica set member may be down, or the primary overloaded; the ids already pinned need no write, this one does; a set that answers slower raises the bound (ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT) (%w)", pinWriteTimeout, err)
	case replicaSetRequired(err):
		return nil, fmt.Errorf("keyagreement: the key pins are written in a transaction, which needs MongoDB as a replica set (docs/cloud-deployment.md, prerequisites): %w", err)
	}
	return nil, fmt.Errorf("keyagreement: the key pins' transaction: %w", err)
}

// retryPin runs attempt until it succeeds, fails otherwise than on a
// conflict with another boot's pin of the same id — a transient
// transaction error while that boot's transaction is in flight, a
// duplicate key once it committed — or ctx ends: each conflict waits
// pinBackoff, then reads again, for as long as ctx lasts. It returns the
// last error.
func retryPin(ctx context.Context, attempt func() (map[string]string, error)) (map[string]string, error) {
	for n := 1; ; n++ {
		pins, err := attempt()
		if err == nil {
			return pins, nil
		}
		var labeled mongo.LabeledError
		conflict := mongo.IsDuplicateKeyError(err) || (errors.As(err, &labeled) && labeled.HasErrorLabel("TransientTransactionError"))
		if !conflict || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(pinBackoff(n)):
		}
	}
}

// pinOnce runs the pin transaction once: the pins read again, compared,
// the absent ids inserted, the commit — on ctx, whose deadline bounds the
// commit's majority wait too (Session.WithTransaction commits on a context
// stripped of its deadline, so it is not used here). A commit whose result
// is unknown is retried while ctx lasts.
func (s *MongoStore) pinOnce(ctx context.Context, session *mongo.Session, ids []string, checks map[string]string) (map[string]string, error) {
	if err := session.StartTransaction(pinTransaction); err != nil {
		return nil, fmt.Errorf("keyagreement: start the pin transaction: %w", err)
	}
	abort := func() {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pinWriteTimeout)
		defer cancel()
		_ = session.AbortTransaction(actx)
	}
	tx := mongo.NewSessionContext(ctx, session)
	pins, err := s.Pins(tx, ids)
	if err != nil {
		abort()
		return nil, err
	}
	if pinsDiffer(pins, checks) {
		abort()
		return pins, nil
	}
	for _, id := range ids {
		if _, ok := pins[id]; ok {
			continue
		}
		if _, err := s.pins.InsertOne(tx, bson.D{{Key: "_id", Value: id}, {Key: "check", Value: checks[id]}, {Key: "pinned_at", Value: time.Now().UTC()}}); err != nil {
			abort()
			return nil, fmt.Errorf("keyagreement: pin %s: %w", id, err)
		}
		pins[id] = checks[id]
	}
	for {
		err := session.CommitTransaction(ctx)
		if err == nil {
			return pins, nil
		}
		var labeled mongo.LabeledError
		if errors.As(err, &labeled) && labeled.HasErrorLabel("UnknownTransactionCommitResult") && ctx.Err() == nil {
			continue
		}
		return nil, err
	}
}

// pinMajorityRead bounds the majority read of the pins before Pins falls
// back to a local one (see NewMongoStore).
var pinMajorityRead = 2 * time.Second

// Pins implements Store: a majority read, then — only when it did not
// answer within pinMajorityRead — a local one, each bounded.
func (s *MongoStore) Pins(ctx context.Context, ids []string) (map[string]string, error) {
	if mongo.SessionFromContext(ctx) != nil {
		// Inside the pin transaction: its own majority read concern applies.
		return s.readPins(ctx, s.pins, ids)
	}
	mctx, cancel := context.WithTimeout(ctx, pinMajorityRead)
	pins, err := s.readPins(mctx, s.pins, ids)
	cancel()
	if err == nil || ctx.Err() != nil || !timedOut(err) {
		return pins, err
	}
	warnFallback("keyagreement: the key id pins' majority read did not answer within %s (%v): they are read on the primary instead — a pin only the primary holds counts", pinMajorityRead, err)
	return s.readPins(ctx, s.pinsLocal, ids)
}

// fallbackWarn is where a majority read that fell back to the primary's own
// view says so (SetFallbackWarn); nil logs nothing.
var fallbackWarn atomic.Pointer[func(format string, args ...any)]

// SetFallbackWarn sets where a majority read of the pins that did not answer
// and fell back to the primary's view is logged, at warn: a process calls it
// once at start with its logger.
func SetFallbackWarn(warn func(format string, args ...any)) {
	fallbackWarn.Store(&warn)
}

func warnFallback(format string, args ...any) {
	if w := fallbackWarn.Load(); w != nil && *w != nil {
		(*w)(format, args...)
	}
}

// readPins reads the pins of ids through coll, bounded.
func (s *MongoStore) readPins(ctx context.Context, coll *mongo.Collection, ids []string) (map[string]string, error) {
	ctx, cancel := bounded(ctx)
	defer cancel()
	cur, err := coll.Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}})
	if err != nil {
		return nil, unanswered("secrets key pins: the read", err)
	}
	var docs []pinDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, unanswered("secrets key pins: the read", err)
	}
	out := make(map[string]string, len(docs))
	for _, d := range docs {
		out[d.ID] = d.Check
	}
	return out, nil
}

// Put implements Store: one upsert whose seen_at is the server's $$NOW.
func (s *MongoStore) Put(ctx context.Context, r Record) error {
	update := mongo.Pipeline{{{Key: "$set", Value: bson.D{
		{Key: "host", Value: r.Host},
		{Key: "current", Value: r.Current},
		{Key: "checks", Value: bson.D{{Key: "$literal", Value: r.Checks}}},
		{Key: "capabilities", Value: bson.D{{Key: "$literal", Value: r.Capabilities}}},
		{Key: "seen_at", Value: "$$NOW"},
	}}}}
	ctx, cancel := bounded(ctx)
	defer cancel()
	if _, err := s.coll.UpdateOne(ctx, bson.D{{Key: "_id", Value: r.ID}}, update, options.UpdateOne().SetUpsert(true)); err != nil {
		return unanswered("record the key checks of "+r.ID, err)
	}
	return nil
}

// Live implements Store: the records whose seen_at lies within window
// before $$NOW, and not after it.
func (s *MongoStore) Live(ctx context.Context, window time.Duration) ([]Record, error) {
	filter := bson.D{{Key: "$expr", Value: bson.D{{Key: "$and", Value: bson.A{
		bson.D{{Key: "$gte", Value: bson.A{"$seen_at", bson.D{{Key: "$subtract", Value: bson.A{"$$NOW", window.Milliseconds()}}}}}},
		bson.D{{Key: "$lte", Value: bson.A{"$seen_at", "$$NOW"}}},
	}}}}}
	ctx, cancel := bounded(ctx)
	defer cancel()
	cur, err := s.coll.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, unanswered("list the live servers' key checks", err)
	}
	var out []Record
	if err := cur.All(ctx, &out); err != nil {
		return nil, unanswered("read the live servers' key checks", err)
	}
	return out, nil
}

// Delete implements Store.
func (s *MongoStore) Delete(ctx context.Context, id string) error {
	ctx, cancel := bounded(ctx)
	defer cancel()
	if _, err := s.coll.DeleteOne(ctx, bson.D{{Key: "_id", Value: id}}); err != nil {
		return unanswered("remove the key checks of "+id, err)
	}
	return nil
}

// MemoryStore keeps the records in memory, against a clock.
type MemoryStore struct {
	mu      sync.Mutex
	now     func() time.Time
	records map[string]Record
	pins    map[string]string
}

// NewMemoryStore returns an empty store whose clock is now (nil: time.Now).
func NewMemoryStore(now func() time.Time) *MemoryStore {
	if now == nil {
		now = time.Now
	}
	return &MemoryStore{now: now, records: map[string]Record{}, pins: map[string]string{}}
}

// PinAbsent implements Store under one lock across the read and the
// inserts.
func (s *MemoryStore) PinAbsent(_ context.Context, checks map[string]string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pins := map[string]string{}
	for id := range checks {
		if v, ok := s.pins[id]; ok {
			pins[id] = v
		}
	}
	if pinsDiffer(pins, checks) {
		return pins, nil
	}
	for id, v := range checks {
		if _, ok := pins[id]; !ok {
			s.pins[id] = v
			pins[id] = v
		}
	}
	return pins, nil
}

// Pins implements Store.
func (s *MemoryStore) Pins(_ context.Context, ids []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for _, id := range ids {
		if v, ok := s.pins[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

// Put implements Store.
func (s *MemoryStore) Put(_ context.Context, r Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	checks := make(map[string]string, len(r.Checks))
	for k, v := range r.Checks {
		checks[k] = v
	}
	r.Checks = checks
	r.SeenAt = s.now().UTC()
	s.records[r.ID] = r
	return nil
}

// PutAt writes r as seen at the given time: a record written by another
// clock, or dated in the future.
func (s *MemoryStore) PutAt(r Record, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.SeenAt = at.UTC()
	s.records[r.ID] = r
}

// Live implements Store.
func (s *MemoryStore) Live(_ context.Context, window time.Duration) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]Record, 0, len(s.records))
	for _, r := range s.records {
		if r.SeenAt.Before(now.Add(-window)) || r.SeenAt.After(now) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Delete implements Store.
func (s *MemoryStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, id)
	return nil
}
