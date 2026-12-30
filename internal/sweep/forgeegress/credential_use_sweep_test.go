package forgeegress

import (
	"fmt"
	"go/ast"
	"go/types"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

// The credential-use rule: a stored credential's plaintext is opened, in
// production code, only by an opener that records the use (last_used_at,
// through a secrets.UseRecorder), or at a site inventoried here with why
// nothing is handed out there. Held over the whole module as the type checker
// resolves it, so an alias, a method value or a new package reaches the same
// verdict.

const (
	secretsPkg    = modulePath + "/pkg/secrets"
	sealPkg       = modulePath + "/pkg/secure/seal"
	catalogPkg    = modulePath + "/pkg/llmgateway/catalog"
	connectionPkg = modulePath + "/pkg/connection"
	forgePkg      = modulePath + "/pkg/forge"
	webhooksPkg   = modulePath + "/pkg/webhooks"
	orgssoPkg     = modulePath + "/pkg/auth/orgsso"
	authPkg       = modulePath + "/pkg/auth"

	useRecorderRecord = "(" + secretsPkg + ".UseRecorder).RecordUse"
	checkUseRecorder  = secretsPkg + ".CheckUseRecorder"
	newPendingUses    = secretsPkg + ".NewPendingUses"
	pendingCommit     = "(*" + secretsPkg + ".PendingUses).Commit"
)

// recordingOpeners are the openers that hand a stored credential's
// plaintext out: each refuses a nil recorder (CheckUseRecorder) and records
// the use (UseRecorder.RecordUse) in its own body.
var recordingOpeners = []string{
	secretsPkg + ".UseGenericSecret",
	secretsPkg + ".UseApiKey",
	secretsPkg + ".UseOAuthPayload",
	connectionPkg + ".ForgeAdminToken",
	connectionPkg + ".UseForgeCredential",
	"(*" + connectionPkg + ".Resolver).resolve",
	forgePkg + ".UseOAuthAppSecret",
	forgePkg + ".UseForgeAppPrivateKey",
	webhooksPkg + ".UseHMACSecret",
	orgssoPkg + ".UseClientSecret",
}

const isOpener = "the recording opener of this primitive"

// rawOpeners are the primitives that open a stored credential's plaintext
// without recording, by primitive, with the functions allowed to reference
// them and why.
var rawOpeners = map[string]map[string]string{
	secretsPkg + ".OpenGenericSecret": {
		secretsPkg + ".UseGenericSecret":      isOpener,
		forgePkg + ".UpsertSecurityReadToken": "maintenance: opens the security-read secret to rewrite its own entries in place; nothing is handed out",
		forgePkg + ".RemoveSecurityReadToken": "maintenance: opens the security-read secret to drop an entry in place; nothing is handed out",
	},
	secretsPkg + ".OpenApiKey": {
		secretsPkg + ".UseApiKey":        isOpener,
		secretsPkg + ".CheckApiKeyOpens": "a probe that the sealed secret opens: the plaintext is cleared, never returned",
	},
	secretsPkg + ".OpenOAuthPayload": {
		secretsPkg + ".UseOAuthPayload":                                isOpener,
		"(*" + modulePath + "/pkg/server.Server).identifyOAuthAccount": "compares the previous record's bearer with the one being connected, in process; nothing is handed out",
	},
	connectionPkg + ".OpenForgeCredential": {
		connectionPkg + ".ForgeAdminToken":    isOpener,
		connectionPkg + ".UseForgeCredential": isOpener,
	},
	connectionPkg + ".openCredential": {
		"(*" + connectionPkg + ".Resolver).resolve": isOpener,
	},
	forgePkg + ".OpenOAuthAppSecret": {
		forgePkg + ".UseOAuthAppSecret": isOpener,
	},
	forgePkg + ".OpenForgeAppPrivateKey": {
		forgePkg + ".UseForgeAppPrivateKey": isOpener,
	},
	forgePkg + ".openPlaintext": {
		forgePkg + ".OpenOAuthAppSecret":     "the raw primitive's own body",
		forgePkg + ".OpenForgeAppPrivateKey": "the raw primitive's own body",
	},
	webhooksPkg + ".OpenHMACSecret": {
		webhooksPkg + ".UseHMACSecret": isOpener,
	},
	orgssoPkg + ".OpenClientSecret": {
		orgssoPkg + ".UseClientSecret": isOpener,
	},
}

// sealerOpenSites are the functions allowed to call a sealer's Open (or a
// key ring's OpenWith/OpenAny), with why: the raw primitives above, the
// sealers' own implementations, and the openings of what is not a stored
// credential.
var sealerOpenSites = map[string]string{
	secretsPkg + ".OpenGenericSecret":                      "raw primitive",
	secretsPkg + ".OpenApiKey":                             "raw primitive",
	secretsPkg + ".OpenOAuthPayload":                       "raw primitive",
	connectionPkg + ".OpenForgeCredential":                 "raw primitive",
	connectionPkg + ".openCredential":                      "raw primitive",
	forgePkg + ".openPlaintext":                            "raw primitive",
	webhooksPkg + ".OpenHMACSecret":                        "raw primitive",
	webhooksPkg + ".VerifyHMACSignature":                   "verifies a delivery in process and hands no plaintext out; the lane that accepts the delivery records the webhook's use",
	orgssoPkg + ".OpenClientSecret":                        "raw primitive",
	"(*" + sealPkg + ".AESGCMSealer).Open":                 "a sealer's own implementation",
	"(*" + sealPkg + ".KeyRingSealer).Open":                "a sealer's own implementation",
	"(*" + sealPkg + ".KeyRingSealer).OpenWith":            "a sealer's own implementation",
	"(*" + sealPkg + ".KeyRingSealer).OpenAny":             "a sealer's own implementation",
	"(*" + secretsPkg + ".lazySealer).Open":                "a sealer's own implementation",
	"(" + catalogPkg + ".Provider).Open":                   "the LLM gateway's provider key, sealed under the gateway's own ring in its own database: each call it serves is a record of the gateway's ledger",
	secretsPkg + ".OpenRunBundle":                          "the per-run sealed bundle, not a stored credential: the credentials it carries were recorded where the publisher resolved them",
	secretsPkg + ".openLegacyBundle":                       "the per-run sealed bundle (legacy AAD), not a stored credential",
	secretsPkg + ".OpenOAuthVerifier":                      "a pending OAuth flow's PKCE verifier: transient state of one authorization, not a stored credential",
	secretsPkg + ".OpenOAuthStarter":                       "a pending OAuth flow’s short-lived authorization context, containing no stored credential",
	"(*" + forgePkg + ".Orchestrator).reserveHookIdentity": "issuance: the webhook identity this provisioning mints, opened to hand to its own forge hook at creation",
	authPkg + ".OpenSealedPasswordHash":                    "an account's password hash, sealed at rest: a verifier the sign-in checks, not a credential the platform uses",
}

var sealerOpenNames = map[string]bool{"Open": true, "OpenWith": true, "OpenAny": true}

// isSealerOpen reports whether fn is a sealer's opening method: Open,
// OpenWith or OpenAny, returning ([]byte, error), whose last two parameters
// are the sealed bytes and the AAD, on a receiver of pkg/secrets or
// pkg/secure/seal, or one that implements seal.Sealer.
func isSealerOpen(fn *types.Func, sealer *types.Interface) bool {
	if fn == nil || !sealerOpenNames[fn.Name()] {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	byteSlice := func(t types.Type) bool {
		s, ok := types.Unalias(t).(*types.Slice)
		if !ok {
			return false
		}
		b, ok := types.Unalias(s.Elem()).(*types.Basic)
		return ok && b.Kind() == types.Byte
	}
	p, r := sig.Params(), sig.Results()
	if p.Len() < 2 || r.Len() != 2 || !byteSlice(p.At(p.Len()-1).Type()) || !byteSlice(p.At(p.Len()-2).Type()) || !byteSlice(r.At(0).Type()) {
		return false
	}
	recv := sig.Recv().Type()
	if n := namedOf(recv); n != nil && n.Obj().Pkg() != nil && (n.Obj().Pkg().Path() == secretsPkg || n.Obj().Pkg().Path() == sealPkg) {
		return true
	}
	return sealer != nil && (types.Implements(recv, sealer) || types.Implements(types.NewPointer(recv), sealer))
}

// useSweep is what the rules read of the module (or of one probe package).
type useSweep struct {
	violations []string
	// rawSites are the raw primitive references read, sealerSites the
	// sealer openings: a sweep that reads none is reading nothing.
	rawSites, sealerSites int
	// bodies records, per function key, whether its body calls
	// CheckUseRecorder, RecordUse, NewPendingUses and PendingUses.Commit.
	bodies map[string]map[string]bool
}

func (w *useSweep) report(format string, args ...any) {
	w.violations = append(w.violations, fmt.Sprintf(format, args...))
}

// sweepUses applies the reference rules to every production file of pkgs.
func sweepUses(m *modtypes.Module, pkgs []*modtypes.Package, sealer *types.Interface) *useSweep {
	w := &useSweep{bodies: map[string]map[string]bool{}}
	for _, p := range pkgs {
		if p.Info == nil {
			continue
		}
		for i, f := range p.Files {
			rel := p.FileRels[i]
			if strings.HasSuffix(rel, "_test.go") {
				continue
			}
			for _, decl := range f.Decls {
				encl := "package-level declarations of " + p.ImportPath
				if fd, ok := decl.(*ast.FuncDecl); ok {
					if fn, ok := p.Info.Defs[fd.Name].(*types.Func); ok {
						encl = modtypes.Key(fn)
					}
				}
				calls := map[string]bool{}
				w.bodies[encl] = calls
				// The name half of a selector is judged with its selector,
				// never twice.
				selName := map[*ast.Ident]bool{}
				ast.Inspect(decl, func(n ast.Node) bool {
					if x, ok := n.(*ast.SelectorExpr); ok {
						selName[x.Sel] = true
					}
					return true
				})
				ast.Inspect(decl, func(n ast.Node) bool {
					var fn *types.Func
					switch x := n.(type) {
					case *ast.SelectorExpr:
						if sel, ok := p.Info.Selections[x]; ok {
							fn, _ = sel.Obj().(*types.Func)
						} else {
							fn, _ = p.Info.Uses[x.Sel].(*types.Func)
						}
					case *ast.Ident:
						if !selName[x] {
							fn, _ = p.Info.Uses[x].(*types.Func)
						}
					}
					if fn == nil {
						return true
					}
					key := modtypes.Key(fn)
					calls[key] = true
					where := fmt.Sprintf("%s:%d (%s)", rel, m.Fset.Position(n.Pos()).Line, encl)
					if allowed, tracked := rawOpeners[key]; tracked {
						w.rawSites++
						if _, ok := allowed[encl]; !ok {
							w.report("%s references %s: production code opens a stored credential through its recording opener (or the site is inventoried in rawOpeners with why nothing is handed out)", where, key)
						}
					}
					if isSealerOpen(fn, sealer) {
						if _, isSel := n.(*ast.SelectorExpr); isSel {
							w.sealerSites++
							if _, ok := sealerOpenSites[encl]; !ok {
								w.report("%s calls %s: a sealer is opened only inside a raw credential primitive or an inventoried non-credential opening (sealerOpenSites)", where, key)
							}
						}
					}
					return true
				})
			}
		}
	}
	for encl, calls := range w.bodies {
		if calls[newPendingUses] && !calls[pendingCommit] {
			w.report("%s builds a secrets.PendingUses and never commits it: the uses its openings record are dropped", encl)
		}
	}
	return w
}

// checkOpeners holds every recording opener to its two calls, and reports
// an opener the sweep did not find.
func (w *useSweep) checkOpeners(openers []string) {
	for _, key := range openers {
		calls, ok := w.bodies[key]
		if !ok {
			w.report("recording opener %s was not found: the inventory names a function the module no longer has", key)
			continue
		}
		if !calls[checkUseRecorder] {
			w.report("recording opener %s never calls secrets.CheckUseRecorder: a nil recorder must refuse before anything is unsealed", key)
		}
		if !calls[useRecorderRecord] {
			w.report("recording opener %s never calls UseRecorder.RecordUse: it hands a credential out without recording its use", key)
		}
	}
}

func sealerInterface(t *testing.T, m *modtypes.Module) *types.Interface {
	t.Helper()
	p := m.Package(secretsPkg)
	if p == nil || p.Types == nil {
		t.Fatalf("modtypes read no package %s", secretsPkg)
	}
	obj := p.Types.Scope().Lookup("Sealer")
	if obj == nil {
		t.Fatalf("%s declares no Sealer", secretsPkg)
	}
	iface, ok := obj.Type().Underlying().(*types.Interface)
	if !ok {
		t.Fatalf("%s.Sealer is not an interface", secretsPkg)
	}
	return iface
}

// TestEveryStoredCredentialOpeningRecordsItsUse: across the module, a raw
// primitive that opens a stored credential's plaintext is referenced only by
// its recording opener or an inventoried non-use, a sealer is opened only
// inside a raw primitive or an inventoried non-credential opening, every
// recording opener refuses a nil recorder and records the use, and every
// PendingUses built is committed.
func TestEveryStoredCredentialOpeningRecordsItsUse(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	w := sweepUses(m, m.Packages, sealerInterface(t, m))
	w.checkOpeners(recordingOpeners)
	if w.rawSites < 15 || w.sealerSites < 15 {
		t.Fatalf("only %d raw-primitive references and %d sealer openings read: the sweep is reading nothing", w.rawSites, w.sealerSites)
	}
	// A stale exemption is a door nobody watches: every inventoried
	// function must still exist.
	for prim, allowed := range rawOpeners {
		for encl := range allowed {
			if _, ok := w.bodies[encl]; !ok {
				w.report("rawOpeners[%s] names %s, which the module no longer has", prim, encl)
			}
		}
	}
	for encl := range sealerOpenSites {
		if _, ok := w.bodies[encl]; !ok {
			w.report("sealerOpenSites names %s, which the module no longer has", encl)
		}
	}
	sort.Strings(w.violations)
	if len(w.violations) > 0 {
		t.Fatalf("stored credential openings that leave no last_used_at:\n  %s", strings.Join(w.violations, "\n  "))
	}
}

// TestTheCredentialUseSweepRefusesEveryBypassShape: each way a new reader
// could open a stored credential without recording is refused; the shapes
// the openers are written in are accepted.
func TestTheCredentialUseSweepRefusesEveryBypassShape(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	sealer := sealerInterface(t, m)
	check := func(t *testing.T, importPath, body string) *useSweep {
		t.Helper()
		p, err := m.CheckSource(importPath, "probe.go", body)
		if err != nil {
			t.Fatalf("probe does not type-check: %v\n%s", err, body)
		}
		return sweepUses(m, []*modtypes.Package{p}, sealer)
	}
	const serverPrelude = `package server

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/connection"
	sx "github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

var (
	_ context.Context
	_ connection.ForgeConnection
	_ sx.Sealer
	_ webhooks.Config
)
`
	refused := []struct{ name, pkg, body string }{
		{"a handler opening a generic secret raw", serverPkg, serverPrelude + `func f(s sx.Sealer, gs sx.GenericSecret) { _, _ = sx.OpenGenericSecret(s, gs.ID, gs.SealedSecret) }`},
		{"the raw opener taken as a value", serverPkg, serverPrelude + `func f() { open := sx.OpenGenericSecret; _ = open }`},
		{"a raw API key opening", serverPkg, serverPrelude + `func f(s sx.Sealer, k sx.ApiKey) { _, _ = sx.OpenApiKey(s, k) }`},
		{"a raw OAuth payload opening", serverPkg, serverPrelude + `func f(s sx.Sealer, r sx.OAuthRecord) { _, _ = sx.OpenOAuthPayload(s, r.UserID, r.Kind, r.SealedPayload) }`},
		{"a raw forge connection opening", serverPkg, serverPrelude + `func f(s sx.Sealer, c connection.ForgeConnection) { _, _ = connection.OpenForgeCredential(s, c.ID, c.SealedPayload) }`},
		{"a raw webhook secret opening", serverPkg, serverPrelude + `func f(s sx.Sealer, c webhooks.Config) { _, _ = webhooks.OpenHMACSecret(s, c.ID, c.HMACSecretSealed) }`},
		{"a sealer opened outside every primitive", serverPkg, serverPrelude + `func f(s sx.Sealer, b []byte) { _, _ = s.Open(b, []byte("generic_secret:x")) }`},
		{"a sealer opened through a method value", serverPkg, serverPrelude + `func f(s sx.Sealer, b []byte) { open := s.Open; _, _ = open(b, nil) }`},
		{"a concrete sealer opened", serverPkg, serverPrelude + `func f(s *sx.AESGCMSealer, b []byte) { _, _ = s.Open(b, nil) }`},
		{"a key ring opened by key", serverPkg, serverPrelude + `func f(s *sx.KeyRingSealer, b []byte) { _, _ = s.OpenWith("k", b, nil) }`},
		{"a PendingUses never committed", serverPkg, serverPrelude + `func f(ctx context.Context, u sx.UseRecorder, s sx.Sealer, gs sx.GenericSecret) { p, _ := sx.NewPendingUses(u); _, _ = sx.UseGenericSecret(ctx, p, s, gs) }`},
	}
	for _, tc := range refused {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			if w := check(t, tc.pkg, tc.body); len(w.violations) == 0 {
				t.Fatalf("the sweep accepted %s:\n%s", tc.name, tc.body)
			}
		})
	}
	accepted := []struct{ name, pkg, body string }{
		{"the recording opener", serverPkg, serverPrelude + `func f(ctx context.Context, u sx.UseRecorder, s sx.Sealer, gs sx.GenericSecret) { _, _ = sx.UseGenericSecret(ctx, u, s, gs) }`},
		{"a committed PendingUses", serverPkg, serverPrelude + `func f(ctx context.Context, u sx.UseRecorder, s sx.Sealer, gs sx.GenericSecret) { p, _ := sx.NewPendingUses(u); _, _ = sx.UseGenericSecret(ctx, p, s, gs); p.Commit(ctx) }`},
		{"a webhook verification, which hands nothing out", serverPkg, serverPrelude + `func f(s sx.Sealer, c webhooks.Config, b []byte) { _ = webhooks.VerifyHMACSignature(s, c.ID, c.HMACSecretSealed, b, "x") }`},
		{"the probe that hands nothing out", serverPkg, serverPrelude + `func f(s sx.Sealer, k sx.ApiKey) { _ = sx.CheckApiKeyOpens(s, k) }`},
	}
	for _, tc := range accepted {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			if w := check(t, tc.pkg, tc.body); len(w.violations) > 0 {
				t.Fatalf("the sweep refused %s: %v", tc.name, w.violations)
			}
		})
	}

	// An opener that opens but does not record: the inventoried name is
	// kept, its body loses the RecordUse — the shape a careless edit of an
	// opener takes.
	const openerPrelude = `package secrets

import "context"

type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

type CredentialUse struct{ ID string }

type UseRecorder interface{ RecordUse(ctx context.Context, use CredentialUse) }

type GenericSecret struct {
	ID           string
	SealedSecret []byte
}

func CheckUseRecorder(uses UseRecorder, id string) error { return nil }

func OpenGenericSecret(sealer Sealer, secretID string, sealed []byte) ([]byte, error) {
	return sealer.Open(sealed, []byte("generic_secret:"+secretID))
}
`
	openerCases := []struct {
		name, body string
		refused    bool
	}{
		{"an opener that does not record", `func UseGenericSecret(ctx context.Context, uses UseRecorder, sealer Sealer, gs GenericSecret) ([]byte, error) {
	if err := CheckUseRecorder(uses, gs.ID); err != nil {
		return nil, err
	}
	return OpenGenericSecret(sealer, gs.ID, gs.SealedSecret)
}`, true},
		{"an opener that does not refuse a nil recorder", `func UseGenericSecret(ctx context.Context, uses UseRecorder, sealer Sealer, gs GenericSecret) ([]byte, error) {
	pt, err := OpenGenericSecret(sealer, gs.ID, gs.SealedSecret)
	if err == nil {
		uses.RecordUse(ctx, CredentialUse{ID: gs.ID})
	}
	return pt, err
}`, true},
		{"the opener as written", `func UseGenericSecret(ctx context.Context, uses UseRecorder, sealer Sealer, gs GenericSecret) ([]byte, error) {
	if err := CheckUseRecorder(uses, gs.ID); err != nil {
		return nil, err
	}
	pt, err := OpenGenericSecret(sealer, gs.ID, gs.SealedSecret)
	if err == nil {
		uses.RecordUse(ctx, CredentialUse{ID: gs.ID})
	}
	return pt, err
}`, false},
	}
	for _, tc := range openerCases {
		t.Run("opener: "+tc.name, func(t *testing.T) {
			w := check(t, secretsPkg, openerPrelude+"\n"+tc.body+"\n")
			w.checkOpeners([]string{secretsPkg + ".UseGenericSecret"})
			if tc.refused && len(w.violations) == 0 {
				t.Fatalf("the sweep accepted %s", tc.name)
			}
			if !tc.refused && len(w.violations) > 0 {
				t.Fatalf("the sweep refused %s: %v", tc.name, w.violations)
			}
		})
	}
}
