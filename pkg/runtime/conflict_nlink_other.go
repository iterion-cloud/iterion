//go:build !unix

package runtime

import "os"

// hardLinked reports whether the file info describes a file with more than
// one name. The platform's file info carries no link count, so it reports
// none.
func hardLinked(os.FileInfo) bool { return false }
