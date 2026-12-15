package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"sync"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// directInputs are the launch inputs of the direct-birth tests: a string, an
// integer and a nested object.
func directInputs() map[string]any {
	return map[string]any{"target": "main", "count": 3, "nested": map[string]any{"k": "v"}}
}

// rootStampOptions is everyStampOption for a root run: no parent, and an
// execution context of its own lineage.
func rootStampOptions() []EngineOption {
	return append(everyStampOption(""), WithParentNodeID(""), WithExecutionContext(&store.ExecutionContext{
		Policy:        store.ContextPolicyReport,
		RunStore:      store.ContextRef{ID: "runs", Kind: "filesystem"},
		Workspace:     store.WorkspaceContext{Mode: store.WorkspaceInherited},
		Workflow:      store.WorkflowContext{WorkflowRevision: "sha256:stamp-launch"},
		Lineage:       store.LineageContext{RootRunID: "run"},
		LaunchSurface: "test",
	}))
}

// TestDirectBirthKeepsTheLegacyRecord is the default build's half of the
// engine's direct birth (ADR-181 D3, Exact P6): an Engine.Run that finds no
// document births it through its own launch preimage, and on a store whose
// policy births legacy the run it starts is the record the historical path
// gave, field by field: the creation spec's legacy birth
// (store.NewLegacyRunInvocation), then the engine's start on it, which stamps
// and saves. A root and a child of the same parent, every stamp option set.
func TestDirectBirthKeepsTheLegacyRecord(t *testing.T) {
	for name, child := range map[string]bool{"root": false, "child": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			start := func(direct bool) *store.Run {
				t.Helper()
				s := newCountingRunStore(t)
				exec := newStubExecutor()
				opts, parentID := rootStampOptions(), ""
				if child {
					parentID = "parent"
					bornLaunch(t, ctx, s, New(stampWorkflow(nil), s, exec, parentOptions()...), store.Run{ID: parentID})
					opts = everyStampOption(parentID)
				}
				e := New(stampWorkflow(launchBudget()), s, exec, opts...)
				runCtx := ctx
				if !direct {
					invocation, err := store.PrepareRunInvocation(ctx, s, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: e.workflow.Name, ParentRunID: parentID, Inputs: directInputs()}})
					if err != nil {
						t.Fatalf("the creation spec's legacy birth: %v", err)
					}
					runCtx = invocation.Context
				}
				if _, _, err := e.runResolveDoc(runCtx, "run", directInputs()); err != nil {
					t.Fatalf("runResolveDoc (direct %v): %v", direct, err)
				}
				_, r, err := store.ObserveRun(ctx, s, "run")
				if err != nil {
					t.Fatal(err)
				}
				if bornExact(r) {
					t.Fatalf("fixture: run born format %d × protocol %d, want a legacy birth", r.FormatVersion, r.DataProtocol)
				}
				return r
			}
			storetest.RequireSameRunRecord(t, start(false), start(true))
		})
	}
}

// goTypedInputs are direct-birth inputs a Go caller hands Engine.Run that
// the exact codec refuses: values with a JSON or text codec of their own (a
// time.Time, a json.RawMessage, a *big.Int) and a struct.
func goTypedInputs() map[string]any {
	huge, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	return map[string]any{
		"target": "main",
		"when":   time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		"raw":    json.RawMessage(`{"a": [1, 2]}`),
		"huge":   huge,
		"point": struct {
			X int `json:"x"`
		}{X: 1},
	}
}

// TestDirectBirthOfGoTypedInputsKeepsTheLegacyRecord: on a store whose
// policy births legacy, a direct Engine.Run whose inputs the exact codec
// refuses births its run (#3953), and the run it starts is the record the
// historical path gave, field by field: the creation spec's legacy birth of
// the same inputs, then the engine's start on it. Each such input reads as
// the legacy JSON record reads it back.
func TestDirectBirthOfGoTypedInputsKeepsTheLegacyRecord(t *testing.T) {
	ctx := context.Background()
	start := func(direct bool) *store.Run {
		t.Helper()
		s := newCountingRunStore(t)
		e := New(stampWorkflow(launchBudget()), s, newStubExecutor(), rootStampOptions()...)
		runCtx := ctx
		if !direct {
			invocation, err := store.PrepareRunInvocation(ctx, s, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: e.workflow.Name, Inputs: goTypedInputs()}})
			if err != nil {
				t.Fatalf("the creation spec's legacy birth: %v", err)
			}
			runCtx = invocation.Context
		}
		if _, _, err := e.runResolveDoc(runCtx, "run", goTypedInputs()); err != nil {
			t.Fatalf("runResolveDoc (direct %v): %v", direct, err)
		}
		_, r, err := store.ObserveRun(ctx, s, "run")
		if err != nil {
			t.Fatal(err)
		}
		if bornExact(r) {
			t.Fatalf("fixture: run born format %d × protocol %d, want a legacy birth", r.FormatVersion, r.DataProtocol)
		}
		return r
	}
	got := start(true)
	if got.Inputs["when"] != "2024-01-02T03:04:05Z" || got.Inputs["huge"] != 1.2345678901234568e+29 {
		t.Fatalf("the direct birth reads when %v huge %v, want them as a legacy record reads them back", got.Inputs["when"], got.Inputs["huge"])
	}
	storetest.RequireSameRunRecord(t, start(false), got)
}

// inputSavingStore is a filesystem run store that keeps the inputs of every
// whole-document save, in order.
type inputSavingStore struct {
	*store.FilesystemRunStore
	mu    sync.Mutex
	saved []map[string]any
}

func (s *inputSavingStore) SaveRun(ctx context.Context, r *store.Run) error {
	s.mu.Lock()
	s.saved = append(s.saved, r.Inputs)
	s.mu.Unlock()
	return s.FilesystemRunStore.SaveRun(ctx, r)
}

// firstSave returns the inputs of the first whole-document save.
func (s *inputSavingStore) firstSave(t *testing.T) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.saved) == 0 {
		t.Fatal("the start saved no run document")
	}
	return s.saved[0]
}

// TestDirectLegacyStartSavesTheLaunchersOwnInputs: a direct legacy
// Engine.Run starts on the launcher's own inputs, as the creation spec's
// legacy birth did, never on the birth record's reading of the ones the
// exact codec refuses: the run runResolveDoc returns holds them, and so does
// the stamp's first save, the record the var gate then re-reads
// (runPromoteAttachments).
func TestDirectLegacyStartSavesTheLaunchersOwnInputs(t *testing.T) {
	ctx := context.Background()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &inputSavingStore{FilesystemRunStore: fs}
	e := New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop()), WithFilePath("x.bot"))
	_, run, err := e.runResolveDoc(ctx, "run", goTypedInputs())
	if err != nil {
		t.Fatalf("runResolveDoc: %v", err)
	}
	if bornExact(run) {
		t.Fatalf("fixture: run born format %d × protocol %d, want a legacy birth", run.FormatVersion, run.DataProtocol)
	}
	if !reflect.DeepEqual(run.Inputs, goTypedInputs()) {
		t.Fatalf("the started run holds inputs %#v, want the launcher's %#v", run.Inputs, goTypedInputs())
	}
	if saved := s.firstSave(t); !reflect.DeepEqual(saved, goTypedInputs()) {
		t.Fatalf("the stamp's first save holds inputs %#v, want the launcher's %#v", saved, goTypedInputs())
	}
}

// TestDirectBirthOfAChildNamingAnUnreadableParentIsRefused: a direct child
// birth whose parent cannot be read is refused, typed, and births nothing,
// as the store refuses a child whose parent it cannot read.
func TestDirectBirthOfAChildNamingAnUnreadableParentIsRefused(t *testing.T) {
	ctx := context.Background()
	s := newCountingRunStore(t)
	e := New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop()), WithParentRunID("missing-parent"))
	if _, _, err := e.runResolveDoc(ctx, "orphan", nil); !errors.Is(err, store.ErrChildParentUnreadable) {
		t.Fatalf("runResolveDoc of a child of a missing parent = %v, want store.ErrChildParentUnreadable", err)
	}
	if _, _, err := store.ObserveRun(ctx, s, "orphan"); err == nil {
		t.Fatal("the refused child was born")
	}
}

// legacyStoreOf hides every optional capability of the store it wraps: it is
// a RunStore and nothing else, a store that births no launch preimage.
type legacyStoreOf struct{ store.RunStore }

// TestDirectBirthOnAStoreThatBirthsNoPreimage: a store that is no
// store.RunLaunchCreator births the launch's creation spec, legacy, as the
// historical path did on it, and the engine's start stamps the rest.
func TestDirectBirthOnAStoreThatBirthsNoPreimage(t *testing.T) {
	ctx := context.Background()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := legacyStoreOf{fs}
	e := New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop()), WithRunName("degraded"), WithFilePath("/bots/degraded.bot"))
	if _, _, err := e.runResolveDoc(ctx, "degraded", directInputs()); err != nil {
		t.Fatalf("runResolveDoc on a store without a launch creator: %v", err)
	}
	r, err := fs.LoadRun(ctx, "degraded")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "degraded" || r.FilePath != "/bots/degraded.bot" || r.Inputs["target"] != "main" || r.BirthBudget != nil {
		t.Fatalf("the run reads name %q file %q inputs %v birth budget %+v, want the creation spec stamped by the start, legacy", r.Name, r.FilePath, r.Inputs, r.BirthBudget)
	}
}
