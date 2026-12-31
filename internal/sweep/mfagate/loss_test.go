package mfagate

import (
	"fmt"
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

const judgeSymbol = service + "writeProtectionLoss"

// protectionRemovers take a source of protection away: an SSO link, its
// manifest entry, a second factor or a recovery batch. Each is a method of
// the store interface or of one of its twins.
var protectionRemovers = map[string][]string{
	identity: {"RemoveLink", "DeleteOIDCLink", "DeleteSessionOIDCLinks"},
	mfa:      {"RemoveFactor", "RemoveRecovery", "DeleteByUser"},
}

// removal is how a function that takes a source of protection away answers
// for the loss without judging it.
type removal struct {
	reason string
	// through hands the judgement to the callers: each reference to the
	// function is then a removal site itself.
	through bool
}

// unjudgedRemovers are the functions that take a source of protection away,
// or write the sticky protection, without calling writeProtectionLoss.
var unjudgedRemovers = map[string]removal{
	"auth.Service.unlink":                  {"the row removal of one unlink", true},
	"auth.Service.RemoveAllSSOLinks":       {"the row removals of an act that ends every link", true},
	"auth.Service.RemoveSessionSSOLinks":   {"the row removals of an act that ends the links sessions wrote", true},
	"auth.Service.RemoveFlowSSOLink":       {"the row removal of a link callback's undo", true},
	"auth.Service.removeMintedLinks":       {"the row removals of endMinted", true},
	"auth.Service.endBootstrap":            {"the endings of a bootstrap act", true},
	"auth.Service.planBootstrap":           {"it plans the removals; writeBootstrap judges them in the transaction", false},
	"auth.accountPlan.resolvePrimaries":    {"it judges a vanished link in the read that consumes its entry, and writes both together", false},
	"auth.lossState.write":                 {"it writes the state foldVoids judged", false},
	"auth.Service.FinishTOTP":              {"the first enrolment protects the account: it clears what an act kept", false},
	"auth.Service.reset":                   {"an administrator's reset marks the account and starts its protection over", false},
	"auth.Service.beginErasure":            {"an erased account signs in nowhere", false},
	"auth.Service.finishErasure":           {"an erased account signs in nowhere", false},
	"auth.Service.sweepAccountGrants":      {"an erased account signs in nowhere", false},
	"auth.Service.UndoLinkWrite":           {"without records: no provenance to judge", false},
	"auth.Service.UnlinkExternal":          {"without records: no provenance to judge", false},
	"auth.Service.removeReusedSSOLinks":    {"without records: no provenance to judge", false},
	"auth.Service.endMinted":               {"without records: no provenance to judge", false},
	"mfa.PreparedVerification.consumeCode": {"the last recovery code: applyProofChanges judges it in the same commitProof", false},
}

// accountGiven are the functions that judge a loss on an account a caller
// read in the same transaction, each with that read.
var accountGiven = map[string]string{
	"auth.Service.RemoveFactor":      "changeFactor reads it through factorAuthority in the transaction that applies the change",
	"auth.Service.settleLosses":      "takeSources reads each account in the same transaction, before the act writes the provider's trust record",
	"auth.Service.applyProofChanges": "the committing evaluation's account, read by the answer's own transaction",
}

type removalSite struct {
	file, name, what string
	stack            []ast.Node
}

// lossSites is what p does with an account's sources of protection.
type lossSites struct {
	// removals refer to a protection remover, to a function that hands the
	// judgement to its callers, or write AccountProvenance.Sticky.
	removals []removalSite
	// judges call (*auth.Service).writeProtectionLoss, by the function they
	// stand in.
	judges map[ast.Node][]removalSite
}

func readLossSites(p *modtypes.Package) lossSites {
	out := lossSites{judges: map[ast.Node][]removalSite{}}
	walkStacks(p, func(file, name string, stack []ast.Node) {
		site := func(what string) removalSite { return removalSite{file, name, what, slices.Clone(stack)} }
		switch n := stack[len(stack)-1].(type) {
		case *ast.CallExpr:
			if fn := callee(p.Info, n.Fun); fn != nil && symbol(fn) == judgeSymbol {
				in := innermost(stack)
				out.judges[in] = append(out.judges[in], site("judges a loss"))
			}
		case *ast.SelectorExpr:
			fn, ok := p.Info.Uses[n.Sel].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Signature().Recv() == nil {
				return
			}
			handed := unjudgedRemovers[strings.TrimPrefix(symbol(fn), "pkg/")].through
			if handed || slices.Contains(protectionRemovers[fn.Pkg().Path()], fn.Name()) {
				out.removals = append(out.removals, site(fn.Name()))
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr); ok && provenanceField(p.Info, sel) == "AccountProvenance.Sticky" {
					out.removals = append(out.removals, site("writes Sticky"))
				}
			}
		}
	})
	return out
}

// lossViolations lists the removals of p that no judgement answers for, and
// the judgements made on an account their transaction did not read. used
// collects the listed functions met.
func lossViolations(p *modtypes.Package, used map[string]bool) []string {
	var out []string
	sites := readLossSites(p)
	facts := runs(p, service+"facts")
	for _, r := range sites.removals {
		if r.name == strings.TrimPrefix(judgeSymbol, "pkg/") {
			continue
		}
		if _, listed := unjudgedRemovers[r.name]; listed {
			used[r.name] = true
			continue
		}
		judges := sites.judges[innermost(r.stack)]
		if len(judges) == 0 {
			out = append(out, fmt.Sprintf("%s: %s %s and judges no loss", r.file, r.name, r.what))
			continue
		}
		if _, given := accountGiven[r.name]; !given && !dominated(r.stack, nil, facts) {
			out = append(out, fmt.Sprintf("%s: %s %s before it reads the account", r.file, r.name, r.what))
		}
	}
	for _, judges := range sites.judges {
		for _, j := range judges {
			if _, given := accountGiven[j.name]; given {
				used[j.name] = true
			} else if !dominated(j.stack, nil, facts) {
				out = append(out, fmt.Sprintf("%s: %s %s on an account it did not read", j.file, j.name, j.what))
			}
		}
	}
	slices.Sort(out)
	return out
}

// TestEveryRemoverJudgesLoss: an act that takes a source of protection away
// judges the loss on the account it read in its transaction, through the
// service's writeProtectionLoss (ADR-191 §2 Rule 3), or is listed with what
// answers for it. A shape guard: the W witnesses prove the judgement.
func TestEveryRemoverJudgesLoss(t *testing.T) {
	m := load(t)
	used := map[string]bool{}
	for _, p := range m.Packages {
		for _, v := range lossViolations(p, used) {
			t.Error(v)
		}
	}
	for name := range unjudgedRemovers {
		if !used[name] {
			t.Errorf("%s takes no protection away any more: drop its row", name)
		}
	}
	for name := range accountGiven {
		if !used[name] {
			t.Errorf("%s judges no loss any more: drop its row", name)
		}
	}
	const head = `package auth
import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)
type Service struct{ store identity.Store; held mfa.Store }
func (s *Service) writeProtectionLoss(context.Context, *identity.AccountProvenance) error { return nil }
func (s *Service) facts(context.Context) (mfa.Account, error) { return mfa.Account{}, nil }
`
	cases := map[string]struct{ src, want string }{
		"Judged": {`func (s *Service) act(tx context.Context, p *identity.AccountProvenance) error {
	if _, err := s.facts(tx); err != nil { return err }
	if err := s.store.DeleteOIDCLink(tx, "", ""); err != nil { return err }
	return s.writeProtectionLoss(tx, p)
}`, ""},
		// Every remover already reaches the deadline's loss replay through
		// afterChange: that dates a requirement and judges no protection.
		"DeadlineApplyLossIsNoJudgement": {`type deadline struct{}
func (deadline) writeProtectionLoss(context.Context, *identity.AccountProvenance) error { return nil }
func (s *Service) act(tx context.Context, d deadline, snap *mfa.Snapshot, p *identity.AccountProvenance) error {
	if _, err := s.facts(tx); err != nil { return err }
	if err := s.store.DeleteOIDCLink(tx, "", ""); err != nil { return err }
	_ = snap.ApplyLoss
	return d.writeProtectionLoss(tx, p)
}`, "fixture.go: auth.Service.act DeleteOIDCLink and judges no loss"},
		"JudgedElsewhere": {`func (s *Service) act(tx context.Context, p *identity.AccountProvenance) func() error {
	_, _ = s.facts(tx)
	_ = s.held.RemoveFactor(tx, "", "", 0)
	return func() error { _, _ = s.facts(tx); return s.writeProtectionLoss(tx, p) }
}`, "fixture.go: auth.Service.act RemoveFactor and judges no loss"},
		"RemovedBeforeFacts": {`func (s *Service) act(tx context.Context, p *identity.AccountProvenance) error {
	n, err := s.store.DeleteSessionOIDCLinks(tx, "", "")
	if err != nil || n == 0 { return err }
	if _, err := s.facts(tx); err != nil { return err }
	return s.writeProtectionLoss(tx, p)
}`, "fixture.go: auth.Service.act DeleteSessionOIDCLinks before it reads the account"},
		"FactsOnOneBranch": {`func (s *Service) act(tx context.Context, armed bool, p *identity.AccountProvenance) error {
	if armed { _, _ = s.facts(tx) }
	return s.writeProtectionLoss(tx, p)
}`, "fixture.go: auth.Service.act judges a loss on an account it did not read"},
		"StickyWrite": {`func stray(p *identity.AccountProvenance) { p.Sticky = false }`,
			"fixture.go: auth.stray writes Sticky and judges no loss"},
		"MethodValue": {`var remove = identity.Store.DeleteOIDCLink`,
			"fixture.go: auth.package-level DeleteOIDCLink and judges no loss"},
	}
	for name, tc := range cases {
		t.Run("SelfCheck/"+name, func(t *testing.T) {
			fixture, err := m.CheckSource(authPackage, "fixture.go", head+tc.src+"\n")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(lossViolations(fixture, map[string]bool{}), "\n"); got != tc.want {
				t.Fatalf("census answered:\n%s\nwant: %s", got, tc.want)
			}
		})
	}
}
