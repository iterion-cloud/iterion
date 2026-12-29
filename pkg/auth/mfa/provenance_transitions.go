package mfa

import "slices"

// AfterReset is the credentials part of an administrator or offline
// reset. The caller also ends sessions and, once armed, advances the PAT
// floor and commits the marking with the new pending password.
func (a Account) AfterReset(password Credential, recordsArmed bool) Account {
	password = Credential{
		ID: password.ID, Version: password.Version, Method: KindPassword,
		Level: AAL1, Anchors: Anchors{}, Designated: recordsArmed,
	}
	credentials := []Credential{password}
	visited(len(a.Credentials))
	for _, c := range a.Credentials {
		if c.Method == KindLink {
			credentials = append(credentials, c.Clone())
		}
	}
	a.Credentials = credentials
	a.Marked = recordsArmed
	a.Sticky = false
	a.FlagKept = nil
	return a
}

// AfterEnrollment is applied to the pre-act snapshot. A first enrolment
// adds its first batch, clears the reset marking, and freezes the status
// of older session links in the same commit as the raised session and
// PAT floors. A later enrolment does not replace an existing batch.
func (a Account) AfterEnrollment(factor, batch Credential) Account {
	first := !a.Enrolled()
	visited(len(a.Credentials))
	a.Credentials = slices.Clone(a.Credentials)
	if first {
		visited(len(a.Credentials))
		for i, c := range a.Credentials {
			if c.Method == KindLink && c.SessionWritten {
				a.Credentials[i].Unproven = true
			}
		}
		a.Credentials = append(a.Credentials, batch.Clone())
		a.Marked = false
		a.FlagKept = nil
	}
	a.Credentials = append(a.Credentials, factor.Clone())
	return a
}

// RotatedPassword carries forward the designated version's provenance on
// forced rotation, including the trust cap of a password marked mail.
// A password that a replaced bootstrap verifier recognizes never inherits
// the right to prove a first enrolment.
func (c Credential) RotatedPassword(version int64, replaced bool) Credential {
	next := c.Clone()
	next.Version = version
	next.Designated = c.Designated && !replaced
	return next
}
