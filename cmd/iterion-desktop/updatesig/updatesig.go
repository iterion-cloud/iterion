// Package updatesig verifies the desktop updater's signature. One object is
// signed per release: the manifest the release workflow's publish job
// generates, by scripts/desktop/sign-release.sh, with ECDSA on NIST P-384
// over the SHA-384 digest of ManifestContext followed by the manifest's
// bytes, as an ASN.1 DER signature written in hex. Each artefact the
// manifest lists is bound by the sha256 it carries, so no file a build job
// uploads is ever signed, and no signature made over anything else verifies
// as a manifest. The package carries no build tag, so `go test ./...` runs
// its tests; the desktop-tagged updater that calls it is only vetted there.
package updatesig

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/textclip"
)

// ManifestExcerptMax bounds the excerpt of a misformed manifest the updater's
// error message carries: enough to debug a stray byte, not a whole file.
const ManifestExcerptMax = 200

// ManifestExcerpt is the head of a misformed manifest, for the updater's
// error message: at most ManifestExcerptMax bytes, cut on a rune boundary so
// the excerpt stays readable (#4466). A character straddling the bound used to
// leave half of itself, which the message's %q showed as an escaped byte; the
// cut now stops before it, so the excerpt can be a few bytes shorter than
// the bound.
func ManifestExcerpt(manifest []byte) string {
	return textclip.Clip(string(manifest), ManifestExcerptMax, "…")
}

// PublicKeyPEM is the updater's verification key, a P-384 public key in
// PKIX form. Its private half was generated offline with
// scripts/desktop/updater-keygen.sh and never enters this repository. A
// binary verifies every update with it, so a new key reaches existing
// installs only through a release signed with the old one.
const PublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAEv3bVW18KdQFWAkcGLssCdlfp4HjobJuE
VMorcCfIr3+h5dUQDymvv5nbxq7GFNd/G5gCNTnZc3kXq8+Z+NAlZhkImyVD9WFf
RGo0abIkPMVhi/Vn92q/DFpM/URp6LTr
-----END PUBLIC KEY-----
`

// ManifestContext prefixes the bytes a manifest signature covers. The key
// signs nothing but manifests, each behind this prefix, so a signature made
// over any other bytes does not verify as a manifest.
const ManifestContext = "iterion-desktop-manifest\x00"

// Manifest is the JSON scripts/desktop/generate-manifest.sh publishes with
// each desktop release, signed as a whole (<manifest>.sig).
type Manifest struct {
	Version         string              `json:"version"`
	ReleasedAt      string              `json:"released_at"`
	Channel         string              `json:"channel"`
	Artifacts       map[string]Artefact `json:"artifacts"`
	ReleaseNotesURL string              `json:"release_notes_url"`
}

// Artefact is one platform's download in a Manifest, keyed by GOOS/GOARCH.
// Its SHA256, which the manifest's signature covers, authenticates the
// downloaded bytes.
type Artefact struct {
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ParsePublicKey reads one PEM "PUBLIC KEY" block holding an ECDSA key on
// P-384, and refuses anything else: another curve, another algorithm, a
// second block or trailing bytes.
func ParsePublicKey(pemText string) (*ecdsa.PublicKey, error) {
	block, rest := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("updatesig: the public key holds no PEM block")
	}
	if block.Type != "PUBLIC KEY" {
		return nil, fmt.Errorf("updatesig: the PEM block is a %q, not a PUBLIC KEY", block.Type)
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("updatesig: the public key carries bytes after its PEM block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("updatesig: parse the public key: %w", err)
	}
	pub, ok := key.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("updatesig: the public key is a %T, not an ECDSA key", key)
	}
	if pub.Curve != elliptic.P384() {
		return nil, fmt.Errorf("updatesig: the public key is on %s, not P-384", pub.Curve.Params().Name)
	}
	return pub, nil
}

// CheckSHA256 checks that body's sha256 is want, the lowercase 64-digit hex
// an Artefact of a verified manifest carries: the artefact's trust anchor.
// Any other form of want (empty, upper case, padded) is refused.
func CheckSHA256(body []byte, want string) error {
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("updatesig: artefact sha256 is %s, the manifest says %q", got, want)
	}
	return nil
}

// Download fetches url with client and returns its bytes once they match
// want, the sha256 a verified manifest carries (CheckSHA256): the
// artefact's whole trust path, untagged so `go test ./...` covers it. A
// positive size bounds the read (one byte more is refused as oversize), so a
// hostile endpoint cannot exhaust memory before the check; progress, when
// set, reports 0 then 1.
func Download(ctx context.Context, client *http.Client, url string, size int64, want string, progress func(float64)) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("updatesig: GET %s: %s", url, resp.Status)
	}
	// A buffered read hashes the bytes before anything touches the disk.
	// The sha256 check runs after the read, so only the size bound keeps
	// an endless body from exhausting memory first.
	if progress != nil {
		progress(0)
	}
	var reader io.Reader = resp.Body
	if size > 0 {
		reader = io.LimitReader(resp.Body, size+1) // +1 to detect an oversize body
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if size > 0 && int64(len(body)) > size {
		return nil, fmt.Errorf("updatesig: artefact at %s exceeds manifest size %d", url, size)
	}
	if err := CheckSHA256(body, want); err != nil {
		return nil, err
	}
	if progress != nil {
		progress(1)
	}
	return body, nil
}

// VerifyManifest checks that sigHex, an ASN.1 DER ECDSA signature in hex
// (blanks around it ignored), signs the SHA-384 digest of ManifestContext
// followed by manifest, under pub.
func VerifyManifest(pub *ecdsa.PublicKey, manifest []byte, sigHex string) error {
	if pub == nil {
		return errors.New("updatesig: no public key")
	}
	sig, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil {
		return fmt.Errorf("updatesig: the signature is not hex: %w", err)
	}
	h := sha512.New384()
	h.Write([]byte(ManifestContext))
	h.Write(manifest)
	digest := h.Sum(nil)
	if !ecdsa.VerifyASN1(pub, digest, sig) {
		return errors.New("updatesig: signature invalid")
	}
	return nil
}
