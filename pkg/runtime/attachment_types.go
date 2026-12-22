package runtime

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/mimesniff"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// admitAttachmentTypes refuses the attachments a run starts with that
// their declaration's accept_mime does not name. An attachment passes when
// a pattern matches the type mimesniff read (MIME) or the type its bytes
// sniff as (Sniffed): an author writes `text/markdown` or `application/zip`
// and either name may be the one meant. Every record the run carries is
// judged — an upload, a bundle default, a context binding — once promotion
// has written it, so a client that skips the studio's own check is held to
// the declaration too. Declarations without accept_mime are not read.
//
// The refusal lists every refused attachment in name order, so it reads
// the same whatever order the run's records come in.
func admitAttachmentTypes(ctx context.Context, st store.RunStore, runID string, wf *ir.Workflow) error {
	if wf == nil {
		return nil
	}
	constrained := false
	for _, decl := range wf.Attachments {
		if decl != nil && len(decl.AcceptMIME) > 0 {
			constrained = true
			break
		}
	}
	if !constrained {
		return nil
	}
	list, err := st.ListAttachments(ctx, runID)
	if err != nil {
		return fmt.Errorf("list the run's attachments to check their types: %w", err)
	}
	records := make(map[string]store.AttachmentRecord, len(list))
	for _, rec := range list {
		records[rec.Name] = rec
	}
	var refused []string
	for _, name := range slices.Sorted(maps.Keys(wf.Attachments)) {
		decl := wf.Attachments[name]
		rec, ok := records[name]
		if !ok || decl == nil || len(decl.AcceptMIME) == 0 {
			continue
		}
		if mimesniff.Match(rec.MIME, decl.AcceptMIME) || mimesniff.Match(rec.Sniffed, decl.AcceptMIME) {
			continue
		}
		label := rec.MIME
		if rec.Sniffed != "" && rec.Sniffed != rec.MIME {
			label += " (sniffed as " + rec.Sniffed + ")"
		}
		refused = append(refused, fmt.Sprintf("%q (%s) is %s, which its accept_mime [%s] does not name",
			name, rec.OriginalFilename, label, strings.Join(decl.AcceptMIME, ", ")))
	}
	if len(refused) > 0 {
		return fmt.Errorf("attachment types: %s", strings.Join(refused, "; "))
	}
	return nil
}
