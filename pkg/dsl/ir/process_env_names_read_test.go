package ir

import (
	"slices"
	"testing"
)

func TestProcessEnvNamesRead(t *testing.T) {
	got := ProcessEnvNamesRead("${PROJECT_DIR}/${FOO:-x}-$BAR-${FOO}", VarString)
	if want := []string{"BAR", "FOO"}; !slices.Equal(got, want) {
		t.Fatalf("ProcessEnvNamesRead = %v, want %v — engine-supplied names are run state, every other name is the environment", got, want)
	}
	if got := ProcessEnvNamesRead("a literal", VarString); got != nil {
		t.Fatalf("ProcessEnvNamesRead(literal) = %v, want nil", got)
	}
	if got := ProcessEnvNamesRead(int64(3), VarInt); got != nil {
		t.Fatalf("ProcessEnvNamesRead(non-text) = %v, want nil", got)
	}
}
