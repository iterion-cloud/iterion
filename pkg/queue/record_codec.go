package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/recordcodec"
	"github.com/iterion-cloud/iterion/pkg/store"
)

var exactRunMessageCodec = sync.OnceValues(func() (*recordcodec.Plan, error) {
	return recordcodec.Compile(reflect.TypeFor[RunMessage](), "Vars", "Resume/Answers", "Resume/HostInputs")
})

// ExactRunMessageCodec is the codec of an ExactSchemaVersion message: Vars
// and the resume's Answers and HostInputs ride as exact-value frames, every
// other field as ordinary JSON. EncodeRunMessage and DecodeRunMessage apply
// it by version; no other wire version uses it.
func ExactRunMessageCodec() (recordcodec.Codec, error) { return exactRunMessageCodec() }

// EncodeRunMessage writes m as its version's wire bytes, DecodeRunMessage's
// twin: an ExactSchemaVersion message through ExactRunMessageCodec, an older
// one through encoding/json, byte for byte what json.Marshal writes. It does
// not validate m.
func EncodeRunMessage(ctx context.Context, m *RunMessage) ([]byte, error) {
	if m == nil {
		return nil, fmt.Errorf("queue: nil RunMessage")
	}
	if m.V < ExactSchemaVersion {
		return json.Marshal(m)
	}
	codec, err := ExactRunMessageCodec()
	if err != nil {
		return nil, fmt.Errorf("queue: the v%d codec: %w", m.V, err)
	}
	body, err := codec.EncodeJSON(ctx, m)
	if err != nil {
		return nil, fmt.Errorf("queue: encode the v%d message of run %s: %w", m.V, m.RunID, err)
	}
	return body, nil
}

// DecodeRunMessage reads a RunMessage from its wire bytes and validates it
// (RunMessage.Validate). The version is read first and picks the codec
// before any other field is read: a version outside [MinSchemaVersion,
// MaxSchemaVersion] is ErrSchemaVersion whatever the rest of the payload
// holds, so a release build never decodes an ExactSchemaVersion message; an
// ExactSchemaVersion message reads through ExactRunMessageCodec, an older one
// through encoding/json. Any other failure does not wrap ErrSchemaVersion.
//
// An ExactSchemaVersion message's payload values come back in the value
// class of the run its header names: exact for an Exact run (a number is a
// json.Number holding its lexeme), and for a legacy run the class
// encoding/json gives them on every older version, so a legacy run executes
// the values it always did.
func DecodeRunMessage(ctx context.Context, data []byte) (*RunMessage, error) {
	var head struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("queue: decode: %w", err)
	}
	if err := checkSchemaWindow(head.V); err != nil {
		return nil, err
	}
	var msg RunMessage
	if head.V < ExactSchemaVersion {
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, fmt.Errorf("queue: decode: %w", err)
		}
		if err := msg.Validate(); err != nil {
			return nil, err
		}
		return &msg, nil
	}
	codec, err := ExactRunMessageCodec()
	if err != nil {
		return nil, fmt.Errorf("queue: the v%d codec: %w", head.V, err)
	}
	if err := codec.DecodeJSON(ctx, data, &msg); err != nil {
		return nil, fmt.Errorf("queue: decode a v%d message: %w", head.V, err)
	}
	if msg.V != head.V {
		return nil, fmt.Errorf("queue: decode: the payload reads as v%d and decodes as v%d", head.V, msg.V)
	}
	if err := msg.Validate(); err != nil {
		return nil, err
	}
	format, err := store.NormalizeValueFormat(int(msg.RunData.Format))
	if err != nil {
		return nil, fmt.Errorf("queue: run %s: %w", msg.RunID, err)
	}
	if format == store.LegacyValueFormat {
		if err := msg.toLegacyValueClass(); err != nil {
			return nil, fmt.Errorf("queue: run %s names the legacy value format: %w", msg.RunID, err)
		}
	}
	return &msg, nil
}

// toLegacyValueClass puts m's payload values, read from exact frames, in the
// class encoding/json gives them: float64 numbers, base64 text for bytes.
func (m *RunMessage) toLegacyValueClass() error {
	var err error
	if m.Vars, err = legacyValueClass(m.Vars); err != nil {
		return fmt.Errorf("vars: %w", err)
	}
	if m.Resume == nil {
		return nil
	}
	if m.Resume.Answers, err = legacyValueClass(m.Resume.Answers); err != nil {
		return fmt.Errorf("resume answers: %w", err)
	}
	if m.Resume.HostInputs, err = legacyValueClass(m.Resume.HostInputs); err != nil {
		return fmt.Errorf("resume host inputs: %w", err)
	}
	return nil
}

// legacyValueClass returns values as encoding/json decodes them from the
// JSON they encode to. A number a float64 cannot hold is an error, as it is
// on every older version.
func legacyValueClass(values map[string]any) (map[string]any, error) {
	if values == nil {
		return nil, nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
