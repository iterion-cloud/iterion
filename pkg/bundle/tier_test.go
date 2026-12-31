package bundle

import (
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/floortest"
)

// An unknown tier is refused at decode, typed, naming the declared value and
// every allowed one: the tier is the seat every roster reads, so a typo must
// not move a bot between rosters in silence.
func TestDecodeManifest_RefusesAnUnknownTier(t *testing.T) {
	for _, declared := range []string{"gold", "experimental", "archived", "stable-ish"} {
		t.Run(declared, func(t *testing.T) {
			m, err := DecodeManifest([]byte("name: probe\ntier: "+declared+"\n"), "probe/manifest.yaml")
			if err == nil {
				t.Fatalf("tier %q decoded (Tier = %q), want a refusal", declared, m.Tier)
			}
			if !errors.Is(err, ErrUnknownBotTier) {
				t.Fatalf("the refusal is not an ErrUnknownBotTier: %v", err)
			}
			var typed *UnknownTierError
			if !errors.As(err, &typed) {
				t.Fatalf("the refusal is not an UnknownTierError: %v", err)
			}
			if typed.Tier != declared {
				t.Errorf("the refusal names tier %q, want %q", typed.Tier, declared)
			}
			for _, allowed := range []string{"stable", "beta", "alpha", "internal"} {
				if !strings.Contains(err.Error(), allowed) {
					t.Errorf("the refusal does not name the allowed tier %q: %v", allowed, err)
				}
			}
			if !strings.Contains(err.Error(), "probe/manifest.yaml") {
				t.Errorf("the refusal does not name its manifest: %v", err)
			}
		})
	}
}

// The closed set is exactly the four tiers the operator decided, and each of
// them decodes, in any case or surrounding space; an absent tier decodes as
// no declaration.
func TestDecodeManifest_AcceptsTheFourTiers(t *testing.T) {
	if got := strings.Join(BotTiers, ","); got != "stable,beta,alpha,internal" {
		t.Fatalf("BotTiers = %s, want stable,beta,alpha,internal", got)
	}
	for _, tier := range BotTiers {
		for _, spelled := range []string{tier, strings.ToUpper(tier), "  " + tier + "  "} {
			m, err := DecodeManifest([]byte("name: probe\ntier: \""+spelled+"\"\n"), "probe")
			if err != nil {
				t.Fatalf("tier %q: %v", spelled, err)
			}
			if m.Tier != tier {
				t.Errorf("tier %q decoded as %q, want %q", spelled, m.Tier, tier)
			}
		}
	}
	m, err := DecodeManifest([]byte("name: probe\n"), "probe")
	if err != nil {
		t.Fatalf("a manifest without tier must load: %v", err)
	}
	if m.Tier != "" {
		t.Errorf("no tier declared, decoded as %q", m.Tier)
	}
}

// The `tier` key owes the release floor its pin names, through the one floors
// table (`validate` C252, the push admission, the scaffold): a build below it
// knows no such field and refuses the whole manifest at its strict decode.
// The key is read from the bytes, so a `tier:` declared with no value owes
// the floor too.
//
// floortest:exempt TierSince — the floor declared in the rows below is the
// one each case is AT, read from its own pin; the release BELOW it comes from
// floortest.Below, never from a sibling pin.
func TestTheTierKeyOwesItsReleaseFloor(t *testing.T) {
	floors := map[string]struct {
		requires string
		wantOK   bool
	}{
		"no floor":         {"", false},
		"a floor below":    {"requires:\n  iterion: \">= " + floortest.Below(t, TierSince) + "\"\n", false},
		"the floor itself": {"requires:\n  iterion: \">= " + TierSince + "\"\n", true},
	}
	for _, declared := range []string{"tier: beta\n", "tier:\n"} {
		for floorName, floor := range floors {
			t.Run(strings.TrimSpace(declared)+"/"+floorName, func(t *testing.T) {
				body := "name: probe\n" + declared + floor.requires
				m, err := DecodeManifest([]byte(body), "probe")
				if err != nil {
					t.Fatalf("decode: %v\nmanifest:\n%s", err, body)
				}
				pf := CheckSyntaxFloor(m, SyntaxRequirements{})
				if pf.OK != floor.wantOK {
					t.Fatalf("floor OK = %v, want %v: %+v\nmanifest:\n%s", pf.OK, floor.wantOK, pf, body)
				}
				if floor.wantOK {
					return
				}
				if pf.Need != TierSince || pf.Reason != "top-level `tier`" {
					t.Fatalf("the verdict asks for %q for %q, want %s for the tier key: %+v", pf.Need, pf.Reason, TierSince, pf)
				}
				if !strings.Contains(pf.Consequence, "refuses the whole document") {
					t.Errorf("the verdict does not say what a build below the floor does: %q", pf.Consequence)
				}
			})
		}
	}

	m, err := DecodeManifest([]byte("name: probe\n"), "probe")
	if err != nil {
		t.Fatal(err)
	}
	if pf := CheckSyntaxFloor(m, SyntaxRequirements{}); !pf.OK {
		t.Errorf("a manifest without tier owes a floor: %+v", pf)
	}
}
