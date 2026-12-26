package mfa

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base32"
	"slices"
	"strings"
	"time"
)

const (
	recoveryCount = 10
	recoveryLabel = "iterion/recovery-code/v1"
)

// RecoveryBatch is replaced as a unit. A successful use removes its verifier.
// A key can be retired only after every batch naming it was consumed or replaced.
type RecoveryBatch struct {
	ID        string      `bson:"batch_id"`
	UserID    string      `bson:"_id"`
	Version   int64       `bson:"version"`
	Algorithm string      `bson:"algorithm"`
	Class     Class       `bson:"class"`
	Transport Transport   `bson:"transport"`
	Anchors   Anchors     `bson:"anchors"`
	CreatedAt time.Time   `bson:"created_at"`
	KeyID     string      `bson:"key_id" json:"-"`
	Stamp     FactorStamp `bson:"stamp" json:"-"`
	Digests   [][]byte    `bson:"digests" json:"-"`
}

func (b RecoveryBatch) clone() RecoveryBatch {
	b.Stamp.Steps = slices.Clone(b.Stamp.Steps)
	b.Anchors = slices.Clone(b.Anchors)
	b.Digests = slices.Clone(b.Digests)
	for i, d := range b.Digests {
		b.Digests[i] = slices.Clone(d)
	}
	return b
}

func (b RecoveryBatch) credential() Credential {
	return Credential{ID: b.ID, Version: b.Version, Method: KindRecovery, Level: AAL2, Class: b.Class, Algorithm: b.Algorithm, Transport: b.Transport, Anchors: slices.Clone(b.Anchors)}
}

type recovery struct{ ring KeyRing }

var _ Method = recovery{}

func (recovery) Kind() Kind   { return KindRecovery }
func (recovery) Class() Class { return Symmetric }
func (recovery) Level() Level { return AAL2 }

func (r recovery) Challenge(req ChallengeRequest) (Prompt, error) {
	accountProof := (req.Binding.Use == StepUp || req.Binding.Use == Enroll) && req.Binding.Category == AccountSecurity
	if req.Binding.Use != Open && !accountProof {
		return Prompt{}, ErrExpiredChallenge
	}
	return req.prompt(r.Kind())
}

func recoveryPepper(ring KeyRing, kid string) ([]byte, error) {
	if kid == "" {
		return nil, ErrKeyUnavailable
	}
	key, err := ring.DeriveKey(kid, recoveryLabel)
	if err != nil || len(key) < sha512.Size384 {
		clear(key)
		return nil, ErrKeyUnavailable
	}
	return key, nil
}

// The random batch ID prevents a copied verifier from validating a code
// issued in another batch. Include the owner even when IDs are unique.
func (b RecoveryBatch) digest(pepper []byte, code string) []byte {
	mac := hmac.New(sha512.New384, pepper)
	mac.Write([]byte(b.UserID))
	mac.Write([]byte{0})
	mac.Write([]byte(b.ID))
	mac.Write([]byte{0})
	mac.Write([]byte(code))
	return mac.Sum(nil)
}

func (r recovery) Enroll(req EnrollRequest) (Enrollment, error) {
	b := RecoveryBatch{ID: rand.Text(), UserID: req.UserID, Version: 1, Algorithm: HMACSHA384, Class: r.Class(), Transport: req.Transport, Anchors: Union(req.Anchors), CreatedAt: req.At, KeyID: r.ring.CurrentKeyID()}
	pepper, err := recoveryPepper(r.ring, b.KeyID)
	if err != nil {
		return Enrollment{}, err
	}
	defer clear(pepper)
	codes := make([]string, 0, recoveryCount)
	for len(codes) < recoveryCount {
		var raw [10]byte
		rand.Read(raw[:])
		code := base32.StdEncoding.EncodeToString(raw[:])
		clear(raw[:])
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
			b.Digests = append(b.Digests, b.digest(pepper, code))
		}
	}
	b.stamp(req.At)
	return Enrollment{Codes: codes, batch: b}, nil
}

func (r recovery) Verify(req VerifyRequest) (Verification, error) {
	b := req.Batch
	if req.Confirm || b.ID == "" || b.UserID == "" || b.Version < 1 || b.Algorithm != HMACSHA384 || b.Class != Symmetric || len(req.Code) != 16 {
		return Verification{}, ErrBadCode
	}
	pepper, err := recoveryPepper(r.ring, b.KeyID)
	if err != nil {
		return Verification{}, err
	}
	defer clear(pepper)
	digest := b.digest(pepper, strings.ToUpper(req.Code))
	matched := false
	for _, d := range b.Digests {
		matched = hmac.Equal(digest, d) || matched
	}
	if !matched {
		return Verification{}, ErrBadCode
	}
	return Verification{Proof: b.credential().Proof(req.At), digest: digest}, nil
}
