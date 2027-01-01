package store

import "time"

// An event's Data holds strings, numbers, booleans, nil, map[string]any and
// []any, the shapes its JSON decodes to. Two typed lists pass beside them,
// []string and []map[string]any, which the secret redaction walks and the exact
// value format encodes; and two values of the store's own, which the event
// profile writes in its control (profileEventControl): the RunAttempt of a run
// attempt and the written_at instant of an artifact. Any other Go type is a
// value the exact format refuses (a struct, a value with its own codec such as
// a time.Time or a json.RawMessage). The builders below give the store's types
// the JSON form, with the keys and texts their JSON encoding has.

// eventInstant is t as an event carries it: the text time.Time encodes to in
// JSON, nil for an instant that has not come.
func eventInstant(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format(time.RFC3339Nano)
}

// InteractionTurnsEventData is a review dialogue as an event carries it, nil
// for no dialogue.
func InteractionTurnsEventData(turns []InteractionTurn) []any {
	if turns == nil {
		return nil
	}
	out := make([]any, 0, len(turns))
	for _, t := range turns {
		turn := map[string]any{"role": t.Role, "at": eventInstant(&t.At)}
		if t.Content != "" {
			turn["content"] = t.Content
		}
		if len(t.Verdict) > 0 {
			turn["verdict"] = t.Verdict
		}
		out = append(out, turn)
	}
	return out
}
