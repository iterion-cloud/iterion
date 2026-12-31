package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DeleteRun permanently removes a run's entire directory (run.json,
// events.jsonl, artifacts, interactions, attachments — everything under
// runs/<id>/) and, for a protocol-1 run, the data root of its birth
// (removeDeletedBirthLocked). Idempotent: a missing run dir is not an error.
// deletionMarkerName is the durable tombstone DeleteRun leaves behind:
// a single file inside the (otherwise emptied) run directory. Every
// writer checks it before creating anything, so a late writer cannot
// resurrect a deleted run by re-creating its tree — the historical
// failure mode of a bare RemoveAll (AppendEvent's MkdirAll would
// happily rebuild the directory). Reaped by `iterion runs prune`.
// Deliberately NOT the dispatcher's in-memory `tombstones` map — that
// is a live slot-holder, this is a durable deletion marker.
const deletionMarkerName = ".deleted"

// runDeleted reports whether the run carries the deletion marker.
func (s *FilesystemRunStore) runDeleted(id string) bool {
	_, err := os.Stat(filepath.Join(s.root, "runs", id, deletionMarkerName))
	return err == nil
}

// guardNotDeleted is the shared write-path check: a typed refusal for
// tombstoned runs, before any directory or file would be (re)created.
func (s *FilesystemRunStore) guardNotDeleted(id string) error {
	if s.runDeleted(id) {
		return fmt.Errorf("store: run %s: %w", id, ErrRunDeleted)
	}
	return nil
}

func (s *FilesystemRunStore) DeleteRun(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("store: DeleteRun requires a run id")
	}
	if err := sanitizePathComponent("run ID", id); err != nil {
		return err
	}
	if err := s.deleteRunContent(ctx, id); err != nil {
		return err
	}
	// The credential-slot ledger (credslot_fs.go) names the run inside the
	// holders of every key it was admitted on: pulled now, so a deleted run
	// frees its slot at once rather than when a refusal's reconcile finds
	// its document gone past CredSlotGrace. Outside mu: the ledger has its
	// own lock, and nothing takes mu then it.
	s.dropCredSlotHolder(id)
	return nil
}

// lockRunDeletion takes the locks a run's deletion decides and acts under
// (a *Locked helper is one whose caller holds mu): the scratch stripe before
// mu, then the stable run metadata lock. The prune and a birth take the same
// locks, so what the caller reads under them — the marker, the entries beside
// it — is what it acts on. The returned function releases them.
func (s *FilesystemRunStore) lockRunDeletion(ctx context.Context, id string) (unlock func(), err error) {
	if ctx == nil {
		return nil, ErrInvalidValueFormat
	}
	scratchLock, err := s.lockCodemodeScratch(ctx, id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	lock, err := s.acquireRunWriteLock(id)
	if err != nil {
		s.mu.Unlock()
		_ = scratchLock.Unlock()
		return nil, err
	}
	return func() {
		_ = lock.Unlock()
		s.mu.Unlock()
		_ = scratchLock.Unlock()
	}, nil
}

// deleteRunContent writes the tombstone and removes the run's content under
// the deletion's locks (lockRunDeletion).
func (s *FilesystemRunStore) deleteRunContent(ctx context.Context, id string) error {
	unlock, err := s.lockRunDeletion(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.checkDeletionHeaderLocked(ctx, id); err != nil {
		return err
	}
	dir := filepath.Join(s.root, "runs", id)
	// Write the tombstone FIRST (MkdirAll is idempotent if the dir was
	// already gone), so a concurrent writer that passes its guard just
	// before our sweep still finds the marker on its next write.
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return fmt.Errorf("store: delete run %s: %w", id, err)
	}
	marker := filepath.Join(dir, deletionMarkerName)
	// Preserve the tenant of a scoped run even after the sweep removes run.json.
	// A repeat deletion leaves the existing marker (and owner) intact.
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		body := []byte(time.Now().UTC().Format(time.RFC3339Nano) + "\n")
		raw, err := os.ReadFile(s.runJSONPath(id))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: read deletion marker owner for %s: %w", id, err)
		}
		if err == nil {
			tenant, err := streamCanonicalTenant(ctx, raw)
			if err != nil {
				return fmt.Errorf("store: read deletion marker owner for %s: %w", id, err)
			}
			if tenant != "" {
				owner, err := json.Marshal(tenant)
				if err != nil {
					return fmt.Errorf("store: encode deletion marker tenant: %w", err)
				}
				body = append(body, owner...)
			}
		}
		if err := WriteFileAtomic(marker, body, filePerm); err != nil {
			return fmt.Errorf("store: write deletion marker for %s: %w", id, err)
		}
	} else if err != nil {
		return fmt.Errorf("store: check deletion marker for %s: %w", id, err)
	}
	if err := s.removeDeletedBirthLocked(ctx, id); err != nil {
		return err
	}
	// Remove everything EXCEPT the marker. A lock file whose removal an open
	// handle refuses (heldLockEntry) stays beside the marker until a prune
	// takes the directory: it is empty, and the tombstone already stops every
	// writer.
	if _, err := removeRunEntries(dir); err != nil {
		return fmt.Errorf("store: delete run %s: %w", id, err)
	}
	return nil
}

// DeleteDecidedRun is the filesystem's decided-only delete
// (DecidedRunDeleter): it finishes the deletion whose marker stands under
// id, and plants none. A deletion that stopped part-way left the marker
// beside run.json or beside entries it could not remove; this call takes
// them away and leaves the marker as it stands. The marker gone — a prune
// reaped the tombstone, and a successor may hold the ID since — answers
// ErrRunNotFound before anything is read of the run or removed.
func (s *FilesystemRunStore) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, fmt.Errorf("store: DeleteDecidedRun requires a run id")
	}
	if err := sanitizePathComponent("run ID", id); err != nil {
		return false, err
	}
	if ctx == nil {
		return false, ErrInvalidValueFormat
	}
	// The marker is the deletion's only anchor: the binding and the format
	// intent the context carries belong to a read of another incarnation.
	finished, err := s.finishRunDeletion(WithoutRunDataBinding(ctx), id)
	if err != nil {
		return false, err
	}
	if finished {
		// A deletion that stopped left its credential-slot pull undone:
		// finishing it frees the run's slot, as any delete does.
		s.dropCredSlotHolder(id)
	}
	return finished, nil
}

// finishRunDeletion is the decided-only delete under the deletion's locks
// (lockRunDeletion): the marker is read there, and only what stands beside
// it is removed. The call finishes the deletion when it removed an entry; a
// tombstone that kept none but the marker, or none a handle does not still
// hold, has nothing left and is not this call's removal.
func (s *FilesystemRunStore) finishRunDeletion(ctx context.Context, id string) (bool, error) {
	unlock, err := s.lockRunDeletion(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !s.runDeleted(id) {
		return false, fmt.Errorf("store: delete run %s: its deletion marker is gone: %w", id, ErrRunNotFound)
	}
	if err := s.checkDeletionHeaderLocked(ctx, id); err != nil {
		return false, err
	}
	dir := s.runDir(id)
	left, err := runContentLeft(dir)
	if err != nil {
		return false, fmt.Errorf("store: delete run %s: %w", id, err)
	}
	if len(left) == 0 {
		return false, nil
	}
	if err := s.removeDeletedBirthLocked(ctx, id); err != nil {
		return false, err
	}
	if _, err := removeRunEntries(dir); err != nil {
		return false, fmt.Errorf("store: delete run %s: %w", id, err)
	}
	after, err := runContentLeft(dir)
	if err != nil {
		return false, fmt.Errorf("store: delete run %s: %w", id, err)
	}
	return len(after) < len(left), nil
}

// runContentLeft lists the entries of a run directory its deletion has not
// removed: every entry but the deletion marker.
func runContentLeft(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var left []string
	for _, e := range entries {
		if e.Name() != deletionMarkerName {
			left = append(left, e.Name())
		}
	}
	return left, nil
}

// errLockFileHeld is a lock file's removal refused by an open handle, as
// tests stage it through removeRunEntry; lockFileHeld recognizes the
// platform's own refusal (a sharing violation on Windows).
var errLockFileHeld = errors.New("store: lock file removal refused by an open handle")

// removeRunEntry removes one entry of a run directory. Tests replace it to
// stage a refused removal.
var removeRunEntry = os.RemoveAll

// heldLockEntry reports a lock file of the run directory whose removal the
// platform refuses because a handle is open on it: its holder's, or a
// transient opener's (a lock contender, a scanner). Such a file is left for
// the prune to retry, behind a marker that already refuses every writer.
// The same refusal on any other entry (a reader holding events.jsonl open on
// Windows) is the delete's error, reported with its own cause.
func heldLockEntry(e os.DirEntry, err error) bool {
	return isLockFileName(e.Name()) && !e.IsDir() &&
		(lockFileHeld(err) || errors.Is(err, errLockFileHeld))
}

// removeRunEntries removes every entry of a run directory except the
// deletion marker. A lock file whose removal an open handle refuses
// (heldLockEntry) stays, and is reported through held; any other failure is
// an error.
func removeRunEntries(dir string) (held bool, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Name() == deletionMarkerName {
			continue
		}
		err := removeRunEntry(filepath.Join(dir, e.Name()))
		if err == nil {
			continue
		}
		if heldLockEntry(e, err) {
			held = true
			continue
		}
		return held, fmt.Errorf("content %s: %w", e.Name(), err)
	}
	return held, nil
}

// readDeletionMarkerTenant distinguishes live runs from both legacy and
// tenant-bound tombstones. Legacy markers have just a timestamp line.
func (s *FilesystemRunStore) readDeletionMarkerTenant(id string) (string, bool, error) {
	data, err := os.ReadFile(filepath.Join(s.runDir(id), deletionMarkerName))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: read deletion marker: %w", err)
	}
	_, body, _ := bytes.Cut(data, []byte{'\n'})
	var tenant string
	if len(body) != 0 && json.Unmarshal(body, &tenant) != nil {
		return "", false, errors.New("store: invalid deletion marker tenant")
	}
	return tenant, true, nil
}

// isLockFileName reports the run directory's lock files: .lock (LockRun)
// and .<name>.lock (such as .worktree-lifecycle.lock).
func isLockFileName(name string) bool {
	return name == ".lock" || (strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".lock"))
}

// PruneDeletionMarkers removes tombstone directories whose marker is
// older than cutoff. The marker's mtime is its creation instant.
func (s *FilesystemRunStore) PruneDeletionMarkers(ctx context.Context, cutoff time.Time) (int, error) {
	if ctx == nil {
		return 0, ErrInvalidValueFormat
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	runsDir := filepath.Join(s.root, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("store: prune deletion markers: %w", err)
	}
	reaped := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Select candidates without contending with unrelated live writers.
		// The observation grants no permission to delete: the marker and its
		// date are checked again after acquiring this candidate's stable lock.
		info, err := os.Stat(filepath.Join(runsDir, e.Name(), deletionMarkerName))
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		pruned, err := s.pruneDeletionMarker(ctx, e.Name(), cutoff)
		if err != nil {
			return reaped, err
		}
		if pruned {
			reaped++
		}
	}
	return reaped, nil
}

// The scan is only a candidate list. Take locks in the same order as deletion:
// the scratch stripe before mu, then the stable run metadata lock.
func (s *FilesystemRunStore) pruneDeletionMarker(ctx context.Context, id string, cutoff time.Time) (bool, error) {
	unlock, err := s.lockRunDeletion(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	dir := s.runDir(id)
	info, err := os.Stat(filepath.Join(dir, deletionMarkerName))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: recheck deletion marker %s: %w", id, err)
	}
	if info.ModTime().After(cutoff) {
		return false, nil
	}
	if err := s.checkDeletionHeaderLocked(ctx, id); err != nil {
		return false, fmt.Errorf("store: reap tombstone %s: %w", id, err)
	}
	if err := s.removeDeletedBirthLocked(ctx, id); err != nil {
		return false, fmt.Errorf("store: reap tombstone %s: %w", id, err)
	}
	// Empty the directory before its marker goes: a lock file whose removal
	// an open handle refuses keeps the tombstone whole (the marker still
	// refuses every writer), and a later prune reaps it once that handle
	// closes.
	held, err := removeRunEntries(dir)
	if err != nil {
		return false, fmt.Errorf("store: reap tombstone %s: %w", id, err)
	}
	if held {
		return false, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return false, fmt.Errorf("store: reap tombstone %s: %w", id, err)
	}
	return true, nil
}

// A failed cleanup can retain run.json beside its marker. Validate its raw
// header even though ordinary loadRunRaw refuses tombstones. Completed
// tombstones can retain only the marker, without run.json.
// Unbound callers (the prune, the CLI, internal deletes) read the format and
// meet the writer fence of an unbound run.json read (requireRunJSONStorage):
// a run.json without a data-protocol header keeps every shape the format
// read accepts, which the strict header parser would refuse, and one that
// claims protocol 1 is refused before the tombstone or the reap unless this
// build stores protocol 1 and the run's marker already decided its deletion.
// A context carrying a run data binding is compared with the run it would
// remove, under the same locks (checkBoundDeletionLocked).
func (s *FilesystemRunStore) checkDeletionHeaderLocked(ctx context.Context, id string) error {
	if ctx == nil {
		return ErrInvalidValueFormat
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := os.ReadFile(s.runJSONPath(id))
	_, bound := RunDataBindingFrom(ctx)
	format := LegacyValueFormat
	if err == nil {
		format, err = RunValueFormatFromJSON(ctx, raw)
		switch {
		case err != nil:
		case bound:
			err = checkBoundDeletionLocked(ctx, id, raw)
		default:
			err = requireRunJSONStorage(ctx, id, raw, s.runDeleted(id))
		}
	} else if os.IsNotExist(err) {
		err = nil
		if bound {
			err = s.boundDeletionAbsence(id)
		}
	}
	if err != nil {
		return err
	}
	r := &Run{ID: id, FormatVersion: int(format)}
	_, err = CheckRunFormatReplacement(ctx, r, r)
	return err
}

// checkBoundDeletionLocked compares a bound delete with the run.json it would
// remove, as a bound load does (loadRunRawContext): the strict header, the
// carried binding and the tenant it observed. A successor recreated under the
// same ID answers ErrRunDataIdentityChanged.
func checkBoundDeletionLocked(ctx context.Context, id string, raw []byte) error {
	header, err := RunDataHeaderFromJSON(ctx, raw)
	if err != nil {
		return runJSONUndecodable(id, raw, err)
	}
	if err := RequireRunDataStorage(header.Protocol); err != nil {
		return err
	}
	if header.RunID != id {
		return ErrRunDataIdentityChanged
	}
	if err := CheckRunDataBinding(ctx, header); err != nil {
		return err
	}
	return checkRunJSONObservation(ctx, raw)
}

// requireRunJSONStorage is the writer fence of a writer that reads run.json
// without loading the run: the unbound delete and the prune
// (checkDeletionHeaderLocked). A run.json that carries no data-protocol
// header is a protocol-0 run and passes, in whatever shape the format read
// accepts. One that carries a header under any spelling the strict parser
// folds to data_protocol meets the fence a load meets (loadRunRawContext):
// the strict header, RequireRunDataStorage, the run's identity and the
// context's binding. A protocol-1 run is refused with the answer an unbound
// load gets in this build, before the writer's first effect.
//
// decided is a run whose deletion marker exists: the deletion that wrote it
// already chose the run, no birth takes its ID until the reap, and no read
// hands out a binding for a deleted run. Its writer finishes that deletion
// under the capability and identity checks, without the binding check, so a
// build that stores protocol 1 finishes a protocol-1 deletion that stopped
// with run.json beside its marker, and one that does not refuses it.
func requireRunJSONStorage(ctx context.Context, id string, raw []byte, decided bool) error {
	claimed, err := runJSONClaimsDataProtocol(ctx, raw)
	if err != nil {
		return runJSONUndecodable(id, raw, err)
	}
	if !claimed {
		return nil
	}
	header, err := RunDataHeaderFromJSON(ctx, raw)
	if err != nil {
		return runJSONUndecodable(id, raw, err)
	}
	if err := RequireRunDataStorage(header.Protocol); err != nil {
		return err
	}
	if header.RunID != id {
		return ErrRunDataIdentityChanged
	}
	if decided {
		return nil
	}
	return CheckRunDataBinding(ctx, header)
}

// runJSONClaimsDataProtocol reports whether the run.json bytes raw carry a
// top-level key that RunDataHeaderFromJSON folds to data_protocol
// (canonicalRunDataHeaderKey), whatever its spelling or value. It reads keys
// only and refuses bytes that are not one JSON object.
func runJSONClaimsDataProtocol(ctx context.Context, raw []byte) (bool, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil {
		return false, err
	}
	if token != json.Delim('{') {
		return false, fmt.Errorf("%w: run object required", ErrInvalidRunDataIdentity)
	}
	for d.More() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if token, err = d.Token(); err != nil {
			return false, err
		}
		key, ok := token.(string)
		if !ok {
			return false, ErrInvalidRunDataIdentity
		}
		if canonicalRunDataHeaderKey(key, "id") == "data_protocol" {
			return true, nil
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return false, err
		}
	}
	if _, err := d.Token(); err != nil {
		return false, err
	}
	if _, err := d.Token(); err != io.EOF {
		if err == nil {
			err = ErrInvalidRunDataIdentity
		}
		return false, err
	}
	return false, ctx.Err()
}

// removeDeletedBirthLocked removes the data of the protocol-1 birth that the
// deletion of id removes: every payload domain of that birth (ADR-181 D7's
// FS protocol 1 column) lives under its own root,
// .run-data-v1/f<format>/<run>/<birth>/, outside runs/<run>/
// (removeIncarnationBirthRoot). The birth is the one run.json names. The
// caller holds the deletion's locks (lockRunDeletion) and
// checkDeletionHeaderLocked accepted that run.json, so the root is the deleted
// run's own: no birth takes the ID while its marker stands. It runs before
// run.json goes, so a deletion that stops on the way keeps the header that
// names the root, for the decided delete or the prune to finish. A run.json of
// protocol 0, without a data-protocol header, names no root, and an absent one
// names none either: the deletion that removed it removed the root first.
func (s *FilesystemRunStore) removeDeletedBirthLocked(ctx context.Context, id string) error {
	raw, err := os.ReadFile(s.runJSONPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: delete run %s: read run.json: %w", id, err)
	}
	claimed, err := runJSONClaimsDataProtocol(ctx, raw)
	if err != nil {
		return runJSONUndecodable(id, raw, err)
	}
	if !claimed {
		return nil
	}
	header, err := RunDataHeaderFromJSON(ctx, raw)
	if err != nil {
		return runJSONUndecodable(id, raw, err)
	}
	if header.Protocol != IncarnationRunData {
		return nil
	}
	if header.RunID != id {
		return ErrRunDataIdentityChanged
	}
	// The root is the deletion's anchor, read under its locks: it is resolved
	// under the binding of run.json's own header, whatever binding ctx carries
	// (checkDeletionHeaderLocked compared that one with the header already).
	binding, err := CaptureRunDataBinding(header)
	if err != nil {
		return err
	}
	bound, err := WithRunDataBinding(WithoutRunDataBinding(ctx), binding)
	if err != nil {
		return err
	}
	scope, err := ResolveIncarnationDataScope(bound, header)
	if err != nil {
		return err
	}
	if err := removeIncarnationBirthRoot(ctx, s.root, scope); err != nil {
		return fmt.Errorf("store: delete run %s: remove the data of birth %s: %w", id, header.BirthID, err)
	}
	return nil
}

// removeIncarnationBirthRoot removes the birth root scope names under the
// filesystem store root storeRoot, .run-data-v1/f<format>/<run>/<birth>/,
// then the run directory above it when no other birth is left in it: a census
// reads each .run-data-v1/f<format>/<run>/ as a run holding incarnation data
// (FSRunDataDir). Every directory is opened through its parent's retained
// handle and a namespace symlink is refused (ErrRunDataIdentityChanged), as
// on the write path. A run directory already gone is nothing left to remove,
// on any platform; one that stands needs the retained handles, which a
// platform without atomic birth publication refuses (ErrRunDataCapability).
func removeIncarnationBirthRoot(ctx context.Context, storeRoot string, scope IncarnationDataScope) error {
	parts, err := scope.components()
	if err != nil {
		return err
	}
	format, run, birth := parts[0], parts[1], parts[2]
	if _, err := os.Lstat(filepath.Join(storeRoot, FSRunDataDir, format, run)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	base, err := openRunDataStoreRoot(storeRoot)
	if err != nil {
		return err
	}
	defer base.Close()
	spaces, err := openIncarnationChildRoot(base, FSRunDataDir, false)
	if err != nil {
		return err
	}
	defer spaces.Close()
	formats, err := openIncarnationChildRoot(spaces, format, false)
	if err != nil {
		return err
	}
	defer formats.Close()
	runs, err := openIncarnationChildRoot(formats, run, false)
	if err != nil {
		return err
	}
	defer runs.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := runs.Lstat(birth)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("birth root %s is not a directory: %w", birth, ErrRunDataIdentityChanged)
	default:
		if err := runs.RemoveAll(birth); err != nil {
			return err
		}
		if err := syncRunPayloadRoot(runs); err != nil {
			return err
		}
	}
	empty, err := incarnationRootEmpty(runs)
	if err != nil || !empty {
		return err
	}
	if err := formats.Remove(run); err != nil {
		return err
	}
	return syncRunPayloadRoot(formats)
}

// incarnationRootEmpty reports whether the directory root holds no entry.
func incarnationRootEmpty(root *os.Root) (bool, error) {
	dir, err := root.Open(".")
	if err != nil {
		return false, err
	}
	names, err := dir.Readdirnames(1)
	closeErr := dir.Close()
	if errors.Is(err, io.EOF) {
		return true, closeErr
	}
	if err != nil {
		return false, errors.Join(err, closeErr)
	}
	return len(names) == 0, closeErr
}

// boundDeletionAbsence answers a bound delete of a run without run.json what a
// bound load answers: the bound run is no longer there to be removed by this
// call, deliberately deleted (ErrRunDeleted) or absent (ErrRunNotFound).
func (s *FilesystemRunStore) boundDeletionAbsence(id string) error {
	if s.runDeleted(id) {
		return fmt.Errorf("store: delete run %s: %w", id, ErrRunDeleted)
	}
	return fmt.Errorf("store: delete run %s: %w", id, ErrRunNotFound)
}
