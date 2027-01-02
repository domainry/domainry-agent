// Package module exposes Agent's two stable Runtime composition factories.
// Embedded and SaaS implementation details remain under internal/assembly.
package module

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
	provider "github.com/domainry/domainry-agent/internal/adapters/model"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	moduleassembly "github.com/domainry/domainry-agent/internal/assembly/module"
	saasassembly "github.com/domainry/domainry-agent/internal/assembly/saas"
	headlessassembly "github.com/domainry/domainry-agent/internal/headless"
)

type HeadlessRequest = headlessassembly.Request
type HeadlessResult = headlessassembly.Result

const HeadlessProfileVersion = headlessassembly.ProfileVersion

// RunHeadless executes one coding task through the production conversation
// loop. The deployment must inject its own restricted coding Runtime.
func RunHeadless(ctx context.Context, request HeadlessRequest) (HeadlessResult, error) {
	return headlessassembly.Run(ctx, request)
}

type ConversationOptions = moduleassembly.ConversationOptions
type ConversationModelConfig = moduleassembly.ConversationModelConfig
type ConversationModelPolicy = agentapplication.ConversationModelPolicy

type TaskReadCompletionPolicy = provider.TaskReadCompletionPolicy
type TaskReadCompletionInput = provider.TaskReadCompletionInput
type TaskReadCompletionCheck = provider.TaskReadCompletionCheck

type Options = moduleassembly.Options
type Factory = moduleassembly.Factory

func OptionsFromEnvironment() Options { return moduleassembly.OptionsFromEnvironment() }

func NewFactory(options Options) *Factory { return moduleassembly.NewFactory(options) }

// DataReplyModel is the optional, tool-free entry point for an application
// supplying a fixed system instruction followed by one authorized JSON object
// in role "data". The caller supplies a scoped idempotency key and byte limit.
// An explicit provider refusal returns no result and a non-retryable
// ConversationModelFailureProvider with error code "model_refused".
type DataReplyModel interface {
	GenerateDataReply(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)
}

// NewConversationModel creates Agent's protocol adapter for an embedding
// product that resolves the endpoint and model through its own governed model
// catalog. The HTTP model also implements DataReplyModel. The product remains
// responsible for credentials, routing and authorization of the input.
func NewConversationModel(config ConversationModelConfig) (agentsdk.ConversationModel, error) {
	registry, err := modeladapter.NewFactoryRegistry(modeladapter.NewHTTPFactory())
	if err != nil {
		return nil, err
	}
	return registry.NewModelAdapter(config)
}

type SaaSOptions = saasassembly.Options
type SaaSFactory = saasassembly.Factory

func SaaSOptionsFromEnvironment() SaaSOptions { return saasassembly.OptionsFromEnvironment() }

// NewSaaSFactory exposes the remote SaaS topology through the same stable
// product entry point as the embedded topology.
func NewSaaSFactory(options SaaSOptions) *SaaSFactory {
	return saasassembly.NewFactory(options)
}
