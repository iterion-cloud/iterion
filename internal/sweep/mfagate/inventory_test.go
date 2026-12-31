package mfagate

import (
	_ "embed"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

//go:embed testdata/authority.txt
var decisions string

// Keep counts as well as owner and receiver. A new read in an existing
// function, a removed gate and an old exception all require review.
func compare(t *testing.T, expected string, got []string) {
	t.Helper()
	delta := map[string]int{}
	for _, line := range strings.Split(expected, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			delta[line]++
		}
	}
	for _, line := range got {
		delta[line]--
	}
	var diff []string
	for line, n := range delta {
		if n > 0 {
			diff = append(diff, "missing "+line)
		}
		if n < 0 {
			diff = append(diff, "unreviewed "+line)
		}
	}
	slices.Sort(diff)
	for _, line := range diff {
		t.Error(line)
	}
}

func TestAuthorityInventory(t *testing.T) {
	m := load(t)
	r := refs{}
	c := callbacks{observed: r, sinks: map[string]bool{}}
	for _, p := range m.Packages {
		inventory(p, r)
		if p.ImportPath == server {
			routes(p, r)
			scopeReads(p, r)
		}
		if p.ImportPath == server || p.ImportPath == module+"pkg/forge" {
			c.check(p)
		}
	}
	for _, p := range m.Packages {
		c.otherCalls(p)
	}
	others := refs{}
	for _, p := range m.Packages {
		c.otherWriters(p, others)
	}
	for _, v := range c.violations {
		t.Error(v)
	}
	served(t, m, r)
	compare(t, decisions, r.lines())
	compare(t, otherWrites, others.lines())
}

// This allow-list is independent of the full inventory. There is no
// third session writer and no way to manufacture a nonzero verdict from
// outside the evaluator. A test seam cannot license a production call.
func TestSessionAndVerdictBoundaries(t *testing.T) {
	m := load(t)
	r := refs{}
	for _, p := range m.Packages {
		inventory(p, r)
	}
	var got []string
	for _, line := range r.lines() {
		if strings.Contains(line, ".CreateSession ") || strings.Contains(line, "construct-verdict ") || strings.Contains(line, ".OpenSessionForTest ") && !strings.HasPrefix(line, "sign "+service+"OpenSessionForTest ") {
			got = append(got, line)
		}
	}
	compare(t, `factor pkg/auth/mfa.evaluation.grant construct-verdict 1
sign pkg/auth.IssueSession pkg/auth.SessionStore.CreateSession 1
sign pkg/auth.Service.writeSuccessor pkg/auth.SessionStore.CreateSession 1`, got)
}

func fixture(t *testing.T, m *modtypes.Module, body string) *modtypes.Package {
	t.Helper()
	p, err := m.CheckSource(server, "fixture.go", body)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAliasesAndHandBuiltIdentities(t *testing.T) {
	m := load(t)
	p := fixture(t, m, `package server
import(
 a "github.com/iterion-cloud/iterion/pkg/auth"
 i "github.com/iterion-cloud/iterion/pkg/identity"
 "net/http"
)
type alias = a.Identity
type unrelated struct{}
func(unrelated) UpsertMembership(){}
func bad(id alias, sessions a.SessionStore, db i.Store, mux *http.ServeMux){
 _=alias{IsSuperAdmin:id.IsSuperAdmin,TeamID:id.TeamID}
 _=sessions.CreateSession
 _=db.UpsertMembership
 unrelated{}.UpsertMembership()
 mux.HandleFunc("GET /api/me/alias",func(http.ResponseWriter,*http.Request){})
}`)
	r := refs{}
	inventory(p, r)
	routes(p, r)
	scopeReads(p, r)
	for _, site := range []string{
		"authority pkg/server.bad pkg/auth.Identity.IsSuperAdmin",
		"identity pkg/server.bad construct",
		"authority pkg/server.bad set-pkg/auth.Identity.IsSuperAdmin",
		"sign pkg/server.bad pkg/auth.SessionStore.CreateSession",
		"write pkg/server.bad pkg/identity.Store.UpsertMembership",
		"route GET /api/me/alias pkg/server.bad",
		"landing pkg/server.bad TeamID",
	} {
		if r[site] != 1 {
			t.Errorf("not seen %s", site)
		}
	}
	if r["write pkg/server.bad pkg/server.unrelated.UpsertMembership"] != 0 {
		t.Fatal("unrelated namesake classified as a writer")
	}
}

func TestWriteMustUseItsOwnContext(t *testing.T) {
	m := load(t)
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"bound", "return store(tx)", true},
		{"outer", "return store(outer)", false},
		{"alias", "local:=tx;return store(local)", true},
		{"alias-replaced", "local:=tx;local=outer;return store(local)", false},
		{"escaped", "ptr:=&tx; *ptr=outer;return store(tx)", false},
		{"background", "return store(context.Background())", false},
		{"reassign", "tx = outer; return store(tx)", false},
		{"shadow", "{tx:=outer; return store(tx)}", false},
		{"deferred", "defer store(tx); return nil", false},
		{"detached", "go store(tx); return nil", false},
		{"dummy", "return nil", false},
		{"end of a team", `return end.EndTeam(tx,"t",func(in context.Context)error{return store(in)})`, true},
		{"end of a team, detached", `return end.EndTeam(tx,"t",func(in context.Context)error{return store(outer)})`, false},
		{"end of a team, from outside", `return end.EndTeam(outer,"t",func(in context.Context)error{return store(in)})`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixture(t, m, `package server
import(
 "context"
 "github.com/iterion-cloud/iterion/pkg/auth"
)
type Server struct{}
var end *auth.Service
func(*Server) platformWrite(f func(context.Context)error){}
func store(context.Context)error{return nil}
func(s *Server) test(outer context.Context){
 s.platformWrite(func(tx context.Context)error{`+tc.body+`})
}`)
			c := callbacks{observed: refs{}, sinks: map[string]bool{}}
			c.check(p)
			if (len(c.violations) == 0) != tc.valid {
				t.Fatalf("invalid callback judgment: %v", c.violations)
			}
		})
	}
}
