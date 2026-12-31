package identity

import (
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// ProvenanceStamp binds the fields a writer annotated. The digest detects
// an older binary changing those fields without knowing the annotation.
// A rewrite that preserves the credential keeps the original steps and time.
type ProvenanceStamp struct {
	Steps   []string             `bson:"steps" json:"-"`
	At      time.Time            `bson:"at" json:"-"`
	Binding [sha512.Size384]byte `bson:"binding" json:"-"`
}

const RecordsStep = mfa.RecordsStep

func StampProvenance(at time.Time, fields ...string) *ProvenanceStamp {
	return &ProvenanceStamp{At: at.UTC().Truncate(time.Millisecond), Steps: mfa.WriterSteps(), Binding: provenanceDigest(fields)}
}

func provenanceDigest(fields []string) [sha512.Size384]byte {
	h := sha512.New384()
	var size [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write([]byte(field))
	}
	var digest [sha512.Size384]byte
	h.Sum(digest[:0])
	return digest
}

func (s *ProvenanceStamp) Matches(fields ...string) bool {
	return s != nil && !s.At.IsZero() && slices.Contains(s.Steps, RecordsStep) && s.Binding == provenanceDigest(fields)
}

func (s *ProvenanceStamp) Clone() *ProvenanceStamp {
	if s == nil {
		return nil
	}
	out := *s
	out.Steps = slices.Clone(s.Steps)
	return &out
}

// AccountProvenance is deliberately separate from login and status
// timestamps. A missing annotation, an absent password, and a password
// annotated with the empty set have distinct meanings.
type AccountProvenance struct {
	// Present only between the transactional terminal mark and anonymization.
	ErasureRevoked    bool             `bson:"erasure_revoked,omitempty" json:"-"`
	BootstrapVerifier string           `bson:"bootstrap_verifier,omitempty" json:"-"`
	ReplacedVerifiers []string         `bson:"replaced_verifiers,omitempty" json:"-"`
	Password          mfa.Credential   `bson:"password" json:"-"`
	PasswordStamp     *ProvenanceStamp `bson:"password_stamp,omitempty" json:"-"`
	PlatformRole      *ProvenanceStamp `bson:"platform_role,omitempty" json:"-"`
	Marked            bool             `bson:"marked" json:"-"`
	Sticky            bool             `bson:"sticky" json:"-"`
	StandIn           mfa.Anchors      `bson:"stand_in" json:"-"`
	Links             []LinkEntry      `bson:"links" json:"-"`
	Removed           []LinkEntry      `bson:"removed" json:"-"`
	// ProtectionEndedSeq is the shared sequence at the last act that ended
	// the account's protection; zero when none did. A vanished link protected
	// the account only if its provider stood since the later of its birth and
	// this cursor.
	ProtectionEndedSeq int64 `bson:"protection_ended_seq,omitempty" json:"-"`
	// FlagKept is the reset path the account's first enrolment owes. Read it
	// through mfa.Account.ResetPath: the links it names may lift it.
	FlagKept *mfa.KeptFlag `bson:"flag_kept,omitempty" json:"-"`
	// TrustSeen holds the committed voids the loss state absorbed, sorted by
	// provider key: a map would decode in a random order and miss the exact
	// compare-and-set of the provenance.
	TrustSeen []mfa.TrustMark `bson:"trust_seen,omitempty" json:"-"`
}

// LinkEntry retains account trust across an unauthorized removal. A
// writer changes this manifest in the same commit as the link itself.
type LinkEntry struct {
	Anchor     string           `bson:"anchor"`
	Provider   string           `bson:"provider"`
	Subject    string           `bson:"subject"`
	CountedFor mfa.Anchors      `bson:"counted_for"`
	Mail       bool             `bson:"mail"`
	WrittenAt  time.Time        `bson:"written_at"`
	RemovedAt  *ProvenanceStamp `bson:"removed_at,omitempty"`
	// TrustFrom is the link's birth cursor: the provider trust record's
	// ChangeSeq read in the transaction that wrote the entry. A dated trust
	// change replays onto the link only when its sequence is above it.
	TrustFrom int64 `bson:"trust_from,omitempty"`
}

func cloneEntries(in []LinkEntry) []LinkEntry {
	out := slices.Clone(in)
	for i, c := range out {
		out[i].CountedFor = slices.Clone(c.CountedFor)
		out[i].RemovedAt = c.RemovedAt.Clone()
	}
	return out
}

func (p *AccountProvenance) Clone() *AccountProvenance {
	if p == nil {
		return nil
	}
	out := *p
	out.ReplacedVerifiers = slices.Clone(p.ReplacedVerifiers)
	out.Password = p.Password.Clone()
	out.PasswordStamp = p.PasswordStamp.Clone()
	out.PlatformRole = p.PlatformRole.Clone()
	out.StandIn = slices.Clone(p.StandIn)
	out.Links = cloneEntries(p.Links)
	out.Removed = cloneEntries(p.Removed)
	out.FlagKept = p.FlagKept.Clone()
	out.TrustSeen = slices.Clone(p.TrustSeen)
	return &out
}

// SetPassword records a credential write. A re-seal uses RebindPassword.
func (p *AccountProvenance) SetPassword(hash string, c mfa.Credential, now time.Time) {
	p.Password = c.Clone()
	p.Password.Anchors = mfa.Union(c.Anchors)
	p.PasswordStamp = StampProvenance(now, "password", hash)
}

func (p *AccountProvenance) RebindPassword(before, after string) bool {
	if p == nil || !p.PasswordStamp.Matches("password", before) {
		return false
	}
	p.PasswordStamp = p.PasswordStamp.Clone()
	p.PasswordStamp.Binding = provenanceDigest([]string{"password", after})
	return true
}

func (p *AccountProvenance) SetPlatformRole(value bool, now time.Time) {
	p.PlatformRole = StampProvenance(now, "platform_role", strconv.FormatBool(value))
}

// EffectivePlatformRole evaluates the current flag using the first
// claim's immutable snapshot only until a role writer has annotated it.
func (p *AccountProvenance) EffectivePlatformRole(flag, claimed, inSnapshot bool) bool {
	if !flag {
		return false
	}
	if p == nil || p.PlatformRole == nil {
		return !claimed || inSnapshot
	}
	return p.PlatformRole.Matches("platform_role", "true")
}

// LinkCredentialID names the provider identity without embedding the IdP subject.
func LinkCredentialID(provider, subject string) string {
	digest := provenanceDigest([]string{"link", provider, subject})
	return "link:" + hex.EncodeToString(digest[:])
}

func (l OIDCLink) Bound() bool {
	p := l.Provenance
	return p != nil && p.Credential.Anchors != nil && p.Credential.ID == LinkCredentialID(l.Provider, l.ProviderUserID) &&
		p.Stamp.Matches("link", l.UserID, l.Provider, l.ProviderUserID)
}

// BindLink is used both by sign-in writers and by the migration.
func (l OIDCLink) BindLink(c mfa.Credential, at time.Time) *LinkProvenance {
	c = c.Clone()
	c.ID = LinkCredentialID(l.Provider, l.ProviderUserID)
	c.Method = mfa.KindLink
	c.Level = mfa.AAL1
	c.Provider = l.Provider
	c.Anchors = mfa.Union(c.Anchors)
	return &LinkProvenance{Credential: c, Stamp: StampProvenance(at, "link", l.UserID, l.Provider, l.ProviderUserID)}
}

// linkEntry is what a link's credential contributes to account trust.
func linkEntry(l OIDCLink) LinkEntry {
	c := l.Provenance.Credential
	return LinkEntry{Provider: l.Provider, Subject: l.ProviderUserID, Anchor: c.ProviderAnchor,
		CountedFor: c.CountedFor(), Mail: c.Anchors.Contains(mfa.Mail)}
}

func (p *AccountProvenance) linkIndex(provider, subject string) int {
	return slices.IndexFunc(p.Links, func(e LinkEntry) bool { return e.Provider == provider && e.Subject == subject })
}

// LinkEntry is a copy of the link's manifest entry, nil when the manifest
// does not list it.
func (p *AccountProvenance) LinkEntry(provider, subject string) *LinkEntry {
	i := -1
	if p != nil {
		i = p.linkIndex(provider, subject)
	}
	if i < 0 {
		return nil
	}
	return &cloneEntries(p.Links[i : i+1])[0]
}

// RecordLink records a link's birth: at, for display, and from, the birth
// cursor (LinkEntry.TrustFrom).
func (p *AccountProvenance) RecordLink(l OIDCLink, at time.Time, from int64) {
	entry := linkEntry(l)
	entry.WrittenAt, entry.TrustFrom = at, from
	p.RestoreLink(entry)
}

// NarrowLink rewrites the contribution of a recorded link whose anchors
// narrowed. Re-anchoring writes no link, so the entry keeps its birth. It
// reports whether the manifest lists the link.
func (p *AccountProvenance) NarrowLink(l OIDCLink) bool {
	i := p.linkIndex(l.Provider, l.ProviderUserID)
	if i < 0 {
		return false
	}
	entry := linkEntry(l)
	entry.WrittenAt, entry.TrustFrom = p.Links[i].WrittenAt, p.Links[i].TrustFrom
	p.Links[i] = entry
	return true
}

// RestoreLink writes an entry back as it was, its birth included.
func (p *AccountProvenance) RestoreLink(entry LinkEntry) {
	entry = cloneEntries([]LinkEntry{entry})[0]
	if i := p.linkIndex(entry.Provider, entry.Subject); i >= 0 {
		p.Links[i] = entry
		return
	}
	p.Links = append(p.Links, entry)
}

// Mark protects the account until its first enrolment, which its designated
// password proves in place of any reset path left. A marking already there
// is left as it stands, so a reconcile that confirms it writes nothing.
func (p *AccountProvenance) Mark() {
	if !p.Marked {
		p.Marked, p.FlagKept = true, nil
	}
}

// RemoveLink records the absence before the row can disappear. An
// unauthorized removal retains its contribution to account trust.
func (p *AccountProvenance) RemoveLink(provider, subject string, authorized bool, at time.Time) {
	i := p.linkIndex(provider, subject)
	if i < 0 {
		return
	}
	if old := p.Links[i]; !authorized {
		old.RemovedAt = StampProvenance(at, "removal", provider, subject)
		p.Removed = append(p.Removed, old)
	}
	p.Links = slices.Delete(p.Links, i, i+1)
}

type LinkProvenance struct {
	Flow       string           `bson:"flow,omitempty" json:"-"`
	Credential mfa.Credential   `bson:"credential" json:"-"`
	Stamp      *ProvenanceStamp `bson:"stamp" json:"-"`
}

func (p *LinkProvenance) Clone() *LinkProvenance {
	if p == nil {
		return nil
	}
	return &LinkProvenance{Flow: p.Flow, Credential: p.Credential.Clone(), Stamp: p.Stamp.Clone()}
}

type GrantProvenance struct {
	Anchors mfa.Anchors      `bson:"anchors" json:"-"`
	Stamp   *ProvenanceStamp `bson:"stamp" json:"-"`
}

func (p *GrantProvenance) Clone() *GrantProvenance {
	if p == nil {
		return nil
	}
	return &GrantProvenance{Anchors: slices.Clone(p.Anchors), Stamp: p.Stamp.Clone()}
}

func NewGrantProvenance(role string, at time.Time, anchors ...mfa.Anchors) *GrantProvenance {
	return &GrantProvenance{Anchors: mfa.Union(anchors...), Stamp: StampProvenance(at, "grant", role)}
}

// A current grant retains its own anchors. A legacy role rewrite keeps
// them too, plus the migration's reconstruction and the mailbox.
func (p *GrantProvenance) Resolve(role string, migrated mfa.Anchors) mfa.Anchors {
	if p == nil {
		return mfa.Union(migrated)
	}
	if p.Anchors != nil && p.Stamp.Matches("grant", role) {
		return mfa.Union(p.Anchors)
	}
	return mfa.Union(p.Anchors, migrated, mfa.Anchors{mfa.Mail})
}
