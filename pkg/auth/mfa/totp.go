package mfa

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // RFC 6238 compatibility, selected at enrolment only.
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"net/url"
	"strconv"
	"time"
)

const (
	seedSize    = 64
	stepSeconds = 30
)

// totp uses RFC 6238, T0=0, six digits. Only confirmation may negotiate
// legacy TOTP. All later checks use the exact enrolled algorithm.
type totp struct {
	ring   KeyRing
	window int64
}

var _ Method = totp{}

func (totp) Kind() Kind   { return KindTOTP }
func (totp) Level() Level { return AAL2 }
func (totp) Class() Class { return Symmetric }

func (t totp) Challenge(r ChallengeRequest) (Prompt, error) {
	return r.prompt(t.Kind())
}

func (t totp) Enroll(r EnrollRequest) (Enrollment, error) {
	f := Factor{ID: rand.Text(), UserID: r.UserID, Version: 1, Method: t.Kind(), Algorithm: SHA512, Class: t.Class(), Transport: r.Transport, CreatedAt: r.At, LastStep: -1}
	seed := make([]byte, seedSize)
	defer clear(seed)
	rand.Read(seed)
	if err := sealSeed(t.ring, &f, seed, true); err != nil {
		return Enrollment{}, err
	}
	q := url.Values{
		"algorithm": {SHA512}, "digits": {"6"}, "period": {strconv.Itoa(stepSeconds)}, "issuer": {"Iterion"},
		"secret": {base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(seed)},
	}
	return Enrollment{URI: "otpauth://totp/Iterion:" + url.PathEscape(r.UserID) + "?" + q.Encode(), factor: f}, nil
}

// A pending seed cannot open as an enrolled seed. The sealed payload
// authenticates immutable metadata, including the negotiated algorithm. The
// evolving replay counter and anchors stay outside the envelope.
func seedAAD(f Factor, pending bool) []byte {
	b, _ := json.Marshal([]string{"iterion/totp/v1", f.UserID, f.ID, f.KeyID, string(f.Method), f.Algorithm, string(f.Class), string(f.Transport), strconv.FormatBool(pending)})
	return b
}

func sealSeed(ring KeyRing, f *Factor, seed []byte, pending bool) error {
	f.KeyID = ring.CurrentKeyID()
	if f.KeyID == "" || f.UserID == "" || f.ID == "" || len(seed) != seedSize {
		return ErrKeyUnavailable
	}
	blob, err := ring.SealWith(f.KeyID, seed, seedAAD(*f, pending))
	if err != nil || len(blob) == 0 {
		return ErrKeyUnavailable
	}
	f.Sealed = blob
	return nil
}

func openSeed(ring KeyRing, f Factor, pending bool) ([]byte, error) {
	known := f.Algorithm == SHA512 && f.Class == Symmetric || f.Algorithm == SHA1 && f.Class == SymmetricLegacy && !pending
	if f.KeyID == "" || f.UserID == "" || f.ID == "" || f.Version < 1 || f.Method != KindTOTP || len(f.Sealed) == 0 ||
		!known {
		return nil, ErrKeyUnavailable
	}
	seed, err := ring.OpenWith(f.KeyID, f.Sealed, seedAAD(f, pending))
	if err != nil || len(seed) != seedSize {
		clear(seed)
		return nil, ErrKeyUnavailable
	}
	return seed, nil
}

func (s *Service) usable(f Factor) bool {
	seed, err := openSeed(s.ring, f, false)
	clear(seed)
	return err == nil
}

// hotp returns the 31-bit dynamic truncation from RFC 4226 section 5.3.
// SHA-1 is confined to authenticators that ignored the SHA-512 URI parameter.
func hotp(seed []byte, algorithm string, step int64) uint32 {
	var h func() hash.Hash
	switch algorithm {
	case SHA512:
		h = sha512.New
	case SHA1:
		h = sha1.New
	default:
		panic("mfa: unsupported TOTP algorithm")
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(h, seed)
	mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 15
	return binary.BigEndian.Uint32(digest[offset:]) & 0x7fffffff
}

// Scan the entire window, even on a match. If two steps give the same
// digits, consuming the highest one retires both.
func (t totp) match(seed []byte, algorithm, code string, at time.Time) int64 {
	step := at.Unix() / stepSeconds
	match := int64(-1)
	for candidate := max(0, step-t.window); candidate <= step+t.window; candidate++ {
		expected := fmt.Sprintf("%06d", hotp(seed, algorithm, candidate)%1_000_000)
		if subtle.ConstantTimeCompare([]byte(code), []byte(expected)) == 1 {
			match = candidate
		}
	}
	return match
}

func negotiateTOTP(preferred, legacy int64) (string, Class, int64, error) {
	if preferred >= 0 && legacy >= 0 {
		return "", "", -1, ErrAmbiguousCode
	}
	if legacy >= 0 {
		return SHA1, SymmetricLegacy, legacy, nil
	}
	if preferred >= 0 {
		return SHA512, Symmetric, preferred, nil
	}
	return "", "", -1, ErrBadCode
}

func (t totp) Verify(r VerifyRequest) (Verification, error) {
	f := r.Factor
	if len(r.Code) != 6 || r.At.Unix() < 0 {
		return Verification{}, ErrBadCode
	}
	seed, err := openSeed(t.ring, f, r.Confirm)
	if err != nil {
		return Verification{}, err
	}
	defer clear(seed)
	step := t.match(seed, f.Algorithm, r.Code, r.At)
	if r.Confirm {
		legacy := t.match(seed, SHA1, r.Code, r.At)
		f.Algorithm, f.Class, step, err = negotiateTOTP(step, legacy)
		if err != nil {
			return Verification{}, err
		}
	}
	if step < 0 || step <= f.LastStep {
		return Verification{}, ErrBadCode
	}
	if r.Confirm {
		if err := sealSeed(t.ring, &f, seed, false); err != nil {
			return Verification{}, err
		}
		f.LastStep = step
	}
	return Verification{Proof: f.credential().Proof(r.At), step: step, confirmed: f}, nil
}
