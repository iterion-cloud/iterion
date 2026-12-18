package mfa

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// RFC 6238, Appendix B. All material here is public test data.
func TestTOTPAppendixB(t *testing.T) {
	for _, row := range []struct {
		when              int64
		legacy, preferred uint32
	}{
		{59, 94287082, 90693936},
		{1111111109, 7081804, 25091201},
		{1111111111, 14050471, 99943326},
		{1234567890, 89005924, 93441116},
		{2000000000, 69279037, 38618901},
		{20000000000, 65353130, 47863826},
	} {
		for _, vector := range []struct {
			alg    string
			size   int
			expect uint32
		}{
			{SHA1, 20, row.legacy}, {SHA512, 64, row.preferred},
		} {
			key := bytes.Repeat([]byte("1234567890"), 7)[:vector.size]
			if hotp(key, vector.alg, row.when/stepSeconds)%100_000_000 != vector.expect {
				t.Errorf("%s at %d: RFC 6238 mismatch", vector.alg, row.when)
			}
		}
	}
	if _, _, _, err := negotiateTOTP(1, 2); !errors.Is(err, ErrAmbiguousCode) {
		t.Fatal("ambiguous confirmation selected an algorithm")
	}
	if _, _, _, err := negotiateTOTP(-1, -1); !errors.Is(err, ErrBadCode) {
		t.Fatal("unmatched confirmation selected an algorithm")
	}
}

func TestTOTPSealedContext(t *testing.T) {
	ring := mfaRing(t, "k1")
	method := totp{ring: ring}
	seed := bytes.Repeat([]byte("1234567890"), 7)[:seedSize]
	f := Factor{UserID: "user", ID: "factor", Version: 1, Algorithm: SHA512, Class: Symmetric, Method: KindTOTP, Transport: TransportPQ, LastStep: -1}
	if err := sealSeed(ring, &f, seed, true); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(59, 0)
	for _, change := range []func(*Factor){
		func(v *Factor) { v.UserID = "other" }, func(v *Factor) { v.ID = "other" },
		func(v *Factor) { v.Transport = TransportClassical }, func(v *Factor) { v.KeyID = "other" },
		func(v *Factor) { v.Sealed[0] ^= 1 },
	} {
		other := f.clone()
		change(&other)
		if _, err := openSeed(ring, other, true); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatal("opened modified seed")
		}
	}
	if _, err := openSeed(ring, f, false); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatal("pending seed opened as active")
	}
	for _, algorithm := range []string{SHA512, SHA1} {
		verify := VerifyRequest{Factor: f, At: at, Confirm: true, Code: testDigits(seed, algorithm, at)}
		got, err := method.Verify(verify)
		if err != nil || got.Proof.Algorithm != algorithm || (got.Proof.Class == SymmetricLegacy) != (algorithm == SHA1) {
			t.Fatalf("confirmation for %s: %v", algorithm, err)
		}
		verify.Factor, verify.Confirm = got.confirmed, false
		if _, err := method.Verify(verify); !errors.Is(err, ErrBadCode) {
			t.Fatal("replayed confirmation")
		}
		verify.At = at.Add(stepSeconds * time.Second)
		other := SHA1
		if algorithm == SHA1 {
			other = SHA512
		}
		verify.Code = testDigits(seed, other, verify.At)
		if _, err := method.Verify(verify); !errors.Is(err, ErrBadCode) {
			t.Fatal("renegotiated algorithm at sign-in")
		}
		verify.Code = testDigits(seed, algorithm, verify.At)
		if _, err := method.Verify(verify); err != nil {
			t.Fatal(err)
		}
	}
}
