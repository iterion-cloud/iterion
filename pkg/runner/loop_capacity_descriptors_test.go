package runner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A lost place parks the run with a text every member of its team reads
// (run.error, the timeline): the capped key's fingerprint never enters it.
// The run_retry_scheduled event names the key under
// credroute.EventKeyFingerprint alone, the one key the read side drops for
// whoever does not administer the key. Red when the park's text formats the
// hold's subject, or the event carries it under another key.
func TestCapacityPickup_LostPlaceKeepsTheKeyFingerprintOutOfTheText(t *testing.T) {
	f := newGuardFixture(t, "cap-lost-descriptor", store.FailureInterrupted, store.ContinuationRedeliveryPending)
	f.msg.PublishedAtRFC = time.Now().UTC().Add(time.Millisecond).Format(time.RFC3339Nano)
	f.evict(t)
	if _, out, proceed := f.pickup(t, 2); proceed || out.action != actionAck {
		t.Fatalf("pickup: proceed=%v action=%v, want parked and acked", proceed, out.action)
	}
	run := f.load(t)
	if run.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("run %s/%s, want parked on CRED_SLOT_WAIT", run.Status, run.FailureCode)
	}
	if strings.Contains(run.Error, capFP) {
		t.Errorf("run.Error = %q carries the capped key's fingerprint %q", run.Error, capFP)
	}
	scheduled := 0
	err := f.fs.ScanEvents(idCtx(), f.msg.RunID, func(evt *store.Event) bool {
		for k, v := range evt.Data {
			if k == credroute.EventKeyFingerprint {
				continue
			}
			if s := fmt.Sprint(v); strings.Contains(s, capFP) {
				t.Errorf("%s.data.%s = %q carries the capped key's fingerprint outside %s", evt.Type, k, s, credroute.EventKeyFingerprint)
			}
		}
		if evt.Type == store.EventRunRetryScheduled {
			scheduled++
			if got, _ := evt.Data[credroute.EventKeyFingerprint].(string); got != capFP {
				t.Errorf("run_retry_scheduled.data.%s = %q, want the lost key %q for its administrators", credroute.EventKeyFingerprint, got, capFP)
			}
		}
		return true
	})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if scheduled != 1 {
		t.Fatalf("run_retry_scheduled events = %d, want 1", scheduled)
	}
}
