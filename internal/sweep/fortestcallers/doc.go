// Package fortestcallers guards the test seams production packages export
// under a ForTest name. A seam such as auth.Service.OpenSessionForTest (a
// session without a login) or auth.Service.SetStoreForTest (a swapped store)
// must never be reached from production code, so every call to a
// ...ForTest / ...ForTests function lives in a _test.go file, in another
// test seam, or in a test-support package (one whose name ends in "test",
// imported by tests only).
//
// The seams stay exported because the packages that need them are other
// packages' tests (pkg/server's tests open sessions in pkg/auth's store),
// which an export_test.go cannot serve, and they read unexported state a
// test-support package could only reach through a wider production export.
package fortestcallers
