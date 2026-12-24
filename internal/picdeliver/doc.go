// Package picdeliver tests scripts/pic/deliver.sh, the script that delivers
// main to the PIC GitLab with each new commit re-signed by the operator
// (docs/pic-delivery.md).
//
// The tests run the real script against scratch repositories: a bare source
// standing for GitHub, a bare target standing for the PIC, and an operator
// clone holding throwaway OpenPGP keys. What the script wrote is judged from
// the target's objects, read back by the test, and tag messages are cut by
// git itself. Each verification guard of the script is also run against a
// mutant of the script whose replay is wrong in exactly one way, and must
// refuse the push.
package picdeliver
