package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
	"github.com/iterion-cloud/iterion/pkg/dsl/migrate"
)

// ErrFixWouldChange is RunFix's error under Check when a file, a side file
// or a manifest floor would change.
var ErrFixWouldChange = errors.New("fix: a file would change")

// TargetFile is one file's outcome of `fix --to`.
type TargetFile struct {
	Path     string                 `json:"path"`
	Changed  bool                   `json:"changed"`
	Written  bool                   `json:"written"`
	Rewrites []fix.Rewrite          `json:"rewrites,omitempty"`
	Left     []fix.Leftover         `json:"left,omitempty"`
	Prompts  []migrate.PromptChange `json:"prompts,omitempty"`
	// Loose says, for a file moved to profile 2 that belongs to no bundle,
	// why no engine floor was raised for it.
	Loose string `json:"loose,omitempty"`
}

// SideFileOutcome is a file `fix --to` writes beside a bot — a preset, the
// bundle manifest — or would.
type SideFileOutcome struct {
	Path      string `json:"path"`
	Construct string `json:"construct"`
	Created   bool   `json:"created"`
	Written   bool   `json:"written"`
}

// runFixTo is RunFix toward opts.To (pkg/dsl/fix.ToV8): every file is
// planned and proven before any is written, and one refusal anywhere
// writes nothing anywhere — the rule of `dsl migrate`, whose rewrite it
// carries. A write that fails stops the run, reporting what it wrote
// before the error; the side files are written before the bots, so a
// preset is then left in its file and in its block, which read the same,
// and a rerun finishes the move (a preset file that carries exactly what
// the move writes is the preset moved already). A file named twice, under
// two spellings, is planned once. A bundle with a file moved to profile 2 gets its
// `requires.iterion` raised as `dsl migrate` raises it. Nothing is
// written under DryRun or Check.
func runFixTo(ctx context.Context, opts FixOptions) (FixResult, error) {
	var res FixResult
	if err := fix.CheckTarget(opts.To); err != nil {
		return res, fmt.Errorf("fix: %w", err)
	}
	if f := strings.TrimPrefix(strings.TrimSpace(opts.Floor), "v"); f != "" {
		if _, ok := bundle.CompareVersions(f, "0"); !ok {
			return res, fmt.Errorf("fix: --floor %q cannot be ordered: give a dotted numeric version (3.141.0), or omit it for this build's", opts.Floor)
		}
	}
	floor, err := resolveFloor(opts.Floor, 2)
	if err != nil {
		return res, err
	}
	files, err := collectBotFiles("fix", opts.Paths)
	if err != nil {
		return res, err
	}
	files = unitFiles(files)
	write := !opts.DryRun && !opts.Check

	type planned struct {
		path string
		out  *fix.TargetResult
	}
	var plans []planned
	sides := map[string]fix.SideFile{}
	movedDirs := map[string]bool{}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			return res, fmt.Errorf("fix: %w", err)
		}
		out, err := fix.ToV8(path, raw, fix.Options{StrictPrompts: opts.StrictPrompts})
		if err != nil {
			res.Refused = append(res.Refused, err.Error())
			continue
		}
		tf := TargetFile{Path: path, Changed: out.Changed, Rewrites: out.Rewrites, Left: out.Left, Prompts: out.Prompts}
		if out.ProfileMoved {
			if dir := bundle.OwningDir(path); dir != "" {
				movedDirs[dir] = true
			} else {
				tf.Loose = looseFileNote(2)
			}
		}
		for _, sf := range out.Files {
			if prev, dup := sides[sf.Path]; dup && string(prev.Content) != string(sf.Content) {
				res.Refused = append(res.Refused, fmt.Sprintf("%s: two files of the run rewrite it otherwise", sf.Path))
				continue
			}
			sides[sf.Path] = sf
		}
		res.Targets = append(res.Targets, tf)
		plans = append(plans, planned{path, out})
	}
	if len(res.Refused) > 0 {
		reportFixTo(opts, res, true)
		return res, fmt.Errorf("%w — nothing was written:\n  %s", ErrFixRefused, strings.Join(res.Refused, "\n  "))
	}

	// The floors, decided before a byte is written, on the sources as the
	// rewrite leaves them: a source the read budget cuts short uses what
	// nobody read (C256), so the run is refused, nothing written.
	dirs := make([]string, 0, len(movedDirs))
	for d := range movedDirs {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	need := map[string]string{}
	for _, dir := range dirs {
		staged := map[string]string{}
		for _, p := range plans {
			if !p.out.Changed || bundle.OwningDir(p.path) != dir {
				continue
			}
			if rel, err := filepath.Rel(dir, p.path); err == nil {
				staged[filepath.ToSlash(rel)] = string(p.out.Fixed)
			}
		}
		syntax := bundle.MaxSyntaxRequirementsDirStaged(dir, staged)
		if len(syntax.Short) > 0 {
			reportFixTo(opts, res, true)
			return res, fmt.Errorf("%w: %s: the floor its sources need cannot be told — not read whole (C256): %s — nothing was written", ErrFixRefused, dir, strings.Join(syntax.Short, "; "))
		}
		bundleFloor := floor
		if req, _ := bundle.RequiredRelease(syntax); req != "" {
			if c, ok := bundle.CompareVersions(req, bundleFloor); !ok || c > 0 {
				bundleFloor = req
			}
		}
		need[dir] = bundleFloor
	}

	// The side files go first, the bots after them: a write that fails
	// part way then leaves a preset in its file and in the block it came
	// from, which read the same, never in neither. From the first write on,
	// a failure reports what was written before its error: the files left
	// on disk are the author's to see.
	stopped := func(err error) (FixResult, error) {
		reportFixTo(opts, res, true)
		return res, err
	}
	paths := make([]string, 0, len(sides))
	for p := range sides {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		sf := sides[path]
		o := SideFileOutcome{Path: path, Construct: sf.Construct, Created: sf.Original == nil}
		if write {
			if err := writeSideFile(ctx, sf); err != nil {
				return stopped(fmt.Errorf("fix: write %s: %w", path, err))
			}
			o.Written = true
		}
		res.SideFiles = append(res.SideFiles, o)
	}
	if write {
		for i, p := range plans {
			if !bytesChanged(p.out) {
				continue
			}
			info, err := os.Stat(p.path)
			if err != nil {
				return stopped(fmt.Errorf("fix: %w", err))
			}
			if err := replaceBotFile(ctx, p.path, p.out.Original, p.out.Fixed, info.Mode().Perm()); err != nil {
				return stopped(fmt.Errorf("fix: write %s: %w", p.path, err))
			}
			res.Targets[i].Written = true
		}
	}

	for _, dir := range dirs {
		mp := manifestPath(dir)
		if mp == "" {
			res.Manifests = append(res.Manifests, ManifestFloor{
				Path:    filepath.Join(dir, bundle.ManifestFile),
				Skipped: "no manifest to carry requires.iterion — create one (`iterion bots create` writes one); until then `iterion validate` asks for the floor (C252)",
			})
			continue
		}
		var mf ManifestFloor
		if _, edited := sides[mp]; edited && !write {
			// The manifest is rewritten by the same run (compat): its floor
			// is read off the bytes the rewrite leaves, not the disk's.
			mf, err = manifestFloorStaged(mp, sides[mp].Content, need[dir])
		} else {
			mf, err = raiseManifestFloor(mp, need[dir], write)
		}
		if err != nil {
			return stopped(err)
		}
		res.Manifests = append(res.Manifests, mf)
	}

	reportFixTo(opts, res, false)
	if opts.Check {
		for _, f := range res.Targets {
			if f.Changed {
				return res, fmt.Errorf("%w: %s", ErrFixWouldChange, f.Path)
			}
		}
		for _, m := range res.Manifests {
			if m.To != "" && !m.Written && m.Skipped == "" {
				return res, fmt.Errorf("%w: %s (requires.iterion %s → %s)", ErrFixWouldChange, m.Path, m.From, m.To)
			}
		}
	}
	return res, nil
}

// bytesChanged reports whether the bot's own bytes change.
func bytesChanged(r *fix.TargetResult) bool { return string(r.Fixed) != string(r.Original) }

// writeSideFile writes a file the rewrite plans beside a bot under the
// authoring lock, over the bytes the plan read — a creation when it read an
// absence — its directory made first.
func writeSideFile(ctx context.Context, sf fix.SideFile) error {
	perm := os.FileMode(0o644)
	if sf.Original != nil {
		info, err := os.Stat(sf.Path)
		if err != nil {
			return err
		}
		perm = info.Mode().Perm()
	} else if err := os.MkdirAll(filepath.Dir(sf.Path), 0o755); err != nil {
		return err
	}
	return replaceBotFile(ctx, sf.Path, sf.Original, sf.Content, perm)
}

// manifestFloorStaged is raiseManifestFloor's verdict, nothing written,
// read off the manifest bytes a rewrite of the same run leaves.
func manifestFloorStaged(path string, body []byte, floor string) (ManifestFloor, error) {
	out := ManifestFloor{Path: path}
	_, m, err := bundle.PatchManifest(path, body, bundle.ManifestPatch{})
	if err != nil {
		return out, fmt.Errorf("fix: %w", err)
	}
	if m != nil && m.Requires != nil {
		out.From = m.Requires.Iterion
	}
	if floor == "" {
		out.Skipped = "this build has no version to write and the profile no release on record: declare `requires: { iterion: \">= <the release that reads the profile>\" }` by hand"
		return out, nil
	}
	if out.From != "" {
		have := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out.From), ">="))
		if cmp, ok := bundle.CompareVersions(have, floor); ok && cmp >= 0 {
			out.Skipped = "already at or above the floor"
			return out, nil
		}
	}
	out.To = ">= " + floor
	return out, nil
}

// reportFixTo prints the run's outcome. stopped is a run that ended before
// its writes were done — refused, nothing written, or cut short by a
// failed write: a file is then called fixed only when it was written, and
// the side files and manifests listed are the ones written before the
// error.
func reportFixTo(opts FixOptions, res FixResult, stopped bool) {
	p := opts.Printer
	if p == nil {
		return
	}
	if p.Format == OutputJSON {
		p.JSON(struct {
			Targets   []TargetFile      `json:"targets"`
			SideFiles []SideFileOutcome `json:"side_files,omitempty"`
			Manifests []ManifestFloor   `json:"manifests,omitempty"`
			Refused   []string          `json:"refused,omitempty"`
		}{res.Targets, res.SideFiles, res.Manifests, res.Refused})
		return
	}
	verb := "fixed"
	if opts.DryRun || opts.Check {
		verb = "would fix"
	}
	for _, f := range res.Targets {
		switch {
		case !f.Changed && len(f.Left) == 0:
			p.Line("%s: nothing v8 removes", f.Path)
		case !f.Changed:
			p.Line("%s: nothing mechanical to rewrite for v8, %d construct(s) left to you", f.Path, len(f.Left))
		case stopped && !f.Written && verb == "fixed":
			p.Line("%s not written: the run stopped before it (%d rewrite(s), %d construct(s) left to you)", f.Path, len(f.Rewrites), len(f.Left))
		default:
			p.Line("%s %s for v8 (%d rewrite(s), %d construct(s) left to you)", verb, f.Path, len(f.Rewrites), len(f.Left))
		}
		if f.Loose != "" {
			p.Line("  %s", f.Loose)
		}
		if opts.DryRun || opts.Check {
			for _, r := range f.Rewrites {
				where := fmt.Sprintf("%d", r.Line)
				if r.File != "" {
					where = fmt.Sprintf("%s:%d", r.File, r.Line)
				}
				switch {
				case r.Writes != "":
					p.Line("  %s: [%s] %s → %s", where, r.Construct, r.From, r.Writes)
				case r.To == "":
					p.Line("  %s: [%s] - %s", where, r.Construct, r.From)
				case r.From == "":
					p.Line("  %s: [%s] + %s", where, r.Construct, r.To)
				default:
					p.Line("  %s: [%s] %s → %s", where, r.Construct, r.From, r.To)
				}
			}
		}
		if opts.ShowPrompts {
			for _, pc := range f.Prompts {
				p.Line("  prompt %s (line %d): %d blank line(s) now reach the model as paragraph breaks", pc.Name, pc.Line, pc.BlankLines)
			}
		}
		for _, l := range f.Left {
			where := "file"
			if l.Line > 0 {
				where = fmt.Sprintf("line %d", l.Line)
			}
			if l.Node != "" {
				where += ", " + l.Node
			}
			p.Line("  left [%s] %s — %s", l.Construct, where, l.Why)
			p.Line("    remedy: %s (%s)", l.Remedy, l.Link)
		}
	}
	for _, s := range res.SideFiles {
		verb := "wrote"
		if !s.Written {
			verb = "would write"
		}
		p.Line("%s %s [%s]", verb, s.Path, s.Construct)
	}
	for _, m := range res.Manifests {
		switch {
		case m.Skipped != "":
			p.Line("%s: requires.iterion left alone — %s", m.Path, m.Skipped)
		case m.Written:
			p.Line("%s: requires.iterion %q → %q", m.Path, m.From, m.To)
		default:
			p.Line("%s: would set requires.iterion %q → %q", m.Path, m.From, m.To)
		}
	}
	for _, r := range res.Refused {
		p.Line("refused: %s", r)
	}
}
