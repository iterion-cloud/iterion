// Package pluginsource persists ORG-PRIVATE plugin bindings: "this team's
// runs get the plugin living in this git repository".
//
// Why it exists. ADR-079 made an enabled plugin's skills reach a cloud runner
// pod, but it resolves them from the LAUNCHING instance's iterion home — and a
// cloud server pod's home is ephemeral too. An operator who installs a private
// plugin there loses it on the next restart, silently: the mirror is
// best-effort, so runs simply proceed without the skill and produce a
// plausible-looking wrong result. There is also no way to scope a plugin to one
// org: enablement is a global per-instance toggle.
//
// A PluginSource fixes both by moving the AUTHORITY off the pod's filesystem:
// the durable record (in Mongo, cloud state) says which git repo holds the
// plugin and which stored secret reads it. The checkout is only ever a
// re-derivable cache. Team-scoped, so each org brings its own private plugins.
//
// The credential is referenced, never inlined: SecretID points at a
// GenericSecret (a PAT or deploy key) the fetcher consumes without the value
// passing through this package.
package pluginsource

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// PluginSource binds a team to a plugin hosted in a git repository.
type PluginSource struct {
	ID       string `bson:"_id" json:"id"`
	TenantID string `bson:"tenant_id" json:"tenant_id"`
	// Name is the plugin name as it will appear in the registry. It must
	// match the plugin.yaml `name` when the repo carries a manifest; for a
	// bare skills/ repo it names the synthesized skills-only plugin.
	Name string `bson:"name" json:"name"`
	// GitURL is the clone URL (https or ssh, per the credential kind).
	GitURL string `bson:"git_url" json:"git_url"`
	// Ref is what to check out. PIN A TAG OR SHA in production: a moving
	// branch turns every launch into a network round-trip AND makes the
	// skill change under the operator's feet, which is the silent-drift
	// failure this whole area exists to prevent. A pinned ref makes the
	// cache immutable and updates an explicit, auditable act.
	Ref string `bson:"ref" json:"ref"`
	// SecretID references the GenericSecret holding the read credential
	// (PAT or deploy key). Empty for a public repository.
	SecretID string `bson:"secret_id,omitempty" json:"secret_id,omitempty"`
	// Enabled gates whether this source contributes to the team's runs.
	Enabled bool `bson:"enabled" json:"enabled"`

	// DegradedReason is set when the last launch-time resolution of this
	// source failed — a fetch the remote refused, a plugin.yaml that does
	// not parse, a contribution file that cannot be read. A degraded source
	// is SKIPPED by the launch that found it so (the run proceeds without
	// its contributions) instead of failing every launch of the team; this
	// flag is what keeps that skip from being silent. It clears on the next
	// resolution that succeeds, or on a re-registration that verifies the
	// source. Written only through MarkDegraded/ClearDegraded — Update
	// never touches it.
	DegradedReason string     `bson:"degraded_reason,omitempty" json:"degraded_reason,omitempty"`
	DegradedAt     *time.Time `bson:"degraded_at,omitempty" json:"degraded_at,omitempty"`

	CreatedBy string    `bson:"created_by" json:"created_by"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// Store persists plugin sources. Mongo-backed in cloud, memory in tests.
type Store interface {
	Create(ctx context.Context, s PluginSource) error
	Get(ctx context.Context, id string) (PluginSource, error)
	Update(ctx context.Context, s PluginSource) error
	Delete(ctx context.Context, id string) error
	// ListEnabledByTenant returns the sources a launch must resolve.
	ListEnabledByTenant(ctx context.Context, tenantID string) ([]PluginSource, error)
	ListByTenant(ctx context.Context, tenantID string) ([]PluginSource, error)
	// MarkDegraded records that a launch could not resolve the source, and
	// why; ClearDegraded records a resolution that succeeded. Keyed by the
	// explicit tenant like ListEnabledByTenant: a launch resolves the team
	// that owns the RUN, which is not always the caller's context tenant.
	// Both return ErrNotFound when (tenant, id) names nothing.
	MarkDegraded(ctx context.Context, tenantID, id, reason string) error
	ClearDegraded(ctx context.Context, tenantID, id string) error
}

var (
	ErrNotFound      = errors.New("pluginsource: not found")
	ErrTenantMissing = errors.New("pluginsource: store called without tenant context")
	ErrNameConflict  = errors.New("pluginsource: a source with this name already exists for the team")
)

// Validate checks a source before it is persisted, after normalising its
// git URL and ref in place to the form Fetch uses (Normalized): what passes
// here is what the fetch receives. Errors are explicit — a malformed source
// must fail at write time, not silently contribute nothing at launch time.
func (s *PluginSource) Validate() error {
	*s = s.Normalized()
	if s.TenantID == "" {
		return ErrTenantMissing
	}
	if err := ValidName(s.Name); err != nil {
		return err
	}
	if s.GitURL == "" {
		return fmt.Errorf("pluginsource: git_url is required")
	}
	if !isSupportedGitURL(s.GitURL) {
		return fmt.Errorf("pluginsource: git_url %q must be http(s):// or ssh (git@host:path)", s.GitURL)
	}
	if s.Ref == "" {
		return fmt.Errorf("pluginsource: ref is required (pin a tag or sha)")
	}
	if strings.HasPrefix(s.Ref, "-") {
		return fmt.Errorf("pluginsource: ref %q must not start with '-' (it would read as a git option)", s.Ref)
	}
	return nil
}

// Degraded reports whether the last resolution of this source failed. The
// reason is in DegradedReason; a degraded source still lists as enabled — it
// is the operator's declaration, and the flag is the engine's readout.
func (s *PluginSource) Degraded() bool {
	return s.DegradedReason != ""
}

// PinnedRef reports whether Ref looks like an immutable pin (a full sha or a
// tag) rather than a moving branch. Callers use it to warn: a moving ref is
// allowed but means the plugin can change under a run without any operator
// action.
func (s *PluginSource) PinnedRef() bool {
	if len(s.Ref) == 40 && isHex(s.Ref) {
		return true
	}
	// Conventional tag shapes: v1.2.3, 1.2.3, release-2026-07-20.
	return strings.HasPrefix(s.Ref, "v") || strings.Contains(s.Ref, ".")
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isSupportedGitURL(u string) bool {
	return gitlib.ValidateFetchURL(u) == nil
}

// Normalized returns s with its git URL and ref in the form a fetch hands
// to git: surrounding space trimmed, and the URL's scheme lower-cased (git
// picks a transport by the scheme exactly as written, while the validators
// read it case-insensitively). Validate and Fetch both apply it, so the
// source a write accepts is the source a fetch uses.
func (s PluginSource) Normalized() PluginSource {
	s.GitURL = NormalizeGitURL(s.GitURL)
	s.Ref = strings.TrimSpace(s.Ref)
	return s
}

// NormalizeGitURL trims raw and lower-cases its scheme, if it has one.
func NormalizeGitURL(raw string) string {
	u := strings.TrimSpace(raw)
	if i := strings.Index(u, "://"); i > 0 {
		u = strings.ToLower(u[:i]) + u[i:]
	}
	return u
}

// ValidName mirrors the plugin registry's naming rule so a source cannot
// persist a name the registry would later reject: lowercase alphanumerics plus
// '-' and '_', no path separators (the name becomes a directory).
func ValidName(name string) error {
	if name == "" {
		return fmt.Errorf("pluginsource: name is required")
	}
	if len(name) > 64 {
		return fmt.Errorf("pluginsource: name %q exceeds 64 characters", name)
	}
	for _, c := range name {
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("pluginsource: name %q must be lowercase alphanumeric, '-' or '_'", name)
		}
	}
	return nil
}
