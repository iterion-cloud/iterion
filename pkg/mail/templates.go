package mail

import (
	"crypto/sha512"
	"fmt"
	"html/template"
	"strings"
	"time"
)

// ResetData parameterises the password-reset email.
type ResetData struct {
	// ResetURL is the SPA link carrying the one-shot token, e.g.
	// https://iterion.example.org/auth/reset?token=iar_…
	ResetURL string
	// ExpiresMinutes is the token lifetime for the copy.
	ExpiresMinutes int
}

// InviteData parameterises the invitation email.
type InviteData struct {
	TeamName string
	Role     string
	// OrgName and OrgRole are the team's parent org and the org membership
	// accepting writes there. The message names them only for a role above
	// member — the one an invitee must know they are being handed.
	OrgName string
	OrgRole string
	// AcceptURL is the SPA link carrying the invitation token.
	AcceptURL string
	// InvitedBy is a display hint (email of the inviting admin).
	InvitedBy string
}

// RenderPasswordReset builds the password-reset message for `to`.
func RenderPasswordReset(to string, d ResetData) Message {
	text := fmt.Sprintf(`Someone (hopefully you) requested a password reset for this iterion account.

Reset your password: %s

The link expires in %d minutes and can be used once. If you didn't
request this, ignore this email — your password is unchanged.`, d.ResetURL, d.ExpiresMinutes)
	html := fmt.Sprintf(`<p>Someone (hopefully you) requested a password reset for this iterion account.</p>
<p><a href="%s">Reset your password</a></p>
<p>The link expires in %d minutes and can be used once. If you didn't request this, ignore this email — your password is unchanged.</p>`,
		template.HTMLEscapeString(d.ResetURL), d.ExpiresMinutes)
	return Message{To: to, Subject: "Reset your iterion password", TextBody: text, HTMLBody: html}
}

// RenderInvitation builds the team-invitation message for `to`.
func RenderInvitation(to string, d InviteData) Message {
	by := ""
	if d.InvitedBy != "" {
		by = fmt.Sprintf(" by %s", d.InvitedBy)
	}
	orgText, orgHTML := "", ""
	if d.OrgRole == "admin" || d.OrgRole == "owner" {
		org := strings.TrimSpace(d.OrgName)
		if org == "" {
			org = "its organization"
		} else {
			org = fmt.Sprintf("its organization %q", org)
		}
		orgText = fmt.Sprintf("\n\nAccepting also makes you %s of %s: every team in it, its members and its sign-in.", d.OrgRole, org)
		orgHTML = fmt.Sprintf("<p>Accepting also makes you <b>%s</b> of %s: every team in it, its members and its sign-in.</p>\n",
			template.HTMLEscapeString(d.OrgRole), template.HTMLEscapeString(org))
	}
	text := fmt.Sprintf(`You've been invited%s to join the iterion team %q as %s.%s

Accept the invitation: %s

If you don't have an account yet, the link lets you register with
this email address.`, by, d.TeamName, d.Role, orgText, d.AcceptURL)
	html := fmt.Sprintf(`<p>You've been invited%s to join the iterion team <b>%s</b> as <b>%s</b>.</p>
%s<p><a href="%s">Accept the invitation</a></p>
<p>If you don't have an account yet, the link lets you register with this email address.</p>`,
		template.HTMLEscapeString(by), template.HTMLEscapeString(d.TeamName),
		template.HTMLEscapeString(d.Role), orgHTML, template.HTMLEscapeString(d.AcceptURL))
	return Message{To: to, Subject: fmt.Sprintf("Invitation to join %s on iterion", strings.TrimSpace(d.TeamName)), TextBody: text, HTMLBody: html}
}

// EmailChangeData parameterises the message that confirms a new account
// address, sent to that address.
type EmailChangeData struct {
	// ConfirmURL is the SPA link carrying the one-shot token, e.g.
	// https://iterion.example.org/auth/email/confirm?token=iae_…
	ConfirmURL string
	// ExpiresMinutes is the token lifetime for the copy.
	ExpiresMinutes int
}

// RenderEmailChangeConfirm builds the message asking the owner of `to` to
// confirm it as the address of their iterion account.
func RenderEmailChangeConfirm(to string, d EmailChangeData) Message {
	text := fmt.Sprintf(`Someone (hopefully you) asked to use this address for an iterion account.

Confirm this address: %s

The link expires in %d minutes and can be used once. Until it is
confirmed, the account keeps its current address. If you didn't ask
for this, ignore this email.`, d.ConfirmURL, d.ExpiresMinutes)
	html := fmt.Sprintf(`<p>Someone (hopefully you) asked to use this address for an iterion account.</p>
<p><a href="%s">Confirm this address</a></p>
<p>The link expires in %d minutes and can be used once. Until it is confirmed, the account keeps its current address. If you didn't ask for this, ignore this email.</p>`,
		template.HTMLEscapeString(d.ConfirmURL), d.ExpiresMinutes)
	return Message{To: to, Subject: "Confirm your new iterion email address", TextBody: text, HTMLBody: html}
}

// EmailChangedData parameterises the notice of an address change.
type EmailChangedData struct {
	// From and To are the account's previous and new addresses.
	From, To string
	// ByAdmin is true when a platform administrator made the change.
	ByAdmin bool
}

// RenderEmailChanged builds the notice sent to `to` — the previous address
// or, for a change an administrator made, the new one too — that the
// account's address moved from d.From to d.To.
func RenderEmailChanged(to string, d EmailChangedData) Message {
	who := "The address of your iterion account was changed"
	if d.ByAdmin {
		who = "A platform administrator changed the address of your iterion account"
	}
	text := fmt.Sprintf(`%s from %s to %s.

You now sign in with %s. If you didn't expect this change, contact your
iterion administrator.`, who, d.From, d.To, d.To)
	html := fmt.Sprintf(`<p>%s from <b>%s</b> to <b>%s</b>.</p>
<p>You now sign in with <b>%s</b>. If you didn't expect this change, contact your iterion administrator.</p>`,
		template.HTMLEscapeString(who), template.HTMLEscapeString(d.From), template.HTMLEscapeString(d.To), template.HTMLEscapeString(d.To))
	return Message{To: to, Subject: "Your iterion email address was changed", TextBody: text, HTMLBody: html}
}

// RenderFactorChanged deliberately knows neither the method nor its material.
func RenderFactorChanged(to string) Message {
	const body = "The two-factor sign-in settings on your iterion account have changed. If you did not make this change, contact your iterion administrator immediately."
	return Message{To: to, Subject: "Your iterion sign-in settings changed", TextBody: body, HTMLBody: "<p>" + body + "</p>"}
}

// PolicyWarningData is what a sign-in policy's deadline will end for one
// account. User and Scope only key the delivery.
type PolicyWarningData struct {
	User, Scope string
	Due         time.Time
	// Tokens and Devices say which kinds of credential stop.
	Tokens, Devices bool
}

// RenderPolicyWarning identifies retries of one owner, setter and due
// date without sending account, tenant or credential IDs in the message.
func RenderPolicyWarning(to string, d PolicyWarningData) Message {
	key := sha512.Sum384([]byte(fmt.Sprintf("%q/%q/%d", d.User, d.Scope, d.Due.UnixMilli())))
	what, act, subject := "A personal access token", "replace affected tokens", "personal access tokens"
	switch {
	case d.Tokens && d.Devices:
		what, act, subject = "A personal access token and an Agora device", "replace affected tokens and connect affected devices again", "personal access tokens and Agora devices"
	case d.Devices:
		what, act, subject = "An Agora device", "connect affected devices again", "Agora devices"
	}
	body := what + " on your iterion account will stop working on " + d.Due.UTC().Format("2 January 2006 at 15:04:05 UTC") + ". Sign in, complete the required authentication and " + act + " before then."
	return Message{To: to, MessageID: fmt.Sprintf("mfa-%x@iterion.invalid", key), Subject: "Review your iterion " + subject, TextBody: body, HTMLBody: "<p>" + body + "</p>"}
}

// NewDeviceData is what a new-device notice names: when the sign-in
// completed, a short client description and the network. Never a token,
// session id or secret.
type NewDeviceData struct {
	At      time.Time
	Client  string
	Network string
}

// RenderNewDeviceSignIn tells an account that a sign-in completed from a
// device it has not recognised before.
func RenderNewDeviceSignIn(to string, d NewDeviceData) Message {
	detail := "A sign-in to your iterion account completed"
	if d.Client != "" {
		detail += " from " + d.Client
	}
	if d.Network != "" {
		detail += " (network " + d.Network + ")"
	}
	body := detail + " on " + d.At.UTC().Format("2 January 2006 at 15:04:05 UTC") +
		". If this was not you, change your password and revoke your sessions in your account security settings."
	return Message{To: to, Subject: "New sign-in to your iterion account",
		TextBody: body, HTMLBody: "<p>" + template.HTMLEscapeString(body) + "</p>"}
}

// EmailOTPData parameterises a mailed one-time code: the code, when it
// stops being valid, and the key naming this send (its message id).
type EmailOTPData struct {
	Code      string
	ExpiresAt time.Time
	Key       string
}

// RenderEmailOTP builds the mail carrying a one-time sign-in code. The
// message is confidential: the log fallback never writes its body. Its id
// is derived from the send's key, never from the code.
func RenderEmailOTP(to string, d EmailOTPData) Message {
	key := sha512.Sum384([]byte(d.Key))
	expires := d.ExpiresAt.UTC().Format("15:04 UTC")
	text := fmt.Sprintf(`Your iterion verification code is %s.

It expires at %s and can be used once. If you did not try to sign in,
someone may know your password: change it in your account security
settings.`, d.Code, expires)
	html := fmt.Sprintf(`<p>Your iterion verification code is <b>%s</b>.</p>
<p>It expires at %s and can be used once. If you did not try to sign in, someone may know your password: change it in your account security settings.</p>`,
		template.HTMLEscapeString(d.Code), template.HTMLEscapeString(expires))
	return Message{To: to, MessageID: fmt.Sprintf("email-otp-%x@iterion.invalid", key), Subject: "Your iterion verification code",
		TextBody: text, HTMLBody: html, Confidential: true}
}
