// Package orgmove tests scripts/org-move/rename-module.sh, the script that
// moves the module and repository path to github.com/iterion-cloud/iterion
// (docs/agents/workflow/module-rename.md).
//
// The tests run the real script against scratch git repositories, so each
// guard of the script is judged by what it does to a tree, not by a Go
// re-reading of its regular expressions.
package orgmove
