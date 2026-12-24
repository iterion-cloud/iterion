// Package bundle implements the `.botz` archive format: a ZIP archive
// that packages an iterion workflow (`main.bot`) with adjacent resources
// (skills, prompts, presets, default attachments, manifest). A downloaded
// `.botz` therefore extracts with `unzip` / double-click. Older bundles
// were gzipped tarballs (tar.gz) — those are still read transparently
// (the loader auto-detects the container format via magic bytes), so the
// migration is backward-compatible. A bundle is loaded once per run,
// extracted into a content-addressed cache directory, and then exposed to
// the engine as a *Bundle so skills/prompts become visible to claude_code
// and the claw tool registry without authoring changes.
//
// The bundle content hash (Bundle.Hash / PackResult.Hash) is computed
// over the LOGICAL content — the sorted sequence of (relative-path,
// file-bytes) — independent of the container format, so the same files
// hash identically whether packed as ZIP or read from a legacy tar.gz.
package bundle

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/pkg/backend/ambient"
	"github.com/iterion-cloud/iterion/pkg/dsl/workflowfile"
)

// Layout directory names. A bundle resolves each by convention at its
// root, so these strings ARE the format — spelling one differently
// silently disables that resource kind.
const (
	// DirSkills holds `SKILL.md` files mirrored into the run
	// workspace's `.claude/skills/`.
	DirSkills = "skills"
	// DirPrompts holds reusable `.md` prompts; the filename stem
	// becomes the prompt name.
	DirPrompts = "prompts"
	// DirAttachments holds default binary inputs referenced from the
	// manifest's `attachments:` map.
	DirAttachments = "attachments"
	// DirPresets holds file-based presets (named sous-bots).
	DirPresets = "presets"
)

// DirDeps is the workspace directory a project's `bots.lock` dependencies
// are materialized into — the record of management for what lives there, so
// a bundle under it is a pinned install and not an authored source tree.
// Named here because the packer skips it, discovery lists it as a root, and
// the catalogue regeneration asks whether the owner it refreshes is pinned.
const DirDeps = ".botz"

// LayoutDirs is the canonical order of the layout directories, shared by
// the loader (which resolves them), the packer (which archives them),
// and pkg/botscaffold (which creates them). Kept as one list so adding a
// convention directory is not a three-package hunt.
var LayoutDirs = []string{DirSkills, DirPrompts, DirAttachments, DirPresets}

// Bundle root file names. Like the layout directories, these strings ARE
// the format: several packages outside pkg/bundle reach into a bundle by
// name, and they must all spell it the same way.
const (
	// MainBotFile is the workflow source at a bundle's root — the
	// familiar main.go / main.rs convention, independent of the bundle
	// directory's own name.
	MainBotFile = "main.bot"
	// ManifestFile is the bundle manifest.
	ManifestFile = "manifest.yaml"
	// ManifestFileAlt is the accepted `.yml` spelling of ManifestFile.
	ManifestFileAlt = "manifest.yml"
)

// dirMarkers are the sibling entries that mark a directory as a bundle
// rather than somewhere a loose main.bot happens to sit. A manifest marks
// only when it is iterion's (manifestVerdict): `manifest.yaml` and
// `manifest.yml` are common filenames of other tools, and a bundle that
// carries a marker but does not open is refused on every surface — so a
// foreign manifest beside a loose main.bot must mark nothing, while an
// iterion manifest that does not decode must still mark its bundle, so the
// open fails loudly instead of the run starting without its prompts and
// skills. A skills/ or presets/ directory also marks the bundle, without a
// manifest. Both manifest spellings count, as the loader reads both: a marker the
// loader reads but the promotion ignored gave the file and the directory
// forms of the same bundle two verdicts. A manifest made only of generic
// keys (a foreign `name`+`version` file) marks too: nothing in its shape
// tells it from a minimal manifest of ours. That is not free — beside a
// main.bot the loader reads it as the bundle's manifest, and an open that
// refuses one of its values (`enabled: maybe`) fails the main.bot; in
// discovery it claims its directory, so the .bot files beneath it are no
// longer listed as bots of their own. The one generic key whose value set
// is closed, `tier`, keeps such a file foreign when its value is none ours
// can carry (manifestVerdict).
var dirMarkers = []string{DirSkills, DirPresets, ManifestFile, ManifestFileAlt}

// genericManifestKeys are the Manifest's top-level keys every tool's
// manifest may carry too: their presence says nothing about whose file it
// is. `tier`, `category` and `tags` are iterion's in meaning but common
// words in other tools' manifests (a service's tier, a package's category,
// an image's tags): beside a foreign key they say nothing. Only the tier's
// values are a closed set, so only a tier's value can be foreign evidence
// (tierValueIsOurs); any category string and any tag list are ours. Pinned by
// TestManifestKeysAreDerivedFromTheStruct — widening it would silently
// stop marking bundles.
var genericManifestKeys = map[string]bool{
	"name": true, "version": true, "description": true, "author": true,
	"icon": true, "enabled": true, "triggers": true, "repo": true,
	"tier": true, "category": true, "tags": true,
}

// tierValueIsOurs reports whether v, the decoded value of a top-level
// `tier:`, is one an iterion manifest can carry: none, or a string the
// decoder accepts — empty once normalized, or a tier of the closed set.
// Any other value (`backend`, `premium`, a number) is refused by every
// iterion decoder, so it is evidence the file is another tool's.
func tierValueIsOurs(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	t := normalizeBotTier(s)
	return t == "" || IsKnownBotTier(t)
}

// manifestStructKeys are the Manifest's top-level yaml keys, derived from
// the struct's tags (yaml.v3 reads an untagged field under its lowercased
// name), so a field added to the struct is known here without a second
// list to keep.
var manifestStructKeys = func() map[string]bool {
	keys := map[string]bool{}
	t := reflect.TypeOf(Manifest{})
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("yaml"), ",")[0]
		switch tag {
		case "-":
			continue
		case "":
			tag = strings.ToLower(f.Name)
		}
		keys[tag] = true
	}
	if len(keys) == 0 {
		panic("bundle: the Manifest struct declares no yaml key")
	}
	return keys
}()

// iterionOnlyKeys are manifestStructKeys minus genericManifestKeys: a key
// that only an iterion manifest carries.
var iterionOnlyKeys = func() map[string]bool {
	out := map[string]bool{}
	for k := range manifestStructKeys {
		if !genericManifestKeys[k] {
			out[k] = true
		}
	}
	return out
}()

// iterionOnlyKeyRe matches a key only an iterion manifest has, at line
// start — the text fallback for a file the YAML parser cannot read at
// all. Only the distinctive keys: a templated or tab-broken manifest of
// another tool carries `name:` at line start too, and matching it would
// refuse a loose main.bot beside it on every surface.
var iterionOnlyKeyRe = func() *regexp.Regexp {
	var keys []string
	for k := range iterionOnlyKeys {
		keys = append(keys, regexp.QuoteMeta(k))
	}
	sort.Strings(keys)
	return regexp.MustCompile(`(?m)^(` + strings.Join(keys, "|") + `)\s*:`)
}()

// maxManifestProbe bounds what manifestVerdict reads: a manifest is small,
// and this runs on every path a workflow is opened from. A file past it
// is not ours — judging the half a bound left readable would be judging
// another document.
const maxManifestProbe = 1 << 20

// manifestVerdict reads whether path is an iterion manifest off its
// SHAPE, never its values (whether it then opens is the loader's verdict,
// which must stay loud), with one exception below: a document whose
// top-level keys are all keys of ours is ours — a valid manifest may carry
// only generic ones,
// `schema_version` included since the loader defaults it; a broken one
// whose only defect is a value (an over-long icon, a bad `enabled`) is
// still ours and must still mark its bundle, so the open fails by name
// instead of the run starting without its prompts and skills; and so is an
// empty or comment-only one, which the loader opens as a manifest of no
// fields, as it always did. A document with foreign keys is another tool's
// unless it also carries a key only ours have. A file the YAML parser
// cannot read is judged on its text: a key only ours have at line start
// marks it. So a `manifest.yaml` of another tool beside a loose main.bot
// marks nothing (Helm, an extension, a compose file, a CI workflow — all
// carry keys of their own), and only a foreign file whose every key
// happens to be one of ours is refused, with the remedy in the message.
//
// The exception is `tier`: a generic word whose values are a closed set,
// so a value no iterion decoder accepts (tierValueIsOurs) counts as
// foreign evidence like a foreign key. Without it `name`/`version`/
// `tier: backend` — a service's manifest — would mark its directory and
// then fail to open, refusing the loose main.bot beside it and hiding the
// bots beneath it from discovery. The price: an iterion manifest made only
// of generic keys whose tier is a typo (`tier: betta`) is read as foreign
// too — its main.bot runs loose, and the reason (C223) names the tier
// value and the closed set, so the typo is one glance away. Beside a key
// only ours have, a bad tier still marks and the open refuses it by name.
//
// The reason is "" when the file is absent, and names what kept a present
// file from marking otherwise — a typo in the only distinctive key would
// else drop a bundle in silence (ForeignManifestBeside surfaces it).
//
// A regular file that is there and cannot be opened, inspected or read is
// no verdict at all: err carries the OS error — EMFILE while descriptors
// run out, EIO, EACCES — and the caller hands it up rather than reading the
// directory as no bundle, since a bundle read as a loose file compiles
// without its prompts and fails on what only its bundle puts in scope.
// Absence (absentEntry) is the one open error that answers: no manifest.
// An open that fails on a file a stat shows is no regular file — a socket
// (ENXIO), a symlink to a directory the caller cannot read (EACCES) —
// answers as any non-regular file does: it can never be a manifest.
//
// The open is non-blocking: a fifo named manifest.yaml would otherwise
// park the caller until a writer shows up, and this runs inside HTTP
// handlers (validate on every debounced keystroke, launch, the board
// projection) with no timeout of their own — O_NONBLOCK returns at once
// and the handle's Stat then refuses it, with no window between two
// syscalls. Stat follows a symlink, so a linked manifest stays one.
func manifestVerdict(path string) (ok bool, reason string, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if absentEntry(err) {
			return false, "", nil
		}
		if st, statErr := os.Stat(path); statErr == nil && !st.Mode().IsRegular() {
			return false, "is not a regular file", nil
		}
		return false, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, "", err
	}
	if !st.Mode().IsRegular() {
		return false, "is not a regular file", nil
	}
	head, err := io.ReadAll(io.LimitReader(f, maxManifestProbe+1))
	if err != nil {
		return false, "", err
	}
	if len(head) > maxManifestProbe {
		return false, "exceeds 1 MiB; no manifest of ours does", nil
	}
	var doc map[string]any
	if err := yaml.Unmarshal(head, &doc); err != nil {
		if iterionOnlyKeyRe.Match(head) {
			return true, "", nil
		}
		return false, "is not YAML this parser reads (" + strings.SplitN(err.Error(), "\n", 2)[0] + ") and carries no key only an iterion manifest has", nil
	}
	var unknown []string
	foreignTier := false
	ours := 0
	for k := range doc {
		switch {
		case iterionOnlyKeys[k]:
			ours++
		case k == keyTier && !tierValueIsOurs(doc[k]):
			foreignTier = true
		case manifestStructKeys[k]:
		default:
			unknown = append(unknown, k)
		}
	}
	if (len(unknown) == 0 && !foreignTier) || ours > 0 {
		return true, "", nil
	}
	sort.Strings(unknown)
	if !foreignTier {
		return false, "carries top-level keys no iterion manifest has (" + strings.Join(unknown, ", ") + ") and none only ours have", nil
	}
	var evidence []string
	if len(unknown) > 0 {
		evidence = append(evidence, "top-level keys no iterion manifest has ("+strings.Join(unknown, ", ")+")")
	}
	evidence = append(evidence, "tier: "+tierValueText(doc[keyTier])+", a value no iterion manifest can declare (a bot tier is one of "+KnownBotTiersJoined()+")")
	return false, "carries " + strings.Join(evidence, " and ") + ", and no key only an iterion manifest has", nil
}

// tierValueText renders a decoded `tier:` value for a reason: a string
// quoted, anything else as Go's %v formats the decoded value (`0x0`
// reads 0, a mapping map[a:b]).
func tierValueText(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("%v", v)
}

// absentEntry reports whether err, from an open or a stat of a bundle
// entry, says the entry is not there: it does not exist (ENOENT), or a
// component of its path is no directory (ENOTDIR — the "parent" of a draft
// path may be a file). Every other error leaves the question open, and the
// probe that met it hands it up.
func absentEntry(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// dirMarker reports whether p is a directory, for the skills/ and presets/
// markers and the bundle's layout directories: absent or a non-directory is
// false, any other stat error is the error.
func dirMarker(p string) (bool, error) {
	st, err := os.Stat(p)
	if err != nil {
		if absentEntry(err) {
			return false, nil
		}
		return false, err
	}
	return st.IsDir(), nil
}

// regularFile reports whether p is a regular file, as dirMarker does for a
// directory.
func regularFile(p string) (bool, error) {
	st, err := os.Stat(p)
	if err != nil {
		if absentEntry(err) {
			return false, nil
		}
		return false, err
	}
	return st.Mode().IsRegular(), nil
}

// DirClaim answers whether dir is a bundle directory by the ONE definition
// this package owns (the markers above): claimed = it carries an iterion
// manifest — either spelling, by the SHAPE verdict, never by existence
// alone — or a skills/ or presets/ directory; openable = main.bot sits beside the
// claim. Discovery's walk and the localize path judge directories through
// this verdict (ADR-140), so a directory cannot be a bundle on one surface
// and a descent on another. reason, when the directory is not claimed but
// carries a manifest, names why that manifest is not ours.
//
// A marker the probe cannot read leaves the directory unclaimed here when
// no other marker claims it, the reason naming the error: discovery lists
// what it can decide. A caller that opens what it finds uses the probes
// that hand the error up (ProbeDirForMainBot, ProbeDirForEntry,
// OpenForWorkflow).
func DirClaim(dir string) (claimed, openable bool, reason string) {
	claimed, reason, err := directoryClaim(dir)
	if err != nil {
		return false, false, err.Error()
	}
	if !claimed {
		return false, false, reason
	}
	_, err = os.Stat(filepath.Join(dir, MainBotFile))
	return true, err == nil, reason
}

// directoryClaim is shared by discovery and file promotion, including a
// studio draft whose main.bot has not been written yet. A marker that
// claims decides, whatever another marker's probe met: a valid manifest
// makes a bundle beside a skills/ whose stat fails, and the opener then
// meets that stat in the bundle's layout. When no marker claims, err is the
// first probe error that is not foreign, else the first foreign one
// (preferProbeError): the directory is then neither claimed nor refused,
// and the caller hands the error up.
func directoryClaim(dir string) (claimed bool, reason string, err error) {
	var firstErr error
	for _, marker := range dirMarkers {
		p := filepath.Join(dir, marker)
		if marker == DirSkills || marker == DirPresets {
			isDir, statErr := dirMarker(p)
			if statErr != nil {
				if preferProbeError(firstErr, statErr) {
					firstErr = fmt.Errorf("bundle: probe %s: %w", marker, statErr)
				}
				continue
			}
			if isDir {
				return true, reason, nil
			}
			continue
		}
		ok, why, probeErr := manifestVerdict(p)
		if probeErr != nil {
			if preferProbeError(firstErr, probeErr) {
				firstErr = fmt.Errorf("bundle: probe %s: %w", marker, probeErr)
			}
			continue
		}
		if ok {
			return true, reason, nil
		}
		if why != "" && reason == "" {
			reason = marker + " " + why
		}
	}
	if firstErr != nil {
		return false, "", firstErr
	}
	return false, reason, nil
}

// ForeignManifestBeside reports a file named like a manifest beside a
// main.bot that DirForMainBot did NOT read as the bundle's manifest, and
// why — the one outcome that would otherwise be silent: a typo in the only
// distinctive key, a file the parser cannot read, one over the size
// bound, a `tier:` value no iterion manifest can declare beside generic
// keys only. The file then compiles alone, without the prompts, presets and
// skills beside it; validate says so. ("", "") when no such file exists,
// or when the sibling does mark.
func ForeignManifestBeside(mainBot string) (manifest, reason string) {
	abs, err := filepath.Abs(mainBot)
	if err != nil || filepath.Base(abs) != MainBotFile {
		return "", ""
	}
	for _, name := range []string{ManifestFile, ManifestFileAlt} {
		p := filepath.Join(filepath.Dir(abs), name)
		ok, why, err := manifestVerdict(p)
		if err != nil {
			return p, "cannot be read: " + err.Error()
		}
		if !ok && why != "" {
			return p, why
		}
	}
	return "", ""
}

// DirForMainBot returns the bundle directory holding path, or "" when
// path is not a bundle's main.bot.
//
// Callers outside pkg/bundle need this to decide whether to open a
// workflow as a bundle (picking up its skills, prompts, presets and
// attachments) or as a loose file. It lives here because it encodes what
// a bundle IS — when two packages answered that question with their own
// copy of the marker list, they could disagree about it after any change
// to the layout.
//
// The path is taken as given: it names the file the caller holds, on disk
// or not — the studio validates a draft main.bot beside a manifest that
// already exists, and must get that bundle's prompts. A caller that walks
// UP a tree looking for the bundle a file belongs to must not call this
// with a constructed `<dir>/main.bot`: that is OwningDir, which requires
// the main.bot to exist.
//
// A marker the probe cannot read answers "" here; a caller that opens the
// bundle it finds calls ProbeDirForMainBot, which hands that error up.
func DirForMainBot(path string) string {
	dir, _ := ProbeDirForMainBot(path)
	return dir
}

// ProbeDirForMainBot is DirForMainBot with the error of a marker the probe
// cannot read — a manifest whose open or read fails for another reason
// than its absence (EMFILE, EIO, EACCES…), a skills/ or presets/ whose stat
// does. That directory may be a bundle: read as a loose file, its main
// would compile without the prompts and skills only the bundle puts in
// scope, and fail as if the program were at fault. ("", nil) is the
// verdict "no bundle's main.bot".
func ProbeDirForMainBot(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("bundle: resolve %s: %w", path, err)
	}
	if filepath.Base(abs) != MainBotFile {
		return "", nil
	}
	parent := filepath.Dir(abs)
	claimed, _, err := directoryClaim(parent)
	if err != nil {
		return "", err
	}
	if claimed {
		return parent, nil
	}
	return "", nil
}

// OwningDir is the root of the bundle a workflow file BELONGS to: the
// nearest directory, from the file's own upward, that holds an existing
// main.bot beside a marker — or "" for a loose file. The existence check
// is what sets it apart from DirForMainBot: a directory that merely
// carries a skills/ directory or a manifest (a repository root, a manifest
// whose main.bot lives elsewhere) is not a bundle, and a loose file under
// it is nobody's. Every walk-up shares this one answer — OpenForWorkflow
// here, `iterion dsl migrate` when it raises a bundle's floor.
//
// The repository root bounds the search: the bundle a file belongs to
// lives in the same repository, so the walk checks the root and stops.
// Past it the answer was whatever a directory of the operator's happened
// to mark — a skills/-carrying agent home took the floor of a loose file
// under an unbundled repository (#1367). A nested repository (a
// submodule, a linked worktree) is its own boundary: the file belongs to
// the inner one. A tree with no .git at all walks on, to the filesystem
// root. The boundary shares ambient.RepoRoot's .git rule: an EMPTY or
// non-pointer .git file (a corrupt checkout) is no boundary, and neither is
// a .git directory that is no repository to git (no HEAD, objects/, refs/) —
// the walk crosses both, and the pre-#1367 misattribution survives those
// shapes.
//
// A main.bot or a marker the walk cannot probe answers "" here;
// OpenForWorkflow walks with owningDir, which hands that error up.
//
// A permission or a symlink loop met at an ANCESTOR of the file's own
// directory (foreignProbeError) reads as that directory owning nothing, and
// the walk climbs on: the file may be another user's — a main.bot and a
// mode-0600 manifest in a shared /tmp — and every loose workflow below it
// would otherwise be refused. Any other probe error, at any level, is the
// walk's: a transient errno at a bundle's root keeps its workflows/ export
// from compiling loose.
func OwningDir(path string) string {
	dir, _ := owningDir(path, "")
	return dir
}

// owningDir is OwningDir with the error of a probe the walk cannot answer:
// a stat of a main.bot or a marker that fails for another reason than
// absence, a manifest that cannot be read (ProbeDirForMainBot) — a
// *WalkError naming the directory the walk had reached.
func owningDir(path, root string) (string, error) {
	if path == "" {
		return "", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("bundle: resolve %s: %w", path, err)
	}
	own := filepath.Dir(abs)
	if root != "" {
		root, err = filepath.Abs(root)
		if err != nil {
			return "", fmt.Errorf("bundle: resolve collection root: %w", err)
		}
		rel, err := filepath.Rel(root, own)
		if err != nil || !filepath.IsLocal(rel) {
			return "", errors.New("bundle: workflow outside its collection")
		}
		// Use the root's spelling even on case-insensitive filesystems.
		own = filepath.Join(root, rel)
	}
	for dir := own; ; dir = filepath.Dir(dir) {
		main := filepath.Join(dir, MainBotFile)
		isFile, probeErr := regularFile(main)
		if probeErr != nil {
			probeErr = fmt.Errorf("bundle: probe %s: %w", main, probeErr)
		} else if isFile {
			var owner string
			owner, probeErr = ProbeDirForMainBot(main)
			if probeErr == nil && owner != "" {
				return dir, nil
			}
		}
		if probeErr != nil && (dir == own || !foreignProbeError(probeErr)) {
			return "", &WalkError{Dir: dir, Err: probeErr}
		}
		if dir == root || ambient.IsRepoRoot(dir) {
			return "", nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
	}
}

// WalkError is an error the walk from a workflow file to the bundle it
// belongs to (OpenForWorkflow) met at Dir — the file's own directory or an
// ancestor of it, absolute: a probe there that cannot answer, or the open
// of the bundle the walk found there. Its text and its chain are Err's;
// Dir is for a boundary that names the walk's files to a client, which
// cuts the server's layout at it (the launch path's relLaunchError).
type WalkError struct {
	Dir string
	Err error
}

func (e *WalkError) Error() string { return e.Err.Error() }

func (e *WalkError) Unwrap() error { return e.Err }

// foreignProbeError reports whether err, from a probe of a main.bot or a
// marker, is a permission (EACCES, EPERM) or a symlink loop (ELOOP): the
// same answer on every attempt, and the shape of a file another user owns.
func foreignProbeError(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ELOOP)
}

// preferProbeError reports whether a marker's probe error next replaces the
// one directoryClaim holds: the first error answers, except that an error
// that is not foreign (EIO, EMFILE, ENAMETOOLONG…, on any marker) outweighs
// a foreign one (a permission or loop error met earlier in dirMarkers
// order). Kept in marker order, the foreign error would hide the other, and
// owningDir would climb past the directory as if it held no bundle.
func preferProbeError(held, next error) bool {
	return held == nil || (foreignProbeError(held) && !foreignProbeError(next))
}

// DirForEntry returns the bundle directory a root-level workflow file is an
// entry of — the file's own directory when it holds an EXISTING main.bot
// the markers (DirForMainBot) make a bundle — or "" when it is no entry: a
// loose file, a non-.bot file, or a file under the bundle's subdirectories
// (lib/, prompts/, …), which is a fragment of its unit, not an entry.
//
// Where DirForMainBot answers for main.bot alone, written or not (a
// draft), DirForEntry answers for the file on disk under any name, so a
// bundle's sibling entries — the extend.bot or sync-harness.bot a README
// names next to main.bot (#1367) — open with the bundle the way main.bot
// does, and the file and directory forms of one bundle give one verdict.
//
// A main.bot or a marker the probe cannot read answers "" here; a caller
// that opens the bundle it finds calls ProbeDirForEntry.
func DirForEntry(path string) string {
	dir, _ := ProbeDirForEntry(path)
	return dir
}

// ProbeDirForEntry is DirForEntry with the error of a probe that cannot
// answer — a stat of the candidate or of the main.bot beside it that fails
// for another reason than absence, a marker ProbeDirForMainBot cannot
// read. ("", nil) is the verdict "no bundle's entry".
func ProbeDirForEntry(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("bundle: resolve %s: %w", path, err)
	}
	if !workflowfile.IsWorkflowFile(abs) {
		return "", nil
	}
	// An existing candidate must be the file itself: a DIRECTORY named
	// *.bot is no entry. A candidate not on disk answers as given — the
	// twin of a draft, as DirForMainBot answers for a draft main.bot.
	info, statErr := os.Stat(abs)
	switch {
	case statErr == nil && !info.Mode().IsRegular():
		return "", nil
	case statErr != nil && !absentEntry(statErr):
		return "", fmt.Errorf("bundle: probe %s: %w", abs, statErr)
	}
	parent := filepath.Dir(abs)
	main := filepath.Join(parent, MainBotFile)
	isFile, err := regularFile(main)
	if err != nil {
		return "", fmt.Errorf("bundle: probe %s: %w", main, err)
	}
	if !isFile {
		return "", nil
	}
	owner, err := ProbeDirForMainBot(main)
	if err != nil || owner == "" {
		return "", err
	}
	return parent, nil
}

// EntryForCopy returns the bundle-root entry a store-materialised COPY of
// one of dir's workflows stands for, or "". The server's inline-source
// cache names a copy `<12 hex>-<entry basename>` (materializeInlineSource;
// a studio launch records that copy as the run's FilePath — the bytes it
// launched — and the bundle as BundlePath): the copy lies OUTSIDE dir, and
// its basename with the hash prefix stripped names the entry at the root.
// main.bot's own copy resolves to main.bot like any entry's; a path inside
// dir (the file itself, not a copy), a basename the pattern does not
// shape, and a rest that is no existing regular .bot of the bundle return
// "". One helper for every surface that maps a recorded copy back to its
// entry — resume compiles it, the studio's run view reads it.
func EntryForCopy(path, dir string) string {
	if path == "" || dir == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if within(abs, root) {
		return "" // inside the bundle it is the file, not a copy of one
	}
	base := filepath.Base(abs)
	if len(base) <= 13 || base[12] != '-' || !isHex12(base[:12]) {
		return ""
	}
	rest := base[13:]
	if !workflowfile.IsWorkflowFile(rest) {
		return ""
	}
	candidate := filepath.Join(root, rest)
	if info, statErr := os.Stat(candidate); statErr != nil || !info.Mode().IsRegular() {
		return ""
	}
	return candidate
}

// isHex12 reports whether s is exactly twelve lowercase hex digits — the
// prefix materializeInlineSource stamps on a copy's basename.
func isHex12(s string) bool {
	if len(s) != 12 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('0' > c || c > '9') && ('a' > c || c > 'f') {
			return false
		}
	}
	return true
}

// OpenForWorkflow opens the bundle an arbitrary workflow file belongs to
// (OwningDir). Unlike DirForMainBot, this also recognizes exported
// workflows under workflows/ so subbot children retain their bundle
// prompts, skills, attachments and sandbox mount. A workflow outside a
// bundle returns (nil, nil). A probe of the walk that cannot answer — a
// manifest that cannot be read, a marker or a main.bot whose stat fails for
// another reason than absence — is the error, wrapped: never (nil, nil),
// which would compile a bundle's workflow without its bundle. A probe's
// error and the found bundle's open error carry the directory the walk met
// them at (*WalkError), their text unchanged.
func OpenForWorkflow(path string) (*Bundle, error) {
	return OpenForWorkflowWithin(path, "")
}

// OpenForWorkflowWithin limits the owner search to the collection holding
// a resolved workflow. A snapshot has no .git to stop the walk. Its root
// is included, its parents are not. An empty root keeps OpenForWorkflow's
// ordinary repository boundary. ResolveSnapshotSource checks symlinks
// before the runner passes the resolved path here.
func OpenForWorkflowWithin(path, root string) (*Bundle, error) {
	return openForWorkflow(path, root, false)
}

// OpenForWorkflowHandedOver is OpenForWorkflow for a workflow file the
// caller compiles without reading it from disk — the .bot an author
// document stands for, written or not: a manifest export naming it is that
// workflow, never a missing file. Every other export is looked for as ever.
func OpenForWorkflowHandedOver(path string) (*Bundle, error) {
	return openForWorkflow(path, "", true)
}

func openForWorkflow(path, root string, handedOver bool) (*Bundle, error) {
	if path == "" {
		return nil, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("bundle: resolve workflow %s: %w", path, err)
	}
	dir, err := owningDir(abs, root)
	if err != nil {
		return nil, fmt.Errorf("bundle: find the bundle of %s: %w", path, err)
	}
	if dir == "" {
		return nil, nil
	}
	standIn := ""
	if handedOver {
		standIn = abs
	}
	b, openErr := openDir(dir, "", standIn)
	if openErr != nil {
		return nil, &WalkError{Dir: dir, Err: openErr}
	}
	return b, nil
}

// Kind discriminates how a workflow path was supplied.
type Kind int

const (
	// KindBot is a plain `.bot` source file.
	KindBot Kind = iota
	// KindBundle is a `.botz` archive (ZIP; older bundles: tar.gz).
	KindBundle
	// KindBundleDir is a directory whose root already contains a
	// recognised bundle layout (`main.bot` at the top).
	// Useful for dev workflows that author bundles in-place.
	KindBundleDir
)

func (k Kind) String() string {
	switch k {
	case KindBot:
		return "bot"
	case KindBundle:
		return "bundle"
	case KindBundleDir:
		return "bundle-dir"
	}
	return "unknown"
}

// Bundle is a resolved, on-disk bundle ready for runtime consumption.
// All path fields are absolute; optional resource directories are the
// empty string when not present in the bundle.
type Bundle struct {
	// Dir is the absolute path of the extracted (or in-place) bundle
	// root. Engine consumers should treat it as read-only.
	Dir string

	// Manifest holds the parsed `manifest.yaml`. Nil when the bundle
	// omits the file (allowed — the field is optional).
	Manifest *Manifest

	// IterPath is the absolute path of the workflow source file
	// inside the bundle (`main.bot`, at the bundle root).
	IterPath string

	// SkillsDir is `<Dir>/skills` when the directory exists, else "".
	SkillsDir string

	// PromptsDir is `<Dir>/prompts` when the directory exists, else "".
	PromptsDir string

	// AttachmentsDir is `<Dir>/attachments` when the directory exists,
	// else "". Holds pre-bundled default values for the workflow's
	// `attachments:` block — runtime uploads (Launch modal) override.
	AttachmentsDir string

	// PresetsDir is `<Dir>/presets` when the directory exists, else "".
	// Holds file-based presets (`<name>.md`, YAML frontmatter + prompt
	// body) — named sous-bots that bias the workflow at launch. Parsed
	// by LoadPresets; merged into the runtime workflow's preset set by
	// the engine at run start.
	PresetsDir string

	// Hash is the SHA-256 of the bundle's logical content (the sorted
	// (relative-path, file-bytes) sequence), used as the cache key. It is
	// independent of the container format, so a ZIP bundle and a legacy
	// tar.gz bundle with identical files share the same hash. Empty for
	// KindBundleDir bundles (no archive to hash; callers handle directory
	// bundles per-run).
	Hash string

	// SourcePath is the original `.botz` filesystem path for KindBundle,
	// or the source directory for KindBundleDir. Persisted with the run
	// so resume can re-extract from the same archive after a cache GC.
	SourcePath string

	// Kind discriminates how the bundle was supplied.
	Kind Kind
}

// Name is the bundle's declared id — the manifest's `name:` — or "" when
// there is no bundle, or a bundle without a manifest (a directory marked
// by `skills/` alone is one). Every reader of the id goes through here:
// the Manifest field is nil in that second case, and a bare dereference
// of it took a dispatcher daemon down on its first dispatch.
func (b *Bundle) Name() string {
	if b == nil || b.Manifest == nil {
		return ""
	}
	return b.Manifest.Name
}
