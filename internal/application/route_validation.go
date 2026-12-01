package application

import (
	"encoding/json"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
)

func ValidateInteractiveRoute(result agentsdk.RouteResult, candidates []agentsdk.RouteCandidate) (agentsdk.RouteResult, error) {
	allowed := map[string]agentsdk.RouteCandidate{}
	for _, candidate := range candidates {
		key := strings.TrimSpace(candidate.RouteType) + "\x00" + strings.TrimSpace(candidate.TargetKey) + "\x00" + strings.TrimSpace(candidate.Version)
		if strings.TrimSpace(candidate.TargetKey) != "" {
			allowed[key] = candidate
		}
	}
	result.RouteType = strings.TrimSpace(result.RouteType)
	result.TargetKey = strings.TrimSpace(result.TargetKey)
	result.TargetVersion = strings.TrimSpace(result.TargetVersion)
	candidate, ok := allowed[result.RouteType+"\x00"+result.TargetKey+"\x00"+result.TargetVersion]
	if !ok {
		return agentsdk.RouteResult{}, forbidden("agent.router.target_denied")
	}
	switch result.RouteType {
	case agentsdk.AgentRouteInteractiveQuery, agentsdk.AgentRouteTask, agentsdk.AgentRouteWorkflow, agentsdk.AgentRouteProposal:
	default:
		return agentsdk.RouteResult{}, forbidden("agent.router.route_type_denied")
	}
	encoded, err := json.Marshal(result.Input)
	if err != nil || len(encoded) > 64*1024 {
		return agentsdk.RouteResult{}, badRequest("agent.router.input_invalid")
	}
	if err = validateInteractiveRouteInput(result, candidate); err != nil {
		return agentsdk.RouteResult{}, badRequest("agent.router.input_invalid")
	}
	if result.RouteType != agentsdk.AgentRouteInteractiveQuery && strings.TrimSpace(result.IdempotencyKey) == "" {
		return agentsdk.RouteResult{}, badRequest("agent.router.idempotency_required")
	}
	return result, nil
}

func validateInteractiveRouteInput(result agentsdk.RouteResult, candidate agentsdk.RouteCandidate) error {
	switch result.RouteType {
	case agentsdk.AgentRouteTask, agentsdk.AgentRouteWorkflow:
		if candidate.InputSchema == nil {
			if len(result.Input) != 0 {
				return errInteractiveConversationOutputInvalid
			}
			return nil
		}
		return validateInteractiveCandidateJSON(candidate.InputSchema, result.Input)
	case agentsdk.AgentRouteProposal:
		if len(result.Input) != 3 {
			return errInteractiveConversationOutputInvalid
		}
		objectKey, objectOK := result.Input["object_key"].(string)
		recordID, recordOK := result.Input["record_id"].(string)
		data, dataOK := result.Input["data"].(map[string]any)
		if !objectOK || strings.TrimSpace(objectKey) == "" || strings.TrimSpace(objectKey) != strings.TrimSpace(candidate.ObjectKey) ||
			!recordOK || strings.TrimSpace(recordID) == "" || !dataOK || data == nil {
			return errInteractiveConversationOutputInvalid
		}
		if candidate.InputSchema == nil {
			if len(data) != 0 {
				return errInteractiveConversationOutputInvalid
			}
			return nil
		}
		return validateInteractiveCandidateJSON(candidate.InputSchema, data)
	case agentsdk.AgentRouteInteractiveQuery:
		return nil
	default:
		return errInteractiveConversationOutputInvalid
	}
}

func validateInteractiveCandidateJSON(schema map[string]any, input map[string]any) error {
	rawSchema, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	compiled, err := execution.CompileSchema(rawSchema)
	if err != nil {
		return err
	}
	rawInput, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return execution.ValidateJSON(compiled, rawInput)
}
