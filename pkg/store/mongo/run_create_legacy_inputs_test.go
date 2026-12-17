package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestLegacyInputsRefusalNamesTheInputTheDriverFails: a legacy encoding's
// failure is explained by the input the driver fails to encode alone. A
// number no 64-bit integer or double holds, wherever the input nests it, is
// refused typed ErrRunLaunchPreimage, naming the top-level input; any other
// failure names its input untyped; inputs that each encode leave the
// encoding's own error, an integer text past int64 (a double) included.
func TestLegacyInputsRefusalNamesTheInputTheDriverFails(t *testing.T) {
	t.Parallel()
	encoding := errors.New("the run's encoding failed")
	for _, tc := range []struct {
		name    string
		inputs  map[string]any
		typed   bool
		refusal string
	}{
		{"past a double", map[string]any{"ok": json.Number("1"), "huge": json.Number("1e400")}, true, `run r: input "huge" holds the number 1e400`},
		{"negative, nested", map[string]any{"deep": map[string]any{"a": []any{json.Number("2"), json.Number("-1e400")}}}, true, `input "deep" holds the number -1e400`},
		{"behind a pointer", map[string]any{"p": &[]json.Number{json.Number("1e999")}}, true, `input "p" holds the number 1e999`},
		{"another failure", map[string]any{"a": 1, "nul\x00": 1}, false, `run r: encode input "nul\x00": `},
		{"a uint64 past int64", map[string]any{"a": 1, "u": uint64(math.MaxUint64)}, false, `run r: encode input "u": 18446744073709551615 overflows int64`},
		{"a uintptr", map[string]any{"a": 1, "p": uintptr(5)}, false, `run r: encode input "p": no encoder found for uintptr`},
		{"each encodes", map[string]any{
			"wide": json.Number("123456789012345678901234567890"),
			"max":  json.Number("9223372036854775807"),
			"min":  json.Number("-9223372036854775808"),
			"d":    json.Number("1.5e300"),
			"tiny": json.Number("1e-400"),
			"s":    "1e400",
		}, false, ""},
	} {
		err := legacyInputsRefusal("r", tc.inputs, encoding)
		switch {
		case tc.refusal == "":
			if err != encoding {
				t.Errorf("%s: %v, want the encoding's own error", tc.name, err)
			}
		case errors.Is(err, store.ErrRunLaunchPreimage) != tc.typed || !strings.Contains(err.Error(), tc.refusal):
			t.Errorf("%s: %v, want a refusal stating %q, typed ErrRunLaunchPreimage %v", tc.name, err, tc.refusal, tc.typed)
		}
	}
}

// TestMongoLegacyLaunchBirthRecordsTheInputsItCanHold drives a legacy launch
// birth on Mongo (#4330). Only the inputs the exact codec refuses are read
// through JSON at phase 0, so their siblings keep their BSON type: an int32
// as an int32, a double that holds an integer as a double, an int64 as an
// int64. An input whose reading holds a number no double holds (a *big.Int of
// 10^400, a json.RawMessage of 1e400) is refused at the seal, typed and
// naming the input, and nothing is written. A sibling kept as given that the
// driver cannot encode (a uint64 past int64) is refused at the seal, naming
// it, as the same input is with no refused sibling.
func TestMongoLegacyLaunchBirthRecordsTheInputsItCanHold(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "kinds", WorkflowName: "wf", Inputs: map[string]any{
		"n":    int32(3),
		"f":    2.0,
		"big":  int64(9007199254740993),
		"when": time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		"raw":  json.RawMessage(`[1, 2.5]`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(ctx, s, store.LaunchBirthInvocation{Preimage: p}); err != nil {
		t.Fatalf("the legacy birth of a launch holding a time and a raw message: %v", err)
	}
	stored, err := s.runs.FindOne(ctx, bson.M{"_id": "kinds"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	inputs := stored.Lookup("inputs").Document()
	for name, want := range map[string]bson.Type{
		"n":    bson.TypeInt32,
		"f":    bson.TypeDouble,
		"big":  bson.TypeInt64,
		"when": bson.TypeString,
		"raw":  bson.TypeArray,
	} {
		if got := inputs.Lookup(name).Type; got != want {
			t.Errorf("input %q is stored as %s, want %s", name, got, want)
		}
	}
	raw := inputs.Lookup("raw").Array()
	if a, b := raw.Index(0), raw.Index(1); a.Type != bson.TypeInt64 || b.Type != bson.TypeDouble {
		t.Errorf("the raw message's reading is stored as [%s, %s], want [int64, double]", a.Type, b.Type)
	}

	huge := new(big.Int).Exp(big.NewInt(10), big.NewInt(400), nil)
	for id, in := range map[string]map[string]any{
		"big-int": {"ok": int32(1), "huge": huge},
		"raw-msg": {"ok": int32(1), "huge": json.RawMessage(`{"a": [1e400]}`)},
	} {
		p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf", Inputs: in})
		if err != nil {
			t.Fatalf("%s: phase 0 refuses an input a legacy JSON record holds: %v", id, err)
		}
		_, err = store.PrepareRunInvocation(ctx, s, store.LaunchBirthInvocation{Preimage: p})
		if !errors.Is(err, store.ErrRunLaunchPreimage) || !strings.Contains(err.Error(), `input "huge"`) || strings.Contains(err.Error(), "ParseFloat") {
			t.Errorf("%s: the legacy birth = %v, want ErrRunLaunchPreimage naming input \"huge\", not the driver's ParseFloat", id, err)
		}
		requireNoMongoRun(t, s, id)
	}

	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	refusals := map[string]string{}
	for id, in := range map[string]map[string]any{
		"u64-time":  {"u": uint64(math.MaxUint64), "when": when},
		"u64-alone": {"u": uint64(math.MaxUint64)},
	} {
		p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf", Inputs: in})
		if err != nil {
			t.Fatalf("%s: phase 0: %v", id, err)
		}
		_, err = store.PrepareRunInvocation(ctx, s, store.LaunchBirthInvocation{Preimage: p})
		if err == nil || !strings.Contains(err.Error(), `encode input "u": 18446744073709551615 overflows int64`) {
			t.Errorf("%s: the legacy birth = %v, want the seal's refusal naming input \"u\"", id, err)
		} else {
			refusals[id] = strings.Replace(err.Error(), id, "<id>", 1)
		}
		requireNoMongoRun(t, s, id)
	}
	if a, b := refusals["u64-time"], refusals["u64-alone"]; a != b {
		t.Errorf("a refused sibling changes the seal's refusal of a uint64 past int64: %q with it, %q without", a, b)
	}
}

// TestACancelledLegacySealIsNoInputRefusal: a legacy seal whose context is
// cancelled reports the cancellation, whatever its inputs hold (#4412): an
// input the driver cannot encode (a uint64 past int64), beside a refused
// input or alone, is not named as the seal's refusal. No Mongo is read: the
// seal encodes before any write.
func TestACancelledLegacySealIsNoInputRefusal(t *testing.T) {
	t.Parallel()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	for id, inputs := range map[string]map[string]any{
		"u64-time":  {"u": uint64(math.MaxUint64), "when": when},
		"u64-alone": {"u": uint64(math.MaxUint64)},
		"encodes":   {"ok": int32(1)},
	} {
		p, err := store.FreezeRunLaunch(t.Context(), &store.Run{ID: id, WorkflowName: "wf", Inputs: inputs})
		if err != nil {
			t.Fatalf("%s: phase 0: %v", id, err)
		}
		res, err := store.ResolveLaunchBirth(t.Context(), fs, p, store.RunStatusQueued)
		if err != nil {
			t.Fatal(err)
		}
		if res.Format() != store.LegacyValueFormat {
			t.Fatalf("%s: the birth resolves format %d, want the legacy format", id, res.Format())
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		birth, born, err := (&Store{}).sealResolvedLaunch(ctx, p, res, false)
		if birth != nil || born != nil || !errors.Is(err, context.Canceled) || strings.Contains(fmt.Sprint(err), "encode input") {
			t.Errorf("%s: the cancelled legacy seal = %v, %v, %v, want context.Canceled and no input named", id, birth, born, err)
		}
	}
}

// TestMongoLegacyBirthHoldsNoInputNestedDeeperThanJSONReads: phase 0 refuses
// an input the exact codec copies when encoding/json writes it nested deeper
// than its reader reads back (10000 levels), beside a refused input (#4412);
// a legacy BSON record holds no such input either. The server refuses a
// document nested past 180 levels, so with no refused sibling phase 0 keeps
// the input as given and the Mongo legacy birth refuses it for its nesting,
// writing nothing, as it refuses an input nested 200 deep and holds one
// nested 150 deep.
func TestMongoLegacyBirthHoldsNoInputNestedDeeperThanJSONReads(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	nested := func(depth int) any {
		var v any = int32(1)
		for range depth {
			v = []any{v}
		}
		return v
	}
	// {"deep": ...} adds one level: encoding/json reads 10000 levels back.
	for id, depth := range map[string]int{"held": 150, "shallow": 200, "json-refused": 10000} {
		p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf", Inputs: map[string]any{"deep": nested(depth)}})
		if err != nil {
			t.Fatalf("%s: phase 0 of an input the exact codec copies: %v", id, err)
		}
		_, err = store.PrepareRunInvocation(ctx, s, store.LaunchBirthInvocation{Preimage: p})
		if id == "held" {
			if err != nil {
				t.Fatalf("the Mongo legacy birth of an input nested %d deep: %v", depth, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "nest") {
			t.Errorf("%s: the Mongo legacy birth of an input nested %d deep = %v, want the server's refusal of its nesting", id, depth, err)
		}
		requireNoMongoRun(t, s, id)
	}
}
