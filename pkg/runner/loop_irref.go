package runner

import (
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// outOfBandIRError is a failure to load a message's out-of-band IR as the
// run shows it. Its text — which reaches the run's pre-engine refusal, its
// error and the DLQ park — names the IR content id with its nonce redacted
// (store.RedactIRContentNonces): the nonce keeps the id unguessable, so a
// reader of the run cannot name a run after it. The operator log keeps the
// full key. errors.Is and errors.As still reach err.
func outOfBandIRError(msg *queue.RunMessage, logger *iterlog.Logger, err error) error {
	logger.Error("runner: run %s: out-of-band IR %s: %v", msg.RunID, msg.IRRef.StorageKey, err)
	return store.RedactIRContentNonceErr(err)
}
