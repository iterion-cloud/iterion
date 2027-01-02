package auth

import (
	"errors"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Read the durable row under the signed lineage. A successful response
// alone cannot distinguish an opening from an unrelated legacy session.
func matrixProofs(t *testing.T, s *Service, id Identity) []mfa.Proof {
	t.Helper()
	row, ok, err := s.sessions.LiveLineageSession(t.Context(), id.UserID, id.SessionLineage)
	if err != nil || !ok || row.Assurance == nil || row.Generation != id.SessionGeneration ||
		!row.ProofStamp.Matches("session", id.UserID, id.SessionLineage) {
		t.Fatal("missing bound session")
	}
	return row.Assurance.Proofs
}

func matrixRows(t *testing.T, s *Service, id string) int {
	t.Helper()
	rows, err := s.sessions.(*MemorySessionStore).ProofRecords(t.Context(), id)
	checkRecord(t, err)
	return len(rows)
}

func matrixOpening(t *testing.T, s *Service, result LoginResult, err error, ext oidc.ExternalUser) Identity {
	t.Helper()
	id := checkSessionMatrix(t, s, result, err, "full")
	p := matrixProofs(t, s, id)
	if len(p) != 1 || !p[0].Opening || p[0].Challenge != 1 || p[0].Level != mfa.AAL1 || p[0].At.IsZero() || p[0].FactorVersion < 1 {
		t.Fatal("opening proof lost")
	}
	if ext.Provider == "" {
		if p[0].Method != mfa.KindPassword || p[0].FactorID != "password" || len(p[0].Anchors) != 0 {
			t.Fatal("registration did not prove its password")
		}
	} else if p[0].Method != mfa.KindLink || p[0].FactorID != identity.LinkCredentialID(ext.Provider, ext.Subject) || p[0].Provider != ext.Provider {
		t.Fatal("opening used a different external identity")
	}
	return id
}

func matrixInvite(t *testing.T, s *Service, owner Identity, email string) (string, identity.Invitation) {
	t.Helper()
	ctx := t.Context()
	_, err := s.CheckDerivation(ctx, owner, MintTeamToken)
	checkRecord(t, err)
	ctx = ContextWithMintVerdict(ctx, NewMintVerdict(MintTeamToken, owner.UserID))
	value, inv, err := s.CreateInvitation(ctx, InvitationRequest{Email: email, TeamID: owner.TeamID, InvitedBy: owner.UserID, Role: identity.RoleMember, OrgRole: identity.OrgRoleMember})
	checkRecord(t, err)
	return value, inv
}

// A newly created account has no factors or reset mark and its own
// primary is fresh. In this slice only refusal or a full opening is
// possible. Invitations grant a scope, never an old session's proofs.
func TestSessionMatrixRegistration(t *testing.T) {
	for _, want := range []string{"full", "none"} {
		t.Run("open/"+want, func(t *testing.T) {
			s := bootService(t, "", true)
			ctx := t.Context()
			const email = "open-matrix@example.org"
			if want == "none" {
				s.bootstrapAdminEmail = email
			}
			result, err := s.Register(ctx, email, challengeFixturePassword, "Open", "", "ua", "ip")
			if want == "none" {
				checkSessionMatrix(t, s, result, err, want)
				if _, err = s.store.GetUserByEmail(ctx, email); !errors.Is(err, identity.ErrNotFound) {
					t.Fatal("reserved address registered")
				}
				return
			}
			id := matrixOpening(t, s, result, err, oidc.ExternalUser{})
			if id.Role != identity.RoleOwner || id.TeamID == "" || id.OrgID == "" || id.Email != email || matrixRows(t, s, id.UserID) != 1 {
				t.Fatal("personal scope missing")
			}
		})

		t.Run("invited/"+want, func(t *testing.T) {
			a, b, owner, _ := memoryActPods(t)
			ctx := t.Context()
			const email = "invited-matrix@example.org"
			value, inv := matrixInvite(t, a, owner, email)
			b.signupMode = SignupInviteOnly
			address := email
			if want == "none" {
				address = "other-matrix@example.org"
			}
			result, err := b.Register(ctx, address, challengeFixturePassword, "Invited", value, "ua", "ip")
			after, readErr := a.store.GetInvitation(ctx, inv.ID)
			checkRecord(t, readErr)
			if want == "none" {
				checkSessionMatrix(t, a, result, err, want)
				if !errors.Is(err, ErrInvitationMismatch) || after.AcceptedAt != nil {
					t.Fatal("mismatch consumed invitation")
				}
				return
			}
			id := matrixOpening(t, a, result, err, oidc.ExternalUser{})
			if after.AcceptedAt == nil || after.AcceptedBy != id.UserID || id.Role != inv.Role || id.OrgRole != inv.OrgRole || id.TeamID != owner.TeamID || id.OrgID != owner.OrgID || matrixRows(t, a, id.UserID) != 1 {
				t.Fatal("invited scope missing")
			}
			again, e := b.Register(ctx, address, challengeFixturePassword, "Again", value, "ua", "ip")
			checkSessionMatrix(t, a, again, e, "none")
			if !errors.Is(e, identity.ErrInvitationUsed) || matrixRows(t, a, id.UserID) != 1 {
				t.Fatal("spent invitation opened another session")
			}
		})
	}
}

func matrixRestricted(t *testing.T, a, b *Service, admin Identity, u identity.User) Identity {
	t.Helper()
	ctx := t.Context()
	live, e := b.store.GetUser(ctx, u.ID)
	checkRecord(t, e)
	reset, e := a.ResetAccount(ctx, admin, live)
	checkRecord(t, e)
	_, e = b.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
	checkRecord(t, e)
	askReset(t, a, u)
	session, e := b.ConfirmPasswordReset(ctx, "synthetic", "other-matrix-password", "ua", "ip")
	return checkSessionMatrix(t, a, session, e, "restricted")
}

// Existing-account acceptance is a grant writer. It needs a full session
// and cannot issue a replacement, even on a successful accept.
func TestSessionMatrixAcceptExisting(t *testing.T) {
	for _, standing := range []string{"none", "restricted", "full"} {
		t.Run(standing, func(t *testing.T) {
			a, b, admin, u := memoryActPods(t)
			ctx := t.Context()
			value, inv := matrixInvite(t, a, admin, u.Email)
			var actor Identity
			switch standing {
			case "full":
				actor = signInForAct(t, a, u, challengeFixturePassword)
			case "restricted":
				actor = matrixRestricted(t, a, b, admin, u)
			}
			before := matrixRows(t, a, u.ID)
			m, err := b.AcceptInvitationForExistingUser(WithIdentity(ctx, actor), u.ID, value)
			after, e := a.store.GetInvitation(ctx, inv.ID)
			checkRecord(t, e)
			if matrixRows(t, a, u.ID) != before {
				t.Fatal("acceptance wrote a session")
			}
			row, e := a.store.GetMembership(ctx, u.ID, admin.TeamID)
			if standing != "full" {
				if err == nil || !errors.Is(e, identity.ErrNotFound) || after.AcceptedAt != nil {
					t.Fatal("grant issued without full standing")
				}
				return
			}
			checkRecord(t, err)
			checkRecord(t, e)
			if after.AcceptedBy != u.ID || row.Role != inv.Role || m.TeamID != admin.TeamID || row.Provenance == nil {
				t.Fatal("acceptance did not persist the grant")
			}
			_, e = a.CheckStanding(ctx, actor)
			checkRecord(t, e)
		})
	}
}

// A new account has no outstanding restriction. On existing accounts
// a reset mark prevents auto-linking outright, while a previously
// recorded link can still open a restricted session. An enrolled
// account must answer its challenge before receiving any credential.
// A submitter has no team grant. Its session is nevertheless full.
func TestSessionMatrixFirstExternal(t *testing.T) {
	for _, path := range []string{"global", "org", "github", "submitter", "global-link", "org-link", "org-return"} {
		auto := path == "global-link" || path == "org-link"
		returning := path == "org-return"
		org := path == "org" || path == "org-link" || returning
		outcomes := []string{"full", "none", "desktop"}
		if auto {
			outcomes = append(outcomes, "marked", "challenge")
		}
		if returning {
			outcomes = append(outcomes, "restricted", "challenge")
		}
		for _, want := range outcomes {
			t.Run(path+"/"+want, func(t *testing.T) {
				a, b, owner, u := memoryActPods(t)
				ctx := t.Context()
				ext := oidc.ExternalUser{Provider: "google", Subject: "first", Email: "first@example.org"}
				team := owner.TeamID
				if org {
					providers := orgsso.NewMemoryStore()
					a.orgSSO = providers
					row := orgsso.OrgSSOProvider{ID: "prov1", TenantID: team, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://sso.example.org", ClientID: "example", DefaultRole: identity.RoleMember, CreatedAt: a.now()}
					checkRecord(t, providers.Create(ctx, row))
					ext.Provider = row.OIDCSlug()
					history := &MemoryEvidence{Catalog: []ProviderFact{{ID: row.ID, TeamID: team, Kind: row.Kind, DefaultRole: row.DefaultRole}}}
					a.records.backfill.Evidence = history
					b.records.backfill.Evidence = history
					if auto && want != "none" {
						d := enableAutoLink(t, a)
						now := a.now()
						checkRecord(t, d.Create(ctx, orgsso.VerifiedDomain{ID: "d1", TenantID: team, Domain: orgsso.EmailDomain(u.Email), VerifiedAt: &now, CreatedAt: now}))
					} else if !auto && want == "none" {
						team = u.DefaultTeamID
					}
				} else if path == "github" || path == "submitter" {
					providers := orgsso.NewMemoryStore()
					a.orgSSO = providers
					checkRecord(t, providers.Create(ctx, orgsso.OrgSSOProvider{ID: "gh", TenantID: team, Kind: orgsso.KindGitHub, Enabled: true, AutoProvision: true, CreatedAt: a.now(), Grants: []orgsso.GitHubTeamGrant{{GitHubOrg: "acme", TeamSlug: "eng", Role: identity.RoleMember, Verified: true}}}))
					ext = githubExt("first")
					if want != "none" {
						if path == "submitter" {
							a.githubUngrantedPolicy = GitHubUngrantedSubmitter
						} else {
							ext.Groups = []string{"acme/*", "acme/eng"}
						}
					}
				} else if auto && want != "none" {
					a.trustedAutoLinkProviders = map[string]struct{}{ext.Provider: {}}
				} else if !auto && want == "none" {
					a.signupMode = SignupInviteOnly
				}
				var before int
				if auto || returning {
					ext.Email = u.Email
					if returning {
						linkFixture(t, a, signInForAct(t, a, u, challengeFixturePassword), ext)
					}
					switch want {
					case "marked", "restricted":
						matrixRestricted(t, a, b, owner, u)
					case "challenge":
						completeEnrollment(t, b, signInForAct(t, a, u, challengeFixturePassword))
					}
					before = matrixRows(t, a, u.ID)
				}

				var result LoginResult
				var err error
				if want == "desktop" {
					var d DesktopLogin
					if org {
						d, err = a.LoginWithExternalForOrgDesktop(ctx, ext, team, "prov1", "ua", "ip")
					} else {
						d, err = a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
					}
					checkRecord(t, err)
					if d.Primary == nil || d.Primary.FactorID != identity.LinkCredentialID(ext.Provider, ext.Subject) || d.Root.ID == "" || d.UserID == "" || matrixRows(t, b, d.UserID) != before {
						t.Fatal("desktop handoff issued or lost a credential")
					}
					result, err = b.RedeemDesktopLogin(ctx, d, "ua", "ip")
				} else if org {
					result, err = a.LoginWithExternalForOrg(ctx, ext, team, "prov1", "ua", "ip")
				} else {
					result, err = a.LoginWithExternal(ctx, ext, "ua", "ip")
				}
				if want == "none" || want == "challenge" || want == "marked" {
					checkSessionMatrix(t, b, result, err, "none")
					if want == "challenge" && !errors.Is(err, ErrSecondFactor) {
						t.Fatalf("expected a pending challenge, got %v", err)
					}
					if want == "marked" && !errors.Is(err, ErrLinkRequiresConsent) {
						t.Fatal("marked account accepted automatic linking")
					}
					if auto || returning {
						if matrixRows(t, b, u.ID) != before {
							t.Fatal("refusal wrote a session")
						}
					} else if _, err = b.store.GetUserByEmail(ctx, ext.Email); !errors.Is(err, identity.ErrNotFound) {
						t.Fatal("refused callback created an account")
					}
					return
				}
				var id Identity
				if want == "restricted" {
					id = checkSessionMatrix(t, b, result, err, want)
				} else {
					id = matrixOpening(t, b, result, err, ext)
				}
				if matrixRows(t, b, id.UserID) != before+1 || (auto || returning) && id.UserID != u.ID {
					t.Fatal("wrong session owner or count")
				}
				switch {
				case org:
					anchor := mfa.ProviderAnchor(owner.OrgID, ext.Provider)
					if id.TeamID != owner.TeamID || id.OrgID != owner.OrgID || !matrixProofs(t, b, id)[0].Anchors.Contains(anchor) {
						t.Fatal("wrong organization or anchor")
					}
				case path == "submitter":
					if id.TeamID != "" || id.OrgID != "" {
						t.Fatal("submitter granted a team")
					}
				case path == "github":
					if id.TeamID != owner.TeamID || id.Role != identity.RoleMember {
						t.Fatal("incorrect GitHub grant")
					}
				case !auto:
					if id.TeamID == "" || id.Role != identity.RoleOwner {
						t.Fatal("personal team missing")
					}
				}
			})
		}
	}
}

func matrixReplacement(t *testing.T, s *Service, before Identity, session *LoginResult, err error, want string, initial []mfa.Proof, first bool) {
	t.Helper()
	if session == nil {
		t.Fatalf("missing replacement session, error %v", err)
	}
	after := checkSessionMatrix(t, s, *session, err, want)
	if before.SessionLineage == after.SessionLineage || after.SessionGeneration != before.SessionGeneration+1 || before.UserID != after.UserID || before.TeamID != after.TeamID {
		t.Fatal("replacement forked or reused the old lineage")
	}
	expectEnded(t, s, before)
	proofs := matrixProofs(t, s, after)
	if first {
		if len(proofs) != len(initial)+1 || proofs[len(initial)].Method != mfa.KindTOTP || proofs[len(initial)].Challenge <= initial[len(initial)-1].Challenge {
			t.Fatal("first enrollment lost its new proof")
		}
		proofs = proofs[:len(initial)]
	}
	if !reflect.DeepEqual(proofs, initial) {
		t.Fatal("replacement changed the inherited proof")
	}
}

// Replacement carries the caller's actual proofs. A reset mark can
// restrict that result when the designated primary changed versions.
// First enrollment clears the mark and adds a held proof, so without
// a later binding policy it can only fail or replace with full standing.
func TestSessionMatrixReplacement(t *testing.T) {
	for _, want := range []string{"full", "restricted", "none"} {
		t.Run("password/"+want, func(t *testing.T) {
			a, b, _, u := memoryActPods(t)
			password := challengeFixturePassword
			if want == "restricted" {
				a, u = unmanagedPasswordFixture(t, true)
				b = a
				password = initialPassword
			}
			ctx := t.Context()
			id := signInForAct(t, a, u, password)
			if want == "full" {
				id = completeEnrollment(t, b, id)
			}
			proofs := matrixProofs(t, b, id)
			if want == "none" {
				password = "wrong-password"
			}
			result, err := a.ChangePassword(WithIdentity(ctx, id), u.ID, password, replacementPassword, "ua", "ip")
			if want == "none" {
				checkSessionMatrix(t, b, result, err, want)
				if !errors.Is(err, ErrInvalidCredentials) {
					t.Fatal("wrong password did not fail authentication")
				}
				_, err = b.CheckStanding(ctx, id)
				checkRecord(t, err)
				return
			}
			matrixReplacement(t, b, id, &result, err, want, proofs, false)
		})
		t.Run("remove/"+want, func(t *testing.T) {
			a, b, _, u := memoryActPods(t)
			ctx := t.Context()
			id := completeEnrollment(t, a, signInForAct(t, b, u, challengeFixturePassword))
			proofs := matrixProofs(t, b, id)
			held, err := b.ListFactors(ctx, id)
			checkRecord(t, err)
			var otp, batch string
			for _, c := range held {
				switch c.Method {
				case mfa.KindTOTP:
					otp = c.ID
				case mfa.KindRecovery:
					batch = c.ID
				}
			}
			if otp == "" || batch == "" {
				t.Fatal("incomplete enrollment")
			}
			midway, err := a.RemoveFactor(ctx, id, batch, "ua", "ip")
			checkRecord(t, err)
			if midway.Session != nil || factorCount(t, b, u.ID) != 1 {
				t.Fatal("non-final removal issued a replacement")
			}
			if want == "restricted" {
				// The operator has declared this account. Its actual password
				// cannot be designated by the newly configured verifier.
				b.bootstrapAdminEmail = u.Email
				b.bootstrapAdminPassword = "unrelated-declaration"
			}
			if want == "none" {
				signOutEverywhere(t, a, id)
			}
			result, err := b.RemoveFactor(ctx, id, otp, "ua", "ip")
			if want == "none" {
				if err == nil || result.Session != nil || factorCount(t, a, u.ID) != 1 {
					t.Fatal("stale removal committed")
				}
				return
			}
			matrixReplacement(t, a, id, result.Session, err, want, proofs, false)
			if factorCount(t, a, u.ID) != 0 {
				t.Fatal("last factor still present")
			}
		})
	}

	for _, want := range []string{"full", "none"} {
		t.Run("enroll/"+want, func(t *testing.T) {
			a, b, _, u := memoryActPods(t)
			id, _, finish := heldEnrollment(t, a, u)
			proofs := matrixProofs(t, b, id)
			if want == "none" {
				signOutEverywhere(t, b, id)
			}
			result, err := finish()
			if want == "none" {
				if err == nil || result.Session != nil || len(result.Codes) != 0 || factorCount(t, b, u.ID) != 0 {
					t.Fatal("stale enrollment committed")
				}
				return
			}
			matrixReplacement(t, b, id, result.Session, err, want, proofs, true)
		})
	}
}

// A password replacement takes only its caller's links to the new
// generation. A different signed-in device also loses its session.
func TestSessionMatrixReplacementLinks(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	ctx := t.Context()
	actor := signInForAct(t, a, u, challengeFixturePassword)
	other := signInForAct(t, b, u, challengeFixturePassword)
	own := oidc.ExternalUser{Provider: "google", Subject: "own", Email: u.Email}
	separate := oidc.ExternalUser{Provider: "github", Subject: "separate", Email: u.Email}
	linkFixture(t, a, actor, own)
	linkFixture(t, b, other, separate)
	initial := matrixProofs(t, b, actor)
	result, err := a.ChangePassword(WithIdentity(ctx, actor), u.ID, challengeFixturePassword, replacementPassword, "ua", "ip")
	matrixReplacement(t, b, actor, &result, err, "full", initial, false)
	expectEnded(t, b, other)
	next, err := b.signer.Verify(result.AccessToken)
	checkRecord(t, err)
	moved, err := b.store.GetOIDCLink(ctx, own.Provider, own.Subject)
	checkRecord(t, err)
	if moved.SessionLineage != next.SessionLineage || moved.WriterGeneration != next.SessionGeneration || !moved.Bound() {
		t.Fatal("own link lost during password replacement")
	}
	unchanged, err := b.store.GetOIDCLink(ctx, separate.Provider, separate.Subject)
	if !errors.Is(err, identity.ErrNotFound) && (err != nil || unchanged.SessionLineage != other.SessionLineage || unchanged.WriterGeneration != other.SessionGeneration) {
		t.Fatal("another device's link moved to this replacement")
	}
}
