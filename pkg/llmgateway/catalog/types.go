// Package catalog is what the LLM gateway knows before a call: the providers
// it may call, the public models it serves and the keys it issued (ADR-196,
// decisions 2, 4, 9 and 10). The gateway reads it on every call, so a change
// applies to the next one; only the administration writes it, except a
// suspension.
package catalog

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

var (
	// ErrNotFound means the catalog has no such entry.
	ErrNotFound = errors.New("catalog: not found")
	// ErrConflict means the entry changed since it was read, or exists already.
	ErrConflict = errors.New("catalog: the entry changed since it was read")
	// ErrSecretTaken refuses a key one of whose secrets another key has.
	ErrSecretTaken = errors.New("catalog: another key has this secret")
	// ErrRepeated refuses a second key for one request.
	ErrRepeated = errors.New("catalog: this request created a key already")
	// ErrInvalid means a Put refused what it was given, which says why.
	ErrInvalid = errors.New("catalog: not a valid entry")
	// ErrRevoked refuses an edit of a revoked key.
	ErrRevoked = errors.New("catalog: the key is revoked")
)

// ErrAlone means the primary recorded a suspension and no majority did: it
// stops the target now, and an election can lose it.
var ErrAlone = errors.New("catalog: only the primary has the suspension")

// Provider is one account at a company that serves models.
type Provider struct {
	ID string `bson:"_id"`
	// Rev is the revision that was read, here and in Model and Key. A Put takes
	// it to know that nothing changed since; zero creates.
	Rev  int64  `bson:"rev"`
	Name string `bson:"name"`
	// BaseURL is where /v1/chat/completions is appended, unless it ends in /v1
	// already. The sealed key is bound to it: moving the provider to another
	// address takes the key again.
	BaseURL string `bson:"base_url"`
	// Sealed is the provider's key; Last4 names it on a screen.
	Sealed []byte `bson:"sealed"`
	Last4  string `bson:"last4,omitempty"`
	// Enabled lets calls go to it.
	Enabled bool `bson:"enabled"`
	// Orgs are the organizations it serves; empty serves all of them.
	Orgs []string `bson:"orgs,omitempty"`
	// FailuresUnbilled is the administrator's word that a call it fails (5xx)
	// costs nothing. Without it such a call counts what was held. Certify
	// believes it of a provider that refuses a call past its window with a 5xx.
	FailuresUnbilled bool `bson:"failures_unbilled,omitempty"`
}

// Model is a public name and what serves it.
type Model struct {
	Name    string `bson:"_id"`
	Rev     int64  `bson:"rev"`
	Enabled bool   `bson:"enabled"`
	// Targets are tried in order. The first version calls only the first.
	Targets []Target `bson:"targets"`
}

// OutputField is the request field in which a target reads its output cap.
type OutputField string

const (
	MaxTokens           OutputField = "max_tokens"
	MaxCompletionTokens OutputField = "max_completion_tokens"
)

// Images is what a target does with an image.
type Images string

const (
	// ImagesRefused is the zero value: a call with an image is refused.
	ImagesRefused Images = ""
	// ImagesInWindow counts an image in the window's tokens, so a call with one
	// holds the whole window. It is also the administrator's word, as every price
	// is, that the provider bills nothing else for an image: no answer says so.
	ImagesInWindow Images = "window"
)

// Target is one model of one provider, with what bounds the cost of a call.
type Target struct {
	Provider string `bson:"provider"`
	// Upstream is the model's id at the provider, sent as it is.
	Upstream string `bson:"upstream"`
	// Window is how many tokens the input and the output of a call may add up
	// to: the provider refuses more. MaxOutput bounds the output, reasoning
	// included.
	Window    int         `bson:"window"`
	MaxOutput int         `bson:"max_output"`
	Output    OutputField `bson:"output_field"`
	Efforts   []string    `bson:"efforts,omitempty"`
	Images    Images      `bson:"images,omitempty"`
	// Allowance is what the chat template adds to the bytes received.
	Allowance Allowance `bson:"allowance"`
	Prices    Prices    `bson:"prices"`
	// Certified is the digest of the target the certification ran on. A target
	// that changed since, or never passed, serves nothing, nor does one that a
	// later certification found out, which empties it.
	Certified string `bson:"certified,omitempty"`
	// CertifiedAt is when a target of the model last passed: its name may have
	// served since.
	CertifiedAt time.Time `bson:"certified_at,omitempty"`
}

// Allowance is a number of tokens: Base once, PerItem for each message and
// each tool.
type Allowance struct {
	Base    int `bson:"base"`
	PerItem int `bson:"per_item"`
}

// Prices are micro-euros per million tokens, before tax. A nil price is
// unknown, and a target with an unknown price serves nothing; zero is a price
// somebody wrote.
type Prices struct {
	Input  *ledger.Micros `bson:"input"`
	Cached *ledger.Micros `bson:"cached"`
	Output *ledger.Micros `bson:"output"`
}

// Rates are known prices.
type Rates struct {
	Input  ledger.Micros `bson:"input"`
	Cached ledger.Micros `bson:"cached"`
	Output ledger.Micros `bson:"output"`
}

// Usage is what a provider says a call used, in tokens. Input includes Cached;
// Output includes reasoning.
type Usage struct {
	Input  int `bson:"input"`
	Cached int `bson:"cached"`
	Output int `bson:"output"`
}

// Key is one gateway key. What it may spend and which models it may call are
// the settings of its holder in the ledger.
type Key struct {
	ID   string `bson:"_id"`
	Rev  int64  `bson:"rev"`
	Name string `bson:"name,omitempty"`
	// Request names the request that created it, once per team: the same one
	// again creates nothing.
	Request string `bson:"request,omitempty"`
	// Digests are the SHA-384 of its secrets, in hexadecimal: two while a
	// rotation leaves the former one valid for a time.
	Digests []Digest `bson:"digests"`
	Last4   string   `bson:"last4,omitempty"`
	// Org and Team own it. Org is the organization the team belongs to in
	// iterion: whoever writes a key reads it from the team, never from a request,
	// since a team's budget is one whatever its keys say. Member or Bot, one at
	// most, is who uses it.
	Org    string `bson:"org"`
	Team   string `bson:"team"`
	Member string `bson:"member,omitempty"`
	Bot    string `bson:"bot,omitempty"`

	// Disabled turns it off until somebody turns it on again; Revoked is for
	// good. Whether its owner still has access is the ledger's to say.
	Disabled *ledger.Mark `bson:"disabled,omitempty"`
	Revoked  *ledger.Mark `bson:"revoked,omitempty"`
	// Expires is when it stops working; zero never.
	Expires time.Time `bson:"expires,omitempty"`
	Created time.Time `bson:"created"`
	By      string    `bson:"by,omitempty"`
}

// Owner selects keys. An empty field selects them all; Member and Bot are read
// within Team.
type Owner struct{ Org, Team, Member, Bot string }

// Digest is one secret of a key. Until is when it stops working; zero never.
type Digest struct {
	Sum   string    `bson:"sum"`
	Until time.Time `bson:"until,omitempty"`
}

// Suspension takes a target out of service after a call that used more than
// was held for it. The gateway adds it, only the administration removes it.
type Suspension struct {
	// ID is Target.Digest.
	ID      string    `bson:"_id"`
	Model   string    `bson:"model"`
	Attempt string    `bson:"attempt"`
	At      time.Time `bson:"at"`
	// Writes counts how often it was recorded: another overrun raises it, and so
	// does a repetition. Suspend ignores the one it is given.
	Writes int64 `bson:"writes"`
}

// Rate is how many dollars one euro buys. The gateway counts in euros and never
// reads it: the prices iterion is told of are in dollars (ADR-196, decision 11).
type Rate struct {
	Rev int64 `bson:"rev"`
	// USD is in millionths of a dollar. Zero is a rate nobody wrote.
	USD ledger.Micros `bson:"usd"`
	At  time.Time     `bson:"at"`
	By  string        `bson:"by,omitempty"`
}

// The states of a certification. One that runs past its lease was interrupted,
// and nothing starts it again.
const (
	CertificationRuns        = "running"
	CertificationPassed      = "passed"
	CertificationFailed      = "failed"
	CertificationInterrupted = "interrupted"
)

// Certification is the last one of a model: who asked for it, how far it is and
// how it ended. What it proved is Target.Certified, not this.
type Certification struct {
	Model string `bson:"_id"`
	Rev   int64  `bson:"rev"`
	// Token names this run: a process that finds another one lost its lease.
	Token string `bson:"token"`
	// Digest is the target it runs on, at Provider.
	Digest   string `bson:"digest"`
	Provider string `bson:"provider"`
	State    string `bson:"state"`
	// Lease is until when a run holds, unless it says so again.
	Lease time.Time `bson:"lease"`
	// Done of Calls were made, and cost Spent. Most is what they may cost.
	Done  int           `bson:"done"`
	Calls int           `bson:"calls"`
	Spent ledger.Micros `bson:"spent"`
	Most  ledger.Micros `bson:"most"`
	// Why it failed.
	Why     string    `bson:"why,omitempty"`
	Started time.Time `bson:"started"`
	Ended   time.Time `bson:"ended,omitempty"`
	By      string    `bson:"by,omitempty"`
}

// StateAt is the state of c at now.
func (c Certification) StateAt(now time.Time) string {
	if c.State == CertificationRuns && !now.Before(c.Lease) {
		return CertificationInterrupted
	}
	return c.State
}

// Reader is what the gateway needs of the catalog. Every method reads the
// primary: a key disabled a moment ago is refused. An absent entry is
// ErrNotFound; any other error means the catalog did not answer.
type Reader interface {
	// KeyByDigest returns the key one of whose secrets has this digest,
	// disabled, expired or not: Key.Refuses judges it.
	KeyByDigest(ctx context.Context, sum string) (Key, error)
	Model(ctx context.Context, name string) (Model, error)
	// Models returns every model, by name.
	Models(ctx context.Context) ([]Model, error)
	Provider(ctx context.Context, id string) (Provider, error)
	Suspended(ctx context.Context, digest string) (bool, error)
	// Suspend records s once; a target already suspended keeps the first. It
	// returns nil once a majority has it, and ErrAlone when only the primary
	// does.
	Suspend(ctx context.Context, s Suspension) error
}

// Store is the catalog as the administration sees it. Each Put validates its
// entry and replaces it whole if its revision is still the one that was read,
// and returns ErrConflict otherwise. After any other error it may have been
// written, and the entry is read again.
type Store interface {
	Reader
	PutProvider(ctx context.Context, p Provider) error
	PutModel(ctx context.Context, m Model) error
	// PutKey never writes on a revoked key: ErrRevoked. A second key of the team
	// for the same request is ErrRepeated.
	PutKey(ctx context.Context, k Key) error
	// StopKey disables a key, or revokes it, whatever its revision, and moves
	// the revision: an edit in flight finds a conflict.
	StopKey(ctx context.Context, id string, m ledger.Mark, forGood bool) error

	Key(ctx context.Context, id string) (Key, error)
	KeyByRequest(ctx context.Context, team, request string) (Key, error)
	// Keys returns the keys of o whose id follows after, in order, limit at
	// most, all for zero.
	Keys(ctx context.Context, o Owner, after string, limit int) ([]Key, error)
	// KeysByID returns the keys among ids that exist, revoked or not.
	KeysByID(ctx context.Context, ids []string) (map[string]Key, error)
	// DropKeys deletes the keys of an organization that is gone.
	DropKeys(ctx context.Context, org string) error
	// Providers and Suspensions return them all, by id.
	Providers(ctx context.Context) ([]Provider, error)
	Suspensions(ctx context.Context) ([]Suspension, error)
	// Unsuspend puts a target back in service if its suspension is still s, as it was
	// read. An overrun recorded since makes it ErrConflict.
	Unsuspend(ctx context.Context, s Suspension) error

	// Rate returns the exchange rate, the zero one if nobody wrote it.
	Rate(ctx context.Context) (Rate, error)
	PutRate(ctx context.Context, r Rate) error
	// Certifications returns the last one of each model, by name.
	Certifications(ctx context.Context) ([]Certification, error)
	Certification(ctx context.Context, model string) (Certification, error)
	PutCertification(ctx context.Context, c Certification) error
}
