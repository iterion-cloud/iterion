package mfa

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// openingLink is a link to provider p, the R7-F1 rows' candidate.
func openingLink(id string) Credential {
	return Credential{ID: id, Version: 1, Method: KindLink, Level: AAL1, Provider: idpProvider, ProviderAnchor: idpAnchor(), Anchors: Anchors{idpAnchor()}}
}

func (c *ceremony) challengeAlone(t *testing.T, b Binding, candidates []Credential, alone []string) (Prompt, error) {
	t.Helper()
	var prompt Prompt
	err := c.runner.Run(t.Context(), func(ctx context.Context) error {
		var err error
		prompt, err = c.service.Challenge(ctx, b, candidates, alone)
		return err
	})
	return prompt, err
}

func (c *ceremony) linkVerifier(id string) func(Binding, Choice) (Proof, error) {
	return func(Binding, Choice) (Proof, error) {
		return Proof{FactorID: id, FactorVersion: 1, Method: KindLink, Level: AAL1, At: c.now.Add(-time.Second), Anchors: Anchors{idpAnchor()}}, nil
	}
}

// runOpeningLink holds R7-F1's reader and issuance rows (I-O2, I-O3) on
// both stores: the fixture is an Open binding whose password primary
// carries no mail.
func runOpeningLink(t *testing.T, fixture func(*testing.T) *ceremony) {
	l := openingLink("L")
	t.Run("IssueMarksAlone", func(t *testing.T) {
		c := fixture(t)
		prompt, err := c.challengeAlone(t, c.b, []Credential{l}, []string{"L"})
		if err != nil {
			t.Fatal(err)
		}
		if len(prompt.Factors) != 1 || prompt.Factors[0].ID != "L" || prompt.Factors[0].Kind != KindLink {
			t.Fatalf("factors %+v, want the link alone", prompt.Factors)
		}
		f, err := c.other.store.getFlow(t.Context(), ticketDigest(prompt.Ticket), false, false, c.now)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Factors) != 1 || !f.Factors[0].Alone {
			t.Fatalf("stored choices %+v, want the link marked alone", f.Factors)
		}
		j, err := json.Marshal(prompt)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(j, []byte("alone")) {
			t.Fatalf("the prompt publishes the mark: %s", j)
		}
	})
	t.Run("ReaderAdmitsAlone", func(t *testing.T) {
		c := fixture(t)
		prompt, err := c.challengeAlone(t, c.b, []Credential{l}, []string{"L"})
		if err != nil {
			t.Fatal(err)
		}
		digest, _, choice, err := c.other.LinkChallenge(t.Context(), prompt.Ticket, "L")
		if err != nil || choice.ID != "L" || !choice.Alone {
			t.Fatalf("LinkChallenge = %+v, %v", choice, err)
		}
		if _, _, err := c.other.LinkAnswerBinding(t.Context(), digest, "L"); err != nil {
			t.Fatalf("LinkAnswerBinding: %v", err)
		}
		before, err := c.other.store.getFlow(t.Context(), digest, false, false, c.now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.other.PrepareLink(t.Context(), digest, "L", c.linkVerifier("L")); err != nil {
			t.Fatalf("PrepareLink: %v", err)
		}
		after, err := c.other.store.getFlow(t.Context(), digest, false, false, c.now)
		if err != nil {
			t.Fatal(err)
		}
		if after.Attempts != before.Attempts+1 {
			t.Fatalf("PrepareLink spent %d attempts, want one", after.Attempts-before.Attempts)
		}
	})
	t.Run("ReaderRefusesUnmarked", func(t *testing.T) {
		for _, mail := range []bool{false, true} {
			c := fixture(t)
			b := c.b
			if mail {
				b.Primary.Anchors = Anchors{Mail}
			}
			id := rand16()
			f := flow{ID: id, Binding: b.clone(), Factors: []Choice{{ID: "L", Kind: KindLink, Version: 1}}, MaxAttempts: 5, ExpiresAt: c.now.Add(time.Hour)}
			if err := c.runner.Run(t.Context(), func(ctx context.Context) error { return c.service.store.putFlow(ctx, f, c.now) }); err != nil {
				t.Fatal(err)
			}
			_, _, err1 := c.other.LinkAnswerBinding(t.Context(), id, "L")
			_, err2 := c.other.PrepareLink(t.Context(), id, "L", c.linkVerifier("L"))
			for _, err := range []error{err1, err2} {
				if mail && err != nil {
					t.Fatalf("an unmarked link beside a mail primary is refused: %v", err)
				}
				if !mail && !errors.Is(err, ErrExpiredChallenge) {
					t.Fatalf("an unmarked link beside a mail-free primary answers %v, want an expired challenge", err)
				}
			}
		}
	})
	t.Run("ErrorMapping", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			anchors Anchors
			want    error
		}{{"MailPrimary", Anchors{Mail}, ErrBadCode}, {"MailFreePrimary", Anchors{}, ErrExpiredChallenge}} {
			c := fixture(t)
			b := c.b
			b.Primary.Anchors = tc.anchors
			prompt, err := c.challengeAlone(t, b, []Credential{l}, []string{"L"})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := c.other.LinkChallenge(t.Context(), prompt.Ticket, "unknown"); !errors.Is(err, tc.want) {
				t.Fatalf("%s: an unknown factor answers %v, want %v", tc.name, err, tc.want)
			}
		}
		c := fixture(t)
		step := c.stepBinding()
		prompt, err := c.challengeAlone(t, step, []Credential{l}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := c.other.LinkChallenge(t.Context(), prompt.Ticket, "L"); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a step ticket at the opening reader answers %v", err)
		}
	})
	t.Run("StepIgnoresAlone", func(t *testing.T) {
		c := fixture(t)
		step := c.stepBinding()
		prompt, err := c.challengeAlone(t, step, []Credential{l}, []string{"L"})
		if err != nil {
			t.Fatal(err)
		}
		f, err := c.other.store.getFlow(t.Context(), ticketDigest(prompt.Ticket), false, false, c.now)
		if err != nil || len(f.Factors) != 1 || f.Factors[0].Alone {
			t.Fatalf("a step ticket's choices %+v (%v), want the link unmarked", f.Factors, err)
		}
		if _, _, err := c.other.StepLinkBinding(t.Context(), ticketDigest(prompt.Ticket), "L"); err != nil {
			t.Fatalf("StepLinkBinding: %v", err)
		}
	})
	t.Run("AloneNeverThePrimary", func(t *testing.T) {
		c := fixture(t)
		b := c.b
		b.Primary = Proof{FactorID: "L", FactorVersion: 1, Method: KindLink, Level: AAL1, At: c.now, Anchors: Anchors{idpAnchor()}, Opening: true, Challenge: 1}
		if _, err := c.challengeAlone(t, b, []Credential{l}, []string{"L"}); !errors.Is(err, ErrFactorChanged) {
			t.Fatalf("the primary offered as its own alone link: %v", err)
		}
	})
	t.Run("AloneFreeFlowEncoding", func(t *testing.T) {
		choice := Choice{ID: "L", Kind: KindLink, Version: 1}
		got, err := bson.Marshal(choice)
		if err != nil {
			t.Fatal(err)
		}
		ct := reflect.TypeOf(choice)
		var fields []reflect.StructField
		for i := range ct.NumField() {
			if f := ct.Field(i); f.Name != "Alone" {
				fields = append(fields, f)
			}
		}
		v := reflect.New(reflect.StructOf(fields)).Elem()
		for i := range v.NumField() {
			v.Field(i).Set(reflect.ValueOf(choice).FieldByName(v.Type().Field(i).Name))
		}
		want, err := bson.Marshal(v.Interface())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("an unmarked choice encodes otherwise than before the mark existed")
		}
	})
}

// stepBinding is a step-up binding of the fixture's account.
func (c *ceremony) stepBinding() Binding {
	return Binding{UserID: c.b.UserID, Generation: c.b.Generation, Root: c.b.Root, Use: StepUp, Scope: AccountScope(), Category: AccountSecurity,
		Primary: c.b.Primary,
		Step: &StepBinding{Action: Action{Operation: "op", Target: "t", Scope: AccountScope(), Use: StepUp, Category: AccountSecurity},
			AccessExpires: c.now.Add(time.Hour)}}
}

func rand16() string { return ticketDigest(rand.Text()) }
