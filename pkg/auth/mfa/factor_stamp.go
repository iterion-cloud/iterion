package mfa

import (
	"crypto/sha512"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// FactorStamp is the Rule 4 binding to the complete base record. These
// record types first ship with the records step. They have no legacy form.
// Re-sealing and replay counters preserve the writer's time and steps.
type FactorStamp struct {
	Steps     []string             `bson:"steps"`
	WrittenAt time.Time            `bson:"written_at"`
	Digest    [sha512.Size384]byte `bson:"digest"`
}

const factorStep = "mfa-records-armed"

func newFactorStamp(at time.Time) FactorStamp {
	return FactorStamp{Steps: []string{factorStep}, WrittenAt: at}
}

func (s FactorStamp) matches(record any) bool {
	if s.WrittenAt.IsZero() || !slices.Contains(s.Steps, factorStep) {
		return false
	}
	b, err := bson.Marshal(record)
	return err == nil && s.Digest == sha512.Sum384(b)
}

func (s *FactorStamp) bind(record any) {
	// Fields in both concrete records are BSON scalars, arrays and structs.
	b, err := bson.Marshal(record)
	if err != nil {
		panic("mfa: cannot encode credential record")
	}
	s.Digest = sha512.Sum384(b)
}

func (f *Factor) stamp(at time.Time) {
	f.Stamp = newFactorStamp(at)
	f.rebind()
}
func (f *Factor) rebind() {
	clear(f.Stamp.Digest[:])
	f.Stamp.bind(*f)
}
func (f Factor) valid() bool {
	stamp := f.Stamp
	clear(f.Stamp.Digest[:])
	return f.Anchors != nil && stamp.matches(f)
}

func (b *RecoveryBatch) stamp(at time.Time) {
	b.Stamp = newFactorStamp(at)
	b.rebind()
}
func (b *RecoveryBatch) rebind() {
	clear(b.Stamp.Digest[:])
	b.Stamp.bind(*b)
}
func (b RecoveryBatch) valid() bool {
	stamp := b.Stamp
	clear(b.Stamp.Digest[:])
	return b.Anchors != nil && stamp.matches(b)
}
