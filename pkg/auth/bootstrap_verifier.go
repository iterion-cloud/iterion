package auth

import (
	"context"
	"errors"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// ErrBootstrapReplaced refuses a rolled-back declaration. In a user's
// successful password proof the same result only denies designation.
var ErrBootstrapReplaced = errors.New("auth: bootstrap declaration has been replaced")

// BootstrapVerifierID separates the additional verifier's associated
// data from that of the login password on the same account.
func BootstrapVerifierID(userID string) string { return "bootstrap-verifier/v1/" + userID }

func (s *Service) newVerifier(ctx context.Context, id, declaration string) (string, error) {
	// This field is new to slice 1. It is always sealed, even while the
	// gate for writing sealed login passwords is dormant.
	if s.passwords.sealer == nil || !s.passwords.sealAllowed() {
		return "", ErrPasswordSealRefused
	}
	encoded, err := s.passwords.hashPHC(ctx, declaration)
	if err != nil {
		return "", err
	}
	return SealPasswordHash(s.passwords.sealer, BootstrapVerifierID(id), encoded)
}

func (s *Service) readVerifier(ctx context.Context, id, password, verifier string) (open, match bool, err error) {
	if verifier == "" {
		return false, false, nil
	}
	if _, sealed := SealedPasswordHashKeyID(verifier); !sealed {
		return false, false, ErrInvalidPasswordHash
	}
	match, _, err = s.passwords.Verify(ctx, BootstrapVerifierID(id), password, verifier)
	if errors.Is(err, ErrPasswordKeyUnavailable) {
		return false, false, nil
	}
	return err == nil, match, err
}

// checkReplaced runs only after successful verification and the lock
// decision. Do not compare the installed PHC with a separately salted one.
func (s *Service) checkReplaced(ctx context.Context, u identity.User, password string) error {
	if u.Provenance == nil {
		return nil
	}
	for _, old := range u.Provenance.ReplacedVerifiers {
		_, match, err := s.readVerifier(ctx, u.ID, password, old)
		if err != nil {
			return err
		}
		if match {
			return ErrBootstrapReplaced
		}
	}
	return nil
}
