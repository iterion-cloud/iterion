// Package picdeliver tests scripts/pic/deliver.sh, the script that delivers
// GitHub's main and its tags to the PIC GitLab as they are
// (docs/pic-delivery.md).
//
// The tests run the real script against scratch repositories: a bare source
// standing for GitHub, a bare target standing for the PIC, and an operator
// clone whose keyring holds throwaway OpenPGP keys. The outcome is read in the
// target's refs, never in what the script prints.
package picdeliver
