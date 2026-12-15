package store

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/recordcodec"
)

// RunFieldDifference names one classified field (runFieldPhases) on which two
// runs differ: a Run field by its Go name, or a sub-field of a split field as
// "Field.SubField". Launch says the field belongs to the immutable launch
// projection (ADR-181 D3).
type RunFieldDifference struct {
	Field  string
	Launch bool
}

// RunFieldDifferences lists the fields on which a and b differ, in the
// declaration order of Run, a split field by its sub-fields in their own
// order. Two values are equal when the exact run codec encodes them alike:
// Inputs as the codec owns its values, every other field as encoding/json
// writes it, its omitempty included, so a value a store round-tripped
// compares equal to the value it was born from. A field JSON omits compares
// with reflect.DeepEqual. A nil split field reads as its zero sub-fields.
//
// Two runs that hold one inputs map (the same map, not two equal ones) hold
// equal inputs, which are then never encoded: a launch compared with the
// engine's stamp of it (runtime's LaunchPreimage) reads no input, so the
// launch's inputs are read at phase 0 alone (FreezeRunLaunch), the one
// reading that knows a legacy birth stores what the exact codec refuses.
//
// It is the comparison the engine's post-birth stamp of an Exact run makes
// (pkg/runtime), over the classification this package owns.
func RunFieldDifferences(ctx context.Context, a, b *Run) ([]RunFieldDifference, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if a == nil || b == nil {
		return nil, fmt.Errorf("%w: compare a run with no run", ErrRunLaunchPreimage)
	}
	leaves, err := runFieldLeaves()
	if err != nil {
		return nil, err
	}
	codec, err := ExactRecordCodec(ExactRun)
	if err != nil {
		return nil, err
	}
	va, vb := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	shared := sharesInputs(a, b)
	if !shared {
		same, err := sameRunEncoding(ctx, codec, a, b)
		if err != nil {
			return nil, fmt.Errorf("compare run %s: %w", a.ID, err)
		}
		if same {
			for _, leaf := range leaves {
				if leaf.unencoded && !reflect.DeepEqual(va.Field(leaf.index).Interface(), vb.Field(leaf.index).Interface()) {
					same = false
					break
				}
			}
			if same {
				return nil, nil
			}
		}
	}
	var out []RunFieldDifference
	for _, leaf := range leaves {
		var same bool
		if shared && leaf.name == "Inputs" {
			continue
		}
		if leaf.unencoded {
			same = reflect.DeepEqual(va.Field(leaf.index).Interface(), vb.Field(leaf.index).Interface())
		} else if same, err = sameRunEncoding(ctx, codec, leaf.only(va), leaf.only(vb)); err != nil {
			return nil, fmt.Errorf("compare field %s of run %s: %w", leaf.name, a.ID, err)
		}
		if !same {
			out = append(out, RunFieldDifference{Field: leaf.name, Launch: leaf.phase == launchField})
		}
	}
	return out, nil
}

// LaunchProjectionFields names the fields of the immutable launch projection,
// in the order RunFieldDifferences reports them: each launch field of
// runFieldPhases, and each launch sub-field of a split field as
// "Field.SubField".
func LaunchProjectionFields() ([]string, error) {
	leaves, err := runFieldLeaves()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, leaf := range leaves {
		if leaf.phase == launchField {
			out = append(out, leaf.name)
		}
	}
	return out, nil
}

// runFieldLeaf is one compared field of Run: a field of a single phase, or
// one sub-field of a split field.
type runFieldLeaf struct {
	name  string
	phase runFieldPhase
	index int
	// sub is the sub-field's index in the split field's struct, -1 for a
	// field of a single phase.
	sub int
	// unencoded marks a field JSON omits (json:"-").
	unencoded bool
}

// runFieldLeaves walks Run in declaration order, once per process. A field
// runFieldPhases does not classify is an error;
// TestEveryRunFieldIsClassified holds the table to the type.
var runFieldLeaves = sync.OnceValues(func() ([]runFieldLeaf, error) {
	t := reflect.TypeFor[Run]()
	var out []runFieldLeaf
	for i := range t.NumField() {
		f := t.Field(i)
		phase, ok := runFieldPhases[f.Name]
		if !ok {
			return nil, fmt.Errorf("store: Run.%s is not classified in runFieldPhases", f.Name)
		}
		if phase != splitField {
			out = append(out, runFieldLeaf{name: f.Name, phase: phase, index: i, sub: -1, unencoded: f.Tag.Get("json") == "-"})
			continue
		}
		st := f.Type
		if st.Kind() == reflect.Pointer {
			st = st.Elem()
		}
		for j := range st.NumField() {
			name := f.Name + "." + st.Field(j).Name
			sp, ok := runFieldPhases[name]
			if !ok {
				return nil, fmt.Errorf("store: Run.%s is not classified in runFieldPhases", name)
			}
			out = append(out, runFieldLeaf{name: name, phase: sp, index: i, sub: j})
		}
	}
	return out, nil
})

// only returns a new run holding v's value of the leaf and nothing else. A
// sub-field is held in a fresh split value, which a nil split field leaves
// zero.
func (l runFieldLeaf) only(v reflect.Value) *Run {
	out := &Run{}
	dst := reflect.ValueOf(out).Elem().Field(l.index)
	src := v.Field(l.index)
	if l.sub < 0 {
		dst.Set(src)
		return out
	}
	if src.Kind() != reflect.Pointer {
		dst.Field(l.sub).Set(src.Field(l.sub))
		return out
	}
	split := reflect.New(src.Type().Elem())
	if !src.IsNil() {
		split.Elem().Field(l.sub).Set(src.Elem().Field(l.sub))
	}
	dst.Set(split)
	return out
}

// sharesInputs reports whether a and b hold one inputs map: the same
// non-nil map, which is equal to itself whatever it holds.
func sharesInputs(a, b *Run) bool {
	return a.Inputs != nil && reflect.ValueOf(a.Inputs).UnsafePointer() == reflect.ValueOf(b.Inputs).UnsafePointer()
}

// sameRunEncoding reports whether the exact run codec encodes a and b alike.
func sameRunEncoding(ctx context.Context, codec recordcodec.Codec, a, b *Run) (bool, error) {
	ea, err := codec.EncodeJSON(ctx, a)
	if err != nil {
		return false, err
	}
	eb, err := codec.EncodeJSON(ctx, b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ea, eb), nil
}
