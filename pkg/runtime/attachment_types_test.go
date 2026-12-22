package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/mimesniff"
	"github.com/iterion-cloud/iterion/pkg/mimesniff/mimesnifftest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// acceptWorkflow is devboxTestWorkflow declaring one file attachment with
// the given accept_mime.
func acceptWorkflow(accept ...string) *ir.Workflow {
	wf := devboxTestWorkflow()
	wf.Attachments = map[string]*ir.Attachment{
		"spec": {Name: "spec", Type: ir.AttachmentFile, AcceptMIME: accept},
	}
	return wf
}

// The call site, not the function: a run whose upload its declaration's
// accept_mime does not name fails at its start, naming the attachment,
// and one that either name satisfies runs.
func TestEngineRun_RefusesAnAttachmentOutsideItsAcceptMIME(t *testing.T) {
	docx := mimesnifftest.OOXML(t, "word/document.xml", false)
	promote := func(fs store.RunStore) AttachmentPromoteFunc {
		return func(ctx context.Context, runID string) error {
			return fs.WriteAttachment(ctx, runID, store.AttachmentRecord{
				Name: "spec", OriginalFilename: "spec.docx", MIME: mimesniff.DOCX, Sniffed: mimesniff.Zip,
			}, strings.NewReader(string(docx)))
		}
	}
	t.Run("refused", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		fs := tmpStore(t)
		eng := New(acceptWorkflow("application/pdf"), fs, newStubExecutor(),
			WithWorkDir(t.TempDir()), WithSandboxOverride("none"), WithLogger(iterlog.Nop()),
			WithAttachmentPromote(promote(fs)))
		err := eng.Run(context.Background(), "run-refused", nil)
		if err == nil || !strings.Contains(err.Error(), `"spec" (spec.docx)`) || !strings.Contains(err.Error(), "accept_mime [application/pdf]") {
			t.Fatalf("err = %v, want a refusal naming spec and its accept_mime", err)
		}
		run, lerr := fs.LoadRun(context.Background(), "run-refused")
		if lerr != nil {
			t.Fatal(lerr)
		}
		if run.Status == store.RunStatusFinished {
			t.Fatalf("run finished despite the refused attachment")
		}
	})
	t.Run("admitted by the sniffed name", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		fs := tmpStore(t)
		eng := New(acceptWorkflow("application/zip"), fs, newStubExecutor(),
			WithWorkDir(t.TempDir()), WithSandboxOverride("none"), WithLogger(iterlog.Nop()),
			WithAttachmentPromote(promote(fs)))
		if err := eng.Run(context.Background(), "run-admitted", nil); err != nil {
			t.Fatalf("run: %v", err)
		}
	})
}

// listFailingStore cannot list attachments.
type listFailingStore struct{ store.RunStore }

var errList = errors.New("list failed")

func (listFailingStore) ListAttachments(context.Context, string) ([]store.AttachmentRecord, error) {
	return nil, errList
}

func TestAdmitAttachmentTypes(t *testing.T) {
	ctx := context.Background()
	fs := tmpStore(t)
	if _, err := fs.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatal(err)
	}
	write := func(rec store.AttachmentRecord) {
		t.Helper()
		if err := fs.WriteAttachment(ctx, "r", rec, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	write(store.AttachmentRecord{Name: "notes", OriginalFilename: "notes.md", MIME: "text/markdown; charset=utf-8", Sniffed: "text/plain; charset=utf-8"})
	write(store.AttachmentRecord{Name: "legacy", OriginalFilename: "old.md", MIME: "text/plain; charset=utf-8"})
	write(store.AttachmentRecord{Name: "zz", OriginalFilename: "z.png", MIME: "image/png"})
	wf := func(decls map[string][]string) *ir.Workflow {
		w := &ir.Workflow{Attachments: map[string]*ir.Attachment{}}
		for name, accept := range decls {
			w.Attachments[name] = &ir.Attachment{Name: name, AcceptMIME: accept}
		}
		return w
	}
	t.Run("either name admits", func(t *testing.T) {
		for _, accept := range [][]string{{"text/markdown"}, {"text/plain"}, {"text/*"}} {
			if err := admitAttachmentTypes(ctx, fs, "r", wf(map[string][]string{"notes": accept})); err != nil {
				t.Errorf("accept %v: %v", accept, err)
			}
		}
	})
	t.Run("a record without a sniffed name is judged on its MIME", func(t *testing.T) {
		err := admitAttachmentTypes(ctx, fs, "r", wf(map[string][]string{"legacy": {"text/markdown"}}))
		if err == nil || !strings.Contains(err.Error(), `"legacy"`) {
			t.Fatalf("err = %v, want legacy refused", err)
		}
	})
	t.Run("every refusal, in name order", func(t *testing.T) {
		err := admitAttachmentTypes(ctx, fs, "r", wf(map[string][]string{"zz": {"application/pdf"}, "notes": {"image/*"}}))
		if err == nil {
			t.Fatal("want a refusal")
		}
		msg := err.Error()
		if i, j := strings.Index(msg, `"notes"`), strings.Index(msg, `"zz"`); i < 0 || j < 0 || i > j {
			t.Fatalf("refusal %q does not list notes before zz", msg)
		}
	})
	t.Run("declarations without accept_mime read nothing", func(t *testing.T) {
		if err := admitAttachmentTypes(ctx, listFailingStore{fs}, "r", wf(map[string][]string{"notes": nil})); err != nil {
			t.Fatalf("unconstrained workflow listed the store: %v", err)
		}
	})
	t.Run("an unreadable listing refuses", func(t *testing.T) {
		err := admitAttachmentTypes(ctx, listFailingStore{fs}, "r", wf(map[string][]string{"notes": {"text/*"}}))
		if !errors.Is(err, errList) {
			t.Fatalf("err = %v, want %v", err, errList)
		}
	})
}
