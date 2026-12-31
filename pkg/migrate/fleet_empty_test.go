package migrate_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// mongoShapedBackend gives the runner Mongo handles over a client that never
// reaches a server, and a filesystem ledger: the empty-registry rule takes
// its Mongo branch, and the fixture step reads nothing. The live Mongo run
// of the same contract is pkg/store/mongo's.
type mongoShapedBackend struct{}

func (mongoShapedBackend) New(t *testing.T) migratetest.Env {
	t.Helper()
	cli, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })
	h, err := migrate.ForMongo(cli.Database("unreached"))
	if err != nil {
		t.Fatal(err)
	}
	return migratetest.Env{Ledger: migrate.NewFSLedger(t.TempDir()), Handles: h}
}

func (mongoShapedBackend) Reopen(context.Context, string) (migratetest.Env, func(), error) {
	return migratetest.Env{}, nil, errors.New("a Mongo-shaped store is not reopened from another process")
}

func TestMongoShapedFleetEmptyContract(t *testing.T) {
	migratetest.FleetEmptyContract(t, mongoShapedBackend{})
}

func TestFSFleetEmptyContract(t *testing.T) {
	migratetest.FleetEmptyContract(t, migratetest.FSBackend{})
}

// The registry refuses a step that asks for an empty registry and for a
// live fleet carrying its capabilities: each refuses what the other needs.
func TestRegistryRefusesAnEmptyFleetStepThatIsAlsoFleetGuarded(t *testing.T) {
	step := &requirementsStep{req: migrate.Requirements{FleetEmpty: true, FleetGuard: true, Capabilities: []string{recordsCapability}}}
	if _, err := migrate.NewRegistry(step); err == nil || !strings.Contains(err.Error(), "FleetEmpty") {
		t.Fatalf("registry over FleetEmpty with FleetGuard: %v, want it refused", err)
	}
	for _, req := range []migrate.Requirements{{FleetEmpty: true}, {FleetGuard: true, Capabilities: []string{recordsCapability}}} {
		if _, err := migrate.NewRegistry(&requirementsStep{req: req}); err != nil {
			t.Fatalf("registry over %+v alone: %v", req, err)
		}
	}
}

// The MFA steps' rule is unchanged beside it: a FleetGuard step still
// refuses an empty registry, at its census and at its claim.
func TestAFleetGuardedStepStillRefusesAnEmptyRegistry(t *testing.T) {
	r, s, f := fleetRun(t)
	ctx := t.Context()
	f.members = []queue.FleetMember{}
	if _, err := r.Census(ctx, []string{s.ID()}); err == nil || !strings.Contains(err.Error(), "no live server") {
		t.Fatalf("FleetGuard census over an empty registry: %v, want the no-live-server refusal", err)
	}
}

// requirementsStep is a step whose requirements a test sets.
type requirementsStep struct {
	fixedCensus
	req migrate.Requirements
}

func (s *requirementsStep) Requirements() migrate.Requirements { return s.req }
