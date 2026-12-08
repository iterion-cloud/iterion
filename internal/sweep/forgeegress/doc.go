// Package forgeegress guards the forge credential egress chokepoint of
// pkg/server (pkg/server/forge_egress.go) over the code as the type checker
// resolves it: every forge client pkg/server builds with an *http.Client or
// a token sends through the chokepoint's bound client, and the plaintext of
// a forge credential is read only at the sites inventoried here.
//
// It lives outside pkg/server because it type-checks the whole module
// (internal/modtypes): hosted there, any Go change would select pkg/server's
// own behaviour tests. The behaviour itself is witnessed in pkg/server
// (forge_egress_test.go and its siblings).
package forgeegress
