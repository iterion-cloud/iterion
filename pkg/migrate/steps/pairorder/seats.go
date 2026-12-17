package pairorder

import (
	"reflect"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// seat is one persisted *llmroute.Policy: the document type that holds it,
// where the cloud store keeps those documents, and how a write to one is
// fenced.
type seat struct {
	// name labels the seat in a report: its collection, and the document
	// when the collection holds other families.
	name string
	// holder is the Go type of the document; field is its field holding
	// the policy, directly or in the type it nests.
	holder reflect.Type
	field  string
	// collection holds the documents; scope narrows it to the seat's
	// (nil: every document of it), on the read and on the write.
	collection string
	scope      bson.D
	// read and write open the collection on the census's read-only handle
	// and on the apply's database, each by its constant at its own call
	// site, so the collections the step reaches are read off the code
	// (internal/docsguard).
	read  func(*migrate.ReadDB) *migrate.ReadCollection
	write func(*mongo.Database) *mongo.Collection
	// single marks a seat of one document: a report names it by the seat.
	single bool
	// path is the bson path of the policy in the document; tenant the
	// path of its tenant id ("" when it has none).
	path   string
	tenant string
	// fence is the document's field whose value, as read, a write must
	// still find: the token the document's own writers commit against
	// ("" when they commit against none, the pair order then being the
	// whole fence).
	fence string
	// bumpVersion increments the document's version with the write, as
	// its own writers do; stampUpdatedAt and stampUpdatedBy set
	// updated_at and updated_by, where the document has them.
	bumpVersion, stampUpdatedAt, stampUpdatedBy bool
	// sealed names a bool field whose true value seals the document
	// against every writer but the one that set it: such a document is
	// reported and never written, and Verify counts it while a rule
	// rewrites its pair order. sealedBy names the field recording who
	// set it, for the report.
	sealed, sealedBy string
	// expected names the field of a parked provisioning approval that
	// records the integration and webhook config versions it reviewed.
	expected string
}

// platformSettingsCollection is the platform family collection
// (platformcfg's colPlatformSettings, unexported there).
const platformSettingsCollection = "platform_settings"

// webhookConfigsCollection is the webhook config collection (webhooks'
// colConfigs, unexported there).
const webhookConfigsCollection = "webhook_configs"

// launchIntentsCollection is the schedules' launch-intent collection
// (cloudsched's intentCollection, unexported there).
const launchIntentsCollection = "schedule_launch_intents"

// seats are the persisted homes of a routing policy, in the order the step
// reads and writes them: the platform level, the org and team levels, then
// the bindings. The seat guard (pkg/migrate/epoch) holds this list to every
// bson-tagged field of the tree that holds a policy, directly or through a
// type that does: the seven homes of the plan, and the launch intents,
// whose snapshot of a schedule (cloudsched.LaunchIntent) is what the ticker
// launches a slot from. Only a pending intent is a seat: a done one is
// never launched again.
var seats = []seat{
	{
		name:   platformSettingsCollection + "/" + platformcfg.FamilyPlatformCredentials,
		holder: reflect.TypeFor[platformcfg.PlatformCredentials](), field: "Routing",
		collection: platformSettingsCollection,
		read:       func(db *migrate.ReadDB) *migrate.ReadCollection { return db.Collection(platformSettingsCollection) },
		write:      func(db *mongo.Database) *mongo.Collection { return db.Collection(platformSettingsCollection) },
		scope:      bson.D{{Key: "_id", Value: platformcfg.FamilyPlatformCredentials}}, single: true,
		path:           "routing",
		stampUpdatedAt: true, stampUpdatedBy: true,
	},
	{
		name:   platformcfg.ColRoutingPolicies,
		holder: reflect.TypeFor[platformcfg.RoutingPolicyRecord](), field: "Policy",
		collection: platformcfg.ColRoutingPolicies,
		read:       func(db *migrate.ReadDB) *migrate.ReadCollection { return db.Collection(platformcfg.ColRoutingPolicies) },
		write:      func(db *mongo.Database) *mongo.Collection { return db.Collection(platformcfg.ColRoutingPolicies) },
		path:       "policy",
		fence:      "updated_at", stampUpdatedAt: true, stampUpdatedBy: true,
	},
	{
		name:   trigger.SubscriptionsCollectionName,
		holder: reflect.TypeFor[trigger.Subscription](), field: "Routing",
		collection: trigger.SubscriptionsCollectionName,
		read: func(db *migrate.ReadDB) *migrate.ReadCollection {
			return db.Collection(trigger.SubscriptionsCollectionName)
		},
		write: func(db *mongo.Database) *mongo.Collection { return db.Collection(trigger.SubscriptionsCollectionName) },
		path:  "routing", tenant: "tenant_id",
		fence: "version", bumpVersion: true, stampUpdatedAt: true,
	},
	{
		name:   forge.ProvisionApprovalsCollectionName,
		holder: reflect.TypeFor[forge.ProvisionApproval](), field: "Routing",
		collection: forge.ProvisionApprovalsCollectionName,
		read: func(db *migrate.ReadDB) *migrate.ReadCollection {
			return db.Collection(forge.ProvisionApprovalsCollectionName)
		},
		write: func(db *mongo.Database) *mongo.Collection {
			return db.Collection(forge.ProvisionApprovalsCollectionName)
		},
		path: "routing", tenant: "tenant_id",
		expected: "expected",
	},
	{
		name:   forge.RepoIntegrationsCollectionName,
		holder: reflect.TypeFor[forge.RepoIntegration](), field: "Routing",
		collection: forge.RepoIntegrationsCollectionName,
		read: func(db *migrate.ReadDB) *migrate.ReadCollection {
			return db.Collection(forge.RepoIntegrationsCollectionName)
		},
		write: func(db *mongo.Database) *mongo.Collection { return db.Collection(forge.RepoIntegrationsCollectionName) },
		path:  "routing", tenant: "tenant_id",
		fence: "version", bumpVersion: true, stampUpdatedAt: true,
	},
	{
		name:   cloudsched.Collection,
		holder: reflect.TypeFor[cloudsched.ScheduledBot](), field: "Routing",
		collection: cloudsched.Collection,
		read:       func(db *migrate.ReadDB) *migrate.ReadCollection { return db.Collection(cloudsched.Collection) },
		write:      func(db *mongo.Database) *mongo.Collection { return db.Collection(cloudsched.Collection) },
		path:       "routing", tenant: "tenant_id",
		// The schedules' writers commit against no token: an edit
		// replaces the document by _id, and the ticker's claim, which
		// stamps updated_at on every fire, fences on next_fire_at.
		stampUpdatedAt: true,
	},
	{
		name:   launchIntentsCollection,
		holder: reflect.TypeFor[cloudsched.LaunchIntent](), field: "Schedule",
		collection: launchIntentsCollection,
		read:       func(db *migrate.ReadDB) *migrate.ReadCollection { return db.Collection(launchIntentsCollection) },
		write:      func(db *mongo.Database) *mongo.Collection { return db.Collection(launchIntentsCollection) },
		scope:      bson.D{{Key: "done", Value: false}},
		path:       "schedule.routing", tenant: "schedule.tenant_id",
	},
	{
		name:   webhookConfigsCollection,
		holder: reflect.TypeFor[webhooks.Config](), field: "Routing",
		collection: webhookConfigsCollection,
		read:       func(db *migrate.ReadDB) *migrate.ReadCollection { return db.Collection(webhookConfigsCollection) },
		write:      func(db *mongo.Database) *mongo.Collection { return db.Collection(webhookConfigsCollection) },
		path:       "routing", tenant: "tenant_id",
		fence: "version", bumpVersion: true, stampUpdatedAt: true,
		sealed: "provision_frozen", sealedBy: "provision_integration_id",
	},
}

// Seat names one seat of the step for the seat guard: the document type
// holding the policy, by package path and type name, and its field.
type Seat struct {
	PkgPath, Type, Field string
	// Collection and Path are where the cloud store keeps it.
	Collection, Path string
}

// Seats are the step's seats, in its order.
func Seats() []Seat {
	out := make([]Seat, len(seats))
	for i, s := range seats {
		out[i] = Seat{PkgPath: s.holder.PkgPath(), Type: s.holder.Name(), Field: s.field, Collection: s.collection, Path: s.path}
	}
	return out
}
