package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
	"github.com/iterion-cloud/iterion/pkg/dsl/unit"
)

// FixOptions drive `iterion fix`.
type FixOptions struct {
	// Paths are `.bot` files, bundle directories or directories to walk.
	Paths []string
	// DryRun lists every edit and writes nothing.
	DryRun bool
	// To names the release whose removed constructs the run rewrites
	// (fix.TargetV8); empty, the run applies the remedies of compile
	// diagnostics, as without it.
	To string
	// Check writes nothing and fails when a file would change (`--to`
	// only: a CI gate).
	Check bool
	// StrictPrompts leaves profile 1 to the author when a named prompt
	// keeps paragraph breaks it used to lose (`--to` only).
	StrictPrompts bool
	// ShowPrompts lists those prompts in the report (`--to` only).
	ShowPrompts bool
	// Floor is the engine version a bundle moved to profile 2 must require
	// at least (`--to` only; MigrateDSLOptions.Floor).
	Floor string
	// Printer receives the report; nil is silent.
	Printer *Printer
}

// FixedFile is one file's outcome.
type FixedFile struct {
	Path    string     `json:"path"`
	Changed bool       `json:"changed"`
	Written bool       `json:"written"`
	Edits   []fix.Edit `json:"edits,omitempty"`
	Left    []fix.Left `json:"left,omitempty"`
}

// FixResult is the whole run's outcome.
type FixResult struct {
	Files []FixedFile `json:"files"`
	// Refused lists the files the fixer would not rewrite, with why.
	Refused []string `json:"refused,omitempty"`
	// Targets, SideFiles and Manifests are the outcome of a run with
	// FixOptions.To: each file's rewrites and what is left to its author,
	// the files written beside the bots, the bundle floors raised.
	Targets   []TargetFile      `json:"targets,omitempty"`
	SideFiles []SideFileOutcome `json:"side_files,omitempty"`
	Manifests []ManifestFloor   `json:"manifests,omitempty"`
}

// ErrFixRefused is RunFix's error when a file was refused; the others were
// fixed all the same.
var ErrFixRefused = errors.New("fix: a file was refused")

// RunFix applies the mechanical remedies of compile diagnostics to every
// `.bot` under opts.Paths (pkg/dsl/fix): each file is rewritten on its own
// bytes and proven — it parses, and compiles to the same diagnostics minus
// the fixed — before it is written. What has no mechanical remedy is listed
// by file, for the author. Under DryRun nothing is written. With opts.To,
// it rewrites the constructs that release removes instead (runFixTo). The
// context is the command's own (cobra cancels it on SIGINT): it bounds the
// wait on a file's authoring lock.
func RunFix(ctx context.Context, opts FixOptions) (FixResult, error) {
	var res FixResult
	if opts.To != "" {
		return runFixTo(ctx, opts)
	}
	if opts.Check || opts.StrictPrompts || opts.ShowPrompts || opts.Floor != "" {
		return res, errors.New("fix: --check, --strict-prompts, --show-prompts and --floor go with --to v8")
	}
	files, err := collectBotFiles("fix", opts.Paths)
	if err != nil {
		return res, err
	}
	files = unitFiles(files)
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			return res, fmt.Errorf("fix: %w", err)
		}
		out, err := fix.Bytes(path, raw)
		if err != nil {
			res.Refused = append(res.Refused, err.Error())
			continue
		}
		f := FixedFile{Path: path, Changed: out.Changed, Edits: out.Applied, Left: out.Left}
		if out.Changed && !opts.DryRun {
			info, err := os.Stat(path)
			if err != nil {
				return res, fmt.Errorf("fix: %w", err)
			}
			if err := replaceBotFile(ctx, path, raw, out.Fixed, info.Mode().Perm()); err != nil {
				if botFileLeftAsItIs(err) {
					// Refused like a file with no mechanical remedy: the
					// others are still fixed, and the command exits on
					// ErrFixRefused.
					res.Refused = append(res.Refused, err.Error())
					continue
				}
				return res, fmt.Errorf("fix: %w", err)
			}
			f.Written = true
		}
		res.Files = append(res.Files, f)
	}
	reportFix(opts, res)
	if len(res.Refused) > 0 {
		return res, ErrFixRefused
	}
	return res, nil
}

// unitFiles adds to files the fragments of every main among them: fixing a
// bot fixes its unit, each file on its own bytes. A file already listed —
// a fragment of a walked bundle, a file named twice under two spellings,
// one of them through a symlinked directory — is not listed twice: `fix
// --to` plans every file before it writes one, and the second write of a
// file planned twice would find the first's bytes and refuse.
func unitFiles(files []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			out = append(out, f)
			continue
		}
		if key := fileKey(abs); !seen[key] {
			seen[key] = true
			out = append(out, f)
		}
	}
	files = out
	out = append([]string(nil), files...)
	for _, f := range files {
		// The membership off the files' import lines (unit.MembersDir), which
		// no read budget moves: a bot past the budget lists every fragment
		// its imports reach, each then refused by its own fix with the
		// cause, rather than the ones a load cut short happened to read.
		abs, err := filepath.Abs(f)
		if err != nil {
			continue
		}
		rels, err := unit.MembersDir(abs, nil)
		if err != nil || len(rels) < 2 || rels[0] != filepath.Base(f) {
			continue // not a main with fragments
		}
		for _, rel := range rels[1:] {
			name := filepath.Join(filepath.Dir(abs), filepath.FromSlash(rel))
			key := fileKey(name)
			if seen[key] {
				continue
			}
			seen[key] = true
			p := name
			if cwd, err := os.Getwd(); err == nil {
				if r, err := filepath.Rel(cwd, name); err == nil && !strings.HasPrefix(r, "..") {
					p = r
				}
			}
			out = append(out, p)
		}
	}
	return out
}

// fileKey is the identity of the file at the absolute path abs for
// unitFiles: its directory with the symlinks resolved, joined with its own
// name, unresolved. A file named through a symlinked directory is the file
// itself, while a symlinked main.bot stays its own bundle's: two bundles
// that read one main.bot are two units, each with its own presets/ and
// manifest; abs itself when the directory does not resolve.
func fileKey(abs string) string {
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return abs
	}
	return filepath.Join(dir, filepath.Base(abs))
}

func reportFix(opts FixOptions, res FixResult) {
	p := opts.Printer
	if p == nil {
		return
	}
	if p.Format == OutputJSON {
		p.JSON(res)
		return
	}
	for _, f := range res.Files {
		switch {
		case !f.Changed:
			p.Line("%s: nothing mechanical to fix", f.Path)
		case f.Written:
			p.Line("fixed %s (%d edit(s))", f.Path, len(f.Edits))
		default:
			p.Line("would fix %s (%d edit(s))", f.Path, len(f.Edits))
		}
		if opts.DryRun || !f.Changed {
			for _, e := range f.Edits {
				p.Line("  %d:%d [%s] %s → %s", e.Line, e.Column, e.Code, e.From, e.To)
			}
		}
		for _, l := range f.Left {
			p.Line("  left [%s] %s — %s", l.Code, l.Message, l.Why)
		}
	}
	for _, r := range res.Refused {
		p.Line("refused: %s", r)
	}
}
