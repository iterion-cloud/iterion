package server

import (
	"context"
	"time"

	"github.com/iterion-cloud/iterion/pkg/lease"
)

const (
	// agoraRetentionInterval is the pace of the passes: an entry is emptied
	// within the hour that follows its retention.
	agoraRetentionInterval = time.Hour
	// agoraRetentionLeasePace is the lease's renewal and campaign pace.
	agoraRetentionLeasePace = time.Minute
)

// agoraRetentionStarts is the retention's start condition. It asks nothing of
// AgoraEnabled: what the relay took while Agora was on is still emptied in
// time.
func (s *Server) agoraRetentionStarts() bool { return s.agoraRelay != nil }

// runElectedAgoraRetention empties old entries on the one replica that holds
// its lease (ADR-194, §5). A pass is idempotent.
func (s *Server) runElectedAgoraRetention(ctx context.Context) {
	health := s.newLeaseHealth()
	err := lease.Run(ctx, s.leases, lease.Spec{
		Name: leaseAgoraRetention, Owner: s.replicaID, TTL: 3 * agoraRetentionLeasePace, Retry: agoraRetentionLeasePace,
		Info: s.infof, Warn: s.warnf, Health: health,
	}, func(ctx context.Context) {
		ticker := time.NewTicker(agoraRetentionInterval)
		defer ticker.Stop()
		for {
			health.Observe(s.emptyOldAgoraEntries(ctx))
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	if err != nil && ctx.Err() == nil {
		s.warnf("Agora retention: the lease campaign ended: %v — entries keep their content past the retention", err)
	}
}

func (s *Server) emptyOldAgoraEntries(ctx context.Context) lease.PassVerdict {
	var pass lease.Pass
	emptied, err := s.agoraRelay.Sweep(ctx)
	if emptied > 0 {
		s.infof("Agora retention: emptied %d entries", emptied)
	}
	if err != nil {
		s.warnf("Agora retention: %v — the next pass, in %s, goes on", err, agoraRetentionInterval)
		pass.FailedUnlessDone(ctx, err)
	} else {
		pass.SucceededUnlessDone(ctx)
	}
	return pass.Verdict()
}
