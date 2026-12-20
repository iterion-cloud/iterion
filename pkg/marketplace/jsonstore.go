package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// jsonStoreFile is the on-disk filename inside the configured dir. The
// file holds the full array of entries; mutations are serialised
// through the shared memory coordinator and written atomically via
// store.WriteFileAtomic, mirroring how pkg/dispatcher/native writes
// board.json.
const jsonStoreFile = "marketplace.json"

const (
	dirPerm  fs.FileMode = 0o755
	filePerm fs.FileMode = 0o644
)

// JSONStore is the file-backed Store, used in self-host / local mode.
// All entries live in <dir>/marketplace.json; the file is loaded once
// at NewJSONStore and rewritten atomically on every mutation. A single
// flat file is fine at the scale this serves (tens, maybe hundreds of
// entries) — the marketplace is not the dispatcher hot path.
type JSONStore struct {
	dir string

	entries map[string]Entry // slug -> entry
}

// NewJSONStore opens (or initialises) the JSON-backed Store at dir. The
// directory is created if missing; a missing marketplace.json is
// treated as an empty registry. A malformed file is a hard error — the
// operator must repair it (or delete it) before the server starts.
func NewJSONStore(dir string) (*JSONStore, error) {
	if dir == "" {
		return nil, errors.New("marketplace: store dir required")
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("marketplace: mkdir: %w", err)
	}
	s := &JSONStore{dir: dir, entries: map[string]Entry{}}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *JSONStore) path() string { return filepath.Join(s.dir, jsonStoreFile) }

func (s *JSONStore) load() error {
	data, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("marketplace: read store: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	var arr []Entry
	if err := json.Unmarshal(data, &arr); err != nil {
		return fmt.Errorf("marketplace: parse %s: %w", s.path(), err)
	}
	for _, e := range arr {
		if e.Slug == "" {
			continue
		}
		s.entries[e.Slug] = cloneEntry(e)
	}
	return nil
}

func (s *JSONStore) view(ctx context.Context) (*JSONStore, func(), error) {
	return credentialtx.ViewContext(ctx, credentialtx.SharedMemory(), s, func() *JSONStore {
		return &JSONStore{dir: s.dir, entries: maps.Clone(s.entries)}
	}, func(v *JSONStore) { s.entries = v.entries })
}

func (s *JSONStore) update(ctx context.Context, change func(*JSONStore) error) error {
	if !credentialtx.InTransaction(ctx) {
		return credentialtx.SharedMemory().Run(ctx, func(tx context.Context) error { return s.update(tx, change) })
	}
	v, release, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := change(v); err != nil {
		return err
	}
	return credentialtx.StageFile(ctx, v.writeLocked)
}

// writeLocked publishes the staged map after all guards have passed.
func (s *JSONStore) writeLocked() error {
	arr := make([]Entry, 0, len(s.entries))
	for _, e := range s.entries {
		arr = append(arr, e)
	}
	sort.Slice(arr, func(i, j int) bool { return arr[i].Slug < arr[j].Slug })
	data, err := json.MarshalIndent(arr, "", "  ")
	if err != nil {
		return fmt.Errorf("marketplace: marshal: %w", err)
	}
	if err := store.WriteFileAtomic(s.path(), data, filePerm); err != nil {
		return fmt.Errorf("marketplace: write: %w", err)
	}
	return nil
}

// List returns every entry matching q, ordered per q.Sort (default:
// Installs desc), with Slug asc as the tie-break for deterministic
// output. A zero-value Query returns every entry.
func (s *JSONStore) List(ctx context.Context, q Query) ([]Entry, error) {
	if err := ValidateSort(q.Sort); err != nil {
		return nil, err
	}
	s, release, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	text := strings.ToLower(strings.TrimSpace(q.Text))
	tag := strings.ToLower(strings.TrimSpace(q.Tag))
	out := make([]Entry, 0, len(s.entries))
	for _, e := range s.entries {
		if !matchEntry(e, text, tag) {
			continue
		}
		if q.Kind != "" && EffectiveKind(e) != q.Kind {
			continue
		}
		if !Visible(e, q.Viewer) {
			continue
		}
		out = append(out, cloneEntry(e))
	}
	sortEntries(out, q.Sort)
	return out, nil
}

// sortEntries orders a listing in place per the (validated) sort mode:
// popular (default) = Installs desc, recent = UpdatedAt desc, name =
// DisplayName-or-Name asc case-insensitive. Slug asc breaks every tie so
// output stays deterministic.
func sortEntries(out []Entry, mode string) {
	sort.Slice(out, func(i, j int) bool {
		switch mode {
		case SortRecent:
			if out[i].UpdatedAt != out[j].UpdatedAt {
				return out[i].UpdatedAt > out[j].UpdatedAt
			}
		case SortName:
			a, b := sortNameOf(out[i]), sortNameOf(out[j])
			if a != b {
				return a < b
			}
		default: // "" | SortPopular
			if out[i].Installs != out[j].Installs {
				return out[i].Installs > out[j].Installs
			}
		}
		return out[i].Slug < out[j].Slug
	})
}

// sortNameOf is the case-folded label the name sort compares: DisplayName
// when set, else Name.
func sortNameOf(e Entry) string {
	n := e.DisplayName
	if n == "" {
		n = e.Name
	}
	return strings.ToLower(n)
}

func (s *JSONStore) Get(ctx context.Context, slug string) (*Entry, bool, error) {
	s, release, err := s.view(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	e, ok := s.entries[slug]
	if !ok {
		return nil, false, nil
	}
	c := cloneEntry(e)
	return &c, true, nil
}

// Upsert inserts or replaces an entry keyed by Slug. Install counts on
// a re-submitted entry are preserved when the caller's Installs is 0
// (the common submit-form case), so a refresh doesn't reset popularity.
func (s *JSONStore) Upsert(ctx context.Context, e Entry) error {
	if strings.TrimSpace(e.Slug) == "" {
		return errors.New("marketplace: slug required")
	}
	return s.update(ctx, func(s *JSONStore) error {
		if prev, ok := s.entries[e.Slug]; ok {
			if e.Installs == 0 {
				e.Installs = prev.Installs
			}
			if e.CreatedAt == "" {
				e.CreatedAt = prev.CreatedAt
			}
		}
		s.entries[e.Slug] = cloneEntry(e)
		return nil
	})
}

// UpsertGuarded writes e under the shared lock: the stored entry, if any, is judged by
// g and replaced in the same critical section (see Store.UpsertGuarded).
func (s *JSONStore) UpsertGuarded(ctx context.Context, e Entry, g WriteGuard) error {
	if strings.TrimSpace(e.Slug) == "" {
		return errors.New("marketplace: slug required")
	}
	return s.update(ctx, func(s *JSONStore) error {
		if prev, ok := s.entries[e.Slug]; ok {
			if err := g.Check(prev, e); err != nil {
				return err
			}
			e.SubmittedBy, e.OrgID, e.CreatedAt = prev.SubmittedBy, prev.OrgID, prev.CreatedAt
			if e.Installs == 0 {
				e.Installs = prev.Installs
			}
		}
		s.entries[e.Slug] = cloneEntry(e)
		return nil
	})
}

// IncrementInstalls bumps the install counter for slug. Missing slug
// returns an error.
func (s *JSONStore) IncrementInstalls(ctx context.Context, slug string) error {
	return s.update(ctx, func(s *JSONStore) error {
		e, ok := s.entries[slug]
		if !ok {
			return fmt.Errorf("marketplace: entry %q not found", slug)
		}
		e.Installs++
		s.entries[slug] = e
		return nil
	})
}

// SetStatus transitions slug's moderation status, optionally guarded by
// expect (CAS). The review metadata is stamped onto the entry. In local
// single-tenant mode the moderation handlers don't call this (submits
// auto-approve), but the method is here so the interface is satisfied
// and tests can exercise it.
func (s *JSONStore) SetStatus(ctx context.Context, slug string, expect, next Status, review Review) error {
	return s.update(ctx, func(s *JSONStore) error {
		e, ok := s.entries[slug]
		if !ok {
			return fmt.Errorf("marketplace: entry %q not found", slug)
		}
		if expect != "" && EffectiveStatus(e) != expect {
			return ErrStatusConflict
		}
		e.Status = next
		e.ReviewedBy = review.By
		e.ReviewedAt = review.At
		if next == StatusRejected {
			e.RejectReason = review.Reason
		} else {
			e.RejectReason = ""
		}
		s.entries[slug] = e
		return nil
	})
}

// ListForModeration returns entries in the requested moderation states
// (default {StatusPending}), scoped to q.OrgIDs unless q.All is set.
// Results are sorted by CreatedAt asc (oldest pending first) then Slug.
func (s *JSONStore) ListForModeration(ctx context.Context, q ModerationQuery) ([]Entry, error) {
	s, release, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	statuses := q.Statuses
	if len(statuses) == 0 {
		statuses = []Status{StatusPending}
	}
	want := make(map[Status]struct{}, len(statuses))
	for _, st := range statuses {
		want[st] = struct{}{}
	}
	out := make([]Entry, 0)
	for _, e := range s.entries {
		if _, ok := want[EffectiveStatus(e)]; !ok {
			continue
		}
		if !q.All && !orgInSet(e.OrgID, q.OrgIDs) {
			continue
		}
		out = append(out, cloneEntry(e))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

// Delete removes slug. A missing slug is a no-op (not an error).
func (s *JSONStore) Delete(ctx context.Context, slug string) error {
	return s.update(ctx, func(s *JSONStore) error {
		if _, ok := s.entries[slug]; !ok {
			return nil
		}
		delete(s.entries, slug)
		return nil
	})
}

// orgInSet reports whether org is one of ids. An empty org never matches
// a non-empty set (org-scoped entries with no owner stay out of scoped
// moderation queues).
func orgInSet(org string, ids []string) bool {
	return slices.Contains(ids, org)
}

// matchEntry returns true when e satisfies the (lowercased) text and
// tag filters. text matches Slug/Name/DisplayName/Description/Author or
// any tag; tag requires an exact case-insensitive tag match.
func matchEntry(e Entry, text, tag string) bool {
	if tag != "" && !slices.ContainsFunc(e.Tags, func(t string) bool { return strings.EqualFold(t, tag) }) {
		return false
	}
	if text != "" {
		hay := strings.ToLower(strings.Join([]string{
			e.Slug, e.Name, e.DisplayName, e.Description, e.Author,
		}, " "))
		if !strings.Contains(hay, text) {
			for _, t := range e.Tags {
				if strings.Contains(strings.ToLower(t), text) {
					return true
				}
			}
			return false
		}
	}
	return true
}

// cloneEntry returns a deep copy so List/Get callers can mutate the
// result without racing the in-memory map.
func cloneEntry(in Entry) Entry {
	out := in
	if in.Tags != nil {
		out.Tags = append([]string(nil), in.Tags...)
	}
	if in.Categories != nil {
		out.Categories = append([]string(nil), in.Categories...)
	}
	if in.Presets != nil {
		out.Presets = make([]EntryPreset, len(in.Presets))
		for i, p := range in.Presets {
			ep := p
			if p.Skills != nil {
				ep.Skills = append([]string(nil), p.Skills...)
			}
			out.Presets[i] = ep
		}
	}
	return out
}
