package model

import (
	"encoding/json"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// Model-hidden fields are a trusted output-schema annotation, not a model
// argument. Durable receipts and frozen messages remain byte-identical for
// evidence validation and result references; only provider serialization omits
// server-only metadata. The exact same projection is used for byte sizing.
func projectModelToolContent(content string, definition agentsdk.ConversationToolDefinition) (string, error) {
	var schema struct {
		Hidden []string `json:"x-agent-model-hidden"`
	}
	if json.Unmarshal(definition.OutputSchema, &schema) != nil || len(schema.Hidden) == 0 {
		return content, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &envelope); err != nil {
		return "", fmt.Errorf("invalid tool result envelope: %w", err)
	}
	raw, exists := envelope["content"]
	if !exists {
		return content, nil
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("invalid tool result content: %w", err)
	}
	if result == nil {
		return content, nil
	}
	for _, key := range schema.Hidden {
		delete(result, key)
	}
	projected, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("encode projected tool result content: %w", err)
	}
	envelope["content"] = projected

	// The durable tool result is content-addressed. Once server-only fields are
	// removed, retaining its original _context manifest would make the payload
	// digest false. Freeze a provider-only child instead so the model receives
	// an internally consistent projection and the durable parent stays intact.
	parent, err := agentharness.DecodeContextDataFragment([]byte(content))
	if err != nil {
		return "", fmt.Errorf("validate projected tool result parent: %w", err)
	}
	delete(envelope, "_context")
	payloadRaw, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("encode projected tool result payload: %w", err)
	}
	payloadDigest := agentharness.NewDigest(payloadRaw)
	identity := agentharness.NewDigest([]byte(string(parent.Digest()) + "\x00" + string(payloadDigest)))
	fragment, err := agentharness.DeriveContextFragment(agentharness.ContextFragmentSpec{
		ID:          agentharness.FragmentID("model-projection-" + string(identity)[:32]),
		Kind:        parent.Kind(),
		Trust:       parent.Trust(),
		ScopeDigest: parent.ScopeDigest(),
		ExpiresAt:   parent.ExpiresAt(),
		Origin: agentharness.ContextOrigin{
			Class:    parent.Origin().Class,
			Locator:  "provider-model-projection:" + string(parent.Digest()),
			Revision: string(payloadDigest),
			Digest:   payloadDigest,
		},
	}, envelope, []agentharness.ContextFragment{parent})
	if err != nil {
		return "", fmt.Errorf("freeze projected tool result: %w", err)
	}
	projectedEnvelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		return "", fmt.Errorf("create projected tool result envelope: %w", err)
	}
	encoded, err := json.Marshal(projectedEnvelope)
	if err != nil {
		return "", fmt.Errorf("encode projected tool result envelope: %w", err)
	}
	return string(encoded), nil
}
