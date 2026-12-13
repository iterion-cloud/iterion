//go:build desktop

package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/cmd/iterion-desktop/updatesig"
)

// updateManifestURL is the GitHub Releases location of the desktop-only
// manifest. Channel-aware: stable uses /releases/latest/download, prerelease
// would walk /releases via the API.
//
// Override at runtime with ITERION_UPDATE_MANIFEST_URL for local testing
// (lets you serve a custom manifest with `python -m http.server`).
const updateManifestURL = "https://github.com/iterion-cloud/iterion/releases/latest/download/iterion-desktop-manifest.json"

// Release describes a single available update.
type Release struct {
	Version         string `json:"version"`
	URL             string `json:"url"`
	Size            int64  `json:"size"`
	SHA256          string `json:"sha256"`
	ReleaseNotesURL string `json:"release_notes_url"`
	ReleasedAt      string `json:"released_at"`
}

// Updater is the desktop's auto-update client. Every manifest it accepts is
// signed under updatesig.PublicKeyPEM, and every artefact it applies matches
// the sha256 such a manifest carries.
type Updater struct {
	cfg    *Config
	pubkey *ecdsa.PublicKey
	keyErr error // why pubkey is nil: the embedded key did not parse
	client *http.Client
}

// NewUpdater constructs an Updater. It returns a usable instance even when
// the embedded key does not parse: every check then fails with that reason.
func NewUpdater(cfg *Config) *Updater {
	pub, err := updatesig.ParsePublicKey(updatesig.PublicKeyPEM)
	return &Updater{
		cfg:    cfg,
		pubkey: pub,
		keyErr: err,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// errManifestNotPublished signals "the channel exists but no release has
// been published yet" — i.e. GitHub Releases returns 404 on the manifest
// URL. The caller treats it as "no update available" rather than a
// hard error so the UI's manual "Check for updates" button can return
// silently instead of surfacing a confusing 404 to the user.
var errManifestNotPublished = errors.New("updater: manifest not yet published")

// CheckForUpdate fetches the manifest, verifies its signature, and returns
// the matching artefact if its version is greater than the running version.
// Returns (nil, nil) when no update is available — including the case
// where the channel has no release yet (manifest 404 from GitHub).
func (u *Updater) CheckForUpdate(ctx context.Context, channel string) (*Release, error) {
	if u.pubkey == nil {
		return nil, fmt.Errorf("updater: public key not configured: %w", u.keyErr)
	}
	if channel == "" {
		channel = ChannelStable
	}
	url := manifestURL(channel)
	body, sig, err := u.fetchManifestAndSig(ctx, url)
	if errors.Is(err, errManifestNotPublished) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := updatesig.VerifyManifest(u.pubkey, body, sig); err != nil {
		return nil, fmt.Errorf("updater: manifest: %w", err)
	}
	var m updatesig.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		// Surface the first chunk of the body so a misformed manifest
		// (e.g. v0.8.0's stray newline inside a signature's hex string)
		// is debuggable from the user-facing error message.
		snippet := string(body)
		const max = 200
		if len(snippet) > max {
			snippet = snippet[:max] + "…"
		}
		return nil, fmt.Errorf("updater: parse manifest (%d bytes from %s): %w; body[:%d]=%q", len(body), url, err, max, snippet)
	}
	if !versionGreater(m.Version, currentVersion()) {
		return nil, nil
	}
	plat := goruntime.GOOS + "/" + goruntime.GOARCH
	a, ok := m.Artifacts[plat]
	if !ok {
		return nil, fmt.Errorf("updater: no artefact for platform %q", plat)
	}
	return &Release{
		Version:         m.Version,
		URL:             a.URL,
		Size:            a.Size,
		SHA256:          a.SHA256,
		ReleaseNotesURL: m.ReleaseNotesURL,
		ReleasedAt:      m.ReleasedAt,
	}, nil
}

// DownloadAndApply fetches the artefact, checks its SHA256, and swaps the
// running binary in place. rel comes from CheckForUpdate: its SHA256 is the
// one the verified manifest carries, so a match authenticates the bytes. The
// exact swap mechanics live in per-platform helpers (apply_*).
func (u *Updater) DownloadAndApply(ctx context.Context, rel *Release, progress func(float64)) error {
	if rel == nil {
		return errors.New("updater: nil release")
	}
	body, err := u.fetchArtifact(ctx, rel.URL, rel.Size, progress)
	if err != nil {
		return err
	}
	// The trust anchor: the signed manifest's sha256 of these bytes.
	if err := updatesig.CheckSHA256(body, rel.SHA256); err != nil {
		return fmt.Errorf("updater: %w", err)
	}
	return applyArtifact(body, rel)
}

// fetchManifestAndSig returns the manifest and its signature, in the hex
// sign-release.sh writes.
func (u *Updater) fetchManifestAndSig(ctx context.Context, url string) ([]byte, string, error) {
	body, err := u.httpGet(ctx, url)
	if err != nil {
		return nil, "", err
	}
	sigHex, err := u.httpGet(ctx, url+".sig")
	if err != nil {
		return nil, "", err
	}
	return body, string(sigHex), nil
}

// maxManifestBytes caps the manifest + signature reads. Both are tiny
// (a JSON blob and a hex signature); the cap only guards against a
// hostile/misconfigured endpoint returning an oversized body.
const maxManifestBytes = 4 << 20 // 4 MiB

func (u *Updater) fetchArtifact(ctx context.Context, url string, size int64, progress func(float64)) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("updater: GET %s: %s", url, resp.Status)
	}
	// We could stream; for v1 a buffered read is simpler and lets us
	// hash + verify before touching the disk. Bound the read by the
	// manifest-declared size so a compromised CDN / MITM can't OOM the
	// process with a multi-GiB body — the sha256 check runs AFTER
	// this read, so it can't protect the allocation.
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
		return nil, fmt.Errorf("updater: artifact at %s exceeds manifest size %d", url, size)
	}
	if progress != nil {
		progress(1)
	}
	return body, nil
}

func (u *Updater) httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// 404 on the manifest URL typically means no desktop release has been
	// published yet (the /releases/latest/download/<file> endpoint returns
	// 404 when the file is missing on the latest release, OR when no
	// release exists at all). Bubble up a sentinel so CheckForUpdate can
	// translate it to "no update available" rather than a user-facing
	// error message.
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", errManifestNotPublished, url)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("updater: GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))
}

func manifestURL(channel string) string {
	// Local-testing override.
	if v := readEnv("ITERION_UPDATE_MANIFEST_URL"); v != "" {
		return v
	}
	if channel == ChannelPrerelease {
		// For prereleases, the CI workflow uploads a separate manifest
		// on the latest prerelease tag — a simple path swap.
		return strings.Replace(updateManifestURL, "/latest/", "/latest-prerelease/", 1)
	}
	return updateManifestURL
}
