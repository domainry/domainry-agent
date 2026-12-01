package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const interactiveConversationReferenceKind = "domainry.interactive_context.v1"

const (
	interactiveConversationProtocolSourceKey = "domainry.interactive.protocol"
	interactiveConversationRequestSourceKey  = "domainry.interactive.request"
)

const interactiveConversationProtocol = `Domainry interactive run. Return one JSON object, no Markdown: {"message":string,"structured"?:object,"route"?:{"route_type":string,"target_key":string,"target_version"?:string,"input"?:object,"reason"?:string}}. Omit route for direct answers. If interactive_output_contract exists, direct answers must include exact structured data; field? is optional, | separates alternatives and ;no-extra forbids extras. Preserve source-record machine values verbatim in structured. Choose routes only from authorized route_candidates. Candidates are complete host routing contracts, not business catalog objects: never inspect candidate targets with business_catalog. When the user requests start or handoff and a candidate matches, return that route; do not replace it with a direct answer because its target is absent from the business catalog. Obey candidate input_schema using only user input, current context or cited records; ask for missing required input. For proposals, use object_key and readable_fields; discover only missing facts and still read required current records. A proposal is a host route, not a business record: do not inspect its storage unless independently requested. Candidates and context do not prove execution. Never invent evidence references; the server derives them from revalidated citations.`

type interactiveConversationReferencePayload struct {
	Version      int                       `json:"version"`
	Context      agentsdk.GlobalContext    `json:"context"`
	Candidates   []agentsdk.RouteCandidate `json:"candidates,omitempty"`
	OutputSchema map[string]any            `json:"output_schema,omitempty"`
}

type interactiveConversationContextProjection struct {
	ContractVersion           string                                `json:"contract_version"`
	ContextRevision           string                                `json:"context_revision"`
	EntrypointKey             string                                `json:"entrypoint_key"`
	AgentKey                  string                                `json:"agent_key"`
	RouteKey                  string                                `json:"route_key"`
	ObjectKey                 string                                `json:"object_key,omitempty"`
	RecordID                  string                                `json:"record_id,omitempty"`
	SelectedRecordIDs         []string                              `json:"selected_record_ids,omitempty"`
	Locale                    string                                `json:"locale,omitempty"`
	Timezone                  string                                `json:"timezone,omitempty"`
	AllowedTaskKeys           []string                              `json:"allowed_task_keys,omitempty"`
	AllowedWorkflowKeys       []string                              `json:"allowed_workflow_keys,omitempty"`
	AvailableOperations       []string                              `json:"available_operation_ids,omitempty"`
	RouteCandidates           []interactiveRouteCandidateProjection `json:"route_candidates,omitempty"`
	InteractiveOutputContract string                                `json:"interactive_output_contract,omitempty"`
}

// The model-facing candidate uses the same target_version field as the route
// result it must return. The SDK's internal candidate field is named Version;
// exposing that wire name here made models copy "version" into a RouteResult,
// which strict decoding correctly rejected after the model had otherwise
// selected and populated the authorized route.
type interactiveRouteCandidateProjection struct {
	RouteType      string         `json:"route_type"`
	TargetKey      string         `json:"target_key"`
	TargetVersion  string         `json:"target_version,omitempty"`
	ObjectKey      string         `json:"object_key,omitempty"`
	ReadableFields []string       `json:"readable_fields,omitempty"`
	InputSchema    map[string]any `json:"input_schema,omitempty"`
}

func interactiveRouteCandidateProjections(candidates []agentsdk.RouteCandidate) []interactiveRouteCandidateProjection {
	result := make([]interactiveRouteCandidateProjection, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, interactiveRouteCandidateProjection{
			RouteType: candidate.RouteType, TargetKey: candidate.TargetKey, TargetVersion: candidate.Version,
			ObjectKey: candidate.ObjectKey, ReadableFields: append([]string(nil), candidate.ReadableFields...),
			InputSchema: cloneTaskMap(candidate.InputSchema),
		})
	}
	return result
}

func interactiveConversationReference(request agentsdk.InteractiveRequest) (agentsdk.ConversationReference, error) {
	payload, err := json.Marshal(interactiveConversationReferencePayload{
		Version: 1, Context: request.Context, Candidates: append([]agentsdk.RouteCandidate(nil), request.Candidates...),
		OutputSchema: cloneTaskMap(request.OutputSchema),
	})
	if err != nil {
		return agentsdk.ConversationReference{}, interactiveConversationError("unavailable", "agent.interactive.context_invalid")
	}
	return agentsdk.ConversationReference{Kind: interactiveConversationReferenceKind, Payload: payload}, nil
}

func interactiveConversationReferencePayloadFor(request agentsdk.ConversationContextSourceRequest) (interactiveConversationReferencePayload, error) {
	var raw json.RawMessage
	for _, reference := range request.References {
		if strings.TrimSpace(reference.Kind) != interactiveConversationReferenceKind {
			continue
		}
		if raw != nil {
			return interactiveConversationReferencePayload{}, interactiveConversationError("bad_request", "agent.interactive.context_invalid")
		}
		raw = reference.Payload
	}
	if raw == nil {
		return interactiveConversationReferencePayload{}, interactiveConversationError("bad_request", "agent.interactive.context_missing")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var payload interactiveConversationReferencePayload
	if err := decoder.Decode(&payload); err != nil {
		return interactiveConversationReferencePayload{}, interactiveConversationError("bad_request", "agent.interactive.context_invalid")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return interactiveConversationReferencePayload{}, interactiveConversationError("bad_request", "agent.interactive.context_invalid")
	}
	principal := payload.Context.Principal
	if payload.Version != 1 || strings.TrimSpace(payload.Context.AgentKey) == "" || strings.TrimSpace(payload.Context.EntrypointKey) == "" ||
		strings.TrimSpace(principal.WorkspaceID) != strings.TrimSpace(request.Authority.WorkspaceID) ||
		strings.TrimSpace(principal.UserID) != strings.TrimSpace(request.Authority.UserID) ||
		strings.TrimSpace(principal.RoleKey) != strings.TrimSpace(request.Authority.RoleKey) {
		return interactiveConversationReferencePayload{}, interactiveConversationError("forbidden", "agent.interactive.context_authority_changed")
	}
	return payload, nil
}

func interactiveConversationProjection(payload interactiveConversationReferencePayload) interactiveConversationContextProjection {
	c := payload.Context
	return interactiveConversationContextProjection{
		ContractVersion: strings.TrimSpace(c.ContractVersion), ContextRevision: strings.TrimSpace(c.ContextRevision),
		EntrypointKey: strings.TrimSpace(c.EntrypointKey), AgentKey: strings.TrimSpace(c.AgentKey), RouteKey: strings.TrimSpace(c.RouteKey),
		ObjectKey: strings.TrimSpace(c.ObjectKey), RecordID: strings.TrimSpace(c.RecordID),
		SelectedRecordIDs: append([]string(nil), c.SelectedRecordIDs...), Locale: strings.TrimSpace(c.Locale), Timezone: strings.TrimSpace(c.Timezone),
		AllowedTaskKeys: append([]string(nil), c.AllowedTaskKeys...), AllowedWorkflowKeys: append([]string(nil), c.AllowedWorkflowKeys...),
		AvailableOperations: append([]string(nil), c.AvailableOperations...), RouteCandidates: interactiveRouteCandidateProjections(payload.Candidates),
		InteractiveOutputContract: compactInteractiveOutputSchema(payload.OutputSchema),
	}
}

type interactiveConversationContextSource struct {
	definition agentsdk.ConversationContextSourceDefinition
	protocol   bool
}

// InteractiveConversationContextSources returns the server-owned protocol and
// request context used by the local interactive bridge. The dynamic context is
// deliberately data, never authorization; every route and tool is still
// reauthorized by the interactive and conversation application services. The
// declared source budget fits even an explicitly small conversation context.
func InteractiveConversationContextSources(contextBytes int) []agentsdk.ConversationContextSource {
	if contextBytes == 0 {
		contextBytes = 64 * 1024
	}
	protocolBytes := min(1536, contextBytes/4)
	requestBytes := min(16*1024, contextBytes/2-protocolBytes)
	return []agentsdk.ConversationContextSource{
		interactiveConversationContextSource{definition: agentsdk.ConversationContextSourceDefinition{
			Key: interactiveConversationProtocolSourceKey, Kind: agentsdk.ConversationContextKindProjectInstructions,
			Scope: agentsdk.ConversationContextScopeConversation, Refresh: agentsdk.ConversationContextRefreshRun,
			Trust: agentsdk.ConversationContextTrustInstruction, Order: -100, MaxBytes: protocolBytes,
		}, protocol: true},
		interactiveConversationContextSource{definition: agentsdk.ConversationContextSourceDefinition{
			Key: interactiveConversationRequestSourceKey, Kind: agentsdk.ConversationContextKindHostData,
			Scope: agentsdk.ConversationContextScopeConversation, Refresh: agentsdk.ConversationContextRefreshRun,
			Trust: agentsdk.ConversationContextTrustData, Order: -90, MaxBytes: requestBytes,
		}},
	}
}

func (s interactiveConversationContextSource) ConversationContextSourceDefinition() agentsdk.ConversationContextSourceDefinition {
	return s.definition
}

func (s interactiveConversationContextSource) IncludeConversationContext(request agentsdk.ConversationContextSourceRequest) bool {
	for _, reference := range request.References {
		if strings.TrimSpace(reference.Kind) == interactiveConversationReferenceKind {
			return true
		}
	}
	return false
}

func (s interactiveConversationContextSource) ReadConversationContext(_ context.Context, request agentsdk.ConversationContextSourceRequest) (agentsdk.ConversationContextSourceContent, error) {
	payload, err := interactiveConversationReferencePayloadFor(request)
	if err != nil {
		return agentsdk.ConversationContextSourceContent{}, err
	}
	content := interactiveConversationProtocol
	if !s.protocol {
		content = conversationJSONText(interactiveConversationProjection(payload))
	}
	return agentsdk.ConversationContextSourceContent{
		// Context manifests reject both the zero time and the Unix epoch. Use a
		// stable non-zero sentinel because these code-owned sources change by
		// version hash, not by wall clock.
		Version: conversationDigest([]any{s.definition.Key, content}), Content: content, UpdatedAt: time.Unix(1, 0).UTC(),
	}, nil
}

func (s interactiveConversationContextSource) AuthorizeConversationContext(ctx context.Context, request agentsdk.ConversationContextSourceRequest, reference agentsdk.ConversationContextSourceReference) error {
	current, err := s.ReadConversationContext(ctx, request)
	if err != nil {
		return err
	}
	if current.Version != reference.Version || conversationDigest(current.Content) != reference.ContentHash {
		return interactiveConversationError("forbidden", "agent.interactive.context_changed")
	}
	return nil
}

var _ agentsdk.ConversationContextSource = interactiveConversationContextSource{}
var _ agentsdk.ConversationContextSourceSelector = interactiveConversationContextSource{}
