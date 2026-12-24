//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The filesystem twin of the Mongo protocol-1 birth over orphan rows of the
// run_id-keyed domains (pkg/store/mongo refusePreexistingPayload). Under
// data protocol 1 the filesystem store keeps turns, tags, git metadata,
// route decisions and interactions under the birth's own root,
// .run-data-v1/f<F>/<run>/<birth>/, and refuses an unbound read of a
// protocol-1 run (CheckRunDataBinding): an orphan an unbound writer leaves
// under runs/<run>/ is never served to the birth, which is admitted beside
// it.

// fsRunScopedWriter writes, under ctx, the record mark names for run id in
// one run_id-keyed domain; domain is where a write without a protocol-1
// binding puts it under runs/<run>/.
type fsRunScopedWriter struct {
	name, domain string
	write        func(ctx context.Context, s *FilesystemRunStore, id, mark string) error
}

var fsRunScopedWriters = []fsRunScopedWriter{
	{"WriteTurn", "turns", func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.WriteTurn(ctx, &TurnCheckpoint{RunID: id, NodeID: mark, Backend: "claw", Messages: []byte(`[{"role":"user"}]`)})
	}},
	{"SetRunTags", "tags.json", func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.SetRunTags(ctx, id, []string{mark})
	}},
	{"SaveRunGitMeta", "gitmeta.json", func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.SaveRunGitMeta(ctx, id, &RunGitMeta{BaseCommit: mark})
	}},
	{"ClaimRouteDecision", "route_decisions.json", func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		claimed, existing, err := s.ClaimRouteDecision(ctx, RouteDecision{RunID: id, Decision: mark}, time.Time{})
		if err == nil && !claimed {
			return fmt.Errorf("the claim met the decision %+v", existing)
		}
		return err
	}},
	{"WriteInteraction", "interactions", func(ctx context.Context, s *FilesystemRunStore, id, mark string) error {
		return s.WriteInteraction(ctx, &Interaction{RunID: id, ID: mark, NodeID: mark, Questions: map[string]any{"q": mark}})
	}},
}

// fsRunScopedReader reads run id under ctx through one reader of a
// run_id-keyed domain, asking for the record mark names, and names what it
// serves: "<reader>:<record>". A miss serves nothing.
type fsRunScopedReader struct {
	name string
	read func(ctx context.Context, s *FilesystemRunStore, id, mark string) ([]string, error)
}

// fsTurnReader adapts a reader of one turn: ErrTurnNotFound is a miss.
func fsTurnReader(name string, read func(ctx context.Context, s *FilesystemRunStore, id, mark string) (*TurnCheckpoint, error)) fsRunScopedReader {
	return fsRunScopedReader{name, func(ctx context.Context, s *FilesystemRunStore, id, mark string) ([]string, error) {
		tc, err := read(ctx, s, id, mark)
		if errors.Is(err, ErrTurnNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []string{tc.NodeID}, nil
	}}
}

var fsRunScopedReaders = []fsRunScopedReader{
	{"ListTurns", func(ctx context.Context, s *FilesystemRunStore, id, mark string) ([]string, error) {
		list, err := s.ListTurns(ctx, id, mark, 0)
		var served []string
		for _, tc := range list {
			served = append(served, tc.NodeID)
		}
		return served, err
	}},
	fsTurnReader("LoadTurn", func(ctx context.Context, s *FilesystemRunStore, id, mark string) (*TurnCheckpoint, error) {
		return s.LoadTurn(ctx, id, mark, 0, 0)
	}),
	fsTurnReader("LatestTurn", func(ctx context.Context, s *FilesystemRunStore, id, mark string) (*TurnCheckpoint, error) {
		return s.LatestTurn(ctx, id, mark)
	}),
	fsTurnReader("LoadTurnAtIndex", func(ctx context.Context, s *FilesystemRunStore, id, mark string) (*TurnCheckpoint, error) {
		return s.LoadTurnAtIndex(ctx, id, mark, 0)
	}),
	{"LoadTurnMessages", func(ctx context.Context, s *FilesystemRunStore, id, mark string) ([]string, error) {
		messages, err := s.LoadTurnMessages(ctx, id, mark, 0, 0)
		if errors.Is(err, ErrTurnNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []string{string(messages)}, nil
	}},
	{"GetRunTags", func(ctx context.Context, s *FilesystemRunStore, id, _ string) ([]string, error) {
		return s.GetRunTags(ctx, id)
	}},
	{"LoadRunGitMeta", func(ctx context.Context, s *FilesystemRunStore, id, _ string) ([]string, error) {
		meta, err := s.LoadRunGitMeta(ctx, id)
		if err != nil || meta == nil {
			return nil, err
		}
		return []string{meta.BaseCommit}, nil
	}},
	{"ListRouteDecisions", func(ctx context.Context, s *FilesystemRunStore, id, _ string) ([]string, error) {
		decisions, err := s.ListRouteDecisions(ctx, id)
		var served []string
		for _, d := range decisions {
			served = append(served, d.Decision)
		}
		return served, err
	}},
	{"LoadInteraction", func(ctx context.Context, s *FilesystemRunStore, id, mark string) ([]string, error) {
		in, err := s.LoadInteraction(ctx, id, mark)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []string{fmt.Sprint(in.Questions["q"])}, nil
	}},
	{"ListInteractions", func(ctx context.Context, s *FilesystemRunStore, id, _ string) ([]string, error) {
		return s.ListInteractions(ctx, id)
	}},
}

// bindFilesystemProtocolOne binds ctx to run r's protocol-1 header and
// format f.
func bindFilesystemProtocolOne(t *testing.T, ctx context.Context, r *Run, f ValueFormat) context.Context {
	t.Helper()
	binding, err := CaptureRunDataBinding(RunDataHeader{RunID: r.ID, Format: f, Protocol: IncarnationRunData, BirthID: r.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	bound, err = WithRunValueFormat(bound, RunValueFormat{RunID: r.ID, Format: f})
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

// TestFilesystemProtocolOneBirthServesNoOrphanRunScopedRows: an unbound
// writer of an ID no run holds — never held, or freed by the prune of
// protocol-1 birth A — writes its record in one run_id-keyed domain, under
// runs/<run>/. A route decision is refused there (ClaimRouteDecision needs
// an existing run), so no orphan holds one. A protocol-1 birth under that ID
// is admitted beside the orphan, except an exact birth over an interaction
// (checkExactBirthNamespace), and none of its bound reads serves the orphan:
// they read the birth's own root. Its unbound reads are refused with
// ErrRunDataBindingRequired, so no reader of the run reaches runs/<run>/.
func TestFilesystemProtocolOneBirthServesNoOrphanRunScopedRows(t *testing.T) {
	requireIncarnation(t)
	const id = "selected"
	for _, history := range []string{"fresh", "successor"} {
		for _, f := range []ValueFormat{LegacyValueFormat, ExactValueFormat} {
			for _, w := range fsRunScopedWriters {
				t.Run(fmt.Sprintf("%s/f%d/%s", history, f, w.domain), func(t *testing.T) {
					s, err := New(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					ctx := context.Background()
					spec := RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: IncarnationRunData}
					if history == "successor" {
						a, err := s.CreateRunWithValueFormat(ctx, spec)
						if err != nil {
							t.Fatal(err)
						}
						if err := s.DeleteRun(bindFilesystemProtocolOne(t, ctx, a, f), id); err != nil {
							t.Fatal(err)
						}
						if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
							t.Fatalf("prune %d %v", n, err)
						}
					}
					err = w.write(ctx, s, id, "orphan")
					if w.domain == "route_decisions.json" {
						if !errors.Is(err, ErrRunNotFound) {
							t.Fatalf("the unbound claim on an ID no run holds = %v, want ErrRunNotFound", err)
						}
					} else {
						if err != nil {
							t.Fatalf("fixture: the unbound %s on an ID no run holds: %v", w.name, err)
						}
						if _, err := os.Stat(filepath.Join(s.runDir(id), w.domain)); err != nil {
							t.Fatalf("fixture: the orphan %s is not under runs/%s: %v", w.domain, id, err)
						}
					}
					b, err := s.CreateRunWithValueFormat(ctx, spec)
					if f == ExactValueFormat && w.domain == "interactions" {
						if !errors.Is(err, ErrInvalidValueFormat) {
							t.Fatalf("the exact birth over an orphan interaction = %v, want ErrInvalidValueFormat", err)
						}
						return
					}
					if err != nil {
						t.Fatalf("the protocol-1 birth beside the orphan %s: %v", w.domain, err)
					}
					bound := bindFilesystemProtocolOne(t, ctx, b, f)
					for _, r := range fsRunScopedReaders {
						if served, err := r.read(bound, s, id, "orphan"); err != nil || len(served) != 0 {
							t.Errorf("birth %s's bound %s serves %v, err %v, want nothing", b.BirthID, r.name, served, err)
						}
						if served, err := r.read(ctx, s, id, "orphan"); !errors.Is(err, ErrRunDataBindingRequired) {
							t.Errorf("an unbound %s of the protocol-1 run serves %v, err %v, want ErrRunDataBindingRequired", r.name, served, err)
						}
					}
				})
			}
		}
	}
}
