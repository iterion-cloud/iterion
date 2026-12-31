// Command releaseflow writes a release through the GitHub API under the
// job's own GITHUB_TOKEN (ADR-187, decision 1). .github/workflows/version.yml
// builds it from main's tree in its trusted jobs:
//
//	releaseflow reconcile -latest-script P -hold-script H        # reconcile: finish every release left pending
//	releaseflow plan    -branch B -event E -input I -proven S -hold-script H  # gate: decide the base
//	releaseflow intent  -dir D -base C -branch B -event E -input I -proven S -hold-script H -out F  # decide, record the intent
//	releaseflow publish -dir D -base C -branch B -event E -input I -proven S -hold-script H -intent F  # write the cut
//	releaseflow sign    -latest-script P -hold-script H        # sign: land every cut that waits, under the release key
//	releaseflow land [-version X.Y.Z] -latest-script P -hold-script H  # the operator signs and lands it (scripts/ci/release-land.sh)
//	releaseflow retract -version X.Y.Z  # an operator's retraction
//	releaseflow notes -version X.Y.Z -repo OWNER/NAME  # print the Release body of tag vX.Y.Z (no token)
//
// The untrusted prepare job runs `releaseflow collect -out D -recommended R`
// (from the tree it releases) to hand over release-it's CHANGELOG.md, the
// version it wrote and the one it recommends; the publish job reads nothing
// else of it. release.yml and desktop-release.yml gate a publication with
// `releaseflow verify-tag -ref R -sha S -hold-script H`, which judges the
// tag's commit the way reconcile adopts one.
//
// The version is release-it's, accepted within bounds: publish takes the
// base's own release (package.json, carried by its tag), and accepts the
// proposal only as its patch or minor successor, the dispatch's exact
// input, or a major dispatched as exactly N+1.0.0 that main's major hold
// releases. The release commit is DERIVED, never taken: publish takes only
// the new CHANGELOG section's text from the handover — refused unless the
// file is byte for byte what the plugin writes with main's header — and
// computes the tree in a worktree of the base: the version in package.json
// and Chart.yaml, the section, main's floors aligner, main's corpus re-pin.
// publish writes that commit on a branch of its own and stops; sign, in the
// next job, signs the one that lands with the same tree, author and message,
// tags it, and writes every later stage. land does the same on the operator's
// machine, under his key.
// The commit names its run (Release-Run), and the run records its intent —
// base, version, derived change, event and input — as its release-intent
// artifact before the commit is written; reconcile adopts, and verify-tag
// publishes, a release commit only when the Actions API proves that run and
// its intent, at a version admissible for the run's event and input.
//
// The trust anchor is a pair of refs this flow writes:
// refs/tags/releaseflow-pending-vX.Y.Z on the base before the commit, and
// refs/tags/releaseflow-done-vX.Y.Z on the release's tag object once every
// stage is written. reconcile acts on pending markers only; a done release
// is never touched again.
//
// plan, collect, verify-tag and reconcile print `key=value` lines on stdout for
// $GITHUB_OUTPUT; every other line goes to stderr.
//
// Run from the root of a checkout whose `origin` is the repository.
// Environment: GITHUB_API_URL, GITHUB_GRAPHQL_URL, GITHUB_SERVER_URL,
// GITHUB_REPOSITORY (set by Actions, or by scripts/ci/release-land.sh) and GH_TOKEN, for every subcommand but
// collect, which reads the checkout only; GITHUB_RUN_ID and
// RELEASE_COMMIT_TOKEN for publish, sign and reconcile-tag (reconcile with the
// token, run by the reconcile-tag job) — the release app's installation
// token, which writes the release commit on its cut branch, the one push that
// lands it with its tag, and the tag's ref of a release commit GitHub signed,
// nothing else (ADR-187, #4427); RELEASE_SIGNING_KEY for sign, the release
// key, armored (ADR-197).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "::error::releaseflow:", err)
		os.Exit(exitStatus(err))
	}
}

// exitStatus is 1 for a failure, and 3 for a landing whose outcome is not
// known, as land.sh has it.
func exitStatus(err error) int {
	if errors.Is(err, errLandingUnknown) {
		return 3
	}
	return 1
}

// newGitHub builds the API client a subcommand runs with; tests replace it.
var newGitHub = func() (*client, repo, error) {
	var missing []string
	env := map[string]string{}
	for _, n := range []string{"GITHUB_API_URL", "GITHUB_GRAPHQL_URL", "GITHUB_SERVER_URL", "GITHUB_REPOSITORY", "GH_TOKEN"} {
		if env[n] = os.Getenv(n); env[n] == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return nil, repo{}, fmt.Errorf("missing environment: %s", strings.Join(missing, ", "))
	}
	gh, err := newGitHubClient(env["GITHUB_API_URL"], env["GITHUB_GRAPHQL_URL"], env["GITHUB_REPOSITORY"], env["GH_TOKEN"])
	if err != nil {
		return nil, repo{}, err
	}
	if env["GITHUB_SERVER_URL"] != "https://github.com" {
		return nil, repo{}, fmt.Errorf("refusing GITHUB_SERVER_URL %q: the token goes to https://github.com only", env["GITHUB_SERVER_URL"])
	}
	return gh, repo{dir: ".", authURL: env["GITHUB_SERVER_URL"], auth: basicAuth(env["GH_TOKEN"])}, nil
}

// newCommitter builds the client publish and reconcile-tag write the release
// commit and the tag's ref with, on the release app's installation token;
// tests replace it. It goes to the same API hosts as the job token, never
// anywhere else.
var newCommitter = func() (*client, error) {
	token, err := appToken()
	if err != nil {
		return nil, err
	}
	return newGitHubClient(os.Getenv("GITHUB_API_URL"), os.Getenv("GITHUB_GRAPHQL_URL"), os.Getenv("GITHUB_REPOSITORY"), token)
}

// appToken takes the release app's installation token from the environment.
func appToken() (string, error) {
	token, err := takeEnv("RELEASE_COMMIT_TOKEN")
	if err == nil && token == "" {
		err = errors.New("missing environment: RELEASE_COMMIT_TOKEN, the release app's installation token: publish, sign and reconcile-tag write the release commit and the tag's ref with it")
	}
	return token, err
}

// ownerRepo is a repository's OWNER/NAME.
var ownerRepo = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// floorsRegistry and corpusCut are the derivation's registry (the pins'
// names; their values are read from the derived tree) and corpus re-pin;
// nil is main's (bundle.SyntaxFloors, corpusreading's cut). Tests replace
// them with their fixture's.
var (
	floorsRegistry func() map[string]string
	corpusCut      func(root string) error
)

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: releaseflow reconcile|reconcile-tag|plan|collect|intent|publish|sign|land|verify-tag|retract|notes [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("releaseflow "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	// Each subcommand's flags; those named in optional may be empty (an
	// automatic run has no input, a dispatch no proven commit).
	flags := map[string][]string{
		"reconcile": {"latest-script", "hold-script"},
		// reconcile with the release app's token, which it requires: the
		// reconcile-tag job, which writes the tags reconcile deferred.
		"reconcile-tag": {"latest-script", "hold-script"},
		"plan":          {"branch", "event", "input", "proven", "hold-script"},
		"collect":       {"out", "recommended"},
		"intent":        {"dir", "base", "branch", "event", "input", "proven", "hold-script", "out"},
		"publish":       {"dir", "base", "branch", "event", "input", "proven", "hold-script", "intent"},
		"sign":          {"latest-script", "hold-script"},
		"land":          {"version", "latest-script", "hold-script"},
		"verify-tag":    {"ref", "sha", "hold-script"},
		"retract":       {"version"},
		"notes":         {"version", "repo"},
	}
	optional := map[string]bool{"input": true, "proven": true, "recommended": true}
	if sub == "land" {
		optional["version"] = true
	}
	names, ok := flags[sub]
	if !ok {
		return fmt.Errorf("unknown subcommand %q", sub)
	}
	values := map[string]*string{}
	for _, n := range names {
		values[n] = fs.String(n, "", n)
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %q", sub, fs.Args())
	}
	var missing []string
	for _, n := range names {
		if *values[n] == "" && !optional[n] {
			missing = append(missing, "-"+n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s needs %s", sub, strings.Join(missing, ", "))
	}
	get := func(n string) string {
		if v, ok := values[n]; ok {
			return *v
		}
		return ""
	}
	if b := get("branch"); b != "" {
		if err := validBranch(b); err != nil {
			return err
		}
	}
	f := &flow{git: repo{dir: "."}, floors: floorsRegistry, cutCorpus: corpusCut, log: stderr, now: time.Now,
		latestScript: get("latest-script"), holdScript: get("hold-script")}
	if sub == "notes" {
		if !ownerRepo.MatchString(get("repo")) {
			return fmt.Errorf("notes: -repo %q is no OWNER/NAME", get("repo"))
		}
		f.repo = get("repo")
		return f.notes(get("version"), stdout)
	}
	if sub != "collect" {
		gh, r, err := newGitHub()
		if err != nil {
			return err
		}
		f.gh, f.git, f.repo = gh, r, gh.repo
		f.runID = os.Getenv("GITHUB_RUN_ID")
	}
	// publish and reconcile-tag write with the release app's token and
	// require it; reconcile holds none, and defers the tags it cannot write.
	if sub == "publish" || sub == "reconcile-tag" {
		c, err := newCommitter()
		if err != nil {
			return err
		}
		f.committer = c
	}
	if sub == "intent" || sub == "publish" || sub == "sign" || sub == "land" || sub == "reconcile" || sub == "reconcile-tag" || sub == "verify-tag" {
		// The header is main's: the workflow runs the helper from main's
		// checkout.
		src, err := os.ReadFile("scripts/changelog-writer.mjs")
		if err != nil {
			return err
		}
		if f.header, err = changelogHeaderOf(src); err != nil {
			return err
		}
	}
	switch sub {
	case "reconcile", "reconcile-tag":
		return f.reconcile(ctx, stdout)
	case "plan":
		p, err := f.plan(ctx, get("branch"), get("event"), get("input"), get("proven"), "")
		if err != nil {
			return err
		}
		if p.Skip != "" {
			f.say("::notice::No release: %s", p.Skip)
		} else {
			f.say("cutting %s at %s, released at v%s", p.Branch, p.Base, p.Current)
		}
		fmt.Fprintf(stdout, "base=%s\n", p.Base)
		return nil
	case "collect":
		return f.collect(get("out"), get("recommended"), stdout)
	case "intent":
		return f.writeIntent(ctx, get("dir"), get("branch"), get("event"), get("input"), get("proven"), get("base"), get("out"), stdout)
	case "publish":
		return f.publish(ctx, get("dir"), get("branch"), get("event"), get("input"), get("proven"), get("base"), get("intent"))
	case "sign":
		key, err := takeEnv(releaseKeyEnv)
		if err != nil {
			return err
		}
		token, err := appToken()
		if err != nil {
			return err
		}
		f.operator = signJob(token)
		return f.sign(ctx, key)
	case "land":
		f.operator = &operator{lock: landLock(f.repo), lockWait: 2 * time.Minute, settle: 2 * time.Second, answer: 10 * time.Second}
		return f.land(ctx, get("version"))
	case "retract":
		return f.retract(ctx, get("version"))
	default:
		return f.verifyTag(ctx, get("ref"), get("sha"), stdout)
	}
}
