package pat

import (
	"errors"
	"testing"
	"time"
)

func TestW3001DisableThenRevokePreservesBothFirstInstants(t *testing.T) {
	s := NewMemoryStore()
	ctx := t.Context()
	if err := s.Create(ctx, Token{ID: "pat", UserID: "owner"}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	for i, tc := range []struct {
		owner            string
		disable, changed bool
		err              error
	}{
		{"other", true, false, ErrNotFound},
		{"owner", true, true, nil},
		{"owner", true, false, nil},
		{"owner", false, true, nil},
		{"owner", false, false, nil},
		{"owner", true, false, ErrRevoked},
	} {
		changed, err := s.EndAccess(ctx, "pat", tc.owner, tc.disable, at.Add(time.Duration(i)*time.Minute))
		if !errors.Is(err, tc.err) || changed != tc.changed {
			t.Fatalf("case %d: changed=%v err=%v", i, changed, err)
		}
	}
	row, err := s.Get(ctx, "pat")
	if err != nil || row.DisabledAt == nil || !row.DisabledAt.Equal(at.Add(time.Minute)) || row.RevokedAt == nil || !row.RevokedAt.Equal(at.Add(3*time.Minute)) {
		t.Fatal("repeat changed the first disable or revoke")
	}
	if err := s.Enable(ctx, "pat"); !errors.Is(err, ErrRevoked) {
		t.Fatal("disabled then revoked PAT enabled")
	}
}
