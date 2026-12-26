package forge

import (
	"context"
	"errors"
)

// RepoCreateSpec describes a repository to create on a forge. Owner is
// the org/group/namespace login; empty targets the credential's own
// namespace.
type RepoCreateSpec struct {
	Owner         string
	Name          string
	Description   string
	Private       bool
	DefaultBranch string
	InitReadme    bool
	// BeforeCreate, when set, runs immediately before the single creation
	// request, after every preparatory call the provider needs (a
	// namespace lookup, a per-call token mint). An error aborts the
	// creation and nothing is sent. Creation has no inverse, so the
	// authority that admitted the request is read again there: preparation
	// can outlast it.
	BeforeCreate func(context.Context) error
}

// ErrRepoCreateRefused reports a creation that BeforeCreate refused.
// Nothing reached the forge.
var ErrRepoCreateRefused = errors.New("forge: repository creation refused before it was sent")

// repoCreateRefusal is the refusal of BeforeCreate together with its cause.
type repoCreateRefusal struct{ cause error }

func (e *repoCreateRefusal) Error() string {
	return ErrRepoCreateRefused.Error() + ": " + e.cause.Error()
}

func (e *repoCreateRefusal) Is(target error) bool { return target == ErrRepoCreateRefused }

func (e *repoCreateRefusal) Unwrap() error { return e.cause }

// Recheck consults BeforeCreate. Its refusal matches ErrRepoCreateRefused
// and unwraps to the read that refused, so a caller can tell an unsent
// creation from a provider failure and answer the cause.
func (s RepoCreateSpec) Recheck(ctx context.Context) error {
	if s.BeforeCreate == nil {
		return nil
	}
	if err := s.BeforeCreate(ctx); err != nil {
		return &repoCreateRefusal{cause: err}
	}
	return nil
}

// RepoCreateCause returns the cause of a refusal that BeforeCreate raised,
// also when a provider wrapped the refusal on its way out; any other error
// is returned unchanged.
func RepoCreateCause(err error) error {
	var r *repoCreateRefusal
	if errors.As(err, &r) {
		return r.cause
	}
	return err
}

// RepoCreator is the optional capability of creating a NEW repository on
// the forge. Deliberately separate from Admin (list/webhook surface):
// creation is a broader privilege — on GitHub Apps it is minted per call
// (administration:write never rides the cached runtime token) — and only
// providers/credentials that support it expose the interface (callers
// type-assert). Iterion only ever CREATES repositories through this
// seam: no update, no delete, no touching existing repos.
type RepoCreator interface {
	CreateRepo(ctx context.Context, spec RepoCreateSpec) (RepoSummary, error)
}

// ErrRepoExists reports a create-time name collision on the forge.
var ErrRepoExists = errors.New("forge: repository already exists")
