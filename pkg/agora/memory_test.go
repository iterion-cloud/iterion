package agora

import "testing"

func TestMemoryStore(t *testing.T) {
	s := NewMemoryStore()
	runSuite(t, s, func(*testing.T) Store { return s })
}
