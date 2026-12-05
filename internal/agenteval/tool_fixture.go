package agenteval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const ToolFixtureVersion = 1

const (
	fixtureToolCatalog   = "catalog"
	fixtureToolAuthorize = "authorize"
	fixtureToolInvoke    = "invoke"
	fixtureToolReconcile = "reconcile"
)

type ToolFixture struct {
	Version int               `json:"version"`
	ID      string            `json:"id"`
	Calls   []ToolFixtureCall `json:"calls"`
	SHA256  string            `json:"sha256"`
}

type ToolFixtureCall struct {
	Operation     string                                  `json:"operation"`
	RequestSHA256 string                                  `json:"request_sha256"`
	ToolCallID    string                                  `json:"tool_call_id,omitempty"`
	Success       bool                                    `json:"success"`
	Definitions   []agentsdk.ConversationToolDefinition   `json:"definitions,omitempty"`
	Authorization *agentsdk.ConversationToolAuthorization `json:"authorization,omitempty"`
	Result        *agentsdk.ConversationToolResult        `json:"result,omitempty"`
	Failure       *ToolFixtureFailure                     `json:"failure,omitempty"`
}

type ToolFixtureFailure struct {
	Class     string `json:"class"`
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
}

// RecordingToolHost wraps only an isolated fixture host. Invoke and Reconcile
// still reach that host while recording; callers must never attach it to a
// production account or non-isolated business environment.
type RecordingToolHost struct {
	base  agentsdk.ConversationToolHost
	mu    sync.Mutex
	calls []ToolFixtureCall
}

func NewRecordingToolHost(base agentsdk.ConversationToolHost) (*RecordingToolHost, error) {
	if base == nil {
		return nil, fmt.Errorf("recording tool host requires an isolated base host")
	}
	return &RecordingToolHost{base: base}, nil
}

func (host *RecordingToolHost) ConversationTools(ctx context.Context, authority agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	digest, err := modelFixtureDigest(authority)
	if err != nil {
		return nil, err
	}
	definitions, callErr := host.base.ConversationTools(ctx, authority)
	call := ToolFixtureCall{Operation: fixtureToolCatalog, RequestSHA256: digest}
	if callErr == nil {
		call.Success = true
		call.Definitions = append([]agentsdk.ConversationToolDefinition{}, definitions...)
	} else {
		call.Failure = recordedToolFailure(callErr)
	}
	host.append(call)
	return definitions, callErr
}

func (host *RecordingToolHost) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	digest, err := toolFixtureRequestDigest(request)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	authorization, callErr := host.base.AuthorizeConversationTool(ctx, request)
	call := ToolFixtureCall{Operation: fixtureToolAuthorize, RequestSHA256: digest, ToolCallID: request.Call.ID}
	if callErr == nil {
		call.Success = true
		copy := authorization
		call.Authorization = &copy
	} else {
		call.Failure = recordedToolFailure(callErr)
	}
	host.append(call)
	return authorization, callErr
}

func (host *RecordingToolHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.execute(ctx, fixtureToolInvoke, request, host.base.InvokeConversationTool)
}

func (host *RecordingToolHost) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.execute(ctx, fixtureToolReconcile, request, host.base.ReconcileConversationTool)
}

func (host *RecordingToolHost) execute(ctx context.Context, operation string, request agentsdk.ConversationToolRequest, fn func(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error)) (agentsdk.ConversationToolResult, error) {
	digest, err := toolFixtureRequestDigest(request)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	result, callErr := fn(ctx, request)
	call := ToolFixtureCall{Operation: operation, RequestSHA256: digest, ToolCallID: request.Call.ID}
	if callErr == nil {
		call.Success = true
		copy := result
		call.Result = &copy
	} else {
		call.Failure = recordedToolFailure(callErr)
	}
	host.append(call)
	return result, callErr
}

func (host *RecordingToolHost) append(call ToolFixtureCall) {
	host.mu.Lock()
	defer host.mu.Unlock()
	host.calls = append(host.calls, call)
}

func (host *RecordingToolHost) Fixture(id string) (ToolFixture, error) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if len(host.calls) == 0 {
		return ToolFixture{}, fmt.Errorf("cannot freeze an empty tool fixture")
	}
	calls, err := cloneToolFixture(host.calls)
	if err != nil {
		return ToolFixture{}, err
	}
	fixture := ToolFixture{Version: ToolFixtureVersion, ID: strings.TrimSpace(id), Calls: calls}
	fixture.SHA256 = ""
	if fixture.ID == "" {
		return ToolFixture{}, fmt.Errorf("tool fixture ID is required")
	}
	digest, err := modelFixtureDigest(fixture)
	if err != nil {
		return ToolFixture{}, err
	}
	fixture.SHA256 = digest
	if err = validateToolFixture(fixture); err != nil {
		return ToolFixture{}, err
	}
	return fixture, nil
}

type ReplayToolHost struct {
	fixture  ToolFixture
	mu       sync.Mutex
	consumed []bool
}

func NewReplayToolHost(fixture ToolFixture) (*ReplayToolHost, error) {
	if err := validateToolFixture(fixture); err != nil {
		return nil, err
	}
	fixture, err := cloneToolFixture(fixture)
	if err != nil {
		return nil, err
	}
	return &ReplayToolHost{fixture: fixture, consumed: make([]bool, len(fixture.Calls))}, nil
}

func (host *ReplayToolHost) ConversationTools(_ context.Context, authority agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	digest, err := modelFixtureDigest(authority)
	if err != nil {
		return nil, err
	}
	call, err := host.take(fixtureToolCatalog, digest)
	if err != nil {
		return nil, err
	}
	if call.Failure != nil {
		return nil, replayToolError(call.Failure)
	}
	return cloneToolFixture(call.Definitions)
}

func (host *ReplayToolHost) AuthorizeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	digest, err := toolFixtureRequestDigest(request)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	call, err := host.take(fixtureToolAuthorize, digest)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	if call.Failure != nil {
		return agentsdk.ConversationToolAuthorization{}, replayToolError(call.Failure)
	}
	return cloneToolFixture(*call.Authorization)
}

func (host *ReplayToolHost) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.result(fixtureToolInvoke, request)
}

func (host *ReplayToolHost) ReconcileConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.result(fixtureToolReconcile, request)
}

func (host *ReplayToolHost) result(operation string, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	digest, err := toolFixtureRequestDigest(request)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	call, err := host.take(operation, digest)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	if call.Failure != nil {
		return agentsdk.ConversationToolResult{}, replayToolError(call.Failure)
	}
	return cloneToolFixture(*call.Result)
}

// take matches by operation and request hash instead of global order. The
// execution owner may run independent reads concurrently, and scheduler order
// must not make a valid fixture flaky. Stable call IDs keep duplicate requests
// distinguishable in their request hashes.
func (host *ReplayToolHost) take(operation, digest string) (ToolFixtureCall, error) {
	host.mu.Lock()
	defer host.mu.Unlock()
	for index, call := range host.fixture.Calls {
		if !host.consumed[index] && call.Operation == operation && call.RequestSHA256 == digest {
			host.consumed[index] = true
			return call, nil
		}
	}
	return ToolFixtureCall{}, fmt.Errorf("tool fixture has no unconsumed %s call for request %s", operation, digest)
}

func (host *ReplayToolHost) AssertConsumed() error {
	host.mu.Lock()
	defer host.mu.Unlock()
	for index, consumed := range host.consumed {
		if !consumed {
			return fmt.Errorf("tool fixture call %d was not consumed", index)
		}
	}
	return nil
}

func validateToolFixture(fixture ToolFixture) error {
	if fixture.Version != ToolFixtureVersion || strings.TrimSpace(fixture.ID) == "" || len(fixture.Calls) == 0 || !validSHA256(fixture.SHA256) {
		return fmt.Errorf("tool fixture identity is invalid")
	}
	want := fixture.SHA256
	fixture.SHA256 = ""
	digest, err := modelFixtureDigest(fixture)
	if err != nil || digest != want {
		return fmt.Errorf("tool fixture hash is invalid")
	}
	for index, call := range fixture.Calls {
		operationValid := call.Operation == fixtureToolCatalog || call.Operation == fixtureToolAuthorize || call.Operation == fixtureToolInvoke || call.Operation == fixtureToolReconcile
		success := call.Success && call.Failure == nil && ((call.Operation == fixtureToolCatalog && call.Definitions != nil && call.Authorization == nil && call.Result == nil) || (call.Operation == fixtureToolAuthorize && call.Definitions == nil && call.Authorization != nil && call.Result == nil) || ((call.Operation == fixtureToolInvoke || call.Operation == fixtureToolReconcile) && call.Definitions == nil && call.Authorization == nil && call.Result != nil))
		failure := !call.Success && call.Failure != nil && call.Definitions == nil && call.Authorization == nil && call.Result == nil && call.Failure.Code != ""
		callIDValid := call.Operation == fixtureToolCatalog && call.ToolCallID == "" || call.Operation != fixtureToolCatalog && strings.TrimSpace(call.ToolCallID) != ""
		if !operationValid || !callIDValid || !validSHA256(call.RequestSHA256) || !(success || failure) {
			return fmt.Errorf("tool fixture call %d is invalid", index)
		}
	}
	return nil
}

func toolFixtureRequestDigest(request agentsdk.ConversationToolRequest) (string, error) {
	copy := request
	copy.LeaseOwner = ""
	projection := struct {
		Request                       agentsdk.ConversationToolRequest
		ResultProducer                *agentsdk.ConversationAuthority
		OutcomeInspectionTokenPresent bool
		SourceAttachments             []agentsdk.ConversationSourceAttachment
	}{
		Request: copy, ResultProducer: request.ResultProducer, OutcomeInspectionTokenPresent: request.OutcomeInspectionToken != "",
		SourceAttachments: append([]agentsdk.ConversationSourceAttachment(nil), request.SourceAttachments...),
	}
	return modelFixtureDigest(projection)
}

func recordedToolFailure(err error) *ToolFixtureFailure {
	failure := &ToolFixtureFailure{Class: string(agentsdk.ErrorClassInternal), Code: "tool_error"}
	var typed *agentsdk.Error
	if errors.As(err, &typed) {
		failure.Class, failure.Code, failure.Retryable = string(typed.Class), strings.TrimSpace(typed.Code), typed.Retryable
	}
	if failure.Code == "" {
		failure.Code = "tool_error"
	}
	return failure
}

func replayToolError(failure *ToolFixtureFailure) error {
	return &agentsdk.Error{Class: agentsdk.ErrorClass(failure.Class), Code: failure.Code, Message: "recorded tool failure: " + failure.Code, Retryable: failure.Retryable}
}

func cloneToolFixture[T any](value T) (T, error) {
	var out T
	raw, err := json.Marshal(value)
	if err != nil {
		return out, fmt.Errorf("clone Tool fixture: %w", err)
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("clone Tool fixture: %w", err)
	}
	return out, nil
}
