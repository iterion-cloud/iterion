// Package orgmove tests scripts/org-move/rename-module.sh, the script that
// moves the module and repository path to github.com/iterion-cloud/iterion
// (docs/agents/workflow/module-rename.md), and
// scripts/org-move/repoint-ghcr.sh, which moves the container image namespace
// to ghcr.io/iterion-cloud.
//
// The tests run the real script against scratch git repositories, so each
// guard of the script is judged by what it does to a tree, not by a Go
// re-reading of its regular expressions. The recipe tests run step 2 of the
// page as it is written, with R1's copy of the script (testdata, checked
// against R1's object id), the copy that step runs. One test runs the
// script's --check on this repository itself, so no tracked file names the
// old module path.
package orgmove
