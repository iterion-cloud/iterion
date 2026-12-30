package mfa

import (
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// ProviderKey names a provider's trust record: "platform:<slug>" for a
// deployment provider, "org:<org>/<slug>" for an org provider. Every key of
// a trust record, an evidence or a reopen is built here.
type ProviderKey string

// DeploymentKey is the key of the deployment-level connector slug.
func DeploymentKey(slug string) ProviderKey { return ProviderKey("platform:" + slug) }

// OrgKey is the key of an org's provider, the same string as its anchor.
func OrgKey(orgID, slug string) ProviderKey { return ProviderKey(ProviderAnchor(orgID, slug)) }

// LinkKey is the trust key of a link to provider: its org anchor for an
// org provider, the deployment key otherwise.
func LinkKey(provider, anchor string) ProviderKey {
	if anchor != "" {
		return ProviderKey(anchor)
	}
	return DeploymentKey(provider)
}

// Parse splits k. deployment reports a platform key; ok is false for a key
// of neither form, an unknown anchor included.
func (k ProviderKey) Parse() (orgID, slug string, deployment, ok bool) {
	if slug, found := strings.CutPrefix(string(k), "platform:"); found {
		return "", slug, true, slug != "" && !strings.Contains(slug, "/")
	}
	if !orgAnchor(string(k)) {
		return "", "", false, false
	}
	orgID, slug, _ = strings.Cut(strings.TrimPrefix(string(k), "org:"), "/")
	return orgID, slug, false, true
}

// RowState is what the provider's configuration says of the provider.
// The zero value is no row state: it never reads as present.
type RowState uint8

const (
	_ RowState = iota
	// RowPresent: the org row, or the deployment connector, exists.
	RowPresent
	// RowAbsent: an org row is missing without a slice-6 delete.
	RowAbsent
	// RowDeleted: a slice-6 delete removed the org row.
	RowDeleted
	// RowGitHub: the org row is a GitHub team gate (KindGitHub).
	RowGitHub
)

// refusedIssuers are the issuers decision 2 refuses, in the Issuer form
// (model.py VOID_FLAG_ISSUERS).
var refusedIssuers = []string{"https://accounts.google.com", "accounts.google.com", "https://github.com"}

// FlagRefused is decision 2 (ADR-191 L147-152, L1301): a flag on the
// deployment-level Google or GitHub connector, on an org's GitHub team gate,
// or on any binding at Google's or GitHub's issuer neither protects nor
// counts. Refusing a destination reads it on the live binding; judging
// protection reads it on the stored one, through Stood.
func FlagRefused(key ProviderKey, row RowState, b idpbind.Binding) bool {
	if key == DeploymentKey("google") || key == DeploymentKey("github") || row == RowGitHub {
		return true
	}
	issuer := idpbind.Issuer(b.Issuer)
	if !strings.Contains(issuer, "://") {
		issuer = idpbind.LowerASCII(issuer)
	}
	return slices.Contains(refusedIssuers, issuer)
}

// ProviderTrust is a provider's trust record (ADR-191 §6). Records are
// inserted off by EnsureOff and never deleted: a provider's trust history
// outlives the provider. A slice-1 document decodes off and unbound.
//
// Invariants (TestTrustStoreConformance, TestTrustEpochSingleWriter):
//   - B1 an epoch names one observed binding;
//   - B2 nothing stands (Enabled, RequiredAMR, Family, an accepted reopen)
//     on an unobserved record;
//   - B3 every write of Binding, Epoch, Enabled, RequiredAMR or Family
//     moves Revision; LinkSeq alone does not;
//   - B4 bumpEpoch is the only epoch writer;
//   - B6 bumpEpoch clears Enabled with the settings, so nothing stands
//     across an epoch;
//   - VS1 0 < VoidSeq ≤ ChangeSeq exactly when Voids > 0;
//   - VS4 Voids moves only on a Void of a record that stood.
type ProviderTrust struct {
	Key     ProviderKey `bson:"_id"`
	Enabled bool        `bson:"enabled"`
	// CreatedAt and LastEnabled keep their slice-1 meaning. LastDisabled is
	// written only when a flag that stood goes off.
	CreatedAt    time.Time  `bson:"created_at"`
	LastEnabled  time.Time  `bson:"last_enabled,omitempty"`
	LastDisabled time.Time  `bson:"last_disabled,omitempty"`
	RequiredAMR  [][]string `bson:"required_amr,omitempty"`
	Family       Family     `bson:"family,omitempty"`
	// Binding is stored, not only digested; the zero value is unbound.
	Binding       idpbind.Binding `bson:"binding,omitempty"`
	BindingDigest string          `bson:"binding_digest,omitempty"`
	// Epoch moves only by bumpEpoch: a void, a rebind or a delete, never a
	// flag toggle or a settings edit.
	Epoch int64 `bson:"epoch,omitempty"`
	// ChangeSeq is the sequence of the key's last TrustChange.
	ChangeSeq int64 `bson:"change_seq,omitempty"`
	// Voids counts the voids of a record that stood. LastVoided is for
	// display only and never compared.
	Voids      int64     `bson:"voids,omitempty"`
	LastVoided time.Time `bson:"last_voided,omitempty"`
	// VoidSeq is the sequence of the TrustChange the last Void logged.
	VoidSeq int64 `bson:"void_seq,omitempty"`
	// LinkSeq fences the provider's link population; it never moves
	// Revision, so link traffic does not starve a fenced void.
	LinkSeq int64 `bson:"link_seq,omitempty"`
	// Revision is the compare-and-set of every trust write.
	Revision int64 `bson:"revision,omitempty"`
	// Stamp records the steps the writing binary knew.
	Stamp FactorStamp `bson:"stamp,omitempty"`
}

// Exists reports whether the record was read from the store.
func (r ProviderTrust) Exists() bool { return r.Key != "" }

// Stood reports whether the record's flag stands: Enabled on a stored
// binding decision 2 does not refuse.
func (r ProviderTrust) Stood() bool { return r.Enabled && !FlagRefused(r.Key, RowPresent, r.Binding) }

// OnHistory reports a record that was ever enabled or voided; never an
// absent one.
func (r ProviderTrust) OnHistory() bool {
	return r.Exists() && (r.Enabled || !r.LastEnabled.IsZero() || r.Voids > 0)
}

// settingsStand reports whether anything bumpEpoch clears is set
// (TestSettingsStandCoversBumpEpoch).
func (r ProviderTrust) settingsStand() bool {
	return r.Enabled || len(r.RequiredAMR) > 0 || r.Family != ""
}

func (r ProviderTrust) clone() ProviderTrust {
	r.RequiredAMR = cloneAMR(r.RequiredAMR)
	r.Stamp.Steps = slices.Clone(r.Stamp.Steps)
	return r
}

func cloneAMR(amr [][]string) [][]string {
	if amr == nil {
		return nil
	}
	out := make([][]string, len(amr))
	for i, set := range amr {
		out[i] = slices.Clone(set)
	}
	return out
}

// bumpEpoch is the only statement that changes Epoch (B4). It clears the
// flag with the settings (B6): every caller (a void, a rebind, a delete,
// a re-point) leaves nothing standing across the epoch, and an act that
// restates a setting applies it after. Every evidence verified at the old
// epoch, and the reopen bound to it, stop counting.
func bumpEpoch(r *ProviderTrust) {
	r.Epoch++
	r.RequiredAMR = nil
	r.Family = ""
	r.Enabled = false
}

// Retired is r, whose flag stands, once its provider is deleted: off, in an
// epoch where nothing stands.
func (r ProviderTrust) Retired(at time.Time) ProviderTrust {
	next := r.clone()
	next.LastDisabled = at
	bumpEpoch(&next)
	return next
}

// AssessState is the single trust predicate's answer.
type AssessState uint8

const (
	// TrustAbsent: no record. Off for a live link, on for a gone link.
	TrustAbsent AssessState = iota
	// TrustOn: the flag stands on a binding the live source confirms.
	TrustOn
	// TrustVoidPending: the flag stood but the live source invalidates
	// its binding. Multi-factor reads it as off at once; protection reads
	// it as kept until the void is materialized.
	TrustVoidPending
	// TrustOff: anything else.
	TrustOff
)

// Live is what a source currently says of a provider: an org row, the
// deployment's configuration, or a discovery.
type Live struct {
	Binding idpbind.Binding
	// Full holds for a discovery, which observes the JWKS too.
	Full bool
	Row  RowState
	// Authoritative holds for an org row, or its absence, read in the act's
	// transaction, and for a deployment key on a server whose OIDC registry
	// holds the connector; never offline.
	Authoritative bool
}

func (l Live) observed() bool { return l.Full && l.Binding.JWKSObserved }

// bound is the binding a writer stores from l: the JWKS component only
// when a discovery observed it.
func (l Live) bound() idpbind.Binding {
	if l.observed() {
		return l.Binding
	}
	return l.Binding.Config()
}

// matches compares the stored binding with l: in full for a discovery, on
// the configured part otherwise. A live whose configured part is unbound
// confirms nothing.
func (r ProviderTrust) matches(l Live) bool {
	if !l.Binding.Config().Bound() {
		return false
	}
	if l.observed() {
		return r.Binding.Digest() == l.Binding.Digest()
	}
	return r.Binding.Config().Digest() == l.Binding.Config().Digest()
}

// WriterCheck reports whether a writer stamp's steps cover every capability
// claimed by its time (WithWriterCheck's shape).
type WriterCheck func(written time.Time, steps []string) bool

// Assessment is Assess's answer. Materialize is the void a writer or an
// authoritative reader commits for a VoidPending record; nil otherwise.
type Assessment struct {
	State       AssessState
	Materialize *BindingOutcome
}

// Assess is the single trust predicate. A nil known is no writer check:
// no stamp is known, so nothing reads On. A flag that stands on an OIDC
// binding is void once the row is a GitHub team gate, as when the row is
// gone; one set on a gate, which has no binding, never stood.
func (r ProviderTrust) Assess(live Live, known WriterCheck, recordsArmed bool) Assessment {
	if !r.Exists() {
		return Assessment{State: TrustAbsent}
	}
	if !r.Stood() || live.Row == RowGitHub && !r.Binding.Config().Bound() {
		return Assessment{State: TrustOff}
	}
	writerKnown := known != nil && known(r.Stamp.WrittenAt, r.Stamp.Steps)
	if live.Row != RowPresent || !r.Binding.JWKSObserved || !writerKnown || !r.matches(live) {
		a := Assessment{State: TrustVoidPending}
		if live.Authoritative {
			switch live.Row {
			case RowAbsent, RowGitHub:
				a.Materialize = &BindingOutcome{Kind: OutcomeVoid, Cause: CauseRowAbsent}
			case RowPresent:
				if out := decideNormalize(r, live); out.Kind == OutcomeVoid {
					a.Materialize = &out
				}
			}
		}
		return a
	}
	if !recordsArmed {
		return Assessment{State: TrustOff}
	}
	return Assessment{State: TrustOn}
}

// OutcomeKind is what a binding decision writes.
type OutcomeKind uint8

const (
	// OutcomeUnchanged writes nothing.
	OutcomeUnchanged OutcomeKind = iota
	// OutcomeAdopt writes the binding only.
	OutcomeAdopt
	// OutcomeRebind writes the binding under a new epoch; no void counted.
	OutcomeRebind
	// OutcomeVoid ends a flag that stood: a new epoch, Voids counted.
	OutcomeVoid
)

// BindingCause is why a binding decision writes.
type BindingCause string

const (
	CauseConfigMoved        BindingCause = "config_moved"
	CauseJWKSMoved          BindingCause = "jwks_moved"
	CauseUnobserved         BindingCause = "unobserved"
	CauseUnobservedSettings BindingCause = "unobserved_settings"
	CauseRowAbsent          BindingCause = "row_absent"
	CauseOrgPurged          BindingCause = "org_purged"
)

// BindingOutcome is a binding decision.
type BindingOutcome struct {
	Kind  OutcomeKind
	Cause BindingCause
}

// voidOr voids a record that stood, and otherwise answers otherwise; an
// unchanged outcome carries no cause.
func voidOr(stood bool, cause BindingCause, otherwise OutcomeKind) BindingOutcome {
	switch {
	case stood:
		return BindingOutcome{OutcomeVoid, cause}
	case otherwise == OutcomeUnchanged:
		return BindingOutcome{}
	}
	return BindingOutcome{otherwise, cause}
}

// decideNormalize is the writers' binding decision, applied by every record
// writer before its own change in the same compare-and-set. Every void
// test reads Stood, never raw Enabled: a flag set on a decision-2 binding
// never stood, so moving it voids nothing.
func decideNormalize(prev ProviderTrust, live Live) BindingOutcome {
	stood, bound := prev.Stood(), prev.Binding.Bound()
	switch {
	case !bound && !live.Binding.Config().Bound():
		// Nothing to bind to; whatever stands cannot stand on nothing.
		if prev.settingsStand() {
			return voidOr(stood, CauseConfigMoved, OutcomeRebind)
		}
		return BindingOutcome{}
	case !bound || prev.Binding.Config() != live.Binding.Config():
		// (a) a move onto a refused issuer included.
		if bound {
			return voidOr(stood, CauseConfigMoved, OutcomeRebind)
		}
		if !prev.settingsStand() {
			return BindingOutcome{OutcomeAdopt, CauseConfigMoved}
		}
		return voidOr(stood, CauseConfigMoved, OutcomeRebind)
	case live.observed() && prev.Binding.JWKSObserved && prev.Binding.JWKS != live.Binding.JWKS:
		// (b)
		return voidOr(stood, CauseJWKSMoved, OutcomeRebind)
	case live.observed() && !prev.Binding.JWKSObserved:
		// (c) both answers that leave something standing fail closed.
		switch {
		case !prev.settingsStand():
			return BindingOutcome{OutcomeAdopt, CauseUnobserved}
		case stood:
			return BindingOutcome{OutcomeVoid, CauseUnobserved}
		default:
			return BindingOutcome{OutcomeRebind, CauseUnobservedSettings}
		}
	}
	// (d) a Config-only live with the Config equal, or the full binding
	// equal: the stored JWKS is kept.
	return BindingOutcome{}
}

// decideObserve is the observers' binding decision (I5′): an observation
// current for its source writes only to void a record that stood, to rebind
// an observed record that did not stand on a JWKS move, or to rebind a
// record that did not stand on a Config move while something stands. It
// voids exactly when decideNormalize does (TestObserveVoidIffNormalizeVoid)
// and never adopts (B2).
func decideObserve(prev ProviderTrust, live Live, reopened bool) BindingOutcome {
	stood := prev.Stood()
	switch {
	case !prev.Binding.Bound():
		// (o1)
		return voidOr(stood, CauseConfigMoved, OutcomeUnchanged)
	case prev.Binding.Config() != live.Binding.Config():
		// (o4)
		if stood || prev.settingsStand() || reopened {
			return voidOr(stood, CauseConfigMoved, OutcomeRebind)
		}
		return BindingOutcome{}
	case !live.observed():
		// (o2) a Config-only live equal on the Config.
		return BindingOutcome{}
	case !prev.Binding.JWKSObserved:
		// (o5)
		return voidOr(stood, CauseUnobserved, OutcomeUnchanged)
	case prev.Binding.JWKS != live.Binding.JWKS:
		// (o3)
		return voidOr(stood, CauseJWKSMoved, OutcomeRebind)
	}
	// (o2) a discovery equal in full on an observed record.
	return BindingOutcome{}
}

// ObserveOutcome is the outcome an observation of live writes on prev: an
// observer's pre-check, which opens no transaction when it is Unchanged.
func ObserveOutcome(prev ProviderTrust, live Live, reopened bool) BindingOutcome {
	return decideObserve(prev, live, reopened)
}

// directOutcome is a purge's or an absent row's void, applied without an
// observation: Void if the flag stood, Rebind if settings stand.
func directOutcome(prev ProviderTrust, cause BindingCause) BindingOutcome {
	switch {
	case prev.Stood():
		return BindingOutcome{OutcomeVoid, cause}
	case prev.settingsStand():
		return BindingOutcome{OutcomeRebind, cause}
	}
	return BindingOutcome{}
}

// applyOutcome returns prev with out applied under the binding l names.
// The writer moves Revision and records the change sequences.
func applyOutcome(prev ProviderTrust, l Live, out BindingOutcome, now time.Time) ProviderTrust {
	next := prev.clone()
	switch out.Kind {
	case OutcomeUnchanged:
		return next
	case OutcomeAdopt:
	case OutcomeRebind:
		bumpEpoch(&next)
	case OutcomeVoid:
		next.LastDisabled, next.LastVoided = now, now
		next.Voids++
		bumpEpoch(&next)
	}
	next.Binding = l.bound()
	return next
}

// normalize is decideNormalize applied: the writers' binding decision.
func normalize(prev ProviderTrust, live Live, now time.Time) (ProviderTrust, BindingOutcome) {
	out := decideNormalize(prev, live)
	return applyOutcome(prev, live, out, now), out
}

// Normalize is the binding decision a trust write applies before its own
// change, and the record it leaves.
func Normalize(prev ProviderTrust, live Live, now time.Time) (ProviderTrust, BindingOutcome) {
	return normalize(prev, live, now)
}

// observe is decideObserve applied: the observers' binding decision.
func observe(prev ProviderTrust, live Live, reopened bool, now time.Time) (ProviderTrust, BindingOutcome) {
	out := decideObserve(prev, live, reopened)
	return applyOutcome(prev, live, out, now), out
}

// MaterializeBinding's log cause for an outcome.
func outcomeCause(out BindingOutcome) TrustCause {
	switch {
	case out.Cause == CauseOrgPurged:
		return TrustCausePurge
	case out.Kind == OutcomeVoid:
		return TrustCauseVoid
	}
	return TrustCauseRebind
}
