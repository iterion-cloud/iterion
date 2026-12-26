package acp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
)

func TestTitleRequiresAdvertisedExtensionAndAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		cap, reply string
		want       error
		calls      int32
	}{
		{`{}`, `{}`, ErrUnsupported, 0},
		{`{"title":null}`, `{}`, ErrUnsupported, 0},
		{`{"title":true}`, `{}`, ErrUnsupported, 0},
		{`{"title":{}}`, `{}`, ErrProtocol, 1},
		{`{"title":{}}`, `{"title":"Unexpected"}`, ErrProtocol, 1},
		{`{"title":{}}`, `{"title":"Iterion"}`, nil, 1},
	} {
		var calls atomic.Int32
		c, _ := pair(t, func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			switch method {
			case "initialize":
				return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":` + tc.cap + `}}`), nil
			case "session/set_title":
				calls.Add(1)
				if !sameJSON(params, json.RawMessage(`{"sessionId":"s","title":"Iterion"}`)) {
					t.Error("wrong title or session")
				}
				return json.RawMessage(tc.reply), nil
			}
			return baseHandler(ctx, method, params)
		})
		ready(t, c)
		ctx := testContext(t)
		if !errors.Is(c.SetTitle(ctx, "foreign", "Iterion"), ErrUnsupported) || !errors.Is(c.SetTitle(ctx, "s", " "), ErrProtocol) {
			t.Fatal("sent invalid request")
		}
		if err := c.SetTitle(ctx, "s", "Iterion"); !errors.Is(err, tc.want) || calls.Load() != tc.calls {
			t.Fatalf("cap=%s reply=%s err=%v calls=%d", tc.cap, tc.reply, err, calls.Load())
		}
	}
}
