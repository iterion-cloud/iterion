package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

var (
	_ RunValueFormatCreator = (*FilesystemRunStore)(nil)
	_ RunLaunchCreator      = (*FilesystemRunStore)(nil)
)

// CreateRunWithValueFormat births spec through the launch creator: the
// store reads its birth policy and the parent under the store lock and
// encodes the run once (SealRunLaunch), then re-reads them under the lock of
// the exclusive create that writes those bytes. A refusal leaves the store
// untouched: the run's write lock file is created after it.
func (s *FilesystemRunStore) CreateRunWithValueFormat(ctx context.Context, spec RunCreateSpec) (*Run, error) {
	p, err := freezeFilesystemSpec(ctx, spec)
	if err != nil {
		return nil, err
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := birth.Insert(ctx); err != nil {
		return nil, err
	}
	return birth.receipt()
}

// freezeFilesystemSpec is phase 0 of a creation spec on this store: the run
// the spec names, its launch map carried unchanged (FreezeRunCreateSpec).
func freezeFilesystemSpec(ctx context.Context, spec RunCreateSpec) (*RunLaunchPreimage, error) {
	// Match the cloud birth: an authenticated local server still needs the
	// principal that owns a run. With no identity (ordinary CLI), both stay empty.
	tenant, _ := TenantFromContext(ctx)
	owner, _ := OwnerFromContext(ctx)
	return FreezeRunCreateSpec(ctx, spec, Run{ID: spec.ID, WorkflowName: spec.WorkflowName, ParentRunID: spec.ParentRunID, FilePath: spec.FilePath, BotID: spec.BotID, Inputs: spec.Inputs, TenantID: tenant, OwnerID: owner})
}

// SealRunLaunch is the filesystem's phase 2 (ADR-181 D3): under the store
// lock it reads the birth policy and the parent (newRunFromSpec), mints the
// birth and encodes its run.json once. The birth's Insert takes the store
// lock again, re-reads the policy and the parent (Verify) and creates
// run.json exclusively with those bytes. The filesystem hosts no capacity
// park: a parked preimage is refused.
func (s *FilesystemRunStore) SealRunLaunch(ctx context.Context, p *RunLaunchPreimage) (RunLaunchBirth, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: no preimage", ErrRunLaunchPreimage)
	}
	if p.park != nil {
		return nil, fmt.Errorf("%w: run %s is parked, and the filesystem store hosts no capacity park to arm its retry in the birth", ErrRunLaunchPreimage, p.spec.ID)
	}
	s.mu.Lock()
	r, res, err := s.newRunFromSpec(ctx, p)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	data, err := marshalRunValueJSON(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("store: marshal run: %w", err)
	}
	format := ValueFormat(r.FormatVersion)
	return SealLaunchBirth(p, res, r, data, func(ctx context.Context, data []byte) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := res.Verify(ctx, s); err != nil {
			return err
		}
		return s.writeRunNewContext(ctx, r.ID, format, data)
	})
}

// newRunFromSpec is the filesystem's creation boundary (ResolveLaunchBirth):
// it bounds the run ID as the stream open does, births running unless the
// launch says otherwise, and mints the birth against this store's real
// parent namespace. SealRunLaunch calls it under the store lock. A staged
// Publish calls it under its per-ID reservation, before it takes the store
// lock; it re-reads the policy and the parent (LaunchResolution.Verify) under
// the store lock it publishes in, as a sealed birth's Insert does.
func (s *FilesystemRunStore) newRunFromSpec(ctx context.Context, p *RunLaunchPreimage) (*Run, *LaunchResolution, error) {
	if err := sanitizePathComponent("run ID", p.spec.ID); err != nil {
		return nil, nil, err
	}
	if len(p.spec.ID) > 255 {
		// The same bound the stream open enforces: a run this store cannot
		// stream must never be created.
		return nil, nil, errors.Join(ErrInvalidRunDataIdentity, fmt.Errorf("run id is %d bytes", len(p.spec.ID)))
	}
	res, err := ResolveLaunchBirth(ctx, s, p, RunStatusRunning)
	if err != nil {
		return nil, nil, err
	}
	return res.Mint(time.Now().UTC()), res, nil
}

// Exact births cannot reinterpret legacy payloads written before run.json.
// Logs, PID/control files and empty directories carry no exact-value records.
func (s *FilesystemRunStore) checkExactBirthNamespace(id string) error {
	if _, err := os.Stat(s.runJSONPath(id)); err == nil {
		return fmt.Errorf("store: run %s already exists: %w", id, fs.ErrExist)
	} else if !os.IsNotExist(err) {
		return err
	}
	eventPath := filepath.Join(s.runDir(id), "events.jsonl")
	if info, err := os.Stat(eventPath); err == nil {
		if info.Size() != 0 {
			return fmt.Errorf("%w: preexisting events", ErrInvalidValueFormat)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, name := range []string{"artifacts", "interactions"} {
		root := filepath.Join(s.runDir(id), name)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) && path == root {
				return nil
			}
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if name == "interactions" && path == filepath.Join(root, ".answer.lock") {
				return nil
			}
			return fmt.Errorf("%w: preexisting %s payload", ErrInvalidValueFormat, name)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
func marshalRunValueJSON(ctx context.Context, r *Run) ([]byte, error) {
	if err := RequireRunDataStorage(r.DataProtocol); err != nil {
		return nil, err
	}
	raw, err := EncodeValueRecordJSON(ctx, ValueFormat(r.FormatVersion), ExactRun, r)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err = json.Indent(&out, raw, "", "  "); err != nil {
		return nil, err
	}
	return out.Bytes(), ctx.Err()
}
