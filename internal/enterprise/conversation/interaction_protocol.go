package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

var (
	ErrInteractionRegistryInvalid = errors.New("conversation interaction registry invalid")
	ErrInteractionContractChanged = errors.New("conversation interaction contract changed")
	ErrInteractionInputInvalid    = errors.New("conversation interaction input invalid")
)

type InteractionDescriptor struct {
	toolKey          string
	toolVersion      string
	definitionDigest harness.Digest
	kind             string
	exclusive        bool
}

func newInteractionDescriptor(definition agentsdk.ConversationToolDefinition, kind string, exclusive bool) (InteractionDescriptor, error) {
	digest, err := ToolDefinitionDigest(definition)
	value := InteractionDescriptor{
		toolKey: definition.Key, toolVersion: definition.Version, definitionDigest: digest,
		kind: strings.TrimSpace(kind), exclusive: exclusive,
	}
	if err != nil || !value.Valid() {
		return InteractionDescriptor{}, errors.Join(ErrInteractionRegistryInvalid, err)
	}
	return value, nil
}

func (descriptor InteractionDescriptor) ToolKey() string     { return descriptor.toolKey }
func (descriptor InteractionDescriptor) ToolVersion() string { return descriptor.toolVersion }
func (descriptor InteractionDescriptor) Kind() string        { return descriptor.kind }
func (descriptor InteractionDescriptor) Exclusive() bool     { return descriptor.exclusive }
func (descriptor InteractionDescriptor) DefinitionDigest() harness.Digest {
	return descriptor.definitionDigest
}
func (descriptor InteractionDescriptor) Digest() harness.Digest {
	if !descriptor.Valid() {
		return ""
	}
	raw, err := json.Marshal(descriptor.snapshot())
	if err != nil {
		return ""
	}
	return harness.NewDigest(raw)
}
func (descriptor InteractionDescriptor) snapshot() any {
	return struct {
		ToolKey          string         `json:"tool_key"`
		ToolVersion      string         `json:"tool_version"`
		DefinitionDigest harness.Digest `json:"definition_digest"`
		Kind             string         `json:"kind"`
		Exclusive        bool           `json:"exclusive"`
	}{descriptor.toolKey, descriptor.toolVersion, descriptor.definitionDigest, descriptor.kind, descriptor.exclusive}
}
func (descriptor InteractionDescriptor) Valid() bool {
	return stableEnterpriseText(descriptor.toolKey, 64) && stableEnterpriseText(descriptor.toolVersion, 64) &&
		descriptor.definitionDigest.Valid() && (descriptor.kind == "input" || descriptor.kind == "confirmation")
}

func (descriptor InteractionDescriptor) Accepts(definition agentsdk.ConversationToolDefinition) bool {
	if !descriptor.Valid() || definition.Key != descriptor.toolKey || definition.Version != descriptor.toolVersion {
		return false
	}
	digest, err := ToolDefinitionDigest(definition)
	return err == nil && digest == descriptor.definitionDigest
}

type InteractionPrompt struct {
	kind     string
	question string
	choices  []string
}

func (prompt InteractionPrompt) Kind() string      { return prompt.kind }
func (prompt InteractionPrompt) Question() string  { return prompt.question }
func (prompt InteractionPrompt) Choices() []string { return append([]string(nil), prompt.choices...) }
func (prompt InteractionPrompt) Valid() bool {
	if prompt.kind != "input" || !stableEnterpriseText(prompt.question, 4096) || len(prompt.choices) > 8 {
		return false
	}
	for _, choice := range prompt.choices {
		if !stableEnterpriseText(choice, 512) {
			return false
		}
	}
	return true
}

type InteractionHandler interface {
	DescribeInteraction() InteractionDescriptor
	PrepareInteraction(agentsdk.ConversationToolCall) (InteractionPrompt, error)
	CompleteInteraction(agentsdk.ConversationInteraction) (agentsdk.ConversationToolResult, error)
	PrincipalAnswer(agentsdk.ConversationToolResult) (string, error)
}

type InteractionWaitHandler interface {
	Kind() string
	WaitState() harness.WaitState
}

type fixedInteractionWaitHandler struct {
	kind  string
	state harness.WaitState
}

func (handler fixedInteractionWaitHandler) Kind() string                 { return handler.kind }
func (handler fixedInteractionWaitHandler) WaitState() harness.WaitState { return handler.state }

func builtinInteractionWaitHandlers() []InteractionWaitHandler {
	return []InteractionWaitHandler{
		fixedInteractionWaitHandler{kind: "input", state: harness.WaitStateInteraction},
		fixedInteractionWaitHandler{kind: "confirmation", state: harness.WaitStateConfirmation},
		fixedInteractionWaitHandler{kind: "approval", state: harness.WaitStateApproval},
		fixedInteractionWaitHandler{kind: "reconciliation", state: harness.WaitStateReconciliation},
	}
}

type InputInteractionHandler struct {
	descriptor InteractionDescriptor
}

func NewInputInteractionHandler(definition agentsdk.ConversationToolDefinition) (*InputInteractionHandler, error) {
	descriptor, err := newInteractionDescriptor(definition, "input", true)
	if err != nil {
		return nil, err
	}
	return &InputInteractionHandler{descriptor: descriptor}, nil
}

func (handler *InputInteractionHandler) DescribeInteraction() InteractionDescriptor {
	if handler == nil {
		return InteractionDescriptor{}
	}
	return handler.descriptor
}

func (handler *InputInteractionHandler) PrepareInteraction(call agentsdk.ConversationToolCall) (InteractionPrompt, error) {
	if handler == nil || call.Name != handler.descriptor.toolKey || !json.Valid([]byte(call.Arguments)) {
		return InteractionPrompt{}, ErrInteractionInputInvalid
	}
	var input struct {
		Question string   `json:"question"`
		Choices  []string `json:"choices"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &input); err != nil {
		return InteractionPrompt{}, fmt.Errorf("%w: decode: %w", ErrInteractionInputInvalid, err)
	}
	prompt := InteractionPrompt{kind: handler.descriptor.kind, question: input.Question, choices: append([]string(nil), input.Choices...)}
	if !prompt.Valid() {
		return InteractionPrompt{}, ErrInteractionInputInvalid
	}
	return prompt, nil
}

func (handler *InputInteractionHandler) CompleteInteraction(interaction agentsdk.ConversationInteraction) (agentsdk.ConversationToolResult, error) {
	if handler == nil || interaction.Kind != handler.descriptor.kind || interaction.Tool != handler.descriptor.toolKey || interaction.ToolVersion != handler.descriptor.toolVersion || interaction.Status != "answered" || !stableEnterpriseText(interaction.Answer, 16384) {
		return agentsdk.ConversationToolResult{}, ErrInteractionInputInvalid
	}
	content, err := json.Marshal(struct {
		Answer        string `json:"answer"`
		InteractionID string `json:"interaction_id"`
	}{Answer: interaction.Answer, InteractionID: interaction.ID})
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("encode conversation interaction result: %w", err)
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: content}, nil
}

func (handler *InputInteractionHandler) PrincipalAnswer(result agentsdk.ConversationToolResult) (string, error) {
	if handler == nil || result.Status != "completed" || !json.Valid(result.Content) {
		return "", ErrInteractionInputInvalid
	}
	var content struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(result.Content, &content); err != nil {
		return "", fmt.Errorf("%w: decode result: %w", ErrInteractionInputInvalid, err)
	}
	if !stableEnterpriseText(content.Answer, 16384) {
		return "", ErrInteractionInputInvalid
	}
	return content.Answer, nil
}

type InteractionRegistry struct {
	byTool      map[string]InteractionHandler
	byKind      map[string]InteractionWaitHandler
	descriptors []InteractionDescriptor
	digest      harness.Digest
}

func NewInteractionRegistry(handlers ...InteractionHandler) (*InteractionRegistry, error) {
	registry := &InteractionRegistry{byTool: make(map[string]InteractionHandler, len(handlers)), byKind: make(map[string]InteractionWaitHandler, 4)}
	diagnostics := make([]error, 0)
	waitHandlers := builtinInteractionWaitHandlers()
	for index, handler := range waitHandlers {
		if handler == nil || !stableEnterpriseText(handler.Kind(), 32) || !handler.WaitState().Valid() || handler.WaitState() == harness.WaitStateNone || registry.byKind[handler.Kind()] != nil {
			diagnostics = append(diagnostics, fmt.Errorf("%w: wait_handler[%d]", ErrInteractionRegistryInvalid, index))
			continue
		}
		registry.byKind[handler.Kind()] = handler
	}
	for index, handler := range handlers {
		if handler == nil {
			diagnostics = append(diagnostics, fmt.Errorf("%w: handler[%d] is nil", ErrInteractionRegistryInvalid, index))
			continue
		}
		descriptor := handler.DescribeInteraction()
		if !descriptor.Valid() {
			diagnostics = append(diagnostics, fmt.Errorf("%w: handler[%d] descriptor", ErrInteractionRegistryInvalid, index))
			continue
		}
		if registry.byTool[descriptor.ToolKey()] != nil {
			diagnostics = append(diagnostics, fmt.Errorf("%w: handler[%d] duplicate %s@%s", ErrInteractionRegistryInvalid, index, descriptor.ToolKey(), descriptor.ToolVersion()))
			continue
		}
		registry.byTool[descriptor.ToolKey()] = handler
		registry.descriptors = append(registry.descriptors, descriptor)
	}
	if len(diagnostics) != 0 {
		return nil, errors.Join(diagnostics...)
	}
	sort.Slice(registry.descriptors, func(i, j int) bool {
		if registry.descriptors[i].ToolKey() != registry.descriptors[j].ToolKey() {
			return registry.descriptors[i].ToolKey() < registry.descriptors[j].ToolKey()
		}
		return registry.descriptors[i].ToolVersion() < registry.descriptors[j].ToolVersion()
	})
	waits := make([]struct {
		Kind  string            `json:"kind"`
		State harness.WaitState `json:"state"`
	}, 0, len(registry.byKind))
	for _, handler := range registry.byKind {
		waits = append(waits, struct {
			Kind  string            `json:"kind"`
			State harness.WaitState `json:"state"`
		}{handler.Kind(), handler.WaitState()})
	}
	sort.Slice(waits, func(i, j int) bool { return waits[i].Kind < waits[j].Kind })
	descriptorSnapshots := make([]any, len(registry.descriptors))
	for index, descriptor := range registry.descriptors {
		descriptorSnapshots[index] = descriptor.snapshot()
	}
	raw, err := json.Marshal(struct {
		Handlers []any `json:"handlers"`
		Waits    any   `json:"waits"`
	}{descriptorSnapshots, waits})
	if err != nil {
		return nil, fmt.Errorf("%w: encode registry: %w", ErrInteractionRegistryInvalid, err)
	}
	registry.digest = harness.NewDigest(raw)
	return registry, nil
}

func (registry *InteractionRegistry) Descriptors() []InteractionDescriptor {
	if registry == nil {
		return nil
	}
	return append([]InteractionDescriptor(nil), registry.descriptors...)
}

func (registry *InteractionRegistry) Digest() harness.Digest {
	if registry == nil {
		return ""
	}
	return registry.digest
}

func (registry *InteractionRegistry) ResolveWait(kind string) (InteractionWaitHandler, bool) {
	if registry == nil {
		return nil, false
	}
	handler, found := registry.byKind[kind]
	return handler, found
}

func (registry *InteractionRegistry) Resolve(definition agentsdk.ConversationToolDefinition) (InteractionHandler, bool, error) {
	if registry == nil {
		return nil, false, nil
	}
	handler, found := registry.byTool[definition.Key]
	if !found {
		return nil, false, nil
	}
	if !handler.DescribeInteraction().Accepts(definition) {
		return nil, true, ErrInteractionContractChanged
	}
	return handler, true, nil
}

func (registry *InteractionRegistry) ResolveTool(toolKey string) (InteractionHandler, bool) {
	if registry == nil {
		return nil, false
	}
	handler, found := registry.byTool[toolKey]
	return handler, found
}
