package storetest

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// birthInstantFields are the fields two births or acquisitions of one launch
// differ on by construction: the store's identities, epochs and version, and
// the instants a clock stamps.
var birthInstantFields = []string{"BirthID", "ExecutionEpoch", "ExecutionGrantEpoch", "CASVersion", "CreatedAt", "UpdatedAt", "QueuedAt", "SubmissionAttemptAt", "StartedAt", "FinishedAt"}

// RequireSameRunRecord fails t unless got and want are the same record field
// by field (store.RunFieldDifferences, a split field by its sub-fields),
// except on the fields a birth mints or a clock stamps (birthInstantFields),
// what each execution's clock measures and identity it mints on its admission
// decision, attempts and checkpoint (withoutAttemptInstants), and on ignore,
// each a field or a "Field.SubField". It holds a launcher's record to the one
// the same launch gave through another birth path: one launch, two stores,
// two births. The report names each differing field with both values.
func RequireSameRunRecord(t testing.TB, want, got *store.Run, ignore ...string) {
	t.Helper()
	want, got = withoutAttemptInstants(want), withoutAttemptInstants(got)
	diffs, err := store.RunFieldDifferences(context.Background(), want, got)
	if err != nil {
		t.Fatalf("compare run records: %v", err)
	}
	skip := map[string]bool{}
	for _, f := range append(append([]string(nil), birthInstantFields...), ignore...) {
		skip[f] = true
	}
	var report []string
	for _, d := range diffs {
		top, _, _ := strings.Cut(d.Field, ".")
		if skip[d.Field] || skip[top] {
			continue
		}
		report = append(report, d.Field+": want "+runFieldJSON(want, d.Field)+", got "+runFieldJSON(got, d.Field))
	}
	if len(report) > 0 {
		t.Fatalf("run %s differs from the record it should equal:\n  %s", got.ID, strings.Join(report, "\n  "))
	}
}

// withoutAttemptInstants is a copy of r whose admission decision, attempts
// and checkpoint keep everything but what a clock measured (the instant of a
// check or a start, the budget time a checkpoint carries) and the identity
// an attempt minted: each execution of a launch reads its own.
func withoutAttemptInstants(r *store.Run) *store.Run {
	c := *r
	if c.Checkpoint != nil {
		cp := *c.Checkpoint
		cp.BudgetElapsedNS = 0
		c.Checkpoint = &cp
	}
	if c.Admission != nil {
		admission := *c.Admission
		admission.CheckedAt = time.Time{}
		c.Admission = &admission
	}
	if c.Attempts != nil {
		c.Attempts = append([]store.RunAttempt(nil), c.Attempts...)
		for i := range c.Attempts {
			c.Attempts[i].ID, c.Attempts[i].StartedAt = "", time.Time{}
		}
	}
	return &c
}

// runFieldJSON renders r's field ("Field" or "Field.SubField") as JSON, for
// a report.
func runFieldJSON(r *store.Run, field string) string {
	v := reflect.ValueOf(r).Elem()
	for _, name := range strings.Split(field, ".") {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return "null"
			}
			v = v.Elem()
		}
		v = v.FieldByName(name)
		if !v.IsValid() {
			return "<no field " + field + ">"
		}
	}
	raw, err := json.Marshal(v.Interface())
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(raw)
}
