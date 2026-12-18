package migrate

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

// A role snapshot has no mutable "latest" pointer. Only a winning
// first claim publishes its ID, via Entry.ClaimSnapshot (ADR-191 §2).
const roleSnapshotsCollection = "mfa_role_snapshots"

type roleSnapshot struct {
	ID    string   `bson:"_id" json:"id"`
	Users []string `bson:"users" json:"users"`
}

// SaveRoles takes an immutable snapshot before a claim. A refused write
// never returns a name even if the primary has already stored the row.
func SaveRoles(ctx context.Context, dst Target, users []string) (string, error) {
	id, err := newToken()
	if err != nil {
		return "", err
	}
	snapshot := roleSnapshot{ID: id, Users: users}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	switch dst.Backend {
	case BackendMongo:
		bound := dst.LedgerWriteTimeout
		if bound == 0 {
			bound = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, bound)
		defer cancel()
		coll := dst.Mongo.Collection(roleSnapshotsCollection, options.Collection().SetWriteConcern(writeconcern.Majority()))
		if _, err := coll.InsertOne(ctx, snapshot); err != nil {
			return "", fmt.Errorf("migrate: save role snapshot under majority write concern: %w", err)
		}
	case BackendFS:
		name := filepath.Join(dst.StoreRoot, "mfa-role-snapshot-"+id+".json")
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", fmt.Errorf("migrate: create role snapshot: %w", err)
		}
		if err := errors.Join(json.NewEncoder(f).Encode(snapshot), f.Sync(), f.Close()); err != nil {
			return "", fmt.Errorf("migrate: save role snapshot: %w", err)
		}
		dir, err := os.Open(dst.StoreRoot)
		if err != nil {
			return "", fmt.Errorf("migrate: open snapshot directory: %w", err)
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return "", fmt.Errorf("migrate: sync snapshot directory: %w", err)
		}
	default:
		return "", fmt.Errorf("migrate: unsupported snapshot backend %q", dst.Backend)
	}
	return id, nil
}

// LoadRoles reads the named, immutable role snapshot on the primary.
// Its write had to reach a majority before the ledger could name it.
func LoadRoles(ctx context.Context, db *mongo.Database, snapshotID string) (map[string]bool, error) {
	if db == nil || snapshotID == "" {
		return nil, errors.New("migrate: role snapshot needs a database and an id")
	}
	coll := db.Collection(roleSnapshotsCollection, options.Collection().
		SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Local()))
	var snapshot roleSnapshot
	if err := coll.FindOne(ctx, bson.M{"_id": snapshotID}).Decode(&snapshot); err != nil {
		return nil, fmt.Errorf("migrate: read recorded role snapshot: %w", err)
	}
	return snapshot.holders(snapshotID)
}

// LoadFileRoles is the FS twin of LoadRoles.
func LoadFileRoles(src Source, snapshotID string) (map[string]bool, error) {
	if _, err := hex.DecodeString(snapshotID); err != nil || len(snapshotID) != 32 || src.FS == nil {
		return nil, errors.New("migrate: invalid file role snapshot reference")
	}
	f, err := src.FS.Open("mfa-role-snapshot-" + snapshotID + ".json")
	if err != nil {
		return nil, fmt.Errorf("migrate: open role snapshot: %w", err)
	}
	defer func() { _ = f.Close() }()
	var snapshot roleSnapshot
	if err := json.NewDecoder(f).Decode(&snapshot); err != nil {
		return nil, fmt.Errorf("migrate: read recorded role snapshot: %w", err)
	}
	return snapshot.holders(snapshotID)
}

func (snapshot roleSnapshot) holders(want string) (map[string]bool, error) {
	if snapshot.ID != want {
		return nil, errors.New("migrate: recorded role snapshot id mismatch")
	}
	out := make(map[string]bool, len(snapshot.Users))
	for _, id := range snapshot.Users {
		out[id] = true
	}
	return out, nil
}
