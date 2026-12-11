package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A merge a member asks for (the board's merge of a card's pull request, the
// merge of a run's branch) goes out under the narrowest credential that may
// merge, never escalated to a credential the member does not hold: on a
// connection that posts as per-repository bots, the repository's project bot
// — when its role may merge (Maintainer: a bot of the repository declares
// forge.token_scopes merge: write) — and never the connection's admin grant,
// which is a group token or a person's own OAuth. A project bot minted at
// Developer refuses the merge, naming the remedy. On any other connection
// the connection's own credential is its only one.

// errMergeCredentialRefused marks a merge refused because no credential
// narrower than the connection's admin grant may perform it.
var errMergeCredentialRefused = errors.New("merge refused: the repository's project bot may not merge, and a member's merge never escalates to the connection's admin grant")

// mergeWriterFor is the client a member-initiated merge on (conn, repo) goes
// out with (see above).
func (s *Server) mergeWriterFor(ctx context.Context, conn forge.Connection, repo string) (forge.Admin, error) {
	if conn.MintsProjectBots() {
		if err := s.projectBotMayMergeRepo(ctx, conn, repo); err != nil {
			return nil, err
		}
	}
	return s.forgeWriterFor(ctx, conn, repo)
}

// projectBotMayMergeRepo refuses, wrapping errMergeCredentialRefused, a merge
// on repo whose project bot (on conn) holds a role that may not merge.
func (s *Server) projectBotMayMergeRepo(ctx context.Context, conn forge.Connection, repo string) error {
	if s.forgeIntegrations == nil {
		return fmt.Errorf("connection %s posts as per-repository bots but no integration store is wired", conn.ID)
	}
	ri, err := s.forgeIntegrations.GetByConnRepo(store.WithTenant(ctx, conn.TenantID), conn.TenantID, conn.ID, strings.TrimSpace(repo))
	if err != nil {
		return fmt.Errorf("resolve the project bot of %s on connection %s: %w", repo, conn.ID, err)
	}
	return projectBotMergeRefusal(ri)
}

// projectBotMergeRefusal refuses, wrapping errMergeCredentialRefused, the
// project bot of ri when its role may not merge. A bot minted before its
// role was recorded holds Maintainer (forge.ProjectBot.AccessLevel).
func projectBotMergeRefusal(ri forge.RepoIntegration) error {
	if ri.ProjectBot == nil {
		return fmt.Errorf("%w: %s carries no minted project bot — enable the repository's bots, which mints it", errMergeCredentialRefused, ri.RepoFullName)
	}
	level := ri.ProjectBot.AccessLevel
	if level == 0 {
		level = forge.ProjectBotMergeAccessLevel
	}
	if level < forge.ProjectBotMergeAccessLevel {
		return fmt.Errorf("%w: the project bot of %s is minted at access level %d (Developer), which may not merge — enable on this repository a bot whose manifest declares forge.token_scopes merge: write (its project bot is then minted Maintainer), or merge on the forge",
			errMergeCredentialRefused, ri.RepoFullName, level)
	}
	return nil
}
