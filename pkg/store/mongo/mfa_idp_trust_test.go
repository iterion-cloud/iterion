package mongo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfaidptrust"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// idpTrustPrior stands in for mfa-step-up-armed, the step idp-trust
// requires applied; it changes nothing.
type idpTrustPrior struct{}

func (idpTrustPrior) ID() string      { return mfa.StepUpStep }
func (idpTrustPrior) Summary() string { return "prerequisite stand-in" }
func (idpTrustPrior) Requirements() migrate.Requirements {
	return migrate.Requirements{ExplicitOnly: true}
}
func (idpTrustPrior) AppliesTo(migrate.Backend) (bool, string) { return true, "" }
func (idpTrustPrior) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return migrate.Census{Fingerprint: migrate.NewFingerprint(mfa.StepUpStep).Sum()}, nil
}
func (idpTrustPrior) Apply(context.Context, migrate.Target, int64) (int64, error) { return 0, nil }
func (idpTrustPrior) Verify(context.Context, migrate.Source) (int64, error)       { return 0, nil }

// idpTrustFleet is a compatible fleet whose watch can run a hook first:
// after the runner's live census, before the step's apply.
type idpTrustFleet struct {
	mu     sync.Mutex
	before func() error
}

func (*idpTrustFleet) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	return []queue.FleetMember{{Role: queue.FleetRoleServer, Instance: "server", Capabilities: []string{mfaidptrust.Capability}}}, nil
}

func (f *idpTrustFleet) WatchFleet(ctx context.Context, _ time.Duration, check func([]queue.FleetMember) error) error {
	f.mu.Lock()
	hook := f.before
	f.before = nil
	f.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	members, err := f.FleetMembers(ctx)
	if err != nil {
		return err
	}
	return check(members)
}

type idpTrustCohort struct {
	t     *testing.T
	db    *mongo.Database
	fleet *idpTrustFleet
	r     *migrate.Runner
	ids   []string
}

// newIdPTrustCohort registers the step behind its stand-in prerequisite,
// already applied, under a store clock that never advances.
func newIdPTrustCohort(t *testing.T) *idpTrustCohort {
	t.Helper()
	db := newMigrationBackend(t).New(t).Handles.Target().Mongo
	handles, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := migrate.NewRegistry(idpTrustPrior{}, mfaidptrust.Step{})
	if err != nil {
		t.Fatal(err)
	}
	c := &idpTrustCohort{t: t, db: db, fleet: &idpTrustFleet{}, ids: []string{mfaidptrust.StepID}}
	c.r = &migrate.Runner{Ledger: NewSchemaMigrations(db), Handles: handles.WithFleet(c.fleet), Registry: registry, Actor: "test",
		Capabilities: migrate.NewCapabilities(mfaidptrust.Capability), Now: func() time.Time { return time.Unix(1, 0) }}
	ctx := t.Context()
	if _, err := c.r.Census(ctx, []string{mfa.StepUpStep}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.r.Apply(ctx, []string{mfa.StepUpStep}, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	return c
}

// row inserts an org provider row of kind under team, and team under org
// when org is not empty.
func (c *idpTrustCohort) row(id string, kind orgsso.Kind, team, org string, created time.Time) mfa.ProviderKey {
	c.t.Helper()
	ctx := c.t.Context()
	if _, err := c.db.Collection(orgsso.SSOProvidersCollectionName).InsertOne(ctx, bson.M{"_id": id, "tenant_id": team, "kind": kind, "created_at": created}); err != nil {
		c.t.Fatal(err)
	}
	if org != "" {
		if _, err := c.db.Collection("teams").UpdateOne(ctx, bson.M{"_id": team}, bson.M{"$set": bson.M{"org_id": org}}, options.UpdateOne().SetUpsert(true)); err != nil {
			c.t.Fatal(err)
		}
	}
	return mfa.OrgKey(org, (orgsso.OrgSSOProvider{ID: id}).OIDCSlug())
}

func (c *idpTrustCohort) records() []mfa.ProviderKey {
	c.t.Helper()
	ctx := c.t.Context()
	cur, err := c.db.Collection(mfa.ProviderTrustCollection).Find(ctx, bson.M{})
	if err != nil {
		c.t.Fatal(err)
	}
	var rows []mfa.ProviderTrust
	if err := cur.All(ctx, &rows); err != nil {
		c.t.Fatal(err)
	}
	var keys []mfa.ProviderKey
	for _, r := range rows {
		if r.Stood() || r.Revision != 0 {
			c.t.Fatalf("the step wrote more than an off record: %+v", r)
		}
		keys = append(keys, r.Key)
	}
	slices.Sort(keys)
	return keys
}

func (c *idpTrustCohort) ensureOff(key mfa.ProviderKey) {
	c.t.Helper()
	store := mfa.NewMongoTrustStore(c.db, mfa.NewMongoStore(c.db))
	if _, err := store.EnsureOff(c.t.Context(), key, time.Unix(2, 0)); err != nil {
		c.t.Fatal(err)
	}
}

// censusVerify reads the step's census and its verify at one snapshot.
func (c *idpTrustCohort) censusVerify() (migrate.Census, int64) {
	c.t.Helper()
	src := c.r.Handles.Source()
	census, err := mfaidptrust.Step{}.Census(c.t.Context(), src)
	if err != nil {
		c.t.Fatal(err)
	}
	verify, err := mfaidptrust.Step{}.Verify(c.t.Context(), src)
	if err != nil {
		c.t.Fatal(err)
	}
	return census, verify
}

func (c *idpTrustCohort) entry() migrate.Entry {
	c.t.Helper()
	e, _, err := c.r.Ledger.Entry(c.t.Context(), mfaidptrust.StepID)
	if err != nil {
		c.t.Fatal(err)
	}
	return e
}

func (c *idpTrustCohort) censusAndApply() {
	c.t.Helper()
	ctx := c.t.Context()
	if _, err := c.r.Census(ctx, c.ids); err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.r.Apply(ctx, c.ids, migrate.ApplyOptions{}); err != nil {
		c.t.Fatal(err)
	}
	if _, verify := c.censusVerify(); verify != 0 {
		c.t.Fatalf("verify %d after apply", verify)
	}
}

func deploymentKeys() []mfa.ProviderKey {
	return []mfa.ProviderKey{mfa.DeploymentKey("github"), mfa.DeploymentKey("google"), mfa.DeploymentKey("sso")}
}

// TestIdPTrustCohort: the step's cohort is the missing records of the key
// space, read with no clock; Census.Count equals Verify at one snapshot
// (I-R3F7), and a population that moves is refused, never half-written.
func TestIdPTrustCohort(t *testing.T) {
	now := time.Unix(1, 0)
	t.Run("CensusEqualsVerify", func(t *testing.T) {
		for name, setup := range map[string]func(*idpTrustCohort) (int64, int){
			"Empty": func(*idpTrustCohort) (int64, int) { return 3, 0 },
			"OrgRowsMissing": func(c *idpTrustCohort) (int64, int) {
				c.row("p1", orgsso.KindOIDC, "t1", "o1", now)
				c.row("p2", orgsso.KindOIDC, "t2", "o1", now)
				return 5, 0
			},
			"DeploymentSlugsMissing": func(c *idpTrustCohort) (int64, int) {
				c.ensureOff(c.row("p1", orgsso.KindOIDC, "t1", "o1", now))
				return 3, 0
			},
			"GitHubAndOrphanRowsNoted": func(c *idpTrustCohort) (int64, int) {
				c.row("gh", orgsso.KindGitHub, "t1", "o1", now)
				c.row("orphan", orgsso.KindOIDC, "t-none", "", now)
				return 3, 2
			},
			"DeletedProviderAbsent": func(c *idpTrustCohort) (int64, int) {
				c.ensureOff(mfa.OrgKey("o1", (orgsso.OrgSSOProvider{ID: "gone"}).OIDCSlug()))
				for _, k := range deploymentKeys() {
					c.ensureOff(k)
				}
				return 0, 0
			},
			"YoungRow": func(c *idpTrustCohort) (int64, int) {
				c.row("young", orgsso.KindOIDC, "t1", "o1", time.Now().Add(time.Hour))
				return 4, 0
			},
		} {
			t.Run(name, func(t *testing.T) {
				c := newIdPTrustCohort(t)
				want, notes := setup(c)
				census, verify := c.censusVerify()
				if census.Count != want || verify != want || len(census.Notes) != notes || !census.Cutoff.IsZero() {
					t.Fatalf("census %d (notes %v, cutoff %v), verify %d; want %d with %d notes", census.Count, census.Notes, census.Cutoff, verify, want, notes)
				}
			})
		}
	})
	t.Run("PostApplyDrift", func(t *testing.T) {
		for _, order := range []string{"CreateThenReplay", "ReplayThenCreate"} {
			for clock, created := range map[string]time.Time{"WriterOnTime": now, "WriterFiveMinutesFast": now.Add(5 * time.Minute)} {
				t.Run(order+"/"+clock, func(t *testing.T) {
					ctx := t.Context()
					c := newIdPTrustCohort(t)
					c.row("p1", orgsso.KindOIDC, "t1", "o1", now)
					c.censusAndApply()
					first := c.entry().FirstApplyAt()
					older := func() { c.row("older", orgsso.KindOIDC, "t1", "o1", created) }
					replay := func() error { _, err := c.r.Apply(ctx, c.ids, migrate.ApplyOptions{}); return err }
					if order == "ReplayThenCreate" {
						if err := replay(); err != nil {
							t.Fatalf("replay of an applied step with nothing to change: %v", err)
						}
					}
					older()
					if _, err := c.r.Verify(ctx, c.ids); !errors.Is(err, migrate.ErrNotDone) {
						t.Fatalf("verify after an older binary's row: %v", err)
					}
					if err := replay(); !errors.Is(err, migrate.ErrDrift) {
						t.Fatalf("replay after an older binary's row: %v", err)
					}
					c.censusAndApply()
					if e := c.entry(); !e.FirstApplyAt().Equal(first) || e.State != migrate.StateApplied {
						t.Fatalf("re-apply moved the first claim %v → %v (state %s)", first, e.FirstApplyAt(), e.State)
					}
				})
			}
		}
	})
	t.Run("Populations", func(t *testing.T) {
		type move struct {
			apply func(*idpTrustCohort, mfa.ProviderKey)
		}
		moves := map[string]move{
			"FirstLink": {func(c *idpTrustCohort, k mfa.ProviderKey) { c.ensureOff(k) }},
			"OlderRow":  {func(c *idpTrustCohort, _ mfa.ProviderKey) { c.row("older", orgsso.KindOIDC, "t1", "o1", now) }},
			"Delete": {func(c *idpTrustCohort, _ mfa.ProviderKey) {
				if _, err := c.db.Collection(orgsso.SSOProvidersCollectionName).DeleteOne(c.t.Context(), bson.M{"_id": "p1"}); err != nil {
					c.t.Fatal(err)
				}
			}},
		}
		for name, m := range moves {
			t.Run(name+"BeforeApply", func(t *testing.T) {
				ctx := t.Context()
				c := newIdPTrustCohort(t)
				k := c.row("p1", orgsso.KindOIDC, "t1", "o1", now)
				if _, err := c.r.Census(ctx, c.ids); err != nil {
					t.Fatal(err)
				}
				before := c.records()
				m.apply(c, k)
				moved := c.records()
				if _, err := c.r.Apply(ctx, c.ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrSnapshotMoved) {
					t.Fatalf("apply over a moved population: %v", err)
				}
				if got := c.records(); !slices.Equal(got, moved) {
					t.Fatalf("a refused apply wrote: before %v, after the move %v, now %v", before, moved, got)
				}
				c.censusAndApply()
			})
			t.Run(name+"AfterClaim", func(t *testing.T) {
				ctx := t.Context()
				c := newIdPTrustCohort(t)
				k := c.row("p1", orgsso.KindOIDC, "t1", "o1", now)
				if _, err := c.r.Census(ctx, c.ids); err != nil {
					t.Fatal(err)
				}
				var moved []mfa.ProviderKey
				ran := false
				c.fleet.mu.Lock()
				c.fleet.before = func() error { m.apply(c, k); moved, ran = c.records(), true; return nil }
				c.fleet.mu.Unlock()
				_, err := c.r.Apply(ctx, c.ids, migrate.ApplyOptions{})
				var mismatch *migrate.CountMismatchError
				if !errors.As(err, &mismatch) {
					t.Fatalf("apply after the live census over a moved population: %v", err)
				}
				if !ran {
					t.Fatal("the hook never ran: the move did not land between the live census and the apply")
				}
				if got := c.records(); !slices.Equal(got, moved) {
					t.Fatalf("a mismatched apply wrote before refusing: after the move %v, now %v", moved, got)
				}
				if e := c.entry(); e.State != migrate.StateApplying {
					t.Fatalf("the entry is %s after a mismatched apply", e.State)
				}
				if _, err := c.r.Apply(ctx, c.ids, migrate.ApplyOptions{Resume: true}); err != nil && !strings.Contains(err.Error(), "mismatch") {
					t.Fatalf("resume: %v", err)
				}
			})
		}
	})
}

// TestIdPTrustApplyRaces: the apply inserts off only, so a record a link or
// a flag-on writes while it runs is never overwritten.
func TestIdPTrustApplyRaces(t *testing.T) {
	for _, race := range []string{"FirstLinkDuringApply", "FlagOnDuringApply"} {
		t.Run(race, func(t *testing.T) {
			ctx := t.Context()
			c := newIdPTrustCohort(t)
			k := c.row("p1", orgsso.KindOIDC, "t1", "o1", time.Unix(1, 0))
			if _, err := c.r.Census(ctx, c.ids); err != nil {
				t.Fatal(err)
			}
			trust := mfa.NewMongoTrustStore(c.db, mfa.NewMongoStore(c.db))
			var raced mfa.ProviderTrust
			c.fleet.mu.Lock()
			c.fleet.before = func() error {
				if race == "FirstLinkDuringApply" {
					var err error
					raced, err = trust.EnsureOff(ctx, k, time.Unix(3, 0))
					return err
				}
				return credentialtx.NewMongo(c.db).Run(ctx, func(tx context.Context) error {
					var err error
					raced, err = trust.Put(tx, mfa.ProviderTrust{Key: k, Enabled: true, CreatedAt: time.Unix(3, 0)}, 0, 0, mfa.TrustCauseFlagOn, time.Unix(3, 0))
					return err
				})
			}
			c.fleet.mu.Unlock()
			_, err := c.r.Apply(ctx, c.ids, migrate.ApplyOptions{})
			var mismatch *migrate.CountMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("apply over a raced record: %v", err)
			}
			got, err := trust.Get(ctx, k)
			if err != nil || got.Revision != raced.Revision || got.Enabled != raced.Enabled || !got.CreatedAt.Equal(raced.CreatedAt) {
				t.Fatalf("the raced record %+v became %+v (%v)", raced, got, err)
			}
		})
	}
}
