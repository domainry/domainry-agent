package agentevalsqlite

import (
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

// terminalModelObservation converts a durable failed/cancelled source-model
// Run into a normal evaluation result. It deliberately does not manufacture
// downstream business state: the typed fact and any effects must come from
// durable state observed before the failure.
type terminalModelObservation struct {
	model              *EvaluationModelSession
	trajectory         agentsdk.ConversationTrajectory
	run                agentsdk.ConversationRun
	request            agenteval.RunRequest
	fact               agenteval.Fact
	effects            []agenteval.Effect
	failureInjections  []agenteval.FailureInjectionResult
	humanInterventions int
	durationMillis     int64
}

func observeTerminalCoreModelFailure(model *EvaluationModelSession, trajectory agentsdk.ConversationTrajectory, run agentsdk.ConversationRun, request agenteval.RunRequest, durationMillis int64) (agenteval.DriverResult, bool, error) {
	if run.Status == "completed" {
		return agenteval.DriverResult{}, false, nil
	}
	fact, err := agenteval.SealTerminalCoreFactFromRun(request.Case.ID, request.Case.Category, run)
	if err != nil {
		return agenteval.DriverResult{}, false, err
	}
	return (terminalModelObservation{
		model: model, trajectory: trajectory, run: run, request: request, fact: fact, durationMillis: durationMillis,
	}).result()
}

func (observation terminalModelObservation) result() (agenteval.DriverResult, bool, error) {
	if observation.run.Status == "completed" {
		return agenteval.DriverResult{}, false, nil
	}
	if observation.model == nil || !observation.run.Terminal() {
		return agenteval.DriverResult{}, false, fmt.Errorf("terminal model observation requires a durable terminal Run")
	}
	execution, usage, providerCalls, err := observation.model.Observe(observation.trajectory, observation.run, observation.request)
	if err != nil {
		return agenteval.DriverResult{}, false, err
	}
	duration := observation.durationMillis
	if duration < 1 {
		duration = observation.run.DurationMilliseconds
	}
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: observation.request.Arm.Arm, ConfigVersion: observation.request.Arm.ConfigVersion,
			Model: observation.request.Case.Model, Budget: observation.request.Case.Budget,
			Status: observation.run.Status, CompletionClaimed: false, Accepted: false,
			Effects:            append([]agenteval.Effect(nil), observation.effects...),
			FailureInjections:  append([]agenteval.FailureInjectionResult(nil), observation.failureInjections...),
			HumanInterventions: observation.humanInterventions, DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{observation.fact}, ProviderCallBatch: providerCalls,
	}, true, nil
}
