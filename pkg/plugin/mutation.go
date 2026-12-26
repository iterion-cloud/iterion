package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Guard serializes the authorization record with every other platform
// write. Probe is read-only. Commit runs after the tentative swaps, and
// contains no filesystem operation, even when the database retries it.
type Guard struct {
	ID           string
	ConfigFields func([]string)
	Probe        func() (bool, error)
	Commit       func() (bool, error)
	Uncertain    func(error) bool
}

var (
	ErrPending = errors.New("plugin change pending recovery")
	ErrMissing = errors.New("plugin not found")
)

// A Change is prepared under the same home as the live registry so the
// publication, backup and compensation paths all use same-device renames.
type Change struct {
	name    string
	install *InstallOptions
	enabled *bool
	config  map[string]string
	remove  bool
}

func Installing(o InstallOptions) Change        { return Change{install: &o} }
func Removing(name string) Change               { return Change{name: name, remove: true} }
func Enabling(name string, enabled bool) Change { return Change{name: name, enabled: &enabled} }
func Configuring(name string, values map[string]string) Change {
	return Change{name: name, config: values}
}

const pendingDir = ".plugin-change"
const lockFile = ".plugins.lock"

func control(path string) *flock.Flock {
	return flock.New(filepath.Join(path, lockFile), flock.SetPermissions(0o600))
}

func lockHome(ctx context.Context, home string) (func(), error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	lock := control(home)
	ok, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrPending
	}
	return func() { _ = lock.Unlock() }, nil
}

// A reader cannot load a half-installed tree or a change that has no
// durable answer yet. Do not plant a lock in an untouched or read-only home.
func readRegistry(home, operatorHome string) (*Registry, error) {
	if _, err := os.Lstat(filepath.Join(home, lockFile)); errors.Is(err, os.ErrNotExist) {
		r, readErr := loadFrom(home, operatorHome)
		if _, err = os.Lstat(filepath.Join(home, lockFile)); errors.Is(err, os.ErrNotExist) {
			if !absent(filepath.Join(home, pendingDir)) {
				return nil, ErrPending
			}
			return r, readErr
		}
	}
	lock := control(home)
	if err := lock.RLock(); err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()
	if !absent(filepath.Join(home, pendingDir)) {
		return nil, ErrPending
	}
	return loadFrom(home, operatorHome)
}

// Apply returns replay=true only when a durable receipt already exists.
// A new install is copied and fully validated outside the live tree. Its
// source can be remote, so the clone runs outside both locks and all
// transaction retries.
func (c Change) Apply(ctx context.Context, guard Guard) (name string, replay bool, err error) {
	home := store.GlobalIterionDataDir()
	if err = os.MkdirAll(home, 0o700); err != nil {
		return "", false, err
	}
	scratch, err := os.MkdirTemp(home, ".plugin-stage-")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(scratch)
	stage := filepath.Join(scratch, "prepared")
	if err = os.Mkdir(stage, 0o700); err != nil {
		return "", false, err
	}
	name = c.name
	if c.install != nil {
		if !absent(filepath.Join(home, pendingDir)) {
			release, err := lockHome(ctx, home)
			if err != nil {
				return "", false, err
			}
			if !absent(filepath.Join(home, pendingDir)) {
				done, err := resolvePending(home, scratch, guard)
				release()
				if err != nil || done {
					return "", done, err
				}
			} else {
				release()
			}
		}
		if guard.Probe != nil {
			done, err := guard.Probe()
			if err != nil || done {
				return "", done, err
			}
		}
		name, err = stageInstall(ctx, *c.install, filepath.Join(stage, "tree"))
		if err != nil {
			return "", false, err
		}
	}
	unlock, err := lockHome(ctx, home)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	if guard.ConfigFields != nil && !c.remove && c.enabled == nil && c.install == nil {
		reg, err := loadFrom(home, store.InheritedIterionDataDir())
		if err != nil {
			return "", false, err
		}
		if p, ok := reg.Get(c.name); ok {
			var fields []string
			for _, f := range p.Manifest.Config {
				if v, present := c.config[f.Key]; present {
					if f.Type == "secret" {
						if strings.TrimSpace(v) == "" {
							continue
						}
						v = "" // Bind only the field name. Never digest a submitted credential.
					}
					fields = append(fields, f.Key, v)
				}
			}
			guard.ConfigFields(fields)
		}
	}
	pending := filepath.Join(home, pendingDir)
	if !absent(pending) {
		done, err := resolvePending(home, scratch, guard)
		if err != nil || done {
			return "", done, err
		}
	}
	if guard.Probe != nil {
		done, err := guard.Probe()
		if err != nil || done {
			return "", done, err
		}
	}
	j, err := c.prepare(home, stage, name, guard.ID)
	if err != nil {
		return "", false, err
	}
	if err = ctx.Err(); err != nil {
		return "", false, err
	}
	// A complete, private recovery record precedes the first live rename.
	if err = os.Rename(stage, pending); err != nil {
		return "", false, err
	}
	if err = j.publish(home); err == nil {
		err = ctx.Err()
		if err == nil && guard.Commit != nil {
			replay, err = guard.Commit()
			if err != nil && guard.Uncertain != nil && guard.Uncertain(err) {
				// Leave the prior state and the exact installed bytes isolated
				// until a majority read decides which tree the same id names.
				return "", false, err
			}
		}
	}
	if err != nil || replay {
		if restoreErr := j.restore(home); restoreErr != nil {
			return "", false, errors.Join(ErrPending, restoreErr)
		}
	}
	if closeErr := os.Rename(pending, filepath.Join(scratch, "finished")); closeErr != nil {
		return "", false, errors.Join(ErrPending, closeErr)
	}
	return name, replay, err
}

func (c Change) prepare(home, stage, name, actID string) (journal, error) {
	j := journal{ID: actID}
	if c.install == nil {
		reg, err := loadFrom(home, store.InheritedIterionDataDir())
		if err != nil {
			return j, err
		}
		p, ok := reg.Get(name)
		if !ok {
			return j, fmt.Errorf("%w: %q", ErrMissing, name)
		}
		reg.home = stage
		switch {
		case c.remove:
			if p.Builtin {
				return j, fmt.Errorf("plugin %q is builtin and cannot be uninstalled (disable it instead)", name)
			}
			j.Tree = filepath.Base(p.Dir)
			delete(reg.state, name)
			err = reg.saveState()
		case c.enabled != nil:
			err = reg.SetEnabled(name, *c.enabled)
		default:
			err = reg.ApplyConfig(name, c.config)
		}
		if err != nil {
			return j, err
		}
		j.State = true
	} else {
		j.Tree = name
	}
	if j.Tree != "" {
		if !validElement(j.Tree) {
			return j, ErrPending
		}
		parent := filepath.Join(home, pluginsSubdir)
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return j, err
		}
		if fi, err := os.Lstat(parent); err != nil || !fi.IsDir() {
			return j, ErrPending
		}
	}
	data, err := json.Marshal(j)
	if err != nil {
		return j, err
	}
	return j, os.WriteFile(filepath.Join(stage, "operation.json"), data, 0o600)
}

func validElement(name string) bool {
	return name != "." && !strings.ContainsAny(name, `/\`) && filepath.IsLocal(name)
}
func absent(path string) bool { _, err := os.Lstat(path); return errors.Is(err, os.ErrNotExist) }

// Only select one plugin directory and/or plugins.yaml. A journal never
// contains submitted values, credentials, repository URLs or absolute paths.
type journal struct {
	ID    string
	Tree  string
	State bool
}

func (j journal) paths(home string) [][2]string {
	var paths [][2]string
	if j.Tree != "" {
		paths = append(paths, [2]string{filepath.Join(home, pluginsSubdir, j.Tree), "tree"})
	}
	if j.State {
		paths = append(paths, [2]string{filepath.Join(home, stateFile), stateFile})
	}
	return paths
}

func (j journal) publish(home string) error {
	dir := filepath.Join(home, pendingDir)
	for _, p := range j.paths(home) {
		live, next, prior := p[0], filepath.Join(dir, p[1]), filepath.Join(dir, "old-"+p[1])
		if !absent(live) {
			if err := os.Rename(live, prior); err != nil {
				return err
			}
		} else if err := os.WriteFile(prior+".absent", nil, 0o600); err != nil {
			return err
		}
		if !absent(next) {
			if err := os.Rename(next, live); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(filepath.Join(dir, "published"), nil, 0o600)
}

// Restore is restartable even if a process stopped between two renames.
func (j journal) restore(home string) error {
	dir := filepath.Join(home, pendingDir)
	for _, p := range j.paths(home) {
		live, next, prior := p[0], filepath.Join(dir, p[1]), filepath.Join(dir, "old-"+p[1])
		if absent(prior) && absent(prior+".absent") {
			continue
		}
		if !absent(live) {
			if !absent(next) {
				return ErrPending
			}
			if err := os.Rename(live, next); err != nil {
				return err
			}
		}
		if !absent(prior) {
			if err := os.Rename(prior, live); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolvePending(home, scratch string, g Guard) (bool, error) {
	dir := filepath.Join(home, pendingDir)
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return false, ErrPending
	}
	data, err := os.ReadFile(filepath.Join(dir, "operation.json"))
	var j journal
	if err != nil || json.Unmarshal(data, &j) != nil || (j.Tree != "" && !validElement(j.Tree)) {
		return false, ErrPending
	}
	if j.Tree != "" {
		if fi, err := os.Lstat(filepath.Join(home, pluginsSubdir)); err != nil || !fi.IsDir() {
			return false, ErrPending
		}
	}
	done := false
	if !absent(filepath.Join(dir, "published")) && j.ID != "" {
		if j.ID != g.ID || g.Probe == nil {
			return false, ErrPending
		}
		done, err = g.Probe()
		if err != nil {
			return false, err
		}
	}
	if !done {
		if err = j.restore(home); err != nil {
			return false, errors.Join(ErrPending, err)
		}
	}
	if err = os.Rename(dir, filepath.Join(scratch, "recovered")); err != nil {
		return false, errors.Join(ErrPending, err)
	}
	return done, nil
}
