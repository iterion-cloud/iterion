package mfa

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func mfaRing(t *testing.T, current string) KeyRing {
	t.Helper()
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": bytes.Repeat([]byte{1}, 32), "k2": bytes.Repeat([]byte{2}, 32)}, current)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

type ceremony struct {
	runner         credentialtx.Runner
	service, other *Service
	now            time.Time
	b              Binding
	seed           []byte
	codes          []string
}

func (c *ceremony) instance(t *testing.T, store Store, ring KeyRing, armed bool) *Service {
	t.Helper()
	service, err := NewService(store, ring, Options{Now: func() time.Time { return c.now }, RecordsArmed: func() bool { return armed }})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func (c *ceremony) account(t *testing.T) Account {
	t.Helper()
	creds, err := c.service.Credentials(t.Context(), c.b.UserID)
	if err != nil {
		t.Fatal(err)
	}
	return Account{Credentials: append(creds, Credential{ID: "pw", Method: KindPassword, Level: AAL1, Version: 1, Anchors: Anchors{}})}
}

func (c *ceremony) verdict(t *testing.T, b Binding, fresh ...Proof) Verdict {
	t.Helper()
	req := Request{AccountID: b.UserID, Root: b.Root, Generation: b.Generation, Scope: b.Scope, Category: b.Category, Use: b.Use, Act: b.Act, Now: c.now, RecordsArmed: true, Account: c.account(t), Verified: fresh}
	if b.Use == Open {
		req.Verified = append([]Proof{b.Primary}, fresh...)
	} else {
		req.Carried = Assurance{Version: 1, Proofs: []Proof{b.Primary}}
	}
	result := Evaluate(req)
	if result.Outcome != Full {
		t.Fatalf("%s verdict = %s", b.Use, result.Outcome)
	}
	return result.Verdict
}

func testDigits(seed []byte, alg string, at time.Time) string {
	return fmt.Sprintf("%06d", hotp(seed, alg, at.Unix()/stepSeconds)%1_000_000)
}

func (c *ceremony) prepareEnroll(t *testing.T, alg string) (*PreparedEnrollment, Verdict) {
	t.Helper()
	b := c.b
	b.Use, b.Category = Enroll, AccountSecurity
	v := c.verdict(t, b)
	var e Enrollment
	err := c.runner.Run(t.Context(), func(ctx context.Context) error {
		var err error
		e, err = c.service.BeginEnroll(ctx, b, TransportClassical, v)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(e.URI)
	if err != nil || u.Scheme != "otpauth" || u.Host != "totp" || u.Query().Get("algorithm") != SHA512 {
		t.Fatal("missing provisioning data")
	}
	c.seed, err = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil || len(c.seed) != 64 {
		t.Fatal("bad seed length")
	}
	flow, err := c.other.store.getFlow(t.Context(), ticketDigest(e.Ticket), true, false, c.now)
	if err != nil || flow.Pending == nil || flow.Pending.ID != e.ID {
		t.Fatal("missing pending enrollment")
	}
	encoded, err := bson.Marshal(flow)
	if err != nil || bytes.Contains(encoded, c.seed) || bytes.Contains(encoded, []byte(e.Ticket)) || bytes.Contains(encoded, []byte(e.URI)) {
		t.Fatal("pending row disclosed enrolment material")
	}
	// A randomly drawn seed can have an ambiguous first confirmation.
	for range 4 {
		p, err := c.other.PrepareEnroll(t.Context(), e.Ticket, testDigits(c.seed, alg, c.now), Anchors{}, TransportPQ, true)
		if errors.Is(err, ErrAmbiguousCode) {
			c.now = c.now.Add(90 * time.Second)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if p.Downgraded() != (alg == SHA1) || p.Proof().Transport != TransportClassical || p.ID() != e.ID {
			t.Fatal("negotiated factor metadata")
		}
		return p, v
	}
	t.Fatal("no unambiguous time step")
	return nil, Verdict{}
}

func (c *ceremony) enroll(t *testing.T, alg string) {
	t.Helper()
	p, v := c.prepareEnroll(t, alg)
	if err := c.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) }); err != nil {
		t.Fatal(err)
	}
	c.codes = p.Codes()
	if len(c.codes) != 10 {
		t.Fatal("incomplete first batch")
	}
	c.now = c.now.Add(time.Minute)
}

func (c *ceremony) issue(t *testing.T, b Binding) Prompt {
	t.Helper()
	factors, err := c.service.Credentials(t.Context(), b.UserID)
	if err != nil {
		t.Fatal(err)
	}
	var prompt Prompt
	err = c.runner.Run(t.Context(), func(ctx context.Context) error {
		var err error
		prompt, err = c.service.Challenge(ctx, b, factors, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return prompt
}
func (c *ceremony) verify(t *testing.T, b Binding, k Kind, code string) (*PreparedVerification, Verdict) {
	t.Helper()
	prompt := c.issue(t, b)
	p, err := c.other.PrepareVerify(t.Context(), prompt.Ticket, k, "", code)
	if err != nil {
		t.Fatal(err)
	}
	return p, c.verdict(t, b, p.Proof())
}

func (c *ceremony) commit(t *testing.T, p *PreparedVerification, v Verdict) error {
	t.Helper()
	return c.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) })
}

func runFactorStore(t *testing.T, store, other Store, runner credentialtx.Runner) {
	fixture := func(t *testing.T) *ceremony {
		t.Helper()
		// Keep the database TTL monitor behind our independently controlled clock.
		c := &ceremony{runner: runner, now: time.Now().UTC().Truncate(time.Minute).Add(time.Hour)}
		c.service = c.instance(t, store, mfaRing(t, "k1"), true)
		c.other = c.instance(t, other, mfaRing(t, "k1"), true)
		c.b = Binding{UserID: rand.Text(), Generation: 7, Root: rand.Text(), Use: Open, Scope: AccountScope(),
			Primary: Proof{FactorID: "pw", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: c.now, Anchors: Anchors{}, Opening: true, Challenge: 1}}
		return c
	}
	t.Run("sealed enrollment survives restart and rollback", func(t *testing.T) {
		c := fixture(t)
		p, v := c.prepareEnroll(t, SHA1)
		if err := p.Commit(t.Context(), p.Binding(), v); !errors.Is(err, ErrTransactionRequired) {
			t.Fatal("committed outside transaction")
		}
		if err := runner.Run(t.Context(), func(ctx context.Context) error {
			if err := p.Commit(ctx, p.Binding(), v); err != nil {
				return err
			}
			return context.Canceled
		}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if c.account(t).Enrolled() {
			t.Fatal("rolled back enrollment visible")
		}
		commit := func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) }
		if err := runner.Run(t.Context(), commit); err != nil {
			t.Fatal(err)
		}
		if err := runner.Run(t.Context(), commit); err == nil {
			t.Fatal("replayed enrollment")
		}
		factors, err := store.Factors(t.Context(), c.b.UserID)
		if err != nil || len(factors) != 1 || !factors[0].valid() || factors[0].Algorithm != SHA1 {
			t.Fatal("confirmed factor missing")
		}
		factors[0].Sealed[0] ^= 1
		if factors[0].valid() {
			t.Fatal("accepted mismatched annotation")
		}
		batch, err := other.Recovery(t.Context(), c.b.UserID)
		if err != nil || !batch.valid() || len(batch.Digests) != 10 || batch.Transport != TransportPQ {
			t.Fatal("wrong recovery metadata")
		}
		seen := map[string]bool{}
		encoded, err := bson.Marshal(batch)
		if err != nil {
			t.Fatal(err)
		}
		for _, code := range p.Codes() {
			if len(code) != 16 || seen[code] || bytes.Contains(encoded, []byte(code)) {
				t.Fatal("batch contains duplicate, wrong sized or clear code")
			}
			seen[code] = true
		}
		batch.Digests[0][0] ^= 1
		for _, cred := range c.account(t).Credentials {
			if cred.Unusable {
				t.Fatal("caller mutated stored record")
			}
		}
		inventory, err := c.service.Inventory(t.Context())
		if err != nil || inventory[InventoryItem{KindTOTP, SHA1, SymmetricLegacy}] < 1 || inventory[InventoryItem{KindRecovery, HMACSHA384, Symmetric}] < 1 {
			t.Fatal("inventory omitted enrolled methods")
		}
	})
	t.Run("generation scope proof use and account all bind", func(t *testing.T) {
		c := fixture(t)
		c.enroll(t, SHA512)
		p, v := c.verify(t, c.b, KindRecovery, c.codes[0])
		for _, change := range []func(*Binding){
			func(b *Binding) { b.UserID += "x" }, func(b *Binding) { b.Root += "x" }, func(b *Binding) { b.Generation++ },
			func(b *Binding) { b.Scope = PlatformScope() }, func(b *Binding) { b.Use = StepUp }, func(b *Binding) { b.Primary.FactorVersion++ },
			func(b *Binding) { b.Primary.Anchors = Anchors{Mail} },
		} {
			b := p.Binding()
			change(&b)
			if err := runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, b, v) }); !errors.Is(err, ErrExpiredChallenge) {
				t.Fatal("binding mismatch accepted")
			}
		}
		if err := c.commit(t, p, Verdict{}); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatal("zero verdict accepted")
		}
		stale := c.b
		stale.Generation++
		if err := c.commit(t, p, c.verdict(t, stale, p.Proof())); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatal("stale generation accepted")
		}
		if err := c.commit(t, p, v); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("expiry attempts and generation invalidation", func(t *testing.T) {
		c := fixture(t)
		c.enroll(t, SHA512)
		prompt := c.issue(t, c.b)
		for range 5 {
			if _, err := c.other.PrepareVerify(t.Context(), prompt.Ticket, KindTOTP, "", "bad"); !errors.Is(err, ErrBadCode) {
				t.Fatal("invalid code did not cost one attempt")
			}
		}
		if _, err := c.service.PrepareVerify(t.Context(), prompt.Ticket, KindRecovery, "", c.codes[0]); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatal("attempt exhaustion did not survive replica change")
		}
		p, v := c.verify(t, c.b, KindRecovery, c.codes[0])
		c.now = c.now.Add(5 * time.Minute)
		if err := c.commit(t, p, v); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatal("expiry boundary ignored")
		}
		stale := c.issue(t, c.b)
		c.b.Generation++
		current := c.issue(t, c.b)
		if err := runner.Run(t.Context(), func(ctx context.Context) error { return store.Invalidate(ctx, c.b.UserID, c.b.Generation) }); err != nil {
			t.Fatal(err)
		}
		if _, err := c.service.BindingFor(t.Context(), stale.Ticket, false); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatal("old generation survived")
		}
		if _, err := c.service.BindingFor(t.Context(), current.Ticket, false); err != nil {
			t.Fatal("current generation removed")
		}
	})
	t.Run("W114 account security consumes terminal code", func(t *testing.T) {
		c := fixture(t)
		c.enroll(t, SHA512)
		b := c.b
		b.Use, b.Category = StepUp, AccountSecurity
		for i, code := range c.codes {
			p, v := c.verify(t, b, KindRecovery, code)
			if p.LastCode() != (i == 9) {
				t.Fatal("incorrect terminal-code classification")
			}
			if err := c.commit(t, p, v); err != nil {
				t.Fatal(err)
			}
			batch, err := store.Recovery(t.Context(), b.UserID)
			if err != nil || len(batch.Digests) != 9-i {
				t.Fatal("wrong number of remaining verifiers")
			}
		}
		if slices.Contains(c.issue(t, c.b).Methods, KindRecovery) {
			t.Fatal("exhausted batch remained eligible")
		}
	})
	t.Run("W271 dormant replica cannot regenerate", func(t *testing.T) {
		c := fixture(t)
		c.enroll(t, SHA512)
		dormant := c.instance(t, other, mfaRing(t, "k1"), false)
		b := c.b
		b.Use, b.Category, b.Act = StepUp, AccountSecurity, IssueRecoveryCodes
		if _, err := dormant.PrepareRecovery(b, Anchors{}, TransportPQ); !errors.Is(err, ErrRecordsDormant) {
			t.Fatal("dormant writer issued codes")
		}
	})
	t.Run("W302 reseal retains old pepper until regeneration", func(t *testing.T) {
		c := fixture(t)
		c.enroll(t, SHA512)
		factors, err := store.Factors(t.Context(), c.b.UserID)
		if err != nil || len(factors) != 1 {
			t.Fatal("missing seed")
		}
		assertHint := func(service *Service, want bool) {
			t.Helper()
			rows, renew, err := service.FactorDisplay(t.Context(), c.b.UserID)
			if err != nil || len(rows) != 2 || rows[1].Method != KindRecovery ||
				(renew != "") != want || (want && renew != rows[1].ID) {
				t.Fatalf("wrong recovery regeneration hint, want %t", want)
			}
		}
		assertHint(c.service, false)
		newRing := mfaRing(t, "k2")
		c.other = c.instance(t, other, newRing, true)
		assertHint(c.other, true)
		if err := c.other.Reseal(t.Context(), factors[0]); err != nil {
			t.Fatal(err)
		}
		if err := c.other.Reseal(t.Context(), factors[0]); !errors.Is(err, ErrFactorChanged) {
			t.Fatal("stale reseal succeeded")
		}
		single, err := secrets.NewKeyRingSealer(map[string][]byte{"k2": bytes.Repeat([]byte{2}, 32)}, "k2")
		if err != nil {
			t.Fatal(err)
		}
		missing := c.instance(t, other, single, true)
		assertHint(missing, false)
		creds, err := missing.Credentials(t.Context(), c.b.UserID)
		if err != nil || len(creds) != 2 || creds[0].Unusable || !creds[1].Unusable {
			t.Fatal("missing pepper treated as available")
		}
		p, v := c.verify(t, c.b, KindTOTP, testDigits(c.seed, SHA512, c.now))
		if err := c.commit(t, p, v); err != nil {
			t.Fatal(err)
		}
		bc := c.b
		bc.Use, bc.Category, bc.Act = StepUp, AccountSecurity, IssueRecoveryCodes
		issue, err := c.other.PrepareRecovery(bc, Anchors{}, TransportPQ)
		if err != nil {
			t.Fatal(err)
		}
		auth := Evaluate(Request{AccountID: bc.UserID, Root: bc.Root, Generation: bc.Generation, Use: bc.Use, Category: bc.Category, Act: bc.Act, Scope: bc.Scope, Account: c.account(t), Now: c.now, RecordsArmed: true, Carried: v.Assurance()})
		if err := runner.Run(t.Context(), func(ctx context.Context) error { return issue.Commit(ctx, creds[1].ID, bc, auth.Verdict) }); err != nil {
			t.Fatal(err)
		}
		assertHint(c.other, false)
		c.service, c.other = missing, missing
		p, v = c.verify(t, c.b, KindRecovery, issue.Codes()[0])
		if err := c.commit(t, p, v); err != nil {
			t.Fatal(err)
		}
		c.now = c.now.Add(time.Minute)
		p, v = c.verify(t, c.b, KindTOTP, testDigits(c.seed, SHA512, c.now))
		if err := c.commit(t, p, v); err != nil {
			t.Fatal(err)
		}
	})
	runFactorRaces(t, fixture)
	t.Run("OpeningLink", func(t *testing.T) { runOpeningLink(t, fixture) })
}

func TestMemoryFactorStore(t *testing.T) {
	tx := credentialtx.NewMemory()
	store := NewMemoryStore(tx)
	runFactorStore(t, store, store, tx)
	t.Run("Receipts", func(t *testing.T) { runLinkReceipts(t, store, store, tx) })
}
func TestMongoFactorStore(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal("connect to test Mongo")
	}
	db := client.Database("iterion_mfa_" + rand.Text())
	t.Cleanup(func() {
		teardown, done := mongotest.TeardownCtx()
		defer done()
		if err := db.Drop(teardown); err != nil {
			t.Error("could not drop test database")
		}
		if err := client.Disconnect(teardown); err != nil {
			t.Error("could not close test client")
		}
	})
	store := NewMongoStore(db)
	for range 2 {
		if err := store.EnsureSchema(ctx); err != nil {
			t.Fatal(err)
		}
	}
	runFactorStore(t, store, NewMongoStore(db), credentialtx.NewMongo(db))
	t.Run("Receipts", func(t *testing.T) { runLinkReceipts(t, store, NewMongoStore(db), credentialtx.NewMongo(db)) })
}
