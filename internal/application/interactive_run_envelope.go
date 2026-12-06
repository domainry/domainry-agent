package application

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-agent/internal/harness"
)

type interactiveRunAdmissionState interface {
	CreateInteractiveRun(context.Context, agentmodel.AgentInteractiveRun, agentpersistence.AgentInteractiveAuthority, harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error)
}

type interactiveTaskRunAdmissionState interface {
	HandoffTaskRun(context.Context, agentmodel.AgentInteractiveRun, agentpersistence.AgentInteractiveRoute, agentmodel.AgentTaskRun, harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error)
}

func interactiveHarnessRunID(authority agentpersistence.AgentInteractiveAuthority, sessionID, idempotencyKey string) (harness.RunID, error) {
	raw, err := json.Marshal(struct {
		TenantID       string `json:"tenant_id"`
		UserID         string `json:"user_id"`
		RoleKey        string `json:"role_key"`
		SessionID      string `json:"session_id"`
		IdempotencyKey string `json:"idempotency_key"`
	}{TenantID: authority.TenantID, UserID: authority.UserID, RoleKey: authority.RoleKey, SessionID: strings.TrimSpace(sessionID), IdempotencyKey: strings.TrimSpace(idempotencyKey)})
	if err != nil {
		return "", fmt.Errorf("encode Interactive Run identity: %w", err)
	}
	digest := harness.NewDigest(raw)
	return harness.RunID("irun_" + string(digest[:32])), nil
}

func (s *InteractiveExecutionService) compileInteractiveRunEnvelope(ctx context.Context, runID harness.RunID, request InteractiveExecutionRequest, authorization modulehost.InteractiveAuthorization) (harness.RunEnvelope, error) {
	if s == nil || s.runCompiler == nil || s.runner == nil {
		return harness.RunEnvelope{}, unavailable("agent.interactive.run_compiler_unavailable")
	}
	describer, ok := s.runner.(enterpriseinteractive.ModelSnapshotProvider)
	if !ok {
		return harness.RunEnvelope{}, unavailable("agent.interactive.model_snapshot_unavailable")
	}
	model, err := describer.InteractiveModelSnapshot(ctx)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("describe Interactive Model snapshot: %w", err)
	}
	handlerDigest := s.HarnessHandlerDigest()
	if !handlerDigest.Valid() {
		return harness.RunEnvelope{}, unavailable("agent.interactive.harness_handler_registry_unavailable")
	}
	envelope, err := s.runCompiler.Compile(enterpriseinteractive.RunCompileRequest{
		RunID: runID, SessionID: request.SessionID, IdempotencyKey: request.IdempotencyKey, Message: request.Message, Authorization: authorization, Model: model, HandlerDigest: handlerDigest, ReleaseDigest: s.HarnessReleaseDigest(),
	})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("compile Interactive Run: %w", err)
	}
	return envelope, nil
}

func (s *InteractiveExecutionService) HarnessHandlerDigest() harness.Digest {
	if s == nil {
		return ""
	}
	return s.handlerDigest
}

func (s *InteractiveExecutionService) HarnessReleaseDigest() harness.Digest {
	if s == nil || !s.releaseDigest.Valid() {
		return harness.DevelopmentReleaseDigest()
	}
	return s.releaseDigest
}

func (s *InteractiveExecutionService) taskReleaseDigest() harness.Digest {
	if s != nil {
		if provider, ok := s.taskHandlers.(interface{ HarnessReleaseDigest() harness.Digest }); ok {
			if digest := provider.HarnessReleaseDigest(); digest.Valid() {
				return digest
			}
		}
	}
	return s.HarnessReleaseDigest()
}
