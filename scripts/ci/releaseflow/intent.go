package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The intent is what a publish job decided, recorded in its own run before
// it writes anything: the base, the version, the derived change, and the
// event and input it judged them under. The publish job uploads it as the
// run's `release-intent` artifact (actions/upload-artifact, between the
// intent and publish steps); only a job of that run can add an artifact to
// it, and one added before the publish job started — by the untrusted
// prepare job — is refused. reconcile adopts a release commit, and
// verify-tag publishes one, only when the run it names recorded the intent
// the commit is.

const (
	intentArtifact = "release-intent"
	intentFile     = "intent.json"
)

// intent is one run's recorded decision.
type intent struct {
	Run         string `json:"run"`
	Event       string `json:"event"`
	Input       string `json:"input"`
	Branch      string `json:"branch"`
	Base        string `json:"base"`
	Version     string `json:"version"`
	Recommended string `json:"recommended"`
	// Change is changeDigest of the derived files.
	Change string `json:"change"`
}

func (in intent) encode() []byte {
	b, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		panic(err) // a struct of strings always encodes
	}
	return append(b, '\n')
}

// changeDigest identifies a derived change set: sha256 over each path and
// its bytes, in path order, each length-prefixed.
func changeDigest(files map[string][]byte) string {
	h := sha256.New()
	for _, p := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(h, "%d:%s\x00%d:", len(p), p, len(files[p]))
		h.Write(files[p])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// decide is everything publish judges before it writes: the plan of exactly
// the gate's base, release-it's proposal within its bounds, the section, the
// derivation. A skip ends the run green; files is the derived change.
func (f *flow) decide(ctx context.Context, dir, branch, event, input, proven, base string) (in intent, files map[string][]byte, skip string, err error) {
	if !runID.MatchString(f.runID) {
		return in, nil, "", fmt.Errorf("GITHUB_RUN_ID is %q: the release commit names the run that writes it", f.runID)
	}
	if base == "" {
		return in, nil, "", fmt.Errorf("publish cuts the base the gate planned, and none was given")
	}
	p, err := f.plan(ctx, branch, event, input, proven, base)
	if err != nil || p.Skip != "" {
		return in, nil, p.Skip, err
	}
	proposal, err := handedOver(dir, "version")
	if err != nil {
		return in, nil, "", err
	}
	recommended, err := handedOver(dir, "recommended")
	if err != nil {
		return in, nil, "", err
	}
	version, skip, err := f.accept(event, branch, input, p.Current, proposal, recommended)
	if err != nil || skip != "" {
		return in, nil, skip, err
	}
	if err := f.compat(p.Base, branch); err != nil {
		return in, nil, "", err
	}
	written, err := readArtifactFile(dir, "CHANGELOG.md", 64<<20)
	if err != nil {
		return in, nil, "", err
	}
	older, err := f.git.show(p.Base, "CHANGELOG.md")
	if err != nil {
		return in, nil, "", err
	}
	section, err := sectionFrom(written, older, f.header, version)
	if err != nil {
		return in, nil, "", fmt.Errorf("the handed-over CHANGELOG.md: %w", err)
	}
	files, err = f.derive(p.Base, branch, version, section)
	if err != nil {
		return in, nil, "", err
	}
	// The cut is judged by the rule verify-tag and reconcile will judge its
	// commit by, before the intent step records anything and before publish
	// writes anything (both decide): a derivation the shape refuses — a
	// release line carrying a *Since pin main's registry lacks, say — would
	// otherwise be cut, tagged and marked done, its Release published and
	// its images dispatched, while release.yml and desktop-release.yml
	// refuse to build its binaries.
	if err := f.releaseShape(p.Base, version, files); errors.Is(err, errShapeUnread) {
		return in, nil, "", fmt.Errorf("the derived cut of v%s could not be checked against the shape a release writes, refusing to cut: %w", version, err)
	} else if err != nil {
		return in, nil, "", fmt.Errorf("the derived cut of v%s does not have the shape a release writes (the rule its commit is judged by), refusing to cut: %w", version, err)
	}
	in = intent{Run: f.runID, Event: event, Input: input, Branch: branch, Base: p.Base, Version: version, Recommended: recommended, Change: changeDigest(files)}
	return in, files, "", nil
}

// writeIntent is the intent step: it decides, and writes the intent for the
// upload step, printing cut=true; or prints cut=false on a skip.
func (f *flow) writeIntent(ctx context.Context, dir, branch, event, input, proven, base, out string, stdout io.Writer) error {
	in, _, skip, err := f.decide(ctx, dir, branch, event, input, proven, base)
	if err != nil {
		return err
	}
	if skip != "" {
		f.say("::notice::No release: %s", skip)
		fmt.Fprintln(stdout, "cut=false")
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, in.encode(), 0o644); err != nil {
		return err
	}
	f.say("intent: v%s on %s at %s (change %s)", in.Version, in.Branch, in.Base, in.Change)
	fmt.Fprintln(stdout, "cut=true")
	return nil
}

// errNoIntent is a run that carries no intent: reconcile names the
// operator's recovery, which depends on how far the release got.
var errNoIntent = errors.New("no intent recorded")

// recordedIntent reads the intent run id recorded: its one release-intent
// artifact, judged on the publish job whose window holds its creation
// (runWindow.recorder) — created after that job's attempt's prepare job
// completed and after that publish job started — strictly, with no clock
// skew: a few seconds' grace there is a window for prepare's runtime token —
// no later than that publish job completed, and no later than at,
// when the release commit was written (skew allowed: the commit date is
// git's clock, not Actions').
func (f *flow) recordedIntent(ctx context.Context, id string, win runWindow, at time.Time) (intent, error) {
	var in intent
	arts, err := f.gh.RunArtifacts(ctx, id, intentArtifact)
	if err != nil {
		return in, fmt.Errorf("list run %s's artifacts: %w", id, err)
	}
	var named []actionsArtifact
	for _, a := range arts {
		if a.Name == intentArtifact {
			named = append(named, a)
		}
	}
	if len(named) == 0 {
		return in, fmt.Errorf("run %s carries no %s artifact, want the one its publish job uploads: either no publish job of it got that far, or a \"Re-run all jobs\" of the run deleted it with every earlier artifact, and the release it wrote can no longer be proven: %w", id, intentArtifact, errNoIntent)
	}
	if len(named) != 1 {
		return in, fmt.Errorf("run %s carries %d %s artifacts, want exactly the one its publish job uploads", id, len(named), intentArtifact)
	}
	a := named[0]
	if a.Expired {
		return in, fmt.Errorf("run %s's %s artifact expired: the release can no longer be proven — an operator deletes its pending marker and releases again", id, intentArtifact)
	}
	if a.CreatedAt == nil {
		return in, fmt.Errorf("run %s's %s artifact has no creation date", id, intentArtifact)
	}
	publish, err := win.recorder(*a.CreatedAt)
	if err != nil {
		return in, err
	}
	prepareDone, err := win.prepareDone(publish)
	if err != nil {
		return in, err
	}
	switch {
	case !a.CreatedAt.After(prepareDone):
		return in, fmt.Errorf("run %s's %s artifact was created at %v, not after its prepare job completed at %v: the untrusted job could have written it", id, intentArtifact, a.CreatedAt, prepareDone)
	case !a.CreatedAt.After(*publish.StartedAt):
		return in, fmt.Errorf("run %s's %s artifact was created at %v, not after its publish job started at %v: no publish step wrote it", id, intentArtifact, a.CreatedAt, publish.StartedAt)
	case publish.CompletedAt != nil && a.CreatedAt.After(*publish.CompletedAt):
		return in, fmt.Errorf("run %s's %s artifact was created at %v, after its publish job completed at %v: no publish step wrote it", id, intentArtifact, a.CreatedAt, publish.CompletedAt)
	case a.CreatedAt.After(at.Add(runClockSkew)):
		return in, fmt.Errorf("run %s's %s artifact was created at %v, after the commit %v: the intent must precede what it records", id, intentArtifact, a.CreatedAt, at)
	}
	raw, err := f.gh.ArtifactZip(ctx, a.ID)
	if statusIs(err, http.StatusNotFound) || statusIs(err, http.StatusGone) {
		// A re-run of all jobs may leave the listing and delete the blob.
		return in, fmt.Errorf("run %s's %s artifact is listed but its content is gone (%v): %w", id, intentArtifact, err, errNoIntent)
	}
	if err != nil {
		return in, fmt.Errorf("download run %s's intent: %w", id, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return in, fmt.Errorf("run %s's intent is no zip: %w", id, err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != intentFile || zr.File[0].UncompressedSize64 > 64<<10 {
		return in, fmt.Errorf("run %s's intent artifact is not one %s", id, intentFile)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		return in, err
	}
	defer rc.Close()
	body, err := io.ReadAll(io.LimitReader(rc, 64<<10))
	if err != nil {
		return in, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("run %s's intent: %w", id, err)
	}
	if !bytes.Equal(in.encode(), body) {
		return in, fmt.Errorf("run %s's intent is not the encoding the publish job writes", id)
	}
	if in.Run != id {
		return in, fmt.Errorf("run %s's intent names run %s", id, in.Run)
	}
	return in, nil
}

// intentMatches holds a release commit to the intent its run recorded (the
// run itself is held by recordedIntent: the intent names the run it is in):
// the same base, version, branch and event, and the change the commit
// carries (committedChange) is the one whose digest the intent recorded.
func intentMatches(in intent, rc releaseCommit, run actionsRun, carried map[string][]byte) error {
	switch {
	case in.Base != rc.Parent:
		return fmt.Errorf("the intent's base is %s, the commit's parent %s", in.Base, rc.Parent)
	case in.Version != rc.Version:
		return fmt.Errorf("the intent releases v%s, the commit v%s", in.Version, rc.Version)
	case in.Branch != rc.Branch:
		return fmt.Errorf("the intent releases %s, the commit lands on %s", in.Branch, rc.Branch)
	case in.Event != run.Event:
		return fmt.Errorf("the intent was judged as %s, but the run is a %s", in.Event, run.Event)
	case in.Change != changeDigest(carried):
		return fmt.Errorf("the intent's change %s is not the commit's %s", in.Change, changeDigest(carried))
	}
	return nil
}
