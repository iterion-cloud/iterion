package identity

import (
	"regexp"
	"testing"
)

func TestPersonalSpaceTitle(t *testing.T) {
	ada := User{ID: "u1", Name: "Ada", Email: "ada@example.org", EmailHistory: []string{"ada@old.example"}}
	anon := User{ID: "u2", Email: "anon@example.org"}
	for name, c := range map[string]struct {
		stored string
		owner  User
		viewer string
		want   string
	}{
		"its owner reads the label alone":                    {"Personal space · Ada", ada, "u1", "Personal space"},
		"another member reads whose it is":                   {"Personal space · Ada", ada, "u9", "Personal space · Ada"},
		"the console reads whose it is":                      {"Personal space · Ada", ada, "", "Personal space · Ada"},
		"an older name is worded the current way":            {"Ada's team", ada, "", "Personal space · Ada"},
		"an older name, to its owner":                        {"Ada's team", ada, "u1", "Personal space"},
		"an address the account left":                        {"ada@old.example", ada, "", "Personal space · Ada"},
		"an account with no name, never by its address":      {"anon@example.org", anon, "", "Personal space"},
		"the account changed name since":                     {"Personal space · Augusta", ada, "", "Personal space · Ada"},
		"the account changed name since an older name":       {"Augusta's team", ada, "u1", "Personal space"},
		"a display name that is an address the account left": {"Personal space", User{ID: "u4", Name: "Old@example.org", Email: "new@example.org", EmailHistory: []string{"old@example.org"}}, "", "Personal space"},
		"a display name that is the address":                 {"anon@example.org", User{ID: "u3", Name: "anon@example.org", Email: "anon@example.org"}, "", "Personal space"},
		"a chosen name stays, to its owner":                  {"My lab", ada, "u1", "My lab"},
		"a chosen name stays, to others":                     {"My lab", ada, "", "My lab"},
		"no viewer is not the owner with no id":              {"Personal space · Ada", User{Name: "Ada"}, "", "Personal space · Ada"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := PersonalSpaceTitle(c.stored, c.owner, c.viewer); got != c.want {
				t.Fatalf("PersonalSpaceTitle(%q) = %q, want %q", c.stored, got, c.want)
			}
		})
	}
}

func TestNewPersonalSpaceSlugIsDrawn(t *testing.T) {
	a, b := NewPersonalSpaceSlug(), NewPersonalSpaceSlug()
	if a == b {
		t.Fatalf("two draws gave %q", a)
	}
	if !regexp.MustCompile(`^personal-[0-9a-f]{12}$`).MatchString(a) || SlugifyTeamName(a) != a {
		t.Fatalf("slug %q is not a slug a personal space draws", a)
	}
}
