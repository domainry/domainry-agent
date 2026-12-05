package agent

import (
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const conversationAgentPayloadVersion = 1

// Operational Agent identity/configuration lives in physical columns. This
// payload contains only descriptive/catalog values that are consumed as one
// bounded object and never drive a query, CAS, lease or capacity decision.
type conversationAgentPayload struct {
	PayloadVersion uint32                                    `json:"payload_version"`
	External       *agentsdk.ConversationExternalAgentConfig `json:"external,omitempty"`
	Name           string                                    `json:"name"`
	Description    string                                    `json:"description,omitempty"`
	Instructions   string                                    `json:"instructions"`
	Tools          []string                                  `json:"tools"`
	SkillKeys      []string                                  `json:"skill_keys"`
}

var conversationAgentRecordColumns = []string{
	"link_id", "owner_user_id",
	"agent_enabled", "agent_max_concurrent", "agent_model_key", "agent_reasoning_effort",
	"agent_delegation_execution", "agent_delegation_role_key",
	"agent_definition_key", "agent_definition_version", "agent_definition_digest", "agent_external",
	"revision", "created_at", "updated_at", "payload_json",
}

type conversationAgentRecordScanner interface{ Scan(...any) error }

func conversationAgentPayloadOf(agent agentsdk.ConversationAgent) conversationAgentPayload {
	return conversationAgentPayload{
		PayloadVersion: conversationAgentPayloadVersion,
		External:       agent.External,
		Name:           agent.Name,
		Description:    agent.Description,
		Instructions:   agent.Instructions,
		Tools:          append([]string(nil), agent.Tools...),
		SkillKeys:      append([]string(nil), agent.SkillKeys...),
	}
}

func encodeConversationAgentPayload(agent agentsdk.ConversationAgent) ([]byte, error) {
	raw, err := marshalDurableJSON(conversationAgentPayloadOf(agent))
	if err != nil {
		return nil, fmt.Errorf("encode Conversation Agent %q cold payload: %w", agent.ID, err)
	}
	return raw, nil
}

func scanConversationAgentRecord(scanner conversationAgentRecordScanner, leading ...any) (agentsdk.ConversationAgent, error) {
	var out agentsdk.ConversationAgent
	var createdAt, updatedAt int64
	var external bool
	var raw []byte
	destinations := append(leading,
		&out.ID, &out.OwnerUserID,
		&out.Enabled, &out.MaxConcurrent, &out.ModelKey, &out.ReasoningEffort,
		&out.DelegationExecution, &out.DelegationRoleKey,
		&out.DefinitionKey, &out.DefinitionVersion, &out.DefinitionDigest, &external,
		&out.Revision, &createdAt, &updatedAt, &raw,
	)
	if err := scanner.Scan(destinations...); err != nil {
		return out, err
	}
	var payload conversationAgentPayload
	if err := unmarshalDurableJSON(raw, &payload); err != nil {
		return out, fmt.Errorf("decode Conversation Agent %q cold payload: %w", out.ID, err)
	}
	if payload.PayloadVersion != conversationAgentPayloadVersion || external != (payload.External != nil) ||
		out.ID == "" || out.OwnerUserID == "" || out.Revision < 1 || createdAt <= 0 || updatedAt < createdAt || out.MaxConcurrent < 1 {
		return agentsdk.ConversationAgent{}, conversationError("conflict", "agent_projection_invalid")
	}
	out.External = payload.External
	out.Name, out.Description, out.Instructions = payload.Name, payload.Description, payload.Instructions
	out.Tools, out.SkillKeys = append([]string(nil), payload.Tools...), append([]string(nil), payload.SkillKeys...)
	out.CreatedAt, out.UpdatedAt = time.UnixMilli(createdAt).UTC(), time.UnixMilli(updatedAt).UTC()
	return out, nil
}

func conversationAgentPhysicalValues(agent agentsdk.ConversationAgent) []any {
	return []any{
		agent.ID, agent.OwnerUserID,
		agent.Enabled, agent.MaxConcurrent, agent.ModelKey, agent.ReasoningEffort,
		agent.DelegationExecution, agent.DelegationRoleKey,
		agent.DefinitionKey, agent.DefinitionVersion, agent.DefinitionDigest, agent.External != nil,
		agent.Revision, agent.CreatedAt.UnixMilli(), agent.UpdatedAt.UnixMilli(),
	}
}
