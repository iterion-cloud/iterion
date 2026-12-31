package kubernetes

import (
	"compress/zlib"
	"crypto/sha1" // #nosec G505 -- git's object id, not a security primitive
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
)

// looseObjectOID reports whether rel, a landing path under `.git`, is a loose
// object — `objects/<2 hex>/<38 or 62 hex>`, a SHA-1 or SHA-256 git object
// id — and returns the id the member's name claims.
func looseObjectOID(rel string) (string, bool) {
	rest, ok := strings.CutPrefix(rel, ".git/objects/")
	if !ok {
		return "", false
	}
	dir, name, ok := strings.Cut(rest, "/")
	if !ok || len(dir) != 2 || name == "" || strings.Contains(name, "/") {
		return "", false
	}
	oid := dir + name
	if len(oid) != 40 && len(oid) != 64 {
		return "", false
	}
	for _, c := range oid {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return oid, true
}

// verifyLooseObject checks that the loose object at abs hashes to the id its
// name claims. git names a loose object by the hash of its inflated header
// and content, so bytes that are another object's would make the host clone
// answer an object id with data git never stored under it: the Commits and
// Files panels would record content the commit id does not name, while a
// push of it fails. A readable zlib stream of the wrong object is the case
// this refuses; anything that does not inflate is refused the same way.
func verifyLooseObject(abs, oid string) error {
	f, err := os.Open(abs)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := zlib.NewReader(f)
	if err != nil {
		return fmt.Errorf("not a zlib stream: %w", err)
	}
	defer zr.Close()
	var h io.Writer
	var sum func() string
	if len(oid) == 64 {
		s := sha256.New()
		h, sum = s, func() string { return hex.EncodeToString(s.Sum(nil)) }
	} else {
		s := sha1.New()
		h, sum = s, func() string { return hex.EncodeToString(s.Sum(nil)) }
	}
	if _, err := io.Copy(h, zr); err != nil {
		return fmt.Errorf("inflate: %w", err)
	}
	if got := sum(); got != oid {
		return fmt.Errorf("its content hashes to %s, not the id its name claims", got)
	}
	return nil
}
