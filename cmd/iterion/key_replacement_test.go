package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

// podStores are what the pods of one deployment share.
type podStores struct {
	name     string
	users    identity.Store
	sessions iterauth.SessionStore
	keys     keyagreement.Store
	// db is the Mongo database of the mongo set, nil for memory: the
	// tools (passwordseal) read it.
	db *mongo.Database
}

func podStoreSets(t *testing.T) []podStores {
	sets := []podStores{{name: "memory", users: identity.NewMemoryStore(), sessions: iterauth.NewMemorySessionStore(), keys: keyagreement.NewMemoryStore(nil)}}
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		return sets
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_keyrepl_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	users := identity.NewMongoStore(db)
	sessions := iterauth.NewMongoSessionStore(db)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema} {
		if err := ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return append(sets, podStores{name: "mongo", users: users, sessions: sessions, keys: keyagreement.NewMongoStore(db), db: db})
}

// bootPod boots one server pod over the shared stores in runServer's order:
// the key ring from the secrets environment, the key-ring agreement (the
// pins first), the auth service with its gates, the arming, the bootstrap
// admin, and — on a pod that boots unarmed — the bootstrap admin's armed
// rerun once it arms (the ledger polled every 20ms). A refused boot returns
// its error; stop ends the pod (its record removed, its goroutines done).
func bootPod(t *testing.T, ctx context.Context, st podStores, ledger *migrate.FSLedger, cfg iterconfig.Config) (*iterauth.Service, func(context.Context), error) {
	t.Helper()
	sealer, err := secrets.NewKeyRingFromConfig(cfg.Auth.SecretsKey, cfg.Auth.SecretsKeys, cfg.Auth.SecretsKeyID)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	keyChecks, stopRecord, err := startKeyRingAgreement(ctx, st.keys, sealer, cfg.Auth.SecretsKeys == "", iterlog.Nop())
	if err != nil {
		cancel()
		return nil, nil, err
	}
	stop := func(c context.Context) {
		stopRecord(c)
		cancel()
	}
	svc, err := iterauth.NewService(iterauth.Config{
		Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
		PasswordHash: cheapPasswordHash, PasswordSealer: sealer,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetPasswordResealGate(keyChecks.agreed)
	svc.SetPasswordSealGate(keyChecks.pinned)
	armed := newArmedSignal(svc)
	if _, err := startPasswordSealingArming(ctx, ledger, armed, 20*time.Millisecond, iterlog.Nop(), keyChecks.divergent); err != nil {
		t.Fatal(err)
	}
	armedAtBootstrap := svc.PasswordSealingArmed()
	if err := bootstrapAdmin(ctx, cfg, st.users, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
		stop(ctx)
		return nil, nil, err
	}
	if !armedAtBootstrap {
		go reconcileOnceArmed(ctx, armed.Armed(), func(ctx context.Context) error {
			return resealBootstrapAdmin(ctx, cfg, st.users, svc, revokerOf(svc), false, iterlog.Nop())
		}, iterlog.Nop())
	}
	return svc, stop, nil
}

// A lost key is replaced through the ring under a new id, never as a new
// bare ITERION_SECRETS_KEY: the bare key is the entry "default", pinned to
// the key it first booted with, so a fleet restarted on a new bare key is
// refused — with the ring form a replacement takes in the error — and the
// same fleet on ITERION_SECRETS_KEYS="new=<key>" with
// ITERION_SECRETS_KEY_ID=new boots, arms, writes the declared bootstrap
// admin password again sealed under new, and the admin signs in.
func TestReplacingALostKeyTakesANewID(t *testing.T) {
	key := func() string {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(k)
	}
	k1, k3 := key(), key()
	const email, declared = "admin@example.org", "admin-password-1"
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ledger := migrate.NewFSLedger(t.TempDir())
			recordApplied(t, ledger)
			env := func(bare, ring, current string) iterconfig.Config {
				cfg := bootstrapConfig(email, declared)
				cfg.Auth.SecretsKey, cfg.Auth.SecretsKeys, cfg.Auth.SecretsKeyID = bare, ring, current
				return cfg
			}
			var stops []func(context.Context)
			for range 2 {
				svc, stop, err := bootPod(t, ctx, st, ledger, env(k1, "", ""))
				if err != nil {
					t.Fatalf("a pod on the bare K1: %v", err)
				}
				if !svc.PasswordSealingArmed() {
					t.Fatal("a pod on the bare K1 did not arm")
				}
				stops = append(stops, stop)
			}
			for _, stop := range stops {
				stop(ctx)
			}
			for range 2 {
				_, _, err := bootPod(t, ctx, st, ledger, env(k3, "", ""))
				msg := ""
				if err != nil {
					msg = err.Error()
				}
				recoverAt, ringAt := strings.Index(msg, "recover it from there before anything else"), strings.Index(msg, `ITERION_SECRETS_KEYS="<new id>=<key>"`)
				if strings.Contains(msg, "printenv") || !strings.Contains(msg, "(umask 077; kubectl -n <namespace> exec <pod> -- iterion migrate password-hashes --export-key default > candidate-key.txt)") || !strings.Contains(msg, "pool runner pods hold no key ring") {
					t.Fatalf("the refusal's recovery advice %q, want the export to a private file, never printenv", msg)
				}
				if !errors.Is(err, keyagreement.ErrPinMismatch) || recoverAt < 0 || ringAt < recoverAt || !strings.Contains(msg, "ITERION_SECRETS_KEY_ID=<new id>") {
					t.Fatalf("a pod on a new bare key: %v, want the boot refused, saying to recover the pinned key from a running pod first, then the ring form of a replacement", err)
				}
			}
			var pods []*iterauth.Service
			for range 2 {
				svc, stop, err := bootPod(t, ctx, st, ledger, env("", "new="+k3, "new"))
				if err != nil {
					t.Fatalf("a pod on ITERION_SECRETS_KEYS=new=K3: %v", err)
				}
				defer stop(ctx)
				if !svc.PasswordSealingArmed() {
					t.Fatal("a pod on the new id did not arm")
				}
				pods = append(pods, svc)
			}
			admin, err := st.users.GetUserByEmail(ctx, email)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(admin.PasswordHash, "$iterion-sealed$v=1$new$") {
				t.Fatalf("the bootstrap admin's hash is %.24q…, want it sealed under new", admin.PasswordHash)
			}
			if _, err := pods[1].Login(ctx, email, declared, "ua", "ip"); err != nil {
				t.Fatalf("the bootstrap admin's sign-in after the replacement: %v", err)
			}
		})
	}
}
