package store

import "regexp"

// RedactedIRContentNonce stands in for the nonce of an IR content id in a
// text a run shows.
const RedactedIRContentNonce = "<nonce>"

// irContentNonce matches an IR content id ("<run_id>-bundle-ir-<digest>-<nonce>",
// IRContentLogicalID) wherever it sits in a text — a logical id, an object
// key, a store's error — and captures everything up to its nonce.
var irContentNonce = regexp.MustCompile(regexp.QuoteMeta(IRBlobFamilyInfix) + `ir-[0-9a-f]{64}-[0-9a-f]{32}`)

// RedactIRContentNonces returns s with the nonce of every IR content id it
// names replaced by RedactedIRContentNonce. The nonce is what keeps the id
// unguessable (IRContentLogicalID): a text a run's readers see — its error,
// a refusal, an event — names the run and the digest, which locate the
// object for an operator, and never the nonce.
func RedactIRContentNonces(s string) string {
	return irContentNonce.ReplaceAllStringFunc(s, func(id string) string {
		return id[:len(id)-2*irContentNonceBytes] + RedactedIRContentNonce
	})
}

// RedactIRContentNonceErr returns err as a run may show it: its text with
// every IR content id's nonce redacted (RedactIRContentNonces). errors.Is and
// errors.As still reach err. Nil stays nil.
func RedactIRContentNonceErr(err error) error {
	if err == nil {
		return nil
	}
	return irContentNonceRedacted{err: err}
}

type irContentNonceRedacted struct{ err error }

func (e irContentNonceRedacted) Error() string { return RedactIRContentNonces(e.err.Error()) }
func (e irContentNonceRedacted) Unwrap() error { return e.err }
