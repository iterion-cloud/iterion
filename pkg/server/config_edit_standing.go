package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/forge"
)

// A share edit is local to the grant until the handler needs a platform
// override. The pinned revision lets us undo a refused publication without
// moving a branch or overwriting another editor's work.
type standingEdit struct {
	forge.FileClient
	server  *Server
	share   *configshare.Share
	start   auth.Starter
	inputs  []string
	before  forge.FileRef
	written forge.PutFile
	repo    string
}

func (s *Server) prepareConfigEdit(w http.ResponseWriter, r *http.Request, sh *configshare.Share, req configSharePatchReq) (*standingEdit, bool) {
	a := mfa.Action{Operation: "config-editor.patch", Scope: mfa.ScopeForTeam("", sh.TenantID), Target: sh.ID, Grant: mfa.EditConfig, Use: mfa.Check}
	if req.interactionID != "" {
		a.Operation = "config-editor.approve"
	}
	// The receipt names the patch as sent: the configuration it writes is
	// the intent, bound as a digest beside the revision it applies to.
	inputs := []string{sh.BotID, editorialScope(sh), req.SHA, req.interactionID, dispatchIntent(req.Patch)}
	start, ok := s.prepareDoor(w, r, a, inputs)
	if !ok || start.Version == 0 {
		return nil, ok
	}
	return &standingEdit{server: s, share: sh, start: start, inputs: inputs}, true
}

func (s *Server) matchShare(ctx context.Context, sh *configshare.Share) error {
	live, err := s.configShares.GetByID(ctx, sh.ID)
	if err != nil {
		return err
	}
	if live == nil || !live.Enabled || live.ReadOnly {
		return errPlatformCAS
	}
	before := *sh
	before.LastUsedAt = live.LastUsedAt
	if !reflect.DeepEqual(before, *live) {
		return errPlatformCAS
	}
	return nil
}

func (e *standingEdit) check(ctx context.Context) error {
	return e.server.authSvc.CheckStarterTarget(ctx, e.start, func(tx context.Context) error { return e.server.matchShare(tx, e.share) })
}

func (e *standingEdit) GetFile(ctx context.Context, repo, path, ref string) (forge.FileRef, error) {
	f, err := e.FileClient.GetFile(ctx, repo, path, ref)
	if err == nil {
		e.repo = repo
		e.before = f
		e.before.Content = bytes.Clone(f.Content)
	}
	return f, err
}

func (e *standingEdit) PutFile(ctx context.Context, repo string, in forge.PutFile) (forge.FileRef, error) {
	if repo != e.repo || in.Path != e.share.ConfigPath || in.Branch != e.share.RepoRef || in.PrevSHA == "" || in.PrevSHA != e.before.SHA {
		return forge.FileRef{}, forge.ErrFileConflict
	}
	if err := e.check(ctx); err != nil {
		return forge.FileRef{}, err
	}
	e.written = in
	return e.FileClient.PutFile(ctx, repo, in)
}

func (e *standingEdit) restore(ctx context.Context, sha string) bool {
	if sha == "" {
		return false
	}
	if e.before.SHA == sha {
		return bytes.Equal(e.before.Content, e.written.Content)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auth.DefaultActTimeout)
	defer cancel()
	in := e.written
	current, err := e.FileClient.GetFile(ctx, e.repo, in.Path, in.Branch)
	if err != nil || current.SHA != sha || !bytes.Equal(current.Content, in.Content) {
		return false
	}
	in.PrevSHA = sha
	in.Content = e.before.Content
	in.Message = "revert(config-share): restore prior revision after refused edit"
	restored, err := e.FileClient.PutFile(ctx, e.repo, in)
	return err == nil && restored.SHA == e.before.SHA
}

func (e *standingEdit) release(w http.ResponseWriter, r *http.Request, writeErr error, sha string, changed []string, interaction string) bool {
	s := e.server
	ctx := r.Context()
	if writeErr != nil {
		err := e.check(ctx)
		if err == nil && !isGrantRefusal(writeErr) && !errors.Is(writeErr, errPlatformCAS) {
			return true
		}
		if err == nil {
			err = writeErr
		}
		s.editRefusal(w, r, err)
		return false
	}
	if sha == "" {
		httpError(w, http.StatusBadGateway, "config write outcome unknown")
		return false
	}
	delivery := s.shareDelivery(r, e.share, http.StatusOK, e.before.SHA, sha, changed, "", interaction)
	replay, err := s.authSvc.WriteStarter(ctx, e.start, e.inputs, func(tx auth.Write) error {
		if err := s.matchShare(tx.Context(), e.share); err != nil {
			return err
		}
		if err := s.configShares.Touch(tx.Context(), e.share.ID, delivery.At); err != nil {
			return err
		}
		return s.configShares.RecordDelivery(tx.Context(), delivery)
	})
	if err != nil {
		if !errors.Is(err, auth.ErrCredentialNotDurable) && !e.restore(ctx, sha) {
			s.logger.Warn("configshare: cannot confirm restoration of refused edit on share %s", e.share.ID)
		}
		s.editRefusal(w, r, err)
		return false
	}
	if err = e.check(ctx); err != nil {
		s.editRefusal(w, r, err)
		return false
	}
	if replay {
		actDone(w, r)
		return false
	}
	return true
}

func (s *Server) editRefusal(w http.ResponseWriter, r *http.Request, err error) {
	if isGrantRefusal(err) {
		s.authError(w, r, err)
		return
	}
	httpError(w, http.StatusConflict, "config edit not confirmed")
}
