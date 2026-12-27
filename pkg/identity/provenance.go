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

func (p *AccountProvenance) RecordLink(l OIDCLink, at time.Time) {
	c := l.Provenance.Credential
	entry := LinkEntry{Provider: l.Provider, Subject: l.ProviderUserID, Anchor: c.ProviderAnchor,
		CountedFor: c.CountedFor(), Mail: c.Anchors.Contains(mfa.Mail), WrittenAt: at}
	for i, old := range p.Links {
		if old.Provider == entry.Provider && old.Subject == entry.Subject {
			p.Links[i] = entry
			return
		}
	}
	p.Links = append(p.Links, entry)
}

// RemoveLink records the absence before the row can disappear. An
// unauthorized removal retains its contribution to account trust.
func (p *AccountProvenance) RemoveLink(provider, subject string, authorized bool, at time.Time) {
	for i, old := range p.Links {
		if old.Provider != provider || old.Subject != subject {
			continue
		}
		if !authorized {
			old.RemovedAt = StampProvenance(at, "removal", provider, subject)
			p.Removed = append(p.Removed, old)
		}
		p.Links = slices.Delete(p.Links, i, i+1)
		return
	}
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
