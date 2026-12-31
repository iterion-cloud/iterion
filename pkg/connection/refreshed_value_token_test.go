package connection

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestForgeIssuedTokenKinds(t *testing.T) {
	installation := "ghs_" + strings.Repeat("A1b2", 9)
	personal := "ghp_" + strings.Repeat("C3d4", 9)
	gitlab := "glpat-" + strings.Repeat("E5f6", 5)
	for _, row := range []struct {
		name  string
		value string
		want  []string
	}{
		{"the whole value", installation, []string{"ghs_"}},
		{"a short whole value", "ghs_short", []string{"ghs_"}},
		{"every string of a JSON document", `{"a":"ghs_short","b":["glpat-short"]}`, []string{"ghs_", "glpat-"}},
		{"long tokens inside a JSON document", `{"a":"` + installation + `","b":["` + gitlab + `"]}`, []string{"ghs_", "glpat-"}},
		{"every embedded token", "first " + installation + " then Bearer " + personal, []string{"ghp_", "ghs_"}},
		{"no token", "a plain note about ghp_ prefixes", nil},
	} {
		if got := ForgeIssuedTokenKinds(row.value); !reflect.DeepEqual(got, row.want) {
			t.Errorf("%s: kinds = %v, want %v", row.name, got, row.want)
		}
	}
}

func TestRefreshedValueForgeTokenRefusal(t *testing.T) {
	installation := "ghs_" + strings.Repeat("A1b2", 9)
	oauthUser := "gho_" + strings.Repeat("G7h8", 9)
	for _, row := range []struct {
		name     string
		admitted []string
		fresh    string
		refused  string // the prefix the refusal names, "" for an admitted value
	}{
		{"a token where the launch value carried none", nil, installation, "ghs_"},
		{"a token of the kind the launch value carried", []string{"ghs_"}, installation, ""},
		{"a token of another kind than the launch value's", []string{"ghs_"}, oauthUser, "gho_"},
		{"a new kind beside the launch value's in a JSON map", []string{"ghs_"}, `{"o1":"` + installation + `","o2":"` + oauthUser + `"}`, "gho_"},
		{"no token at all", nil, "plain-value", ""},
	} {
		err := RefreshedValueForgeTokenRefusal(`secret "forge_token"`, row.admitted, row.fresh)
		if row.refused == "" {
			if err != nil {
				t.Errorf("%s: err = %v, want the value admitted", row.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrRunValueForgeToken) {
			t.Errorf("%s: err = %v, want ErrRunValueForgeToken", row.name, err)
			continue
		}
		if !strings.Contains(err.Error(), "("+row.refused+"…)") || !strings.Contains(err.Error(), `secret "forge_token"`) {
			t.Errorf("%s: refusal %q does not name the secret and the prefix %s", row.name, err, row.refused)
		}
		if strings.Contains(err.Error(), installation) || strings.Contains(err.Error(), oauthUser) {
			t.Errorf("%s: refusal echoes the token", row.name)
		}
	}
}
