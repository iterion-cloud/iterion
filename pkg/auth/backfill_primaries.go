package auth

import (
	"context"
	"slices"
	"time"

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
	a := mfa.Account{Providers: facts.live, Marked: record.Marked, Sticky: record.Sticky, Disabled: u.Status.SignInRefused()}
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
			record.RecordLink(next, now)
			if facts.source != nil {
				key := providerKey(row.Provider, c.ProviderAnchor)
				p.stage(func(tx context.Context) error {
					_, err := facts.source.Trust().EnsureOff(tx, key, now)
					return err
				})
			}
		}
	}
	// A vanished row with a live manifest entry has no evidence of an
	// authorized removal. Keep its cap, never re-create the credential.
	for _, entry := range slices.Clone(record.Links) {
		if slices.ContainsFunc(links, func(row identity.OIDCLink) bool {
			return row.Provider == entry.Provider && row.ProviderUserID == entry.Subject
		}) {
			continue
		}
		if !entry.Mail && facts.source != nil {
			// No trust change can stand before idp-trust is armed, so the
			// whole log reads as today: an absent record is on.
			wasOn, err := facts.source.Trust().ProviderEverOn(ctx, providerKey(entry.Provider, entry.Anchor), 0)
			if err != nil {
				return nil, err
			}
			if wasOn {
				record.Sticky = true
				a.Sticky = true
			}
		}
		record.RemoveLink(entry.Provider, entry.Subject, false, now)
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

func providerKey(provider, anchor string) mfa.ProviderKey {
	if anchor != "" {
		return mfa.ProviderKey(anchor)
	}
	return mfa.DeploymentKey(provider)
}
