package conversation

import (
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// ToolEffectAdapter is the Enterprise protocol boundary between a catalog
// Tool and the source-neutral Effect Runtime. Concrete Tool identities are
// registration data; the application execution loop never switches on them.
type ToolEffectAdapter interface {
	Compile(harness.EffectID, string, agentsdk.ConversationToolRequest) (harness.EffectRequest, error)
	DecodeRequest(harness.EffectRequest) (agentsdk.ConversationToolRequest, error)
	DecodeResult(harnessports.EffectResult) (agentsdk.ConversationToolResult, error)
}

type ToolEffectAdapterRegistry struct {
	fallback  ToolEffectAdapter
	overrides map[string]ToolEffectAdapter
}

type ToolEffectAdapterRegistration struct {
	ToolKey string
	Adapter ToolEffectAdapter
}

// NewToolEffectAdapterRegistry compiles an immutable lookup table. The
// fallback handles ordinary Tool/Coding Effects, while exceptional protocols
// such as the Code sandbox are explicit Enterprise registrations.
func NewToolEffectAdapterRegistry(fallback ToolEffectAdapter, registrations ...ToolEffectAdapterRegistration) (*ToolEffectAdapterRegistry, error) {
	if fallback == nil {
		return nil, fmt.Errorf("Tool Effect adapter fallback is required")
	}
	overrides := make(map[string]ToolEffectAdapter, len(registrations))
	for index, registration := range registrations {
		key := strings.TrimSpace(registration.ToolKey)
		if key == "" || key != registration.ToolKey || len(key) > 64 || registration.Adapter == nil {
			return nil, fmt.Errorf("Tool Effect adapter registration %d is invalid", index)
		}
		if _, duplicate := overrides[key]; duplicate {
			return nil, fmt.Errorf("Tool Effect adapter %q is registered more than once", key)
		}
		overrides[key] = registration.Adapter
	}
	return &ToolEffectAdapterRegistry{fallback: fallback, overrides: overrides}, nil
}

func (registry *ToolEffectAdapterRegistry) Resolve(toolKey string) (ToolEffectAdapter, error) {
	if registry == nil || registry.fallback == nil {
		return nil, fmt.Errorf("Tool Effect adapter registry is unavailable")
	}
	key := strings.TrimSpace(toolKey)
	if key == "" || key != toolKey {
		return nil, fmt.Errorf("Tool Effect adapter key is invalid")
	}
	if adapter := registry.overrides[key]; adapter != nil {
		return adapter, nil
	}
	return registry.fallback, nil
}

type standardToolEffectAdapter struct{}

func NewStandardToolEffectAdapter() ToolEffectAdapter { return standardToolEffectAdapter{} }

func (standardToolEffectAdapter) Compile(effectID harness.EffectID, idempotencyKey string, request agentsdk.ConversationToolRequest) (harness.EffectRequest, error) {
	return NewToolEffectRequest(effectID, idempotencyKey, request)
}

func (standardToolEffectAdapter) DecodeRequest(effect harness.EffectRequest) (agentsdk.ConversationToolRequest, error) {
	return DecodeToolEffectRequest(effect)
}

func (standardToolEffectAdapter) DecodeResult(result harnessports.EffectResult) (agentsdk.ConversationToolResult, error) {
	return DecodeToolEffectResult(result)
}

type codeToolEffectAdapter struct{}

func NewCodeToolEffectAdapter() ToolEffectAdapter { return codeToolEffectAdapter{} }

func (codeToolEffectAdapter) Compile(effectID harness.EffectID, idempotencyKey string, request agentsdk.ConversationToolRequest) (harness.EffectRequest, error) {
	return NewCodeEffectRequest(effectID, idempotencyKey, request)
}

func (codeToolEffectAdapter) DecodeRequest(effect harness.EffectRequest) (agentsdk.ConversationToolRequest, error) {
	return DecodeCodeEffectRequest(effect)
}

func (codeToolEffectAdapter) DecodeResult(result harnessports.EffectResult) (agentsdk.ConversationToolResult, error) {
	return DecodeCodeEffectResult(result)
}
