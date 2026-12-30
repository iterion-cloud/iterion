package mongo

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

func TestEnforcementActivation(t *testing.T) {
	migratetest.ActivationContract(t, newMigrationBackend(t))
}

type enforcementFleet struct{}

func (enforcementFleet) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	return []queue.FleetMember{{Role: queue.FleetRoleServer, Instance: "server", Capabilities: epoch.CapabilityNames()}}, nil
}

func (f enforcementFleet) WatchFleet(ctx context.Context, d time.Duration, check func([]queue.FleetMember) error) error {
	if d != 2*migrate.ClockSkew {
		return errors.New("wrong skew watch")
	}
	members, err := f.FleetMembers(ctx)
	if err != nil {
		return err
	}
	return check(members)
}

func TestW187EnforcementAfterRecords(t *testing.T) {
	ctx := t.Context()
	r := recordsFixture(t, newMigrationBackend(t).New(t).Handles.Target().Mongo)
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	enforcement, ok := reg.Lookup(epoch.EnforcementStepID)
	if !ok {
		t.Fatal("missing enforcement step")
	}
	stepUp, ok := reg.Lookup(epoch.StepUpStepID)
	if !ok {
		t.Fatal("missing step-up")
	}
	idpTrust, ok := reg.Lookup(epoch.IdPTrustStepID)
	if !ok {
		t.Fatal("missing provider trust")
	}
	r.Registry, err = migrate.NewRegistry(r.Registry.Steps()[0], enforcement, stepUp, idpTrust)
	if err != nil {
		t.Fatal(err)
	}
	r.Handles.WithFleet(enforcementFleet{})
	r.Capabilities = epoch.Capabilities()
	ids := []string{epoch.EnforcementStepID}
	if _, err := r.Census(ctx, ids); err == nil {
		t.Fatal("enforcement before records")
	}
	apply := func(id string) {
		t.Helper()
		steps := []string{id}
		if _, err := r.Census(ctx, steps); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Verify(ctx, steps); err != nil {
			t.Fatal(err)
		}
	}
	apply(epoch.RecordsStepID)
	if _, ok, err := r.Ledger.Entry(ctx, epoch.EnforcementStepID); err != nil || ok {
		t.Fatal("records touched enforcement")
	}
	before, _, err := r.Ledger.Entry(ctx, epoch.RecordsStepID)
	if err != nil || before.Activation != nil || before.ClaimSnapshot == "" {
		t.Fatal("invalid records claim")
	}
	if _, err := r.Census(ctx, []string{epoch.StepUpStepID}); err == nil {
		t.Fatal("step-up before enforcement")
	}
	apply(epoch.EnforcementStepID)
	after, _, err := r.Ledger.Entry(ctx, epoch.RecordsStepID)
	if err != nil || after.Revision != before.Revision || after.ClaimSnapshot != before.ClaimSnapshot {
		t.Fatal("records changed")
	}
	e, _, err := r.Ledger.Entry(ctx, epoch.EnforcementStepID)
	if err != nil || e.State != migrate.StateApplied || e.Apply.Changed != 0 || e.ClaimSnapshot != "" || e.Activation == nil || e.Activation.At.Before(e.FirstApplyAt()) || e.FirstApplyAt().Before(before.FirstApplyAt()) {
		t.Fatal("missing activation or unexpected data migration")
	}
	if _, err := r.Census(ctx, []string{epoch.IdPTrustStepID}); err == nil {
		t.Fatal("provider trust before step-up")
	}
	t.Run("W103/StepUp", func(t *testing.T) {
		apply(epoch.StepUpStepID)
		got, ok, err := r.Ledger.Entry(ctx, epoch.StepUpStepID)
		if err != nil || !ok || got.State != migrate.StateApplied || got.Apply == nil || got.Apply.Changed != 0 || got.ClaimSnapshot != "" || got.Activation != nil || got.FirstApplyAt().Before(e.FirstApplyAt()) || !slices.Equal(got.Apply.Capabilities, []string{epoch.StepUpCapability}) {
			t.Fatal("invalid data-free step-up")
		}
		same, _, err := r.Ledger.Entry(ctx, epoch.EnforcementStepID)
		if err != nil || same.Revision != e.Revision || !same.Activation.At.Equal(e.Activation.At) {
			t.Fatal("step-up moved enforcement")
		}
	})
	t.Run("W208/IdPTrust", func(t *testing.T) {
		db := r.Handles.Target().Mongo
		provider := func(id string) {
			t.Helper()
			if _, err := db.Collection(orgsso.SSOProvidersCollectionName).InsertOne(ctx, bson.M{"_id": id, "tenant_id": "team", "kind": orgsso.KindOIDC}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Collection("teams").InsertOne(ctx, bson.M{"_id": "team", "org_id": "org"}); err != nil {
			t.Fatal(err)
		}
		provider("first")
		prior, _, err := r.Ledger.Entry(ctx, epoch.StepUpStepID)
		if err != nil {
			t.Fatal(err)
		}
		apply(epoch.IdPTrustStepID)
		got, ok, err := r.Ledger.Entry(ctx, epoch.IdPTrustStepID)
		// The deployment's three connectors and the organization's provider.
		if err != nil || !ok || got.State != migrate.StateApplied || got.Apply == nil || got.Apply.Changed != 4 || got.Activation != nil || got.FirstApplyAt().Before(prior.FirstApplyAt()) || !slices.Equal(got.Apply.Capabilities, []string{epoch.IdPTrustCapability}) {
			t.Fatalf("the registered step left %+v, %v", got, err)
		}
		if same, _, err := r.Ledger.Entry(ctx, epoch.StepUpStepID); err != nil || same.Revision != prior.Revision {
			t.Fatal("provider trust moved step-up")
		}
		// A provider an older binary creates past the claim is found again.
		provider("older")
		if _, err := r.Verify(ctx, []string{epoch.IdPTrustStepID}); !errors.Is(err, migrate.ErrNotDone) {
			t.Fatalf("verify over an older binary's provider: %v", err)
		}
		if _, err := r.Apply(ctx, []string{epoch.IdPTrustStepID}, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrDrift) {
			t.Fatalf("replay over an older binary's provider: %v", err)
		}
		apply(epoch.IdPTrustStepID)
		if again, _, err := r.Ledger.Entry(ctx, epoch.IdPTrustStepID); err != nil || !again.FirstApplyAt().Equal(got.FirstApplyAt()) {
			t.Fatal("the repair moved the first claim")
		}
	})
}
