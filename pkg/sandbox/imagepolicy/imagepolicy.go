// Package imagepolicy decides which container images a run's sandbox may
// start from when the image was chosen by a WRITABLE source: the platform
// setting `sandbox.default_image`, a workflow's `sandbox: { image: … }`, the
// target repository's devcontainer.json, a launch-time
// `--sandbox-default-image` (and the run record that replays it on resume).
//
// The image is the code the run's isolation boundary is built from, so a
// source that can name it chooses the agent. Two rules, both required:
//
//   - the reference is pinned by digest (`repo@sha256:<64 hex>`), so what was
//     reviewed is what starts — a tag means whatever the registry serves at
//     pull time;
//   - its repository belongs to the operator's allow-list,
//     ITERION_SANDBOX_IMAGE_ALLOW, matched on a path boundary: the entry
//     `ghcr.io/iterion-cloud` admits `ghcr.io/iterion-cloud/x`, never
//     `ghcr.io/iterion-cloud-evil/x`.
//
// When the policy is armed: always in cloud mode, and in local mode as soon
// as the allow-list is set. In cloud mode an UNSET allow-list refuses every
// image a writable source names — an unset list never means "anything". The
// deliberate escape hatch is the value `*`, which admits every repository
// (the digest rule still holds).
//
// What it does not judge: the images the deployment itself chooses — the
// operator's ITERION_SANDBOX_DEFAULT_IMAGE, the binary's built-in default and
// the stock classes (`image: sec`) it resolves to its own release tag. Those
// are set by whoever controls the deployment (the chart's
// image.requireDigest guards the env value), not by an API caller.
package imagepolicy

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/iterion-cloud/iterion/internal/isolationenv"
)

// EnvAllow is the operator's allow-list: comma- or space-separated repository
// prefixes (`ghcr.io/iterion-cloud, registry.example.com/team/sandbox`), or `*`
// alone to admit every repository. Read INHERITED (isolationenv): a project
// `.env` that plants `*` is ignored.
const EnvAllow = isolationenv.SandboxImageAllow

// AnyRepository is the allow-list value that admits every repository.
const AnyRepository = "*"

// digestRef is an image reference pinned by a sha256 digest. The name part
// may carry a tag (`repo:tag@sha256:…`); the digest is what the runtime pulls.
var digestRef = regexp.MustCompile(`^([^@\s]+)@sha256:[0-9a-f]{64}$`)

// Policy is the operator's answer for this process, read once per decision
// by [Load].
type Policy struct {
	armed    bool
	cloud    bool
	anyRepo  bool
	prefixes []string
}

// Load reads the allow-list and arms the policy for this process. cloud is
// the caller's own reading of the deployment mode (the server's
// config.Mode, the sandbox factory's host detection on the runtime side).
// A malformed allow-list is an error: an entry that can never match reads
// like a configured guard and is not one.
func Load(cloud bool) (Policy, error) {
	raw, _ := isolationenv.Value(EnvAllow)
	prefixes, anyRepo, err := parseAllowList(raw)
	if err != nil {
		return Policy{}, err
	}
	set := anyRepo || len(prefixes) > 0
	return Policy{
		armed:    cloud || set,
		cloud:    cloud,
		anyRepo:  anyRepo,
		prefixes: prefixes,
	}, nil
}

// Armed reports whether [Policy.Check] refuses anything at all.
func (p Policy) Armed() bool { return p.armed }

// Unset reports a cloud policy with no allow-list: every image a writable
// source names is refused. The server and the runner warn about it at boot.
func (p Policy) Unset() bool { return p.cloud && !p.anyRepo && len(p.prefixes) == 0 }

// Describe names the allow-list for a log line or an error.
func (p Policy) Describe() string {
	switch {
	case p.anyRepo:
		return EnvAllow + "=" + AnyRepository + " (every repository, by digest)"
	case len(p.prefixes) > 0:
		return EnvAllow + "=" + strings.Join(p.prefixes, ",")
	case p.cloud:
		return EnvAllow + " unset (cloud: no custom sandbox image is admitted)"
	default:
		return EnvAllow + " unset (local: unchecked)"
	}
}

// Refusal is the typed answer of [Policy.Check]: which field named the
// image, the image, why it is refused and what admits it. Callers map it to
// their surface (400 at a write, a typed run failure at use).
type Refusal struct {
	Field  string
	Image  string
	Reason string
	Remedy string
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("%s: sandbox image %q refused: %s — %s", r.Field, r.Image, r.Reason, r.Remedy)
}

// Check judges ref, named by field (the setting or block that chose it).
// nil when the policy is not armed.
func (p Policy) Check(field, ref string) error {
	if !p.armed {
		return nil
	}
	ref = strings.TrimSpace(ref)
	m := digestRef.FindStringSubmatch(ref)
	if m == nil {
		return &Refusal{
			Field:  field,
			Image:  ref,
			Reason: "the reference is not pinned by digest (want <repository>@sha256:<64 lowercase hex>), so it starts whatever the registry serves under that name at pull time",
			Remedy: "pin it by digest (`docker buildx imagetools inspect <ref>` prints it), or name a stock class (`image: slim|full|sec|browser|rgaa`) the binary resolves itself",
		}
	}
	repo := Repository(m[1])
	if p.anyRepo {
		return nil
	}
	if len(p.prefixes) == 0 {
		return &Refusal{
			Field:  field,
			Image:  ref,
			Reason: "this cloud deployment sets no " + EnvAllow + ", and an unset allow-list admits no custom sandbox image",
			Remedy: "the operator lists the trusted repositories in " + EnvAllow + " (e.g. `ghcr.io/iterion-cloud`), or sets it to `*` on purpose to admit every repository by digest",
		}
	}
	for _, prefix := range p.prefixes {
		if repo == prefix || strings.HasPrefix(repo, prefix+"/") {
			return nil
		}
	}
	return &Refusal{
		Field:  field,
		Image:  ref,
		Reason: fmt.Sprintf("repository %q is outside %s (%s; matched on a path boundary)", repo, EnvAllow, strings.Join(p.prefixes, ", ")),
		Remedy: "use an image from an allowed repository, or the operator adds its repository to " + EnvAllow,
	}
}

// CheckBuild judges a `build:` (workflow or devcontainer): an image built at
// run start from a Dockerfile has no digest anyone reviewed, and its FROM
// lines are free. Refused whenever the policy is armed.
func (p Policy) CheckBuild(field string) error {
	if !p.armed {
		return nil
	}
	return &Refusal{
		Field:  field,
		Image:  "(built from a Dockerfile)",
		Reason: "an image built at run start carries no digest pinned in advance, and its FROM lines escape " + EnvAllow,
		Remedy: "build and push the image in CI, then reference it by digest from an allowed repository",
	}
}

// Repository returns the normalised repository of an image name (tag and
// digest removed), the way the container runtimes resolve it: a name with no
// registry host is Docker Hub's (`ubuntu` → `docker.io/library/ubuntu`,
// `org/x` → `docker.io/org/x`). Allow-list entries are compared to this form.
func Repository(name string) string {
	repo := strings.TrimSpace(name)
	if at := strings.Index(repo, "@"); at >= 0 {
		repo = repo[:at]
	}
	if colon := strings.LastIndex(repo, ":"); colon > strings.LastIndex(repo, "/") {
		repo = repo[:colon]
	}
	slash := strings.Index(repo, "/")
	if slash < 0 {
		return "docker.io/library/" + repo
	}
	host := repo[:slash]
	if !strings.ContainsAny(host, ".:") && host != "localhost" {
		return "docker.io/" + repo
	}
	return repo
}

// parseAllowList reads the allow-list. Entries are repository prefixes, taken
// literally (a trailing `/` dropped); `*` stands alone.
func parseAllowList(raw string) (prefixes []string, anyRepo bool, err error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	for _, f := range fields {
		if f == AnyRepository {
			anyRepo = true
			continue
		}
		entry := strings.TrimRight(f, "/")
		switch {
		case entry == "":
			return nil, false, fmt.Errorf("%s entry %q is empty once its trailing / is dropped (want a repository prefix like ghcr.io/iterion-cloud, or %s alone)", EnvAllow, f, AnyRepository)
		case strings.ContainsAny(entry, "@*"):
			return nil, false, fmt.Errorf("%s entry %q is not a repository prefix: no digest, no wildcard inside an entry (want e.g. ghcr.io/iterion-cloud, or %s alone)", EnvAllow, f, AnyRepository)
		case strings.Contains(entry, "/") && strings.LastIndex(entry, ":") > strings.LastIndex(entry, "/"):
			return nil, false, fmt.Errorf("%s entry %q carries a tag: entries are repositories, the digest rule pins the version", EnvAllow, f)
		case !strings.Contains(entry, "/") && !strings.ContainsAny(entry, ".:") && entry != "localhost":
			// A bare word is no registry host: `ubuntu` would match nothing
			// (Docker Hub names are compared normalised), so it is refused
			// rather than kept as a guard that never admits.
			return nil, false, fmt.Errorf("%s entry %q is neither a registry host nor a repository path: write the registry and namespace (ghcr.io/iterion-cloud, docker.io/library) — Docker Hub names are matched normalised", EnvAllow, f)
		}
		prefixes = append(prefixes, entry)
	}
	if anyRepo && len(prefixes) > 0 {
		return nil, false, fmt.Errorf("%s mixes %s with repository prefixes (%s): %s admits every repository, so the prefixes would mean nothing — keep one or the other", EnvAllow, AnyRepository, strings.Join(prefixes, ", "), AnyRepository)
	}
	return prefixes, anyRepo, nil
}
