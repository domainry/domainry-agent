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
	source := s.repositoryCapabilities().core.monitoring
	if source == nil {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent persistence does not expose monitoring facts")
	}
	return source.AgentMonitoringSnapshot(ctx, observedAt)
}

func (s *ConversationService) AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot {
	if s == nil {
		return monitoringmodel.RuntimeSnapshot{}
	}
	s.executionWakeMu.RLock()
	executionBound := s.executionWake != nil
	s.executionWakeMu.RUnlock()
	running := s.maintenance != nil && s.maintenance.Running() && executionBound
	modelConfigured := s.conversationModelByKey("default") != nil
	modelReady := modelConfigured && s.modelAdmissions.ready("default")
	toolsConfigured := s.options.ToolHost != nil
	snapshot := monitoringmodel.RuntimeSnapshot{
		ModelConfigured: modelConfigured,
		ModelReady:      running && modelReady,
		ToolsConfigured: toolsConfigured,
		ToolsReady:      running && modelReady && toolsConfigured,
	}
	if s.executionRuntime != nil {
		snapshot = monitoringmodel.MergeRuntime(snapshot, s.executionRuntime.AgentRuntimeMonitoringSnapshot())
	}
	return snapshot
}

func (s *TaskExecutionService) AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot {
	if s == nil {
		return monitoringmodel.RuntimeSnapshot{}
	}
	s.mu.RLock()
	workerStarted := s.executionWake != nil
	s.mu.RUnlock()
	hostBound, providerConfigured := false, false
	if s.runSource != nil {
		s.runSource.mu.RLock()
		hostBound = s.runSource.host != nil
		providerConfigured = s.runSource.provider != nil
		s.runSource.mu.RUnlock()
	}
	ready := workerStarted && hostBound && providerConfigured
	snapshot := monitoringmodel.RuntimeSnapshot{
		ModelConfigured: providerConfigured,
		ModelReady:      ready,
		ToolsConfigured: hostBound,
		ToolsReady:      ready && hostBound,
	}
	return snapshot
}
