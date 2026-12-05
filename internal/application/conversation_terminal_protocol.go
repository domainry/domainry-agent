package application

import (
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
)

type conversationTerminalKind string

const (
	conversationTerminalPlain      conversationTerminalKind = "plain_answer"
	conversationTerminalStructured conversationTerminalKind = "structured_answer"
	conversationTerminalRoute      conversationTerminalKind = "route_result"
	conversationTerminalBackground conversationTerminalKind = "background_result"
)

// conversationTerminalProtocol is the final fail-closed boundary before a
// generated value can become the Run's terminal projection. Implementations
// may only validate and classify an already-produced value; they cannot add a
// Tool, route, source, authorization, budget, or other capability.
type conversationTerminalProtocol interface {
	Validate(agentsdk.ConversationModelResult) (conversationTerminalKind, error)
}

type plainConversationTerminalProtocol struct {
	background bool
}

func (protocol plainConversationTerminalProtocol) Validate(result agentsdk.ConversationModelResult) (conversationTerminalKind, error) {
	if strings.TrimSpace(result.Content) == "" {
		return "", fmt.Errorf("plain terminal result is empty")
	}
	if protocol.background {
		return conversationTerminalBackground, nil
	}
	return conversationTerminalPlain, nil
}

type interactiveConversationTerminalProtocol struct {
	outputSchema *execution.JSONContract
	requiresData bool
	routes       map[interactiveConversationTerminalRoute]struct{}
}

func (protocol interactiveConversationTerminalProtocol) Validate(result agentsdk.ConversationModelResult) (conversationTerminalKind, error) {
	envelope, ok := decodeInteractiveConversationEnvelope(result.Content)
	if !ok || strings.TrimSpace(envelope.Message) == "" || envelope.Route != nil && envelope.Structured != nil {
		return "", errInteractiveConversationOutputInvalid
	}
	if envelope.Route != nil {
		route := envelope.Route
		if route.RouteType != agentsdk.AgentRouteTask && route.RouteType != agentsdk.AgentRouteWorkflow && route.RouteType != agentsdk.AgentRouteProposal || strings.TrimSpace(route.TargetKey) == "" || route.Input == nil {
			return "", errInteractiveConversationOutputInvalid
		}
		identity := interactiveConversationTerminalRoute{
			RouteType: route.RouteType, TargetKey: strings.TrimSpace(route.TargetKey), TargetVersion: strings.TrimSpace(route.TargetVersion),
		}
		if _, allowed := protocol.routes[identity]; !allowed {
			return "", errInteractiveConversationOutputInvalid
		}
		return conversationTerminalRoute, nil
	}
	if protocol.requiresData {
		if envelope.Structured == nil || validateInteractiveConversationOutput(result.Content, protocol.outputSchema) != nil {
			return "", errInteractiveConversationOutputInvalid
		}
		return conversationTerminalStructured, nil
	}
	if envelope.Structured != nil {
		return "", errInteractiveConversationOutputInvalid
	}
	return conversationTerminalPlain, nil
}

func compileConversationTerminalProtocol(input agentsdk.ConversationStepRequest, run agentsdk.ConversationRun) (conversationTerminalProtocol, error) {
	projection, active, err := interactiveConversationRequestProjection(input)
	if !active {
		return plainConversationTerminalProtocol{background: run.BackgroundTask != nil}, nil
	}
	if err != nil || run.Agent == nil || projection.InteractiveOutputContract != compactInteractiveOutputSchema(run.Agent.Profile.InteractiveOutputSchema) || projection.InteractiveOutputSHA256 != interactiveOutputContractDigest(run.Agent.Profile.InteractiveOutputSchema) {
		return nil, errInteractiveConversationOutputInvalid
	}
	compiled, _, err := compileInteractiveConversationOutputSchema(run.Agent.Profile.InteractiveOutputSchema)
	if err != nil {
		return nil, fmt.Errorf("compile interactive terminal output schema: %w", err)
	}
	routes := make(map[interactiveConversationTerminalRoute]struct{}, len(projection.TerminalRoutes))
	for _, route := range projection.TerminalRoutes {
		route.RouteType = strings.TrimSpace(route.RouteType)
		route.TargetKey = strings.TrimSpace(route.TargetKey)
		route.TargetVersion = strings.TrimSpace(route.TargetVersion)
		if route.TargetKey == "" || route.RouteType != agentsdk.AgentRouteTask && route.RouteType != agentsdk.AgentRouteWorkflow && route.RouteType != agentsdk.AgentRouteProposal {
			return nil, errInteractiveConversationOutputInvalid
		}
		if _, duplicate := routes[route]; duplicate {
			return nil, errInteractiveConversationOutputInvalid
		}
		routes[route] = struct{}{}
	}
	return interactiveConversationTerminalProtocol{outputSchema: compiled, requiresData: run.Agent.Profile.InteractiveOutputSchema != nil, routes: routes}, nil
}

func compileConversationModelTerminalProtocol(input agentsdk.ConversationModelRequest, run agentsdk.ConversationRun) (conversationTerminalProtocol, error) {
	messages, err := conversationStepMessages(input)
	if err != nil {
		return nil, fmt.Errorf("compile terminal protocol input: %w", err)
	}
	return compileConversationTerminalProtocol(agentsdk.ConversationStepRequest{Messages: messages, Context: input.Context}, run)
}
