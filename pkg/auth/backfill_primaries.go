package auth

import (
	"context"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func resolvedPassword(user identity.User, p *identity.AccountProvenance, claim, now time.Time, eager bool) {
	if p.PasswordStamp.Matches("password", user.PasswordHash) && p.Password.Anchors != nil {
		return
	}
	password := mfa.Credential{ID: "password", Version: p.Password.Version + 1, Method: mfa.KindPassword, Level: mfa.AAL1, Anchors: mfa.Anchors{}}
	// An eager first pass may still be seeing a pre-rollout account.
	// Once applied, a fieldless password came from an older writer.
	conservative := p.PasswordStamp != nil || !claim.IsZero() && !eager
	if user.PasswordHash != "" && conservative {
		password.Anchors = mfa.Anchors{mfa.Mail}
		if p.PasswordStamp != nil && p.Password.ID != "" {
			password.StandsFor = p.Password.CountedFor()
		}
	}
	if user.PasswordHash == "" {
		password.ID = ""
	}
	p.SetPassword(user.PasswordHash, password, now)
}

func historicLink(row identity.OIDCLink, created time.Time, anchor string) mfa.Credential {
	if row.Bound() {
		return row.Provenance.Credential.Clone()
	}
	c := mfa.Credential{ID: identity.LinkCredentialID(row.Provider, row.ProviderUserID), Version: 1,
		Method: mfa.KindLink, Level: mfa.AAL1, Provider: row.Provider, ProviderAnchor: anchor, Anchors: mfa.Anchors{}}
	if anchor != "" {
		c.Anchors = append(c.Anchors, anchor)
	}
	if row.SessionLineage == "" && row.CreatedAt.After(created) {
		c.Anchors = mfa.Union(c.Anchors, mfa.Anchors{mfa.Mail})
	}
	if row.Provenance != nil {
		prior := row.Provenance.Credential
		c.Anchors = mfa.Union(c.Anchors, prior.Anchors, mfa.Anchors{mfa.Mail})
		c.StandsFor = prior.CountedFor()
		c.Version = prior.Version + 1
		c.Unproven = true
	}
	return c
}

func (p *accountPlan) resolvePrimaries(ctx context.Context, store identity.Store, u identity.User, links []identity.OIDCLink, facts *evidence, claim, now time.Time, eager bool) (*identity.AccountProvenance, error) {
	record := u.Provenance.Clone()
	if record == nil {
		record = &identity.AccountProvenance{}
	}
	p.writers.password(record)
	resolvedPassword(u, record, claim, now, eager)
	a := mfa.Account{Providers: facts.live, Marked: record.Marked, Sticky: record.Sticky, FlagKept: record.FlagKept.Clone(), Disabled: u.Status.SignInRefused()}
	if u.PasswordHash != "" {
		a.Credentials = append(a.Credentials, record.Password.Clone())
	}
	// The non-session primaries and the sign-in audit, frozen before
	// deriving any session-written link, prevent cursor-order dependence.
	for _, l := range links {
		if l.SessionLineage == "" {
			a.Credentials = append(a.Credentials, historicLink(p.writers.link(l), u.CreatedAt, facts.anchor(l.Provider)))
		}
	}
	originals := a
	originals.Credentials = slices.DeleteFunc(slices.Clone(a.Credentials), func(c mfa.Credential) bool { return c.SessionWritten })
	capAtWrite := originals.AccountTrust()
	base := facts.signins(u.ID)
	for _, c := range originals.Credentials {
		base = mfa.Union(base, c.Anchors)
	}
	known := func(provider, subject string) bool {
		return slices.ContainsFunc(record.Links, func(c identity.LinkEntry) bool { return c.Provider == provider && c.Subject == subject })
	}
	for _, row := range links {
		eligible := p.writers.link(row)
		c := historicLink(eligible, u.CreatedAt, facts.anchor(row.Provider))
		if row.SessionLineage != "" {
			if !eligible.Bound() {
				c.AccountCap = mfa.Union(capAtWrite, c.Anchors)
				c.Anchors = mfa.Union(c.Anchors, base)
				c.SessionWritten = true
			}
			a.Credentials = append(a.Credentials, c)
		}
		next := row
		if !eligible.Bound() {
			next.Provenance = row.BindLink(c, now)
			p.stage(func(tx context.Context) error { return store.AnnotateOIDCLink(tx, row, next.Provenance) })
		}
		if !known(row.Provider, row.ProviderUserID) {
			// Every writer records the entry with its link: this one is a
			// link older than the manifest, whose birth no cursor dates.
			record.RecordLink(next, now, 0)
			if facts.source != nil {
				key := providerKey(row.Provider, c.ProviderAnchor)
				p.stage(func(tx context.Context) error {
					_, err := facts.source.Trust().EnsureOff(tx, key, now)
					return err
				})
			}
		}
	}
	if facts.source != nil {
		trust, err := p.linkTrust(ctx, facts.source.Trust(), a, record.Links)
		if err != nil {
			return nil, err
		}
		a.IdPTrust = trust
	}
	// A vanished row with a live manifest entry has no evidence of an
	// authorized removal. Keep its cap, never re-create the credential.
	var gone []string
	for _, entry := range slices.Clone(record.Links) {
		if slices.ContainsFunc(links, func(row identity.OIDCLink) bool {
			return row.Provider == entry.Provider && row.ProviderUserID == entry.Subject
		}) {
			continue
		}
		if facts.source != nil {
			protected, err := goneProtected(ctx, facts.source.Trust(), entry, record.ProtectionEndedSeq)
			if err != nil {
				return nil, err
			}
			if protected {
				gone = append(gone, identity.LinkCredentialID(entry.Provider, entry.Subject))
			}
		}
		record.RemoveLink(entry.Provider, entry.Subject, false, now)
	}
	if len(gone) > 0 {
		// The entries are consumed with this judgement, so it is written
		// with them, whatever read met them first.
		full, err := p.inventory(a)
		if err != nil {
			return nil, err
		}
		after := full.AfterGoneLinks(gone, now)
		record.Sticky, a.Sticky = after.Sticky, after.Sticky
		if p.trust.inEffect(a) {
			record.FlagKept, a.FlagKept = after.FlagKept.Clone(), after.FlagKept
			if p.trust.kept != nil {
				p.stage(func(tx context.Context) error {
					p.trust.kept(tx, u.ID)
					return nil
				})
			}
		}
	}
	if err := p.foldVoids(&a, record); err != nil {
		return nil, err
	}
	for _, entry := range record.Removed {
		if entry.CountedFor != nil {
			a.Retained = append(a.Retained, slices.Clone(entry.CountedFor))
		}
	}
	if record.StandIn == nil {
		record.StandIn = facts.signins(u.ID)
		for _, c := range a.Credentials {
			record.StandIn = mfa.Union(record.StandIn, c.Anchors)
		}
	}
	p.account = a
	return record, nil
}

func providerKey(provider, anchor string) mfa.ProviderKey { return mfa.LinkKey(provider, anchor) }

// goneProtected reports whether a vanished link protected the account: it
// carried no mail and its provider stood since the later of the link's
// birth and the last act that ended the account's protection (ADR-191
// §2). A deployment provider decision 2 refuses never protects.
func goneProtected(ctx context.Context, trust mfa.TrustStore, entry identity.LinkEntry, ended int64) (bool, error) {
	key := providerKey(entry.Provider, entry.Anchor)
	if entry.Mail || mfa.FlagRefused(key, 0, idpbind.Binding{}) {
		return false, nil
	}
	return trust.ProviderEverOn(ctx, key, max(entry.TrustFrom, ended))
}

// linkTrust builds a fresh IdPTrust map for the account's manifest links,
// the gone ones included (a vanished row whose entry the manifest still
// lists): for each, the provider's trust record read now, assessed against
// the provider's live configuration, and the entry's birth cursor. A gone
// link has no credential, so only its OnHistory is ever read.
func (p *accountPlan) linkTrust(ctx context.Context, store mfa.TrustStore, a mfa.Account, entries []identity.LinkEntry) (map[string]mfa.IdPTrust, error) {
	var out map[string]mfa.IdPTrust
	add := func(id string, key mfa.ProviderKey, from int64) error {
		if _, ok := out[id]; ok {
			return nil
		}
		t, err := p.idpTrust(ctx, store, key, from)
		if err != nil {
			return err
		}
		if out == nil {
			out = map[string]mfa.IdPTrust{}
		}
		out[id] = t
		return nil
	}
	for _, c := range a.Credentials {
		if c.Method != mfa.KindLink || c.Provider == "" {
			continue
		}
		var from int64
		for _, e := range entries {
			if identity.LinkCredentialID(e.Provider, e.Subject) == c.ID {
				from = e.TrustFrom
				break
			}
		}
		if err := add(c.ID, providerKey(c.Provider, c.ProviderAnchor), from); err != nil {
			return nil, err
		}
	}
	for _, e := range entries {
		if err := add(identity.LinkCredentialID(e.Provider, e.Subject), providerKey(e.Provider, e.Anchor), e.TrustFrom); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// idpTrust is one provider's trust as this read sees it. Flagged is the
// single trust predicate's On, read against the live configuration and
// the writers this binary knows; OnHistory holds on a record actually read
// that was ever enabled or voided.
func (p *accountPlan) idpTrust(ctx context.Context, store mfa.TrustStore, key mfa.ProviderKey, from int64) (mfa.IdPTrust, error) {
	k, err := p.keyTrust(ctx, store, key)
	if err != nil {
		return mfa.IdPTrust{}, err
	}
	rec := k.record
	plaintext := p.trust.plaintext != nil && p.trust.plaintext(key)
	return mfa.IdPTrust{
		Key: key, Issuer: rec.Binding.Issuer, Binding: rec.Binding.Digest(), Epoch: rec.Epoch,
		ChangeSeq: rec.ChangeSeq, From: from,
		Flagged:     k.state == mfa.TrustOn,
		Assessable:  p.trust.armed && p.writers.known(rec.Stamp.WrittenAt, rec.Stamp.Steps),
		OnHistory:   rec.OnHistory(),
		Family:      rec.Family,
		RequiredAMR: rec.RequiredAMR,
		TransportOK: mfa.BindingHTTPS(rec.Binding) || plaintext, PlaintextAllowed: plaintext,
	}, nil
}
