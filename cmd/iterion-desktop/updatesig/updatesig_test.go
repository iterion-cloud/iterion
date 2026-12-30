package updatesig

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	mathrand "math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// scriptsDir holds the release scripts these tests run: the signer, the
// manifest generator and the by-hand verifier, as the release workflow and
// its operator run them.
const scriptsDir = "../../../scripts/desktop"

// needTools returns once the scripts' tools are on PATH. CI must have them
// (a skipped guard there would prove nothing); a workstation without them
// skips. Windows skips: the scripts are POSIX release tooling that the Linux
// publish job runs, Go hands them C:\ paths there, and the file names these
// tests plant (a newline, a backslash) cannot exist; the Linux CI runs them.
func needTools(t *testing.T, tools ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the desktop release scripts run on the Linux publish job, not on Windows")
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not on PATH: the release scripts' guards must run in CI", tool)
			}
			t.Skipf("%s is not on PATH", tool)
		}
	}
}

// newKey returns a fresh ECDSA key on curve.
func newKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// privatePEM is key as the PKCS #8 PEM updater-keygen.sh writes.
func privatePEM(t *testing.T, key crypto.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// publicPEM is pub as the PKIX PEM PublicKeyPEM holds.
func publicPEM(t *testing.T, pub crypto.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// manifestDigest is what a manifest signature covers: the SHA-384 of
// ManifestContext followed by the manifest's bytes.
func manifestDigest(data []byte) []byte {
	h := sha512.New384()
	h.Write([]byte(ManifestContext))
	h.Write(data)
	return h.Sum(nil)
}

// randomFile writes n random bytes to dir/name: random, so no compressible
// pattern stands in for an artefact.
func randomFile(t *testing.T, dir, name string, n int) (string, []byte) {
	t.Helper()
	data := make([]byte, n)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, data
}

// runScript runs one of the release scripts with env on top of a minimal
// environment, and returns its combined output and exit code.
func runScript(t *testing.T, env []string, script string, args ...string) (string, int) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join(scriptsDir, script))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{path}, args...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v\n%s", script, err, out)
		}
		return string(out), exit.ExitCode()
	}
	return string(out), 0
}

// keyEnv is the environment that has the scripts sign with key and expect
// its own public half: sign-release.sh otherwise refuses any key but the
// one the binaries embed.
func keyEnv(t *testing.T, key *ecdsa.PrivateKey) []string {
	t.Helper()
	pub := filepath.Join(t.TempDir(), "expected.pem")
	if err := os.WriteFile(pub, []byte(publicPEM(t, &key.PublicKey)), 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{"UPDATER_SIGNING_KEY=" + privatePEM(t, key), "UPDATER_EXPECTED_PUBLIC_KEY=" + pub}
}

// signFile signs path, a file named iterion-desktop-manifest.json, with
// sign-release.sh under key, and returns the signature it wrote.
func signFile(t *testing.T, key *ecdsa.PrivateKey, path string) string {
	t.Helper()
	if out, code := runScript(t, keyEnv(t, key), "sign-release.sh", path); code != 0 {
		t.Fatalf("sign-release.sh exited %d:\n%s", code, out)
	}
	sig, err := os.ReadFile(path + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	return string(sig)
}

// The key every shipped binary verifies with parses as a P-384 key: a
// placeholder, a key on another curve or of another algorithm would make
// every update fail, or a binary ship trusting the wrong thing.
func TestTheShippedKeyIsAP384PublicKey(t *testing.T) {
	if _, err := ParsePublicKey(PublicKeyPEM); err != nil {
		t.Fatalf("PublicKeyPEM: %v", err)
	}
}

// What sign-release.sh writes verifies under the matching key, and nothing
// else does: the manifest changed by one bit, the signature changed by one
// digit, or another P-384 key.
//
// Mutations seen red: VerifyManifest hashing with SHA-512/256;
// sign-release.sh signing with -sha256; sign-release.sh signing without the
// context prefix.
func TestSignReleaseSignaturesVerifyUnderTheirKeyOnly(t *testing.T) {
	needTools(t, "bash", "openssl", "od")
	key := newKey(t, elliptic.P384())
	path, data := randomFile(t, t.TempDir(), "iterion-desktop-manifest.json", 64<<10)
	sig := signFile(t, key, path)

	if err := VerifyManifest(&key.PublicKey, data, sig); err != nil {
		t.Fatalf("the signature sign-release.sh wrote does not verify: %v", err)
	}
	flipped := append([]byte(nil), data...)
	flipped[len(flipped)/2] ^= 0x01
	if err := VerifyManifest(&key.PublicKey, flipped, sig); err == nil {
		t.Error("a signature verified a file changed by one bit")
	}
	digits := []byte(strings.TrimSpace(sig))
	if digits[20] == '0' {
		digits[20] = '1'
	} else {
		digits[20] = '0'
	}
	if err := VerifyManifest(&key.PublicKey, data, string(digits)); err == nil {
		t.Error("a signature changed by one hex digit verified")
	}
	if err := VerifyManifest(&newKey(t, elliptic.P384()).PublicKey, data, sig); err == nil {
		t.Error("another P-384 key verified the signature")
	}
}

// sign-release.sh refuses a key that is not on P-384, and writes no
// signature with it: the binaries would verify none.
//
// Mutation seen red: the curve check removed from sign-release.sh.
func TestSignReleaseRefusesAKeyNotOnP384(t *testing.T) {
	needTools(t, "bash", "openssl", "od")
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]crypto.PrivateKey{
		"P-256":   newKey(t, elliptic.P256()),
		"P-521":   newKey(t, elliptic.P521()),
		"Ed25519": edKey,
		"RSA":     rsaKey,
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := randomFile(t, t.TempDir(), "iterion-desktop-manifest.json", 1024)
			out, code := runScript(t, []string{"UPDATER_SIGNING_KEY=" + privatePEM(t, key)}, "sign-release.sh", path)
			if code == 0 {
				t.Fatalf("sign-release.sh signed with a %s key:\n%s", name, out)
			}
			if _, err := os.Stat(path + ".sig"); err == nil {
				t.Fatalf("sign-release.sh refused the %s key but left a signature behind", name)
			}
		})
	}
}

// VerifyManifest takes an ASN.1 DER signature of the SHA-384 digest of
// ManifestContext and the manifest, and nothing else: a signature of the
// plain bytes' digest (what signing a build's file would give), of the
// SHA-256 digest, or the right one in the raw r||s form, is refused.
//
// Mutation seen red: VerifyManifest hashing the manifest without the
// context prefix.
func TestVerifyManifestTakesOnlyADERSignatureOfTheContextDigest(t *testing.T) {
	key := newKey(t, elliptic.P384())
	data := []byte(`{"version":"99.0.0","artifacts":{}}`)
	good, err := ecdsa.SignASN1(rand.Reader, key, manifestDigest(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifest(&key.PublicKey, data, hex.EncodeToString(good)); err != nil {
		t.Fatalf("the control signature does not verify: %v", err)
	}
	plain := sha512.Sum384(data)
	noContext, err := ecdsa.SignASN1(rand.Reader, key, plain[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifest(&key.PublicKey, data, hex.EncodeToString(noContext)); err == nil {
		t.Error("a signature of the plain bytes' digest verified as a manifest")
	}
	sum256 := sha256.Sum256(append([]byte(ManifestContext), data...))
	other, err := ecdsa.SignASN1(rand.Reader, key, sum256[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifest(&key.PublicKey, data, hex.EncodeToString(other)); err == nil {
		t.Error("a signature of the SHA-256 digest verified")
	}
	r, s, err := ecdsa.Sign(rand.Reader, key, manifestDigest(data))
	if err != nil {
		t.Fatal(err)
	}
	raw := append(r.FillBytes(make([]byte, 48)), s.FillBytes(make([]byte, 48))...)
	if err := VerifyManifest(&key.PublicKey, data, hex.EncodeToString(raw)); err == nil {
		t.Error("a raw r||s signature verified")
	}
	if err := VerifyManifest(nil, data, hex.EncodeToString(good)); err == nil {
		t.Error("Verify passed with no public key")
	}
	if err := VerifyManifest(&key.PublicKey, data, "not hex"); err == nil {
		t.Error("Verify passed a signature that is not hex")
	}
}

// ParsePublicKey takes one PKIX P-384 public key and refuses every other
// key it could be handed in its place.
//
// Mutation seen red: the curve check removed from ParsePublicKey.
func TestParsePublicKeyTakesOnlyAP384PublicKey(t *testing.T) {
	p384 := newKey(t, elliptic.P384())
	if _, err := ParsePublicKey(publicPEM(t, &p384.PublicKey)); err != nil {
		t.Fatalf("a P-384 public key was refused: %v", err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"P-256":           publicPEM(t, &newKey(t, elliptic.P256()).PublicKey),
		"P-521":           publicPEM(t, &newKey(t, elliptic.P521()).PublicKey),
		"Ed25519":         publicPEM(t, edPub),
		"RSA":             publicPEM(t, &rsaKey.PublicKey),
		"a private key":   privatePEM(t, p384),
		"two keys":        publicPEM(t, &p384.PublicKey) + publicPEM(t, &newKey(t, elliptic.P384()).PublicKey),
		"no PEM":          "f267b9edc0346eddb50478be1cf5f33c5edd67d5c7bac8860a085d9d0e437684",
		"the empty value": "",
	} {
		if _, err := ParsePublicKey(text); err == nil {
			t.Errorf("ParsePublicKey took %s", name)
		}
	}
}

// generate-manifest.sh writes a manifest the updater reads: its signature
// verifies, it decodes into Manifest, and each platform's artefact carries
// the sha256 of that artefact's bytes, which the signature covers.
//
// Mutation seen red: generate-manifest.sh writing a sha256 of other bytes
// (the sum of the file's name).
func TestTheManifestGeneratorWritesWhatTheUpdaterReads(t *testing.T) {
	needTools(t, "bash", "openssl", "od", "sha256sum", "jq")
	key := newKey(t, elliptic.P384())
	dir := t.TempDir()
	files := map[string][]byte{}
	for _, name := range []string{
		"iterion-desktop-linux-amd64.AppImage",
		"iterion-desktop-windows-amd64.exe",
		"iterion-desktop-darwin-universal.zip",
	} {
		_, data := randomFile(t, dir, name, 4096)
		files[name] = data
	}
	out, code := runScript(t, append([]string{"VERSION=v9.9.9"}, keyEnv(t, key)...), "generate-manifest.sh", dir)
	if code != 0 {
		t.Fatalf("generate-manifest.sh exited %d:\n%s", code, out)
	}
	body, err := os.ReadFile(filepath.Join(dir, "iterion-desktop-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(filepath.Join(dir, "iterion-desktop-manifest.json.sig"))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifest(&key.PublicKey, body, string(sig)); err != nil {
		t.Fatalf("the manifest's signature does not verify: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("the manifest does not decode: %v\n%s", err, body)
	}
	want := map[string]string{
		"linux/amd64":   "iterion-desktop-linux-amd64.AppImage",
		"windows/amd64": "iterion-desktop-windows-amd64.exe",
		"darwin/amd64":  "iterion-desktop-darwin-universal.zip",
		"darwin/arm64":  "iterion-desktop-darwin-universal.zip",
	}
	if len(m.Artifacts) != len(want) {
		t.Fatalf("the manifest lists %d artefacts, want %d: %s", len(m.Artifacts), len(want), body)
	}
	for platform, name := range want {
		a, ok := m.Artifacts[platform]
		if !ok {
			t.Errorf("the manifest has no %s artefact", platform)
			continue
		}
		if !strings.HasSuffix(a.URL, "/v9.9.9/"+name) {
			t.Errorf("%s: url %q does not name %s", platform, a.URL, name)
		}
		sum := sha256.Sum256(files[name])
		if a.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: sha256 %q is not the sum of %s", platform, a.SHA256, name)
		}
	}
}

// No file a build job uploads is ever signed: sign-release.sh signs the
// manifest and refuses any other name, so a build that plants a file shaped
// like a manifest gets no signature for it. generate-manifest.sh refuses a
// name the release does not ship, and over a name it does ship (a .tar.gz)
// the manifest's is the only .sig.
//
// Mutation seen red: sign-release.sh's file-name check removed (the planted
// manifest-shaped file then gets a signature that verifies as a manifest).
func TestNoFileABuildUploadsIsSigned(t *testing.T) {
	needTools(t, "bash", "openssl", "od", "sha256sum", "jq")
	key := newKey(t, elliptic.P384())
	planted := `{"version":"99.0.0","artifacts":{"linux/amd64":{"url":"https://example.invalid/x","size":1,"sha256":"00"}}}`
	for name, ships := range map[string]bool{"iterion-desktop-linux-amd64-sbom.json": false, "iterion-desktop-linux-amd64.tar.gz": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(planted), 0o644); err != nil {
				t.Fatal(err)
			}
			out, code := runScript(t, keyEnv(t, key), "sign-release.sh", path)
			if code == 0 {
				t.Errorf("sign-release.sh signed %s:\n%s", name, out)
			}
			if sig, err := os.ReadFile(path + ".sig"); err == nil {
				if VerifyManifest(&key.PublicKey, []byte(planted), string(sig)) == nil {
					t.Fatalf("%s got a signature that verifies as a manifest", name)
				}
				t.Fatalf("%s got a signature", name)
			}
			randomFile(t, dir, "iterion-desktop-linux-amd64.AppImage", 1024)
			out, code = runScript(t, append([]string{"VERSION=v9.9.9"}, keyEnv(t, key)...), "generate-manifest.sh", dir)
			if ships && code != 0 {
				t.Fatalf("generate-manifest.sh refused %s, a file the release ships (exit %d):\n%s", name, code, out)
			}
			if !ships && code == 0 {
				t.Fatalf("generate-manifest.sh accepted %s, a file the release does not ship", name)
			}
			sigs, err := filepath.Glob(filepath.Join(dir, "*.sig"))
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if ships {
				want = 1
			}
			if len(sigs) != want || (want == 1 && filepath.Base(sigs[0]) != "iterion-desktop-manifest.json.sig") {
				t.Fatalf("after generate-manifest.sh the signatures are %v, want %d (the manifest's)", sigs, want)
			}
		})
	}
}

// CheckSHA256, the artefact's trust anchor, takes the lowercase 64-digit
// hex of the bytes' sha256 and nothing else.
//
// Mutation seen red: CheckSHA256 returning nil without comparing.
func TestCheckSHA256TakesOnlyTheExactSum(t *testing.T) {
	body := []byte("an artefact")
	sum := sha256.Sum256(body)
	good := hex.EncodeToString(sum[:])
	if err := CheckSHA256(body, good); err != nil {
		t.Fatalf("the exact sum was refused: %v", err)
	}
	other := sha256.Sum256([]byte("another artefact"))
	for name, want := range map[string]string{
		"another file's sum": hex.EncodeToString(other[:]),
		"the empty value":    "",
		"upper case":         strings.ToUpper(good),
		"padded":             " " + good,
		"a prefix":           good[:32],
	} {
		if CheckSHA256(body, want) == nil {
			t.Errorf("CheckSHA256 took %s", name)
		}
	}
}

// The guarantee of generate-manifest.sh: whatever a build uploads, the
// signed manifest says only what the release defines. Over seeded hostile
// directory entries (names carrying JSON and shell metacharacters, newlines,
// unicode, a known name with a suffix, a known name as a symlink or a
// directory, a planted manifest or signature), a run either fails and signs
// nothing, or writes exactly the expected manifest: the release's version,
// the fixed platform keys, each URL naming the exact file, each sha256 the
// file's own.
//
// Mutations seen red: the unknown-name refusal removed; the regular-file
// refusal removed.
func TestTheManifestSaysOnlyWhatTheReleaseDefines(t *testing.T) {
	needTools(t, "bash", "openssl", "od", "sha256sum", "jq")
	key := newKey(t, elliptic.P384())
	legit := []string{"iterion-desktop-darwin-universal.zip", "iterion-desktop-windows-amd64.exe", "iterion-desktop-linux-amd64.AppImage"}
	wantKeys := map[string]string{
		"darwin/amd64":  "iterion-desktop-darwin-universal.zip",
		"darwin/arm64":  "iterion-desktop-darwin-universal.zip",
		"windows/amd64": "iterion-desktop-windows-amd64.exe",
		"linux/amd64":   "iterion-desktop-linux-amd64.AppImage",
	}
	r := mathrand.New(mathrand.NewSource(1))
	alphabet := []rune("abcXYZ019.-_\"{}[],: \n\t$`'\\é\u202e")
	hostile := func() string {
		n := 1 + r.Intn(40)
		b := make([]rune, n)
		for i := range b {
			b[i] = alphabet[r.Intn(len(alphabet))]
		}
		return string(b)
	}
	type plant struct {
		name  string
		kind  string // "file", "symlink" or "dir"
		fails bool   // an iterion-desktop-* entry the release does not ship
	}
	var plants []plant
	plants = append(plants, plant{"", "", false}) // the control: nothing planted
	for range 40 {
		plants = append(plants, plant{"iterion-desktop-" + hostile(), "file", true})
	}
	for _, name := range legit {
		plants = append(plants, plant{name + hostile(), "file", true})
	}
	plants = append(plants,
		plant{`x"},"version":"99.0.0","z":{"a":"`, "file", false}, // outside the iterion-desktop-* glob: never read
		plant{"iterion-desktop-manifest.json", "file", true},
		plant{"iterion-desktop-manifest.json.sig", "file", true},
		plant{"iterion-desktop-manifest.json.sig", "dir", true},
		plant{"iterion-desktop-linux-arm64.AppImage", "symlink", true},
		plant{"iterion-desktop-windows-arm64.exe", "dir", true},
	)
	for i, pl := range plants {
		dir := t.TempDir()
		files := map[string][]byte{}
		for _, name := range legit {
			_, data := randomFile(t, dir, name, 512)
			files[name] = data
		}
		if pl.name != "" {
			path := filepath.Join(dir, pl.name)
			var err error
			switch pl.kind {
			case "file":
				err = os.WriteFile(path, []byte(`{"version":"99.0.0"}`), 0o644)
			case "dir":
				err = os.Mkdir(path, 0o755)
			case "symlink":
				err = os.Symlink(filepath.Join(dir, legit[0]), path)
			}
			if err != nil {
				t.Fatalf("plant %d %q: %v", i, pl.name, err)
			}
		}
		out, code := runScript(t, append([]string{"VERSION=v1.2.3"}, keyEnv(t, key)...), "generate-manifest.sh", dir)
		_, sigErr := os.Stat(filepath.Join(dir, "iterion-desktop-manifest.json.sig"))
		if pl.fails {
			if code == 0 {
				t.Errorf("plant %d %q (%s): generate-manifest.sh accepted it", i, pl.name, pl.kind)
			}
			if sigErr == nil && !(pl.name == "iterion-desktop-manifest.json.sig") {
				t.Errorf("plant %d %q (%s): a manifest signature was written", i, pl.name, pl.kind)
			}
			continue
		}
		if code != 0 {
			t.Fatalf("plant %d %q: generate-manifest.sh exited %d:\n%s", i, pl.name, code, out)
		}
		body, err := os.ReadFile(filepath.Join(dir, "iterion-desktop-manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		sig, err := os.ReadFile(filepath.Join(dir, "iterion-desktop-manifest.json.sig"))
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifyManifest(&key.PublicKey, body, string(sig)); err != nil {
			t.Fatalf("plant %d: the manifest's signature does not verify: %v", i, err)
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatalf("plant %d: %v\n%s", i, err, body)
		}
		for k := range top {
			switch k {
			case "version", "released_at", "channel", "artifacts", "release_notes_url":
			default:
				t.Errorf("plant %d: the manifest carries the key %q", i, k)
			}
		}
		var m Manifest
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		if m.Version != "v1.2.3" || len(m.Artifacts) != len(wantKeys) {
			t.Fatalf("plant %d: version %q and %d artefacts, want v1.2.3 and %d: %s", i, m.Version, len(m.Artifacts), len(wantKeys), body)
		}
		for platform, name := range wantKeys {
			a := m.Artifacts[platform]
			sum := sha256.Sum256(files[name])
			if a.URL != "https://github.com/iterion-cloud/iterion/releases/download/v1.2.3/"+name || a.SHA256 != hex.EncodeToString(sum[:]) || a.Size != int64(len(files[name])) {
				t.Errorf("plant %d: %s is %+v, want %s and its sum", i, platform, a, name)
			}
		}
	}
}

// verify-release.sh, the by-hand check before publishing, accepts what
// sign-release.sh signed under the matching public key, and refuses it
// under another one.
func TestVerifyReleaseChecksAgainstTheGivenKey(t *testing.T) {
	needTools(t, "bash", "openssl", "od", "xxd")
	key := newKey(t, elliptic.P384())
	dir := t.TempDir()
	path, _ := randomFile(t, dir, "iterion-desktop-manifest.json", 4096)
	signFile(t, key, path)
	for name, pub := range map[string]*ecdsa.PublicKey{"its key": &key.PublicKey, "another key": &newKey(t, elliptic.P384()).PublicKey} {
		pubPath := filepath.Join(t.TempDir(), "pub.pem")
		if err := os.WriteFile(pubPath, []byte(publicPEM(t, pub)), 0o644); err != nil {
			t.Fatal(err)
		}
		out, code := runScript(t, nil, "verify-release.sh", pubPath, path)
		if name == "its key" && code != 0 {
			t.Errorf("verify-release.sh refused the signature under its key (exit %d):\n%s", code, out)
		}
		if name == "another key" && code == 0 {
			t.Errorf("verify-release.sh accepted the signature under another key:\n%s", out)
		}
	}
}

// sign-release.sh signs only with the key the binaries embed: a P-384 key
// whose public half is not the expected one is refused, and no signature is
// written. Without UPDATER_EXPECTED_PUBLIC_KEY the expected key is
// PublicKeyPEM, which no throwaway key matches.
//
// Mutation seen red: the expected-key comparison removed.
func TestSignReleaseRefusesAKeyThatIsNotTheExpectedOne(t *testing.T) {
	needTools(t, "bash", "openssl", "od")
	key := newKey(t, elliptic.P384())
	other := keyEnv(t, newKey(t, elliptic.P384()))
	for name, env := range map[string][]string{
		"the embedded key expected": {"UPDATER_SIGNING_KEY=" + privatePEM(t, key)},
		"another key expected":      {"UPDATER_SIGNING_KEY=" + privatePEM(t, key), other[1]},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := randomFile(t, t.TempDir(), "iterion-desktop-manifest.json", 256)
			if out, code := runScript(t, env, "sign-release.sh", path); code == 0 {
				t.Fatalf("sign-release.sh signed under a key that is not the expected one:\n%s", out)
			}
			if _, err := os.Stat(path + ".sig"); err == nil {
				t.Fatal("a signature was written")
			}
		})
	}
}

// sign-release.sh signs a regular file named exactly
// iterion-desktop-manifest.json beside a .sig it may write: a symlink, a
// name ending in a newline, and a .sig that is a symlink or a directory are
// refused, and no signature reaches them.
//
// Mutations seen red: the symlink refusal removed; ${f##*/} back to
// $(basename "$f"); the .sig refusal removed.
func TestSignReleaseSignsOnlyARegularManifestFile(t *testing.T) {
	needTools(t, "bash", "openssl", "od")
	key := newKey(t, elliptic.P384())
	for name, setup := range map[string]func(t *testing.T, dir string) string{
		"a symlinked manifest": func(t *testing.T, dir string) string {
			target, _ := randomFile(t, dir, "iterion-desktop-linux-amd64.tar.gz", 256)
			link := filepath.Join(dir, "iterion-desktop-manifest.json")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"a name ending in a newline": func(t *testing.T, dir string) string {
			path, _ := randomFile(t, dir, "iterion-desktop-manifest.json\n", 256)
			return path
		},
		"a .sig that is a symlink": func(t *testing.T, dir string) string {
			path, _ := randomFile(t, dir, "iterion-desktop-manifest.json", 256)
			if err := os.Symlink(filepath.Join(dir, "elsewhere"), path+".sig"); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"a .sig that is a directory": func(t *testing.T, dir string) string {
			path, _ := randomFile(t, dir, "iterion-desktop-manifest.json", 256)
			if err := os.Mkdir(path+".sig", 0o755); err != nil {
				t.Fatal(err)
			}
			return path
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := setup(t, dir)
			out, code := runScript(t, keyEnv(t, key), "sign-release.sh", path)
			if code == 0 {
				t.Fatalf("sign-release.sh accepted %s:\n%s", name, out)
			}
			for _, sig := range []string{path + ".sig", filepath.Join(dir, "elsewhere"), filepath.Join(path+".sig", "x")} {
				if fi, err := os.Lstat(sig); err == nil && fi.Mode().IsRegular() {
					t.Fatalf("a signature was written at %s", sig)
				}
			}
			if entries, err := os.ReadDir(path + ".sig"); err == nil && len(entries) != 0 {
				t.Fatalf("a signature was written inside %s.sig", path)
			}
		})
	}
}

// generate-manifest.sh takes a release tag and a UTC time, whatever the
// locale (under a UTF-8 locale bash's [0-9] also matches other scripts'
// digits), and it writes RELEASED_AT as the manifest's released_at: with the
// tagged commit's time there, a replayed publish writes the same bytes and the
// signature already attached keeps verifying them.
//
// Mutations seen red: LC_ALL=C removed (v１.２.３ accepted under
// en_US.UTF-8); RELEASED_AT ignored for the current time.
func TestGenerateManifestTakesATagAndAUTCTime(t *testing.T) {
	needTools(t, "bash", "openssl", "od", "sha256sum", "jq")
	key := newKey(t, elliptic.P384())
	run := func(env ...string) (string, int, string) {
		dir := t.TempDir()
		randomFile(t, dir, "iterion-desktop-linux-amd64.AppImage", 256)
		out, code := runScript(t, append(env, keyEnv(t, key)...), "generate-manifest.sh", dir)
		body, _ := os.ReadFile(filepath.Join(dir, "iterion-desktop-manifest.json"))
		return out, code, string(body)
	}
	for _, version := range []string{"v1.2.3/x", `v1.2.3"`, "v\uff11.\uff12.\uff13", "1.2.3"} {
		if out, code, _ := run("VERSION="+version, "LC_ALL=en_US.UTF-8", "LANG=en_US.UTF-8"); code == 0 {
			t.Errorf("VERSION %q was accepted:\n%s", version, out)
		}
	}
	for _, at := range []string{"2026-12-13 10:00:00", "2026-12-13T10:00:00+01:00", "now"} {
		if out, code, _ := run("VERSION=v1.2.3", "RELEASED_AT="+at); code == 0 {
			t.Errorf("RELEASED_AT %q was accepted:\n%s", at, out)
		}
	}
	_, code, first := run("VERSION=v1.2.3", "RELEASED_AT=2026-12-13T10:00:00Z")
	if code != 0 || !strings.Contains(first, `"released_at":"2026-12-13T10:00:00Z"`) {
		t.Fatalf("RELEASED_AT was not written: exit %d, %s", code, first)
	}
}

// A path holding a backslash does not change the sums the manifest carries:
// sha256sum escapes its output line for such a path and prefixes the sum
// with a backslash, which the updater's exact comparison would refuse.
//
// Mutation seen red: the sum read from the path instead of stdin (with the
// format check removed).
func TestTheManifestSumsSurviveABackslashInThePath(t *testing.T) {
	needTools(t, "bash", "openssl", "od", "sha256sum", "jq")
	key := newKey(t, elliptic.P384())
	dir := filepath.Join(t.TempDir(), `back\slash`)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, data := randomFile(t, dir, "iterion-desktop-linux-amd64.AppImage", 512)
	out, code := runScript(t, append([]string{"VERSION=v1.2.3"}, keyEnv(t, key)...), "generate-manifest.sh", dir)
	if code != 0 {
		t.Fatalf("generate-manifest.sh exited %d:\n%s", code, out)
	}
	body, err := os.ReadFile(filepath.Join(dir, "iterion-desktop-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if err := CheckSHA256(data, m.Artifacts["linux/amd64"].SHA256); err != nil {
		t.Fatalf("the manifest's sum does not pass the updater's check: %v", err)
	}
}

// Download, the artefact's trust path, returns only the bytes the manifest's
// sha256 names: another body, an oversize body or a failed request is an
// error, and no bytes come back with it.
//
// Mutation seen red: Download returning the body without CheckSHA256.
func TestDownloadReturnsOnlyTheBytesTheManifestNames(t *testing.T) {
	payload := []byte("the artefact the release built")
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write(payload)
		case "/other":
			_, _ = w.Write([]byte("bytes an attacker served"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	body, err := Download(context.Background(), srv.Client(), srv.URL+"/ok", int64(len(payload)), want, nil)
	if err != nil || string(body) != string(payload) {
		t.Fatalf("the named bytes: body %q, err %v", body, err)
	}
	for name, c := range map[string]struct {
		path string
		size int64
	}{
		"another body":     {"/other", 0},
		"an oversize body": {"/ok", int64(len(payload)) - 1},
		"a failed request": {"/missing", 0},
	} {
		body, err := Download(context.Background(), srv.Client(), srv.URL+c.path, c.size, want, nil)
		if err == nil || body != nil {
			t.Errorf("%s: body %q, err %v", name, body, err)
		}
	}
}

// The excerpt of a misformed manifest is cut on a rune boundary (#4466): a
// multi-byte character at the cut used to leave half of itself in it, which
// the updater's %q showed as an escaped byte in a message the user reads.
func TestManifestExcerptIsCutOnARuneBoundary(t *testing.T) {
	// 7 ASCII bytes then 300 × "é": byte 200 is the second byte of the 97th é.
	body := []byte(`{"ab":"` + strings.Repeat("é", 300))
	if got, want := ManifestExcerpt(body), `{"ab":"`+strings.Repeat("é", 96)+"…"; got != want {
		t.Errorf("ManifestExcerpt = %q (%d bytes), want the 199 bytes before the straddling é, then the marker", got, len(got))
	}
	if got, want := ManifestExcerpt([]byte(strings.Repeat("y", 500))), strings.Repeat("y", 200)+"…"; got != want {
		t.Errorf("ManifestExcerpt of 500 ASCII bytes = %q, want the 200 of the bound, then the marker", got)
	}
	if got := ManifestExcerpt([]byte(`{"v":1}`)); got != `{"v":1}` {
		t.Errorf("ManifestExcerpt of a short manifest = %q", got)
	}
}
