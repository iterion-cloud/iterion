package gitgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// mirrorDirName is the runner-private bare mirror of the forge, under the
// gateway's scratch directory. It is never mounted into the run's sandbox
// and the agent's clone holds no alternate pointing at it.
const mirrorDirName = "mirror.git"

// proveFastForward proves, for every update in updates, that the push moves
// its ref forward from the value the forge holds now. The pack the client
// sent (packPath from packOffset) is indexed in a throwaway quarantine whose
// only alternate is the mirror, so nothing of an unproven push lands in the
// mirror. It returns one reason per refused update (keyed by its index in
// the push's command list); an error means the proof could not be run, and
// the caller refuses the whole push.
//
// The checks, in order: the mirror's copy of the forge ref equals the
// command's old value (else the client pushes from a stale view); the pack
// indexes without --fix-thin (the advertisement asked for no-thin); new is a
// commit; old is an ancestor of new (`merge-base --is-ancestor` exiting 0 —
// any other exit refuses).
func (g *Gateway) proveFastForward(ctx context.Context, req *pushRequest, updates map[int]Command, packPath string, packOffset int64) (map[int]string, error) {
	g.mirrorMu.Lock()
	defer g.mirrorMu.Unlock()

	token, err := g.currentToken()
	if err != nil {
		return nil, err
	}
	mirror := filepath.Join(g.scratch, mirrorDirName)
	if err := g.ensureMirror(ctx, mirror, req.hasCap("object-format=sha256")); err != nil {
		return nil, err
	}
	gitDir := []string{"GIT_DIR=" + mirror}
	if _, err := g.mustGit(ctx, nil, gitDir, token, "fetch", "--no-tags", "--prune", "--no-write-fetch-head", "--quiet",
		g.repoURL, "+refs/heads/*:refs/gw/heads/*", "+refs/tags/*:refs/gw/tags/*"); err != nil {
		return nil, fmt.Errorf("refresh the gateway's mirror from the forge: %w", err)
	}

	reasons := map[int]string{}
	for i, c := range updates {
		mirrored := "refs/gw/heads/" + strings.TrimPrefix(c.Ref, branchPrefix)
		res, err := g.runGit(ctx, nil, gitDir, "", "rev-parse", "--verify", "--quiet", mirrored)
		if err != nil {
			return nil, err
		}
		if res.exitCode != 0 {
			reasons[i] = fmt.Sprintf("%s does not exist on the forge, so it cannot be updated from %s; fetch and retry", c.Ref, c.Old)
			continue
		}
		if got := strings.TrimSpace(string(res.stdout)); got != c.Old {
			reasons[i] = fmt.Sprintf("stale: %s is %s on the forge, not %s; fetch and retry", c.Ref, got, c.Old)
		}
	}
	if len(reasons) > 0 {
		return reasons, nil
	}

	quarantine, err := os.MkdirTemp(g.scratch, "quarantine-")
	if err != nil {
		return nil, fmt.Errorf("create the push quarantine: %w", err)
	}
	defer func() { _ = os.RemoveAll(quarantine) }()
	if err := os.Mkdir(filepath.Join(quarantine, "pack"), 0o700); err != nil {
		return nil, fmt.Errorf("create the push quarantine: %w", err)
	}
	quarantined := []string{
		"GIT_DIR=" + mirror,
		"GIT_OBJECT_DIRECTORY=" + quarantine,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(mirror, "objects"),
	}
	pack, err := os.Open(packPath) // #nosec G304 -- the spool file this gateway created under its scratch dir
	if err != nil {
		return nil, fmt.Errorf("reopen the spooled push: %w", err)
	}
	defer func() { _ = pack.Close() }()
	if _, err := pack.Seek(packOffset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek to the spooled pack: %w", err)
	}
	res, err := g.runGit(ctx, pack, quarantined, "", "index-pack", "--stdin")
	if err != nil {
		return nil, err
	}
	if res.exitCode != 0 {
		reason := "the pack does not index against the forge's objects (" + firstLine(res.stderr) + ")"
		for i := range updates {
			reasons[i] = reason
		}
		return reasons, nil
	}
	for i, c := range updates {
		res, err := g.runGit(ctx, nil, quarantined, "", "cat-file", "-t", c.New)
		if err != nil {
			return nil, err
		}
		if res.exitCode != 0 || strings.TrimSpace(string(res.stdout)) != "commit" {
			reasons[i] = fmt.Sprintf("%s is not a commit", c.New)
			continue
		}
		res, err = g.runGit(ctx, nil, quarantined, "", "merge-base", "--is-ancestor", c.Old, c.New)
		if err != nil {
			return nil, err
		}
		switch res.exitCode {
		case 0:
		case 1:
			reasons[i] = fmt.Sprintf("non-fast-forward: %s is not an ancestor of %s", c.Old, c.New)
		default:
			reasons[i] = fmt.Sprintf("the fast-forward proof of %s failed (%s)", c.Ref, firstLine(res.stderr))
		}
	}
	return reasons, nil
}

// ensureMirror creates the bare mirror on first use.
func (g *Gateway) ensureMirror(ctx context.Context, mirror string, sha256 bool) error {
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat the gateway's mirror: %w", err)
	}
	args := []string{"init", "--bare", "--quiet"}
	if sha256 {
		args = append(args, "--object-format=sha256")
	}
	if _, err := g.mustGit(ctx, nil, nil, "", append(args, mirror)...); err != nil {
		return fmt.Errorf("create the gateway's mirror: %w", err)
	}
	return nil
}

// firstLine returns the first non-empty line of git's stderr, for a reason.
func firstLine(b []byte) string {
	for l := range strings.SplitSeq(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return "no diagnostic"
}
