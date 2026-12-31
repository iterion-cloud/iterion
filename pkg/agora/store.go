package agora

import (
	"context"
	"errors"
)

// ErrNotFound is a row that is not there.
var ErrNotFound = errors.New("agora: not found")

// ErrTaken is a write that lost to another one: the number, the request or
// the place it wanted is held. The caller reads again and starts over.
var ErrTaken = errors.New("agora: another write came first")

// rowBytes is what a row weighs beside its content: an emptied entry still
// counts it.
const rowBytes = 512

// Log is a numbered log and who may reach it. Its last number is not here:
// the last entry is the only place that says it (Head).
type Log struct {
	ID       string   `bson:"_id" json:"id"`
	Org      string   `bson:"org_id" json:"org_id"`
	Audience Audience `bson:"audience" json:"audience"`
	// Request is the digest of the device and the request that made the log,
	// absent on a directory.
	Request string  `bson:"request,omitempty" json:"request,omitempty"`
	Places  []Place `bson:"places,omitempty" json:"places,omitempty"`
	Created int64   `bson:"created" json:"created"`
}

// Place is an account on the access list of a log. It counts only while
// Membership is the one the account holds in the organisation: a place left
// behind by a departure is dead, and a return does not revive it.
type Place struct {
	Account    string `bson:"account" json:"account"`
	Membership string `bson:"membership" json:"membership"`
	Role       Role   `bson:"role" json:"role"`
}

// Holder is an account and the place a list gives it, nil for none.
type Holder struct {
	Account string
	Place   *Place
}

// Entry is one number of a log. It is never removed while its log exists.
type Entry struct {
	Org    string `bson:"org_id" json:"org_id"`
	Log    string `bson:"log" json:"log"`
	Number int64  `bson:"number" json:"number"`
	// Change is the change mark: the number of the last change at or before
	// this entry, 0 for none.
	Change int64 `bson:"change" json:"change"`
	// Request is the digest of the device and its request identifier, Content
	// the one of what was posted. They outlive the body, so that a retry is
	// recognised however late it comes.
	Request string `bson:"request,omitempty" json:"request,omitempty"`
	Content string `bson:"content,omitempty" json:"content,omitempty"`
	// Closing marks the end of a closed log. It takes the number an entry
	// would have, so an append that races with it loses like any other. It is
	// never shown, and does not count in the last number.
	Closing bool `bson:"closing,omitempty" json:"closing,omitempty"`
	// Body goes when the entry is emptied.
	Body *Body `bson:"body,omitempty" json:"body,omitempty"`
}

// Body is what retention takes away.
type Body struct {
	Device  string   `bson:"device" json:"device"`
	Request string   `bson:"request" json:"request"`
	Kind    Kind     `bson:"kind" json:"kind"`
	Cites   Position `bson:"cites" json:"cites"`
	Time    int64    `bson:"time" json:"time"`
	Size    int64    `bson:"size" json:"size"`
	Payload []byte   `bson:"payload" json:"payload"`
	// Ages repeats Time on an entry that retention empties. A line of the
	// directory has none.
	Ages int64 `bson:"ages,omitempty" json:"ages,omitempty"`
}

// Head is where a log ends.
type Head struct {
	Last   int64
	Change int64
	Closed bool
}

// next is the number of the row that comes after h.
func (h Head) next() int64 { return h.Last + 1 }

// headOf reads the end of a log from its last row.
func headOf(e Entry) Head {
	if e.Closing {
		return Head{Last: e.Number - 1, Change: e.Change, Closed: true}
	}
	return Head{Last: e.Number, Change: e.Change}
}

// Package is a key package, until it expires.
type Package struct {
	// ID is the digest of its device and its bytes: a package counts once.
	ID         string `bson:"_id" json:"id"`
	Org        string `bson:"org_id" json:"org_id"`
	Account    string `bson:"account" json:"account"`
	Membership string `bson:"membership" json:"membership"`
	Device     string `bson:"device" json:"device"`
	Bytes      []byte `bson:"bytes" json:"bytes"`
	Size       int64  `bson:"size" json:"size"`
	Expires    int64  `bson:"expires" json:"expires"`
	LastResort bool   `bson:"last_resort" json:"last_resort"`
	// Order is when it was published: the oldest one goes first.
	Order int64 `bson:"order" json:"order"`
	// TakenBy is the mark of the request an ordinary package was spent on.
	TakenBy string `bson:"taken_by,omitempty" json:"taken_by,omitempty"`
	// Current ranks the last-resort packages of a device: the highest one is
	// handed out, and the others lose theirs. The store draws it.
	Current int64 `bson:"current,omitempty" json:"current,omitempty"`
}

// Handout is the answer a take got, kept until its package expires.
type Handout struct {
	// Request is the digest of the asking device and its request identifier.
	Request string `bson:"_id" json:"request"`
	Org     string `bson:"org_id" json:"org_id"`
	Device  string `bson:"device" json:"device"`
	Package string `bson:"package" json:"package"`
	Expires int64  `bson:"expires" json:"expires"`
}

// Store keeps the relay's rows. Each method is one atomic step, durable
// before it answers; the rules that chain them are Relay's. Every row carries
// its organisation, which a purge matches on. Times are seconds since 1970.
type Store interface {
	// LogMadeBy answers the log a request made. ErrNotFound for none.
	LogMadeBy(ctx context.Context, org, request string) (Log, error)
	// CreateLog stores l. ErrTaken when its request already made a log.
	CreateLog(ctx context.Context, l Log) error
	// Directory answers the directory of l's organisation, and stores l as it
	// when there is none.
	Directory(ctx context.Context, l Log) (Log, error)
	// Logs answers those of ids that are logs of org, by identifier. Their
	// Places hold account's alone.
	Logs(ctx context.Context, org, account string, ids []string) (map[string]Log, error)
	// ListLogs answers every log of org but its directory, by identifier.
	// Their Places hold account's alone.
	ListLogs(ctx context.Context, org, account string) ([]Log, error)
	Places(ctx context.Context, log string) ([]Place, error)
	// SwapPlace puts after where before is, on the access list of a log. nil
	// is no place. ErrTaken when the list no longer says before, or no longer
	// gives by what its right rests on.
	SwapPlace(ctx context.Context, log string, before, after *Place, by *Holder) error

	// Heads answers where each log ends. A log with no entry is absent.
	Heads(ctx context.Context, logs []string) (map[string]Head, error)
	// Tail answers where a log ends and the entry a request made in it, nil
	// for none. The entry is not older than the end: a request accepted
	// before the end was read is found.
	Tail(ctx context.Context, log, request string) (Head, *Entry, error)
	// Insert adds an entry. ErrTaken when its number or its request is held.
	Insert(ctx context.Context, e Entry) error
	// Page answers the entries after a number, in order, and where the log
	// ends: no more of them than count, and than bytes of payload unless the
	// first one alone is larger.
	Page(ctx context.Context, log string, after int64, count int, bytes int64) ([]Entry, Head, error)

	// KnownPackages answers which of ids are packages that have not expired,
	// handed out or not.
	KnownPackages(ctx context.Context, ids []string, now int64) (map[string]bool, error)
	// AddPackage stores p. A last-resort package takes the place of the one
	// before it. ErrTaken when p is known.
	AddPackage(ctx context.Context, p Package, now int64) error
	// PackageStock counts what is left of a device's packages under a
	// membership: the ordinary ones, and whether there is one of last resort.
	PackageStock(ctx context.Context, device, membership string, now int64) (int64, bool, error)
	// HandedOut answers what a request got, nil for nothing. An answer whose
	// package expired, or is gone, is forgotten.
	HandedOut(ctx context.Context, request string, now int64) (*Handout, *Package, error)
	// TakePackage marks an ordinary package of a device, or answers the one
	// that bears this mark already. Nil when none is left. ErrTaken when the
	// same mark was put on another one meanwhile.
	TakePackage(ctx context.Context, device, membership, mark string, now int64) (*Package, error)
	// LastResort answers the package a device keeps for the end, nil for none.
	LastResort(ctx context.Context, device, membership string, now int64) (*Package, error)
	// RecordHandout stores what a request gets. ErrTaken when it has an
	// answer already.
	RecordHandout(ctx context.Context, h Handout) error

	// Reserve counts bytes against a ceiling, and reports whether they fit.
	// Without an account the ceiling is the organisation's; with one, the
	// account's in the directory. The count is a ceiling and not a bill: a
	// crash can leave it a little high until the next Sweep.
	Reserve(ctx context.Context, org, account string, bytes, limit int64) (bool, error)
	Release(ctx context.Context, org, account string, bytes int64) error

	// RemoveMember forgets the places and packages of an account in an
	// organisation, RemoveAccount all that names an account, RemovePackages
	// the packages of an account's device, or of all of them when device is
	// empty. They join the transaction ctx carries.
	RemoveMember(ctx context.Context, org, account string) error
	RemoveAccount(ctx context.Context, account string) error
	RemovePackages(ctx context.Context, account, device string) error

	// Sweep empties the entries posted before cutoff, forgets the packages
	// that expired by now, and counts each organisation's volume again. It
	// answers how many entries it emptied. What is reserved and not written
	// yet while it counts may be left out, until the next Sweep.
	Sweep(ctx context.Context, cutoff, now int64) (int64, error)
}
