package moduleassembly

import (
	"context"
	"errors"
	"fmt"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	provider "github.com/domainry/domainry-agent/internal/adapters/model"
	"github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/capability"
	agenthttp "github.com/domainry/domainry-agent/internal/transport/http/module"
	actioncontract "github.com/domainry/domainry-foundation/action"
)

func (b *binding) BindConversationHost(host modulehost.ConversationApplicationHost) error {
	b.assemblyMu.Lock()
	defer b.assemblyMu.Unlock()
	if b.closed {
		return fmt.Errorf("Agent Module binding is closed")
	}
	if b.pendingConversations == nil {
		return fmt.Errorf("Agent conversations are not awaiting host binding")
	}
	if host == nil || host.ConversationAuthorizer() == nil {
		return fmt.Errorf("deferred Agent conversations require a current application authorizer")
	}
	if err := b.openConversations(b.pendingConversations, host); err != nil {
		return err
	}
	b.pendingConversations = nil
	b.adapters = append(b.adapters, b.conversationAdapter)
	return nil
}

var _ modulehost.ConversationApplicationHostBinder = (*binding)(nil)

type conversationAssembly struct {
	lifetime            context.Context
	repository          application.ConversationRepositorySet
	model               agentsdk.ConversationModel
	runtimeID, timezone string
	options             ConversationOptions
}

func bindHostExecutionRuntimes(options *ConversationOptions, model agentsdk.ConversationModel, host any) {
	if options == nil || host == nil {
		return
	}
	if _, capable := model.(agentsdk.ConversationAgentModel); !capable {
		return
	}
	if code, ok := host.(modulehost.ConversationCodeHost); ok && options.CodeRuntime == nil {
		options.CodeRuntime = code.ConversationCodeRuntime()
	}
	if coding, ok := host.(modulehost.ConversationCodingHost); ok && options.CodingRuntime == nil {
		options.CodingRuntime = coding.ConversationCodingRuntime()
	}
}

// This is startup-only assembly. The host binds before publishing the service;
// no running conversation service or frozen execution input is hot-swapped.
func (b *binding) openConversations(a *conversationAssembly, host modulehost.ConversationApplicationHost) error {
	options := a.options
	var boundToolActions []actioncontract.ActionDefinition
	if host != nil {
		if options.MemoryProvider == nil && len(options.MemoryProviders) == 0 {
			if registry, ok := host.(agentsdk.MemoryContextProviderRegistry); ok {
				options.MemoryProviders = append([]agentsdk.MemoryContextProvider(nil), registry.MemoryContextProviders()...)
			} else {
				options.MemoryProvider, _ = host.(agentsdk.MemoryContextProvider)
			}
		}
		if ranker, ok := host.(agentsdk.MemoryContextRanker); ok {
			options.MemoryRanker = ranker
		}
		if options.PersonalAuthorizer == nil {
			options.PersonalAuthorizer = host.ConversationAuthorizer()
		}
		if options.SourceAuthorizationBatcher == nil {
			options.SourceAuthorizationBatcher, _ = any(host).(application.ConversationSourceAuthorizationBatcher)
		}
		if options.SourceAuthorizationBatcher == nil {
			options.SourceAuthorizationBatcher, _ = host.ConversationAuthorizer().(application.ConversationSourceAuthorizationBatcher)
		}
		if options.AttachmentAuthorizer == nil {
			options.AttachmentAuthorizer, _ = host.ConversationAuthorizer().(agentsdk.ConversationAttachmentAuthorizer)
		}
		if options.ExecutionAuthorizer == nil {
			options.ExecutionAuthorizer, _ = options.PersonalAuthorizer.(agentsdk.ConversationExecutionAuthorizer)
		}
		if options.CollaborationAuthorizer == nil {
			options.CollaborationAuthorizer, _ = host.ConversationAuthorizer().(agentsdk.ConversationCollaborationAuthorizer)
		}
		if options.FollowUpPublisher == nil {
			if followUps, ok := host.(modulehost.ConversationFollowUpHost); ok {
				options.FollowUpPublisher = followUps.ConversationFollowUpPublisher()
			}
		}
		if lifecycle, ok := host.(modulehost.ConversationLifecycleHost); ok {
			policies, observers, err := application.ClassifyConversationLifecycleRegistrations(lifecycle.ConversationLifecycleExtensions())
			if err != nil {
				return fmt.Errorf("compile host Conversation Lifecycle registrations: %w", err)
			}
			options.LifecyclePolicies = append(options.LifecyclePolicies, policies...)
			options.LifecycleObservers = append(options.LifecycleObservers, observers...)
		}
		if options.ExecutionAuthorizer == nil {
			options.ExecutionAuthorizer, _ = host.ConversationAuthorizer().(agentsdk.ConversationExecutionAuthorizer)
		}
		if options.ExecutionAuthorizer == nil {
			return fmt.Errorf("Agent conversation application host requires current execution authorization")
		}
		// Tool definitions are part of the product's authorization contract, not
		// a side effect of having a model provider configured. Publish their
		// Actions during host binding even for a management-only conversation
		// surface; actual tool assembly and execution still require a tool-capable
		// model below.
		_, toolCapable := a.model.(agentsdk.ConversationAgentModel)
		if composer, ok := host.(modulehost.ConversationToolComposer); ok {
			composed, definitions, err := conversationassembly.ComposeHostTools(options, composer)
			if err != nil {
				return err
			}
			// Keep unexecutable tools out of the effect registry while
			// publishing exactly the same authorization manifest.
			if toolCapable {
				options = composed
			}
			boundToolActions, err = agentsdk.ConversationToolAuthorizationActions(definitions)
			if err != nil {
				return fmt.Errorf("compile host conversation tool authorization: %w", err)
			}
			staticActions, staticErr := capability.AuthorizationActions()
			if staticErr != nil {
				return staticErr
			}
			if _, err = mergeAuthorizationActions(staticActions, boundToolActions); err != nil {
				return err
			}
		}
		if toolCapable {
			if options.ToolAvailability == nil {
				options.ToolAvailability, _ = host.(agentsdk.ConversationToolAvailability)
			}
			if options.ToolHost == nil {
				var err error
				options.PersonalHost, err = application.NewPersonalConversationHost(a.repository, options.PersonalAuthorizer, a.timezone)
				if err != nil {
					return err
				}
				options.ToolHost = options.PersonalHost
			}
			// Runtime advertises optional execution worlds independently of this
			// Agent's model. A management-only conversation surface must not
			// inherit an unusable code Runtime: code
			// and coding execution both require a tool-capable model and ToolHost.
			bindHostExecutionRuntimes(&options, a.model, host)
		}
	}
	if options.MemoryRanker == nil && a.model != nil {
		options.MemoryRanker = provider.NewModelMemoryContextRanker(a.model)
	}
	if a.model != nil && options.ExecutionAuthorizer == nil {
		return fmt.Errorf("Agent conversation model requires current execution authorization")
	}
	service, err := conversationassembly.NewServiceWithoutExecutionRuntime(a.lifetime, a.repository, a.model, a.runtimeID, options)
	if err != nil {
		return err
	}
	if b.conversationRunSlot == nil {
		return errors.Join(fmt.Errorf("Conversation Run execution slot is unavailable"), service.Close())
	}
	if err = b.conversationRunSlot.Bind(application.NewConversationRunExecutionSource(service)); err != nil {
		return errors.Join(fmt.Errorf("bind Conversation Run execution source: %w", err), service.Close())
	}
	adapter, err := agenthttp.NewConversationAdapter(service, a.runtimeID)
	if err != nil {
		return errors.Join(err, service.Close())
	}
	b.conversations, b.conversationAdapter = service, adapter
	b.conversationToolActions = cloneActionDefinitions(boundToolActions)
	return nil
}
