package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// CredentialKind names the kind of stored credential whose plaintext an
// opener handed out. The vocabulary is closed: each kind is one record type
// with its own `last_used_at` field and one marker in the UseLedger.
type CredentialKind string

const (
	CredentialGenericSecret CredentialKind = "generic_secret"
	CredentialAPIKey        CredentialKind = "api_key"
	CredentialOAuth         CredentialKind = "oauth_credential"
	CredentialForgeConn     CredentialKind = "forge_connection"
	CredentialConnection    CredentialKind = "connection"
	CredentialForgeOAuthApp CredentialKind = "forge_oauth_app"
	CredentialWebhook       CredentialKind = "webhook"
	CredentialOrgSSO        CredentialKind = "org_sso_provider"
)

// CredentialUse names one stored credential whose plaintext was handed out:
// its kind, its record id, and the tenant the record lives in (the marker
// writes under the record's own tenant, never the reader's — a pool-lent or
// platform key lives elsewhere than the run that reads it).
type CredentialUse struct {
	Kind     CredentialKind
	ID       string
	TenantID string
}

// UseRecorder records that a stored credential's plaintext was handed out.
// Every opener that hands out a stored credential's plaintext takes one and
// calls it after the opening succeeded (and after any refusal the opener
// applies): a refused or failed opening hands nothing out and records
// nothing. RecordUse never fails the reader — see UseLedger.
type UseRecorder interface {
	RecordUse(ctx context.Context, use CredentialUse)
}

// ErrNoUseRecorder is returned by an opener called without a UseRecorder: an
// opening that would leave no trace is refused rather than served.
var ErrNoUseRecorder = errors.New("secrets: no credential use recorder: refusing to open a stored credential without recording its use")

// CheckUseRecorder refuses a nil recorder, naming the credential the caller
// was about to open. Openers call it BEFORE opening, so a missing recorder
// refuses before any plaintext exists.
func CheckUseRecorder(uses UseRecorder, kind CredentialKind, id string) error {
	if uses == nil {
		return fmt.Errorf("%w (%s %s)", ErrNoUseRecorder, kind, id)
	}
	return nil
}

// UseMarker writes `last_used_at = at` on one credential record. A record
// that no longer exists is not an error.
type UseMarker func(ctx context.Context, use CredentialUse, at time.Time) error

// CredentialUseThrottle is the shortest interval between two `last_used_at`
// writes for one credential on one replica: a hot reader (a webhook lane, an
// App key minting every forge call) writes at most once per interval, and the
// recorded time is at most this stale.
const CredentialUseThrottle = time.Minute

// credentialUseWriteTimeout bounds one marker write: the reader waits at
// most this long on a slow store, once per CredentialUseThrottle.
const credentialUseWriteTimeout = 5 * time.Second

// credentialUsePruneAt is the throttle table size past which entries older
// than the throttle are dropped (they no longer throttle anything).
const credentialUsePruneAt = 4096

// UseLedger is the UseRecorder of a process: it throttles per credential and
// writes through the marker of the credential's kind.
//
// A use is telemetry: a failed write is logged and the reader is served
// anyway. This is the one place a store failure does not fail the caller —
// refusing a webhook delivery or a run because `last_used_at` could not be
// written would turn an observability outage into a service outage.
type UseLedger struct {
	markers map[CredentialKind]UseMarker
	logger  *iterlog.Logger
	now     func() time.Time

	throttle UseThrottle
}

// UseThrottle is the ledger's per-process write limit. Its zero value is
// ready for use. A second instance keeps the runner's fingerprint stamps
// independent of the opener's per-row stamps.
type UseThrottle struct {
	mu   sync.Mutex
	last map[CredentialUse]time.Time
}

// NewUseLedger builds a ledger over the given markers. A kind without a
// marker is not served by this process; recording one is logged as an error
// (a wiring defect), never silently dropped. A nil logger logs to stderr at
// the environment's level: a failed write is never silent.
func NewUseLedger(logger *iterlog.Logger, markers map[CredentialKind]UseMarker) *UseLedger {
	if logger == nil {
		logger = iterlog.NewFromEnv(os.Stderr)
	}
	m := make(map[CredentialKind]UseMarker, len(markers))
	for k, v := range markers {
		if v != nil {
			m[k] = v
		}
	}
	return &UseLedger{markers: m, logger: logger, now: time.Now}
}

// SetClock replaces the ledger's clock (tests).
func (l *UseLedger) SetClock(now func() time.Time) { l.now = now }

// RecordUse writes the use unless the same credential was written less than
// CredentialUseThrottle ago by this ledger. The write runs on a context
// detached from the reader's cancellation and bounded by
// credentialUseWriteTimeout.
func (l *UseLedger) RecordUse(ctx context.Context, use CredentialUse) {
	key := CredentialUse{Kind: use.Kind, ID: use.ID}
	now := l.now().UTC()
	err := l.throttle.Record(key, now, func() error {
		mark, ok := l.markers[use.Kind]
		if !ok {
			return errUnknownMarker
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), credentialUseWriteTimeout)
		defer cancel()
		return mark(wctx, use, now)
	})
	if errors.Is(err, errUnknownMarker) {
		l.logger.Error("secrets: no last_used_at marker wired for credential kind %q (id %s): its use is not recorded", use.Kind, use.ID)
	} else if err != nil {
		l.logger.Warn("secrets: record last_used_at of %s %s (tenant %q): %v", use.Kind, use.ID, use.TenantID, err)
	}
}

var errUnknownMarker = errors.New("unknown credential use marker")

// Record reserves the interval before the write, so concurrent uses cannot
// race through. An out-of-order attempt cannot backdate a newer stamp.
func (l *UseThrottle) Record(key CredentialUse, now time.Time, mark func() error) error {
	l.mu.Lock()
	if prev, ok := l.last[key]; ok && now.Sub(prev) < CredentialUseThrottle {
		l.mu.Unlock()
		return nil
	}
	if l.last == nil {
		l.last = make(map[CredentialUse]time.Time)
	}
	l.last[key] = now
	if len(l.last) > credentialUsePruneAt {
		for k, t := range l.last {
			if now.Sub(t) >= CredentialUseThrottle {
				delete(l.last, k)
			}
		}
	}
	l.mu.Unlock()
	err := mark()
	if err != nil {
		// Retry on the next use unless a later writer took over.
		l.mu.Lock()
		if t, ok := l.last[key]; ok && t.Equal(now) {
			delete(l.last, key)
		}
		l.mu.Unlock()
	}
	return err
}

// NewSecretStoresUseLedger is a ledger over this package's stores — the
// recorder of a component that reads its credentials from these stores and
// was handed no process-wide one. A nil store wires no marker for its kind.
func NewSecretStoresUseLedger(logger *iterlog.Logger, generic GenericSecretStore, apiKeys ApiKeyStore, oauth OAuthStore) *UseLedger {
	markers := map[CredentialKind]UseMarker{}
	if generic != nil {
		markers[CredentialGenericSecret] = GenericSecretUseMarker(generic)
	}
	if apiKeys != nil {
		markers[CredentialAPIKey] = ApiKeyUseMarker(apiKeys)
	}
	if oauth != nil {
		markers[CredentialOAuth] = OAuthUseMarker(oauth)
	}
	return NewUseLedger(logger, markers)
}

// PendingUses holds the uses an opening records until its caller has applied
// a refusal the opener cannot know (a pasted-token policy, an origin
// binding): Commit forwards them to the recorder it was built over once the
// plaintext is actually handed on, and a refused opening is simply never
// committed. A function that builds one commits it in the same body
// (internal/sweep/forgeegress).
type PendingUses struct {
	to   UseRecorder
	mu   sync.Mutex
	uses []CredentialUse
}

// NewPendingUses buffers uses bound for to; a nil to is refused like an
// opener refuses one.
func NewPendingUses(to UseRecorder) (*PendingUses, error) {
	if to == nil {
		return nil, ErrNoUseRecorder
	}
	return &PendingUses{to: to}, nil
}

// RecordUse buffers use.
func (p *PendingUses) RecordUse(_ context.Context, use CredentialUse) {
	p.mu.Lock()
	p.uses = append(p.uses, use)
	p.mu.Unlock()
}

// Commit forwards every buffered use to the bound recorder and empties the
// buffer.
func (p *PendingUses) Commit(ctx context.Context) {
	p.mu.Lock()
	uses := p.uses
	p.uses = nil
	p.mu.Unlock()
	for _, u := range uses {
		p.to.RecordUse(ctx, u)
	}
}
