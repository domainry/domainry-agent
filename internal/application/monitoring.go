package application

import (
	"context"
	"fmt"
	"time"

	"github.com/domainry/domainry-agent/internal/monitoringmodel"
)

type agentMonitoringPersistence interface {
	AgentMonitoringSnapshot(context.Context, time.Time) (monitoringmodel.PersistenceSnapshot, error)
}

// AgentMonitoringSnapshot delegates persistence facts through the exact
// repository instance whose queue limits were configured at service startup.
// This prevents Monitoring from observing an unconfigured look-alike store.
func (s *ConversationService) AgentMonitoringSnapshot(ctx context.Context, observedAt time.Time) (monitoringmodel.PersistenceSnapshot, error) {
	if s == nil {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent conversation monitoring source is unavailable")
	}
	source, ok := s.repo.(agentMonitoringPersistence)
	if !ok || source == nil {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent persistence does not expose monitoring facts")
	}
	return source.AgentMonitoringSnapshot(ctx, observedAt)
}

func (s *ConversationService) AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot {
	if s == nil {
		return monitoringmodel.RuntimeSnapshot{}
	}
	running := s.lifetime != nil && s.lifetime.Err() == nil
	modelConfigured := s.model != nil
	toolsConfigured := s.options.ToolHost != nil
	snapshot := monitoringmodel.RuntimeSnapshot{
		WorkerRunning:   running && modelConfigured,
		ModelConfigured: modelConfigured,
		ModelReady:      running && modelConfigured,
		ToolsConfigured: toolsConfigured,
		ToolsReady:      running && modelConfigured && toolsConfigured,
	}
	if snapshot.WorkerRunning {
		snapshot.WorkerSlots = s.options.Workers
	}
	return snapshot
}

func (s *TaskExecutionService) AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot {
	if s == nil {
		return monitoringmodel.RuntimeSnapshot{}
	}
	s.mu.RLock()
	workerStarted := s.cancel != nil
	hostBound := s.host != nil
	providerConfigured := s.provider != nil
	s.mu.RUnlock()
	ready := workerStarted && hostBound && providerConfigured
	snapshot := monitoringmodel.RuntimeSnapshot{
		WorkerRunning:   ready,
		ModelConfigured: providerConfigured,
		ModelReady:      ready,
		ToolsConfigured: hostBound,
		ToolsReady:      ready && hostBound,
	}
	if ready {
		snapshot.WorkerSlots = 1
	}
	return snapshot
}
