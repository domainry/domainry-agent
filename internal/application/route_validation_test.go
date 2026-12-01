package application

import (
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestValidateInteractiveRouteEnforcesCandidateInputContract(t *testing.T) {
	dataSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"amount": map[string]any{"type": "integer", "minimum": 1}},
		"required":   []any{"amount"}, "additionalProperties": false,
	}
	tests := []struct {
		name      string
		candidate agentsdk.RouteCandidate
		input     map[string]any
		valid     bool
	}{
		{
			name: "proposal wrapper", valid: true,
			candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", InputSchema: dataSchema},
			input:     map[string]any{"object_key": "quota_account", "record_id": "account-one", "data": map[string]any{"amount": 250}},
		},
		{
			name:      "proposal top level business field",
			candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", InputSchema: dataSchema},
			input:     map[string]any{"object_key": "quota_account", "record_id": "account-one", "amount": 250},
		},
		{
			name:      "proposal wrong object",
			candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", InputSchema: dataSchema},
			input:     map[string]any{"object_key": "other", "record_id": "account-one", "data": map[string]any{"amount": 250}},
		},
		{
			name:      "proposal invalid data",
			candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", InputSchema: dataSchema},
			input:     map[string]any{"object_key": "quota_account", "record_id": "account-one", "data": map[string]any{"amount": "250"}},
		},
		{
			name: "task input", valid: true,
			candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteTask, TargetKey: "vendor.review", Version: "v1", InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"reference": map[string]any{"type": "string"}}, "required": []any{"reference"}, "additionalProperties": false,
			}},
			input: map[string]any{"reference": "VND-318"},
		},
		{
			name: "task unknown input",
			candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteTask, TargetKey: "vendor.review", Version: "v1", InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"reference": map[string]any{"type": "string"}}, "required": []any{"reference"}, "additionalProperties": false,
			}},
			input: map[string]any{"record_id": "VND-318"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := ValidateInteractiveRoute(agentsdk.RouteResult{
				RouteType: test.candidate.RouteType, TargetKey: test.candidate.TargetKey, TargetVersion: test.candidate.Version,
				Input: test.input, IdempotencyKey: "request-one",
			}, []agentsdk.RouteCandidate{test.candidate})
			if test.valid && err != nil {
				t.Fatalf("valid route rejected: %v", err)
			}
			if !test.valid && err == nil {
				t.Fatalf("invalid route accepted: %#v", result)
			}
		})
	}
}
