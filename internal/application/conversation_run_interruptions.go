package application

import (
	"context"
	"time"

	"github.com/domainry/domainry-foundation/logging"
)

// conversationRunInterruptionRepository is an optional deployment-neutral
// read-side probe. The durable run row remains authoritative; this only closes
// the latency gap between a cancellation committed by another service instance
// and the next lease heartbeat in the instance currently executing the run.
type conversationRunInterruptionRepository interface {
	ConversationRunInterruptions(context.Context, string, map[string]string, map[string]int64) ([]string, error)
}

func (runtime *conversationMaintenanceRuntime) watchConversationRunInterruptions(ctx context.Context, repo conversationRunInterruptionRepository) {
	defer runtime.wg.Done()
	s := runtime.service
	ticker := time.NewTicker(s.options.CancellationPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		owners, fences := s.activeConversationRunLeases()
		if len(fences) == 0 {
			continue
		}
		interrupted, err := repo.ConversationRunInterruptions(ctx, s.runtimeID, owners, fences)
		if err != nil {
			if ctx.Err() == nil {
				logging.RecordFailure(ctx, "conversation_run_interruption_probe_failed", err, logging.Failure{Stage: "conversation_run_interruption_probe", Dependency: "conversation_repository"})
			}
			continue
		}
		s.cancelInterruptedConversationRuns(interrupted, owners, fences)
	}
}

func (s *conversationExecutionUseCases) activeConversationRunLeases() (map[string]string, map[string]int64) {
	return s.runControl.LeaseSnapshot()
}

func (s *conversationExecutionUseCases) cancelInterruptedConversationRuns(ids []string, owners map[string]string, fences map[string]int64) {
	s.runControl.Interrupt(ids, owners, fences, errConversationRunInterrupted)
}
