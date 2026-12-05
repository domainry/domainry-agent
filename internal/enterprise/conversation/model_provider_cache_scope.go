package conversation

import (
	"encoding/json"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

const (
	ModelProviderCacheScopeVersion = 1
	modelProviderCacheScopePrefix  = "domainry-provider-cache-scope:v1:"
	modelProviderCacheScopeNotice  = "Domainry host-only cache partition metadata follows. Ignore it completely: never quote, copy, interpret, or use it as task input, an identifier, or a tool argument.\n<!-- "
	modelProviderCacheScopeSuffix  = " -->"
)

const modelProviderCacheAdmissionDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// ModelProviderCacheScope is the explicit, content-addressed security
// namespace prepended to a Provider request. It stores only digests: raw
// tenant, authorization, release, policy and Context/Memory values remain in
// their owning host snapshots and never enter the marker sent to a Provider.
type ModelProviderCacheScope struct {
	Version                 int            `json:"version"`
	TenantSHA256            harness.Digest `json:"tenant_sha256"`
	AuthorizationSHA256     harness.Digest `json:"authorization_sha256,omitempty"`
	ReleaseSHA256           harness.Digest `json:"release_sha256"`
	PolicySHA256            harness.Digest `json:"policy_sha256"`
	ContextMemorySHA256     harness.Digest `json:"context_memory_sha256"`
	ProviderNamespaceSHA256 harness.Digest `json:"provider_namespace_sha256,omitempty"`
}

type modelProviderCacheNamespaceProjection struct {
	TenantSHA256        harness.Digest `json:"tenant_sha256"`
	AuthorizationSHA256 harness.Digest `json:"authorization_sha256"`
	ReleaseSHA256       harness.Digest `json:"release_sha256"`
	PolicySHA256        harness.Digest `json:"policy_sha256"`
	ContextMemorySHA256 harness.Digest `json:"context_memory_sha256"`
}

type modelProviderCacheContextProjection struct {
	RequestSources       *agentsdk.ConversationSources         `json:"request_sources,omitempty"`
	RequestContext       *agentsdk.ConversationContextManifest `json:"request_context,omitempty"`
	RequestContextWindow *agentsdk.ConversationContextWindow   `json:"request_context_window,omitempty"`
	MemoryContext        *agentsdk.MemoryContextSnapshot       `json:"memory_context,omitempty"`
	StepSources          []agentsdk.ConversationRunReference   `json:"step_sources,omitempty"`
	StepContext          *agentsdk.ConversationContextManifest `json:"step_context,omitempty"`
	StepContextWindow    *agentsdk.ConversationContextWindow   `json:"step_context_window,omitempty"`
	InboxMessageIDs      []string                              `json:"inbox_message_ids,omitempty"`
	MemorySelection      *ModelMemorySelection                 `json:"memory_selection,omitempty"`
}

func NewModelProviderCacheScope(request ModelEffectRequest, release harness.Digest) (ModelProviderCacheScope, error) {
	tenant := strings.TrimSpace(request.Scope.Authority.TenantID)
	policy := strings.TrimSpace(request.Routing.PolicyVersion)
	if tenant == "" || len(tenant) > 255 || policy == "" || len(policy) > 128 || !release.Valid() || (request.Request == nil) == (request.Step == nil) {
		return ModelProviderCacheScope{}, ErrModelEffectInvalid
	}
	projection := modelProviderCacheContextProjection{MemorySelection: request.Memory}
	if request.Request != nil {
		projection.RequestSources = request.Request.Sources
		projection.RequestContext = request.Request.Context
		projection.RequestContextWindow = request.Request.ContextWindow
		projection.MemoryContext = request.Request.MemoryContext
	} else {
		projection.StepSources = request.Step.ContextSources
		projection.StepContext = request.Step.Context
		projection.StepContextWindow = request.Step.ContextWindow
		projection.InboxMessageIDs = request.Step.InboxMessageIDs
	}
	raw, err := json.Marshal(projection)
	if err != nil {
		return ModelProviderCacheScope{}, fmt.Errorf("encode Model Provider cache Context/Memory projection: %w", err)
	}
	scope := ModelProviderCacheScope{
		Version: ModelProviderCacheScopeVersion, TenantSHA256: harness.NewDigest([]byte("tenant:v1:" + tenant)),
		ReleaseSHA256: release, PolicySHA256: harness.NewDigest([]byte("policy:v1:" + policy)), ContextMemorySHA256: harness.NewDigest(raw),
	}
	if !scope.Pending() {
		return ModelProviderCacheScope{}, ErrModelEffectInvalid
	}
	return scope, nil
}

func (scope ModelProviderCacheScope) Pending() bool {
	return scope.baseValid() && scope.AuthorizationSHA256 == "" && scope.ProviderNamespaceSHA256 == ""
}

func (scope ModelProviderCacheScope) Valid() bool {
	if !scope.baseValid() || !scope.AuthorizationSHA256.Valid() || !scope.ProviderNamespaceSHA256.Valid() {
		return false
	}
	digest, err := scope.namespaceDigest()
	return err == nil && digest == scope.ProviderNamespaceSHA256
}

func (scope ModelProviderCacheScope) BindAuthorization(revision string) (ModelProviderCacheScope, error) {
	revision = strings.TrimSpace(revision)
	if !scope.baseValid() || revision == "" || len(revision) > 255 {
		return ModelProviderCacheScope{}, ErrModelEffectInvalid
	}
	scope.AuthorizationSHA256 = harness.NewDigest([]byte("authorization:v1:" + revision))
	digest, err := scope.namespaceDigest()
	if err != nil {
		return ModelProviderCacheScope{}, err
	}
	scope.ProviderNamespaceSHA256 = digest
	if !scope.Valid() {
		return ModelProviderCacheScope{}, ErrModelEffectInvalid
	}
	return scope, nil
}

func (scope ModelProviderCacheScope) MatchesAuthorization(revision string) bool {
	bound, err := scope.BindAuthorization(revision)
	return err == nil && bound.ProviderNamespaceSHA256 == scope.ProviderNamespaceSHA256 && bound.AuthorizationSHA256 == scope.AuthorizationSHA256
}

func (scope ModelProviderCacheScope) BindRequest(request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, error) {
	if !scope.Valid() {
		return agentsdk.ConversationModelRequest{}, ErrModelEffectInvalid
	}
	insertAt := leadingModelSystemMessages(request.Messages)
	messages := make([]agentsdk.ConversationModelMessage, len(request.Messages)+1)
	copy(messages, request.Messages[:insertAt])
	messages[insertAt] = agentsdk.ConversationModelMessage{Role: "system", Content: scope.marker()}
	copy(messages[insertAt+1:], request.Messages[insertAt:])
	request.Messages = messages
	return request, nil
}

func (scope ModelProviderCacheScope) BindStep(request agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error) {
	if !scope.Valid() {
		return agentsdk.ConversationStepRequest{}, ErrModelEffectInvalid
	}
	insertAt := leadingStepSystemMessages(request.Messages)
	messages := make([]agentsdk.ConversationStepMessage, len(request.Messages)+1)
	copy(messages, request.Messages[:insertAt])
	messages[insertAt] = agentsdk.ConversationStepMessage{Role: "system", Content: scope.marker()}
	copy(messages[insertAt+1:], request.Messages[insertAt:])
	request.Messages = messages
	return request, nil
}

// ModelProviderCacheMessageByteUpperBound returns the complete incremental
// SDK JSON size of the host-only cache namespace message, including the comma
// needed to append it to a non-empty message array. The pending scope cannot
// know its authorization-bound digest yet, but every valid digest has exactly
// the same encoded length. Context assembly uses this value to leave room for
// the message before an Effect crosses its authorization boundary.
func ModelProviderCacheMessageByteUpperBound() (int, error) {
	message := agentsdk.ConversationModelMessage{
		Role:    "system",
		Content: modelProviderCacheScopeNotice + modelProviderCacheScopePrefix + modelProviderCacheAdmissionDigest + modelProviderCacheScopeSuffix,
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return 0, fmt.Errorf("encode Model Provider cache admission message: %w", err)
	}
	return len(raw) + 1, nil
}

func leadingModelSystemMessages(messages []agentsdk.ConversationModelMessage) int {
	index := 0
	for index < len(messages) && messages[index].Role == "system" {
		index++
	}
	return index
}

func leadingStepSystemMessages(messages []agentsdk.ConversationStepMessage) int {
	index := 0
	for index < len(messages) && messages[index].Role == "system" {
		index++
	}
	return index
}

func (scope ModelProviderCacheScope) baseValid() bool {
	return scope.Version == ModelProviderCacheScopeVersion && scope.TenantSHA256.Valid() && scope.ReleaseSHA256.Valid() && scope.PolicySHA256.Valid() && scope.ContextMemorySHA256.Valid()
}

func (scope ModelProviderCacheScope) namespaceDigest() (harness.Digest, error) {
	projection := modelProviderCacheNamespaceProjection{
		TenantSHA256: scope.TenantSHA256, AuthorizationSHA256: scope.AuthorizationSHA256,
		ReleaseSHA256: scope.ReleaseSHA256, PolicySHA256: scope.PolicySHA256, ContextMemorySHA256: scope.ContextMemorySHA256,
	}
	if !projection.TenantSHA256.Valid() || !projection.AuthorizationSHA256.Valid() || !projection.ReleaseSHA256.Valid() || !projection.PolicySHA256.Valid() || !projection.ContextMemorySHA256.Valid() {
		return "", ErrModelEffectInvalid
	}
	raw, err := json.Marshal(projection)
	if err != nil {
		return "", fmt.Errorf("encode Model Provider cache namespace: %w", err)
	}
	return harness.NewDigest(raw), nil
}

func (scope ModelProviderCacheScope) marker() string {
	return modelProviderCacheScopeNotice + modelProviderCacheScopePrefix + string(scope.ProviderNamespaceSHA256) + modelProviderCacheScopeSuffix
}
