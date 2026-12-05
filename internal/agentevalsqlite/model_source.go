package agentevalsqlite

import (
	"context"
	"errors"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

// ExternalModelFactory creates one production model boundary per evaluation
// run. A model instance is never shared across cases or arms, so recorder
// state, Provider continuation state and failure injection remain isolated.
type ExternalModelFactory interface {
	NewEvaluationModel(context.Context, agenteval.RunRequest) (agentsdk.ConversationModel, error)
}

type ExternalModelFactoryFunc func(context.Context, agenteval.RunRequest) (agentsdk.ConversationModel, error)

func (fn ExternalModelFactoryFunc) NewEvaluationModel(ctx context.Context, request agenteval.RunRequest) (agentsdk.ConversationModel, error) {
	if fn == nil {
		return nil, fmt.Errorf("external evaluation model factory is nil")
	}
	return fn(ctx, request)
}

// EvaluationModelSource owns the policy for simulated versus external model
// execution. Adapters provide their deterministic model only as the simulated
// implementation; an external source replaces it at the complete production
// model boundary and records the Provider calls.
type EvaluationModelSource struct {
	external ExternalModelFactory
}

func NewSimulatedEvaluationModelSource() *EvaluationModelSource {
	return &EvaluationModelSource{}
}

func NewExternalEvaluationModelSource(factory ExternalModelFactory) (*EvaluationModelSource, error) {
	if factory == nil {
		return nil, fmt.Errorf("external evaluation model factory is required")
	}
	return &EvaluationModelSource{external: factory}, nil
}

type EvaluationModelSession struct {
	model    agentsdk.ConversationModel
	recorder *agenteval.ExternalProviderRecorder
}

func (source *EvaluationModelSource) Open(ctx context.Context, request agenteval.RunRequest, simulated agentsdk.ConversationModel) (*EvaluationModelSession, error) {
	model, err := source.Resolve(ctx, request, simulated)
	if err != nil {
		return nil, err
	}
	if source.external == nil {
		return &EvaluationModelSession{model: model}, nil
	}
	recorder, err := agenteval.NewExternalProviderRecorder(model)
	if err != nil {
		return nil, fmt.Errorf("record external evaluation model for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err)
	}
	return &EvaluationModelSession{model: recorder, recorder: recorder}, nil
}

// Resolve returns the concrete model descriptor boundary for an evaluation
// run without attaching a Provider-call recorder. Seed adapters use it to
// freeze the same capabilities and default reasoning effort that Run will
// register later, while making no model request and collecting no fake usage.
func (source *EvaluationModelSource) Resolve(ctx context.Context, request agenteval.RunRequest, simulated agentsdk.ConversationModel) (agentsdk.ConversationModel, error) {
	if source == nil {
		return nil, fmt.Errorf("evaluation model source is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source.external == nil {
		if simulated == nil {
			return nil, fmt.Errorf("simulated evaluation model is required")
		}
		return simulated, nil
	}
	base, err := source.external.NewEvaluationModel(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("create external evaluation model for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err)
	}
	want := request.Case.Model
	identified, ok := base.(interface {
		ConversationModelIdentity() agentsdk.ConversationModelIdentity
	})
	if !ok {
		return nil, fmt.Errorf("external evaluation model for case %s arm %s has no identity", request.Case.ID, request.Arm.Arm)
	}
	got := identified.ConversationModelIdentity()
	if got.Provider != want.Provider || got.Protocol != want.Protocol || got.Model != want.Model || got.Fingerprint != want.Fingerprint {
		return nil, fmt.Errorf("external evaluation model for case %s arm %s drifted from the frozen model identity", request.Case.ID, request.Arm.Arm)
	}
	return base, nil
}

func (session *EvaluationModelSession) Model() agentsdk.ConversationModel {
	if session == nil {
		return nil
	}
	return session.model
}

func (session *EvaluationModelSession) External() bool {
	return session != nil && session.recorder != nil
}

// AttachFailureEvidence must run after the workflow worker has stopped. It
// keeps the original error chain and attaches only a complete, redacted batch
// when Provider calls actually occurred; it never manufactures Run usage.
func (session *EvaluationModelSession) AttachFailureEvidence(request agenteval.RunRequest, cause error) error {
	if cause == nil || session == nil || session.recorder == nil {
		return cause
	}
	batch, found, err := session.recorder.BatchIfRecorded(agenteval.ExternalProviderCallScope{
		SuiteID: request.SuiteID, Split: request.Split, Repeat: request.Repeat, CaseID: request.Case.ID, Arm: request.Arm.Arm,
		Workload: agenteval.ProviderWorkloadExecution,
	})
	if err != nil {
		return errors.Join(cause, fmt.Errorf("snapshot interrupted external Provider calls for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err))
	}
	if !found {
		return cause
	}
	failure, err := agenteval.NewInterruptedRunProviderCallError(cause, batch)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("attach interrupted external Provider calls for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err))
	}
	return failure
}

func (session *EvaluationModelSession) Observe(trajectory agentsdk.ConversationTrajectory, run agentsdk.ConversationRun, request agenteval.RunRequest) (agenteval.ExecutionEvidence, agenteval.Usage, *agenteval.ExternalProviderCallBatch, error) {
	if session == nil || session.model == nil {
		return agenteval.ExecutionEvidence{}, agenteval.Usage{}, nil, fmt.Errorf("evaluation model session is incomplete")
	}
	if session.recorder == nil {
		execution, usage, err := agenteval.IsolatedEffectObservation(trajectory, run, agenteval.SimulatedProviderCallSource())
		return execution, usage, nil, err
	}
	batch, err := session.recorder.Batch(agenteval.ExternalProviderCallScope{
		SuiteID: request.SuiteID, Split: request.Split, Repeat: request.Repeat, CaseID: request.Case.ID, Arm: request.Arm.Arm,
		Workload: agenteval.ProviderWorkloadExecution,
	})
	if err != nil {
		return agenteval.ExecutionEvidence{}, agenteval.Usage{}, nil, fmt.Errorf("freeze external Provider calls for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err)
	}
	source, err := batch.Source()
	if err != nil {
		return agenteval.ExecutionEvidence{}, agenteval.Usage{}, nil, fmt.Errorf("bind external Provider calls for case %s arm %s: %w", request.Case.ID, request.Arm.Arm, err)
	}
	execution, usage, err := agenteval.IsolatedEffectObservation(trajectory, run, source)
	if err != nil {
		return agenteval.ExecutionEvidence{}, agenteval.Usage{}, nil, err
	}
	return execution, usage, &batch, nil
}
