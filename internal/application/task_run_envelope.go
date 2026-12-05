package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskRunAdmissionState interface {
	CreateTaskRun(context.Context, agentmodel.AgentTaskRun, harness.RunEnvelope) (agentmodel.AgentTaskRun, bool, error)
}

func (s *TaskExecutionService) compileTaskRunEnvelope(ctx context.Context, request agentsdk.TaskRequest) (harness.RunEnvelope, error) {
	if s == nil || s.runCompiler == nil || s.modelSnapshot == nil {
		return harness.RunEnvelope{}, unavailable("agent.task.run_compiler_unavailable")
	}
	model, err := s.modelSnapshot.TaskModelSnapshot(ctx)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("describe Task Model snapshot: %w", err)
	}
	handlerDigest := s.HarnessHandlerDigest()
	if !handlerDigest.Valid() {
		return harness.RunEnvelope{}, unavailable("agent.task.harness_handler_registry_unavailable")
	}
	envelope, err := s.runCompiler.Compile(enterprisetask.RunCompileRequest{Task: request, Model: model, HandlerDigest: handlerDigest, ReleaseDigest: s.HarnessReleaseDigest()})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Task Run: %w", err)
	}
	return envelope, nil
}

func (s *TaskExecutionService) HarnessHandlerDigest() harness.Digest {
	if s == nil || s.handlerErr != nil {
		return ""
	}
	return s.handlerDigest
}

func (s *TaskExecutionService) HarnessReleaseDigest() harness.Digest {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.releaseDigest
}

func (s *TaskExecutionService) TaskModelSnapshot(ctx context.Context) (harness.SnapshotRef, error) {
	if s == nil || s.modelSnapshot == nil {
		return harness.SnapshotRef{}, unavailable("agent.task.model_snapshot_unavailable")
	}
	return s.modelSnapshot.TaskModelSnapshot(ctx)
}
