package git

import "testing"

// A source that starts with '-', or that names a user or host starting with
// '-', is refused by both the clone and the fetch validator, in every shape
// git reads (scp-like, ssh://, https://), surrounding space included; a '-'
// inside a host, a user or a path is not refused.
func TestValidators_RefuseAnOptionShapedSource(t *testing.T) {
	for _, bad := range []string{
		"-option@host:org/repo",
		" -option@host:org/repo",
		"git@-option:org/repo",
		"git@[-option]:org/repo",
		"ssh://-option/org/repo",
		"ssh://-user@host.example/org/repo",
		"https://-host.example/org/repo",
	} {
		if err := ValidateCloneSource(bad); err == nil {
			t.Errorf("ValidateCloneSource(%q) = nil, want a refusal", bad)
		}
		if err := ValidateFetchURL(bad); err == nil {
			t.Errorf("ValidateFetchURL(%q) = nil, want a refusal", bad)
		}
	}
	for _, ok := range []string{
		"git@host-a.example:org/repo.git",
		"ssh://git-user@host-a.example/org/-repo.git",
		"https://host-a.example/-org/repo.git",
	} {
		if err := ValidateCloneSource(ok); err != nil {
			t.Errorf("ValidateCloneSource(%q) = %v, want nil", ok, err)
		}
		if err := ValidateFetchURL(ok); err != nil {
			t.Errorf("ValidateFetchURL(%q) = %v, want nil", ok, err)
		}
	}
}
