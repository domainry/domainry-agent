package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
)

const interactiveConversationReferenceKind = "domainry.interactive_context.v1"

const (
	interactiveConversationProtocolSourceKey = "domainry.interactive.protocol"
	interactiveConversationRequestSourceKey  = "domainry.interactive.request"
)

const interactiveConversationProtocol = `Domainry interactive run. Finish only with exactly one host-provided domainry_interactive_answer or domainry_interactive_route_* terminal tool; never return final JSON or plain text. Terminal tools are typed host controls, not business effects. Use domainry_interactive_answer for a direct answer. Its message must be the complete user-visible answer; structured fields never replace requested content. Route types differ: agent_task starts a durable async Agent task; workflow starts a published workflow; proposal creates a draft for one governed action. When the user asks to start, run, launch or hand off a matching async task, choose agent_task even if it later creates an approval proposal; never substitute proposal. Choose the route terminal whose description matches the request. Its target, version and object identity are host-bound, so never copy or invent them. Supply only typed input that obeys its JSON Schema. Use business read tools before the terminal when current evidence is required; ask_user for missing required input. Candidate terminal tools are the authorized route catalog: never inspect their targets with business_catalog or reject them because business_catalog omits them. A proposal is a host route, not a business record. Candidates and context do not prove execution. In structured fields, copy requested source machine values exactly; put labels, explanations and citations only in message. Never invent evidence references; the server derives them from revalidated citations.`

type interactiveConversationReferencePayload struct {
	Version        int                       `json:"version"`
	Context        agentsdk.GlobalContext    `json:"context"`
	Candidates     []agentsdk.RouteCandidate `json:"candidates,omitempty"`
	ReadableFields []string                  `json:"readable_fields,omitempty"`
	OutputSchema   map[string]any            `json:"output_schema,omitempty"`
}

type interactiveConversationTerminalRoute struct {
	RouteType     string `json:"route_type"`
	TargetKey     string `json:"target_key"`
	TargetVersion string `json:"target_version,omitempty"`
}

type interactiveConversationContextProjection struct {
	ContractVersion           string                                 `json:"contract_version"`
	ContextRevision           string                                 `json:"context_revision"`
	EntrypointKey             string                                 `json:"entrypoint_key"`
	AgentKey                  string                                 `json:"agent_key"`
	RouteKey                  string                                 `json:"route_key"`
	ObjectKey                 string                                 `json:"object_key,omitempty"`
	RecordID                  string                                 `json:"record_id,omitempty"`
	SelectedRecordIDs         []string                               `json:"selected_record_ids,omitempty"`
	Locale                    string                                 `json:"locale,omitempty"`
	Timezone                  string                                 `json:"timezone,omitempty"`
	AllowedTaskKeys           []string                               `json:"allowed_task_keys,omitempty"`
	AllowedWorkflowKeys       []string                               `json:"allowed_workflow_keys,omitempty"`
	AvailableOperations       []string                               `json:"available_operation_ids,omitempty"`
	TerminalRoutes            []interactiveConversationTerminalRoute `json:"terminal_routes,omitempty"`
	ReadableFields            []string                               `json:"readable_fields,omitempty"`
	RouteContractSHA256       string                                 `json:"route_contract_sha256,omitempty"`
	InteractiveOutputContract string                                 `json:"interactive_output_contract,omitempty"`
	InteractiveOutputSHA256   string                                 `json:"interactive_output_sha256,omitempty"`
}

func interactiveRouteContractDigest(candidates []agentsdk.RouteCandidate) string {
	if len(candidates) == 0 {
		return ""
	}
	canonical := append([]agentsdk.RouteCandidate(nil), candidates...)
	for index := range canonical {
		canonical[index].InputSchema = cloneTaskMap(canonical[index].InputSchema)
		if canonical[index].InputSchema == nil {
			continue
		}
		raw, err := json.Marshal(canonical[index].InputSchema)
		if err != nil {
			return ""
		}
		normalized, _, err := execution.CanonicalJSONContract(raw)
		if err != nil || json.Unmarshal(normalized, &canonical[index].InputSchema) != nil {
			return ""
		}
	}
	return mustConversationDigest(canonical)
}

func interactiveOutputContractDigest(schema map[string]any) string {
	if schema == nil {
		return ""
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	_, digest, err := execution.CanonicalJSONContract(raw)
	if err != nil {
		return ""
	}
	return digest
}

func interactiveConversationReference(request agentsdk.InteractiveRequest) (agentsdk.ConversationReference, error) {
	readableFields, valid := interactiveReadableFields(request.Context.ObjectKey, request.ReadableFields)
	if !valid {
		return agentsdk.ConversationReference{}, interactiveConversationError("bad_request", "agent.interactive.context_invalid")
	}
	payload, err := json.Marshal(interactiveConversationReferencePayload{
		Version: 1, Context: request.Context, Candidates: append([]agentsdk.RouteCandidate(nil), request.Candidates...),
		ReadableFields: readableFields,
		OutputSchema:   cloneTaskMap(request.OutputSchema),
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
	readableFields, valid := interactiveReadableFields(payload.Context.ObjectKey, payload.ReadableFields)
	if payload.Version != 1 || strings.TrimSpace(payload.Context.AgentKey) == "" || strings.TrimSpace(payload.Context.EntrypointKey) == "" ||
		!valid ||
		strings.TrimSpace(principal.TenantID) != strings.TrimSpace(request.Authority.TenantID) ||
		strings.TrimSpace(principal.UserID) != strings.TrimSpace(request.Authority.UserID) ||
		strings.TrimSpace(principal.RoleKey) != strings.TrimSpace(request.Authority.RoleKey) {
		return interactiveConversationReferencePayload{}, interactiveConversationError("forbidden", "agent.interactive.context_authority_changed")
	}
	payload.ReadableFields = readableFields
	return payload, nil
}

func interactiveReadableFields(objectKey string, fields []string) ([]string, bool) {
	if len(fields) == 0 {
		return nil, true
	}
	if strings.TrimSpace(objectKey) == "" {
		return nil, false
	}
	out := append([]string(nil), fields...)
	seen := make(map[string]bool, len(out))
	for _, field := range out {
		if field == "" || field != strings.TrimSpace(field) || len([]byte(field)) > agentsdk.AgentRouteCandidateKeyMaxBytes || seen[field] {
			return nil, false
		}
		seen[field] = true
	}
	sort.Strings(out)
	raw, err := json.Marshal(out)
	return out, err == nil && len(raw) <= agentsdk.AgentRouteCandidateMaxBytes
}

func interactiveConversationProjection(payload interactiveConversationReferencePayload) interactiveConversationContextProjection {
	c := payload.Context
	terminalRoutes := make([]interactiveConversationTerminalRoute, 0, len(payload.Candidates))
	for _, candidate := range payload.Candidates {
		if candidate.RouteType == agentsdk.AgentRouteInteractiveQuery {
			continue
		}
		terminalRoutes = append(terminalRoutes, interactiveConversationTerminalRoute{
			RouteType: strings.TrimSpace(candidate.RouteType), TargetKey: strings.TrimSpace(candidate.TargetKey), TargetVersion: strings.TrimSpace(candidate.Version),
		})
	}
	return interactiveConversationContextProjection{
		ContractVersion: strings.TrimSpace(c.ContractVersion), ContextRevision: strings.TrimSpace(c.ContextRevision),
		EntrypointKey: strings.TrimSpace(c.EntrypointKey), AgentKey: strings.TrimSpace(c.AgentKey), RouteKey: strings.TrimSpace(c.RouteKey),
		ObjectKey: strings.TrimSpace(c.ObjectKey), RecordID: strings.TrimSpace(c.RecordID),
		SelectedRecordIDs: append([]string(nil), c.SelectedRecordIDs...), Locale: strings.TrimSpace(c.Locale), Timezone: strings.TrimSpace(c.Timezone),
		AllowedTaskKeys: append([]string(nil), c.AllowedTaskKeys...), AllowedWorkflowKeys: append([]string(nil), c.AllowedWorkflowKeys...),
		AvailableOperations: append([]string(nil), c.AvailableOperations...), TerminalRoutes: terminalRoutes, ReadableFields: append([]string(nil), payload.ReadableFields...),
		RouteContractSHA256:       interactiveRouteContractDigest(payload.Candidates),
		InteractiveOutputContract: compactInteractiveOutputSchema(payload.OutputSchema),
		InteractiveOutputSHA256:   interactiveOutputContractDigest(payload.OutputSchema),
	}
}

type interactiveConversationContextSource struct {
	definition agentsdk.ConversationContextSourceDefinition
	protocol   bool
}

type interactiveConversationContextSourceBatcher struct {
	definitions map[string]agentsdk.ConversationContextSourceDefinition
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

// InteractiveConversationContextSourceBatcher resolves the paired protocol
// and request contributors as one in-memory collection. The host must install
// it with InteractiveConversationContextSources; a multi-source registry is
// deliberately rejected when no real batch boundary is available.
func InteractiveConversationContextSourceBatcher(contextBytes int) ConversationContextSourceBatcher {
	sources := InteractiveConversationContextSources(contextBytes)
	definitions := make(map[string]agentsdk.ConversationContextSourceDefinition, len(sources))
	for _, source := range sources {
		definition := source.ConversationContextSourceDefinition()
		definitions[definition.Key] = definition
	}
	return &interactiveConversationContextSourceBatcher{definitions: definitions}
}

func interactiveConversationContextContents(request agentsdk.ConversationContextSourceRequest, keys []string) ([]ConversationContextSourceBatchContent, []error) {
	results := make([]ConversationContextSourceBatchContent, len(keys))
	itemErrors := make([]error, len(keys))
	payload, err := interactiveConversationReferencePayloadFor(request)
	for index, key := range keys {
		results[index].Key = key
		if err != nil {
			itemErrors[index] = err
			continue
		}
		content := interactiveConversationProtocol
		switch key {
		case interactiveConversationProtocolSourceKey:
		case interactiveConversationRequestSourceKey:
			content, err = marshalConversationJSONText(interactiveConversationProjection(payload))
			if err != nil {
				itemErrors[index] = err
				continue
			}
		default:
			itemErrors[index] = fmt.Errorf("unknown interactive context contributor %q", key)
			continue
		}
		results[index].Content = agentsdk.ConversationContextSourceContent{
			Version: mustConversationDigest([]any{key, content}), Content: content, UpdatedAt: time.Unix(1, 0).UTC(),
		}
	}
	return results, itemErrors
}

func (batcher *interactiveConversationContextSourceBatcher) ReadConversationContexts(_ context.Context, request agentsdk.ConversationContextSourceRequest, keys []string) ([]ConversationContextSourceBatchContent, []error, error) {
	results, itemErrors := interactiveConversationContextContents(request, keys)
	return results, itemErrors, nil
}

func (batcher *interactiveConversationContextSourceBatcher) AuthorizeConversationContexts(_ context.Context, request agentsdk.ConversationContextSourceRequest, references []agentsdk.ConversationContextSourceReference) ([]string, []error, error) {
	keys := make([]string, len(references))
	for index, reference := range references {
		keys[index] = reference.Key
	}
	current, itemErrors := interactiveConversationContextContents(request, keys)
	for index, reference := range references {
		definition, exists := batcher.definitions[reference.Key]
		if itemErrors[index] != nil {
			continue
		}
		if !exists || reference.DefinitionHash != mustConversationDigest(definition) || current[index].Content.Version != reference.Version || mustConversationDigest(current[index].Content.Content) != reference.ContentHash {
			itemErrors[index] = conversationFailure("conflict", "context_source_changed")
		}
	}
	return keys, itemErrors, nil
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
		content, err = marshalConversationJSONText(interactiveConversationProjection(payload))
		if err != nil {
			return agentsdk.ConversationContextSourceContent{}, err
		}
	}
	return agentsdk.ConversationContextSourceContent{
		// Context manifests reject both the zero time and the Unix epoch. Use a
		// stable non-zero sentinel because these code-owned sources change by
		// version hash, not by wall clock.
		Version: mustConversationDigest([]any{s.definition.Key, content}), Content: content, UpdatedAt: time.Unix(1, 0).UTC(),
	}, nil
}

func (s interactiveConversationContextSource) AuthorizeConversationContext(ctx context.Context, request agentsdk.ConversationContextSourceRequest, reference agentsdk.ConversationContextSourceReference) error {
	current, err := s.ReadConversationContext(ctx, request)
	if err != nil {
		return err
	}
	if current.Version != reference.Version || mustConversationDigest(current.Content) != reference.ContentHash {
		return interactiveConversationError("forbidden", "agent.interactive.context_changed")
	}
	return nil
}

var _ agentsdk.ConversationContextSource = interactiveConversationContextSource{}
var _ agentsdk.ConversationContextSourceSelector = interactiveConversationContextSource{}
