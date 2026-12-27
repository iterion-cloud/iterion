// Package agora is the relay of Agora (ADR-194): numbered logs of ciphertext
// that it stores, hands out and forgets, and never reads. It holds no key and
// no MLS code.
//
// The format is agora.relay/0, defined in iterion-cloud/agora (docs/relay.md).
// This file has its bodies, relay.go its rules, store.go what a store owes.
package agora

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
)

// Version is the contract this package speaks.
const Version = "agora.relay/0"

// What one request or one answer holds at most.
const (
	maxWaitLogs    = 256
	maxPackages    = 64
	maxPageEntries = 256
	maxPageBytes   = 8 << 20
)

// Kind is what an entry is, as its author declares it.
type Kind string

// The kinds of agora.relay/0. The relay acts on the first two alone.
const (
	KindNote       Kind = "note"
	KindChange     Kind = "change"
	KindWelcome    Kind = "welcome"
	KindRevocation Kind = "revocation"
	KindCheckpoint Kind = "checkpoint"
	KindStatement  Kind = "statement"
	KindJoin       Kind = "join"
)

func (k Kind) valid() bool {
	switch k {
	case KindNote, KindChange, KindWelcome, KindRevocation, KindCheckpoint, KindStatement, KindJoin:
		return true
	}
	return false
}

// Audience is who a log is open to.
type Audience string

// AudienceDirectory is the relay's own: no request names it, no answer shows it.
const (
	AudienceMembers      Audience = "members"
	AudienceOrganisation Audience = "organisation"
	AudienceDirectory    Audience = "directory"
)

// Role is the place of an account on an access list.
type Role string

const (
	RoleMember        Role = "member"
	RoleAdministrator Role = "administrator"
	// RoleShutOut exists only on a log open to the organisation.
	RoleShutOut Role = "shut-out"
)

// Position is how far a reader has read: a number, and the digest of the log
// up to it. The relay compares the number, and believes the digest.
type Position struct {
	Number uint64 `json:"number"`
	Digest string `json:"digest"`
}

// The requests below carry the contract's names for the schema of the API
// alone: only the Parse functions read a body.

// Append is an entry to add to a log.
type Append struct {
	Request string   `json:"request"`
	Kind    Kind     `json:"kind"`
	Cites   Position `json:"cites"`
	Payload []byte   `json:"payload"`
}

// CreateLog asks for a new log.
type CreateLog struct {
	Request  string   `json:"request"`
	Audience Audience `json:"audience"`
}

// Wait gives the last number a client has for each log.
type Wait struct {
	After map[string]uint64 `json:"after"`
}

// Grant puts an account on the access list of a log.
type Grant struct {
	Role Role `json:"role"`
}

// NewPackage is a key package as its device publishes it.
type NewPackage struct {
	Package    []byte `json:"package"`
	Expires    uint64 `json:"expires"`
	LastResort bool   `json:"last_resort"`
}

// Publish adds key packages to the stock of a device.
type Publish struct {
	Packages []NewPackage `json:"packages"`
}

// Take asks for a key package of a device.
type Take struct {
	Request string `json:"request"`
	Device  string `json:"device"`
}

// Versions is the answer that comes first.
type Versions struct {
	Relay []string `json:"relay"`
}

// Hello says who the token speaks for, and what this relay allows.
type Hello struct {
	Account   string      `json:"account"`
	Device    string      `json:"device"`
	Directory string      `json:"directory"`
	Limits    HelloLimits `json:"limits"`
}

type HelloLimits struct {
	EntryBytes    int64 `json:"entry_bytes"`
	WaitSeconds   int64 `json:"wait_seconds"`
	RetentionDays int64 `json:"retention_days"`
}

// LogView is a log as a client sees it.
type LogView struct {
	Log      string   `json:"log"`
	Audience Audience `json:"audience"`
	Last     uint64   `json:"last"`
	Closed   bool     `json:"closed"`
}

type Logs struct {
	Logs []LogView `json:"logs"`
}

// Appended is the place an entry got. Time is absent once it was emptied.
type Appended struct {
	Number uint64  `json:"number"`
	Time   *uint64 `json:"time,omitempty"`
}

// EntryView is one entry of a page: whole, or Emptied and nothing but its
// number.
type EntryView struct {
	Number  uint64    `json:"number"`
	Emptied bool      `json:"emptied,omitempty"`
	Time    *uint64   `json:"time,omitempty"`
	Device  string    `json:"device,omitempty"`
	Request string    `json:"request,omitempty"`
	Kind    Kind      `json:"kind,omitempty"`
	Cites   *Position `json:"cites,omitempty"`
	Payload []byte    `json:"payload,omitempty"`
}

type Page struct {
	Entries []EntryView `json:"entries"`
	Last    uint64      `json:"last"`
}

// Ready names the logs a wait is over for. Both fields are empty when time
// ran out, or when the server is about to stop.
type Ready struct {
	Logs        map[string]uint64 `json:"logs"`
	Unavailable []string          `json:"unavailable"`
}

type AccessPlace struct {
	Account string `json:"account"`
	Role    Role   `json:"role"`
}

type Access struct {
	Accounts []AccessPlace `json:"accounts"`
}

// Stock is what is left of a device's key packages.
type Stock struct {
	Available  uint64 `json:"available"`
	LastResort bool   `json:"last_resort"`
}

type Taken struct {
	Account    string `json:"account"`
	Package    []byte `json:"package"`
	LastResort bool   `json:"last_resort"`
}

var (
	idPattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{96}$`)
)

// reader takes the fields of a body. The first one that does not fit is
// remembered, and the values read after it mean nothing.
type reader struct{ err error }

func (r *reader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf(format, args...)
	}
}

// fields reads an object that has no other field than these. Every field of a
// request is required: the calls that read them one by one refuse an absent
// one.
func (r *reader) fields(v any, names ...string) object {
	o, ok := v.(object)
	if !ok {
		r.fail("an object is expected")
		return object{}
	}
	if len(o) > len(names) {
		r.fail("the request has an unknown field")
	}
	return o
}

func (r *reader) text(o object, name string) string {
	s, ok := o[name].(string)
	if !ok {
		r.fail("the field %s is absent, or not a text", name)
	}
	return s
}

func (r *reader) id(o object, name string) string {
	s := r.text(o, name)
	if !idPattern.MatchString(s) {
		r.fail("the field %s is not an identifier", name)
	}
	return s
}

func (r *reader) number(o object, name string) uint64 {
	n, ok := o[name].(uint64)
	if !ok {
		r.fail("the field %s is absent, or not a number", name)
	}
	return n
}

func (r *reader) flag(o object, name string) bool {
	b, ok := o[name].(bool)
	if !ok {
		r.fail("the field %s is absent, or neither true nor false", name)
	}
	return b
}

// payload reads standard base64, padded, in its one spelling, and not empty.
func (r *reader) payload(o object, name string) []byte {
	s := r.text(o, name)
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) == 0 || base64.StdEncoding.EncodeToString(b) != s {
		r.fail("the field %s is not a payload in base64", name)
		return nil
	}
	return b
}

// body reads a request with read, and refuses it as malformed.
func body[T any](data []byte, read func(*reader, any) T) (T, error) {
	var zero T
	v, err := parseStrict(data)
	if err != nil {
		return zero, malformed(err)
	}
	r := &reader{}
	out := read(r, v)
	if r.err != nil {
		return zero, malformed(r.err)
	}
	return out, nil
}

// ParseAppend reads the body of an append.
func ParseAppend(data []byte) (Append, error) {
	return body(data, func(r *reader, v any) Append {
		o := r.fields(v, "request", "kind", "cites", "payload")
		a := Append{Request: r.id(o, "request"), Kind: Kind(r.text(o, "kind")), Payload: r.payload(o, "payload")}
		if !a.Kind.valid() {
			r.fail("the field kind names no kind")
		}
		cites := r.fields(o["cites"], "number", "digest")
		a.Cites = Position{Number: r.number(cites, "number"), Digest: r.text(cites, "digest")}
		if !digestPattern.MatchString(a.Cites.Digest) {
			r.fail("the field digest is not a digest")
		}
		return a
	})
}

// ParseCreateLog reads the body of a creation.
func ParseCreateLog(data []byte) (CreateLog, error) {
	return body(data, func(r *reader, v any) CreateLog {
		o := r.fields(v, "request", "audience")
		c := CreateLog{Request: r.id(o, "request"), Audience: Audience(r.text(o, "audience"))}
		if c.Audience != AudienceMembers && c.Audience != AudienceOrganisation {
			r.fail("the field audience names no audience")
		}
		return c
	})
}

// ParseWait reads the body of a wait.
func ParseWait(data []byte) (Wait, error) {
	return body(data, func(r *reader, v any) Wait {
		o := r.fields(v, "after")
		after, ok := o["after"].(object)
		if !ok {
			r.fail("the field after is not an object")
		}
		if len(after) == 0 || len(after) > maxWaitLogs {
			r.fail("a wait names 1 to %d logs", maxWaitLogs)
		}
		w := Wait{After: make(map[string]uint64, len(after))}
		for log := range after {
			if !idPattern.MatchString(log) {
				r.fail("a log is not an identifier")
			}
			w.After[log] = r.number(after, log)
		}
		return w
	})
}

// ParseGrant reads the body of a grant.
func ParseGrant(data []byte) (Role, error) {
	return body(data, func(r *reader, v any) Role {
		role := Role(r.text(r.fields(v, "role"), "role"))
		if role != RoleMember && role != RoleAdministrator && role != RoleShutOut {
			r.fail("the field role names no role")
		}
		return role
	})
}

// ParsePublish reads the body of a publication.
func ParsePublish(data []byte) (Publish, error) {
	return body(data, func(r *reader, v any) Publish {
		packages, ok := r.fields(v, "packages")["packages"].([]any)
		if !ok {
			r.fail("the field packages is not a list")
		}
		if len(packages) == 0 || len(packages) > maxPackages {
			r.fail("a publication holds 1 to %d packages", maxPackages)
		}
		var p Publish
		for _, v := range packages {
			o := r.fields(v, "package", "expires", "last_resort")
			p.Packages = append(p.Packages, NewPackage{
				Package: r.payload(o, "package"), Expires: r.number(o, "expires"), LastResort: r.flag(o, "last_resort"),
			})
		}
		return p
	})
}

// ParseTake reads the body of a take.
func ParseTake(data []byte) (Take, error) {
	return body(data, func(r *reader, v any) Take {
		o := r.fields(v, "request", "device")
		return Take{Request: r.id(o, "request"), Device: r.id(o, "device")}
	})
}

// ParseAfter reads the query of a read: nothing, or after=N in digits alone.
func ParseAfter(query string) (uint64, error) {
	if query == "" {
		return 0, nil
	}
	const field = "after="
	if len(query) <= len(field) || query[:len(field)] != field {
		return 0, malformed(errors.New("the query of a read is after=N"))
	}
	n, err := strictNumber(query[len(field):])
	if err != nil {
		return 0, malformed(err)
	}
	return n, nil
}

// ParseAll reads the query of a list: nothing, or all=true.
func ParseAll(query string) (bool, error) {
	switch query {
	case "":
		return false, nil
	case "all=true":
		return true, nil
	}
	return false, malformed(errors.New("the query of a list is all=true"))
}
