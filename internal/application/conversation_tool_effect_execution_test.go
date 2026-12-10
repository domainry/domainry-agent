package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

type conversationEffectExecutionRepository struct {
	persistence.ConversationRepository
}

type conversationPlanRejectionRepository struct {
	persistence.ConversationRepository
	calls int
}

func (repo *conversationPlanRejectionRepository) RejectExecutionTools(_ context.Context, _ persistence.ConversationClaim, step int, callIDs []string, results []agentsdk.ConversationToolResult) ([]persistence.ConversationToolExecution, []bool, error) {
	repo.calls++
	if len(callIDs) != len(results) {
		return nil, nil, fmt.Errorf("rejection fixture length mismatch")
	}
	records := make([]persistence.ConversationToolExecution, len(callIDs))
	for index, callID := range callIDs {
		result := results[index]
		records[index] = persistence.ConversationToolExecution{Step: step, Call: agentsdk.ConversationToolCall{ID: callID}, State: "completed", Result: &result}
	}
	return records, make([]bool, len(callIDs)), nil
}

type conversationEffectClock struct{ now time.Time }

func (clock conversationEffectClock) Now() time.Time { return clock.now }

type conversationEffectCommitStore struct {
	mu       sync.Mutex
	current  harness.CommittedState
	commits  []harness.CommitRequest
	prepared map[harness.EffectID]harness.PreparedEffect
}

func (store *conversationEffectCommitStore) LoadCommittedState(_ context.Context, namespace, scope string, runID harness.RunID) (harness.CommittedState, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.current.RunNamespace != namespace || store.current.ScopeKey != scope || store.current.State.RunID() != runID {
		return harness.CommittedState{}, false, nil
	}
	return store.current, true, nil
}

func (store *conversationEffectCommitStore) CommitDecision(_ context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := request.Validate(); err != nil {
		return harness.CommitReceipt{}, err
	}
	if request.RunNamespace != store.current.RunNamespace || request.ScopeKey != store.current.ScopeKey || request.Fence != store.current.Fence || request.ExpectedRevision != store.current.Revision || !request.Decision.Transition.Before.Equal(store.current.State) {
		return harness.CommitReceipt{}, harness.ErrRevisionConflict
	}
	digest, err := request.Digest()
	if err != nil {
		return harness.CommitReceipt{}, err
	}
	store.commits = append(store.commits, request)
	if store.prepared == nil {
		store.prepared = make(map[harness.EffectID]harness.PreparedEffect, len(request.PreparedEffects))
	}
	for _, prepared := range request.PreparedEffects {
		store.prepared[prepared.Request().ID] = prepared.Clone()
	}
	store.current.Revision = request.Decision.Transition.After.Sequence()
	store.current.State = request.Decision.Transition.After.Clone()
	store.current.Digest = digest
	return harness.CommitReceipt{RunID: store.current.State.RunID(), Revision: store.current.Revision, Digest: digest}, nil
}

func (store *conversationEffectCommitStore) LoadPreparedEffects(_ context.Context, namespace, scope string, runID harness.RunID, effectIDs []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.current.RunNamespace != namespace || store.current.ScopeKey != scope || store.current.State.RunID() != runID {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	records := make([]harnessports.PreparedEffectRecord, len(effectIDs))
	for index, effectID := range effectIDs {
		prepared, found := store.prepared[effectID]
		if !found {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		records[index] = harnessports.PreparedEffectRecord{Index: index, EffectID: effectID, Prepared: prepared.Clone()}
	}
	return records, nil
}

type conversationEffectBatchHost struct {
	definition agentsdk.ConversationToolDefinition

	catalogCalls        int
	authorizeCalls      int
	authorizeBatchCalls int
	invokeCalls         int
	invokeBatchCalls    int
}

func (host *conversationEffectBatchHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	host.catalogCalls++
	return []agentsdk.ConversationToolDefinition{host.definition}, nil
}

func (host *conversationEffectBatchHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	host.authorizeCalls++
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "authorization-v1"}, nil
}

func (host *conversationEffectBatchHost) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.invokeCalls++
	return conversationEffectResult(request.Call.ID), nil
}

func (host *conversationEffectBatchHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected reconciliation")
}

func (host *conversationEffectBatchHost) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	host.authorizeBatchCalls++
	values := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range values {
		values[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "authorization-v1"}
	}
	return values, nil, nil
}

func (host *conversationEffectBatchHost) InvokeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	host.invokeBatchCalls++
	values := make([]agentsdk.ConversationToolResult, len(requests))
	for index, request := range requests {
		values[index] = conversationEffectResult(request.Call.ID)
	}
	return values, nil, nil
}

type conversationEffectSingleHost struct {
	definition     agentsdk.ConversationToolDefinition
	catalogCalls   int
	authorizeCalls int
	invokeCalls    int
	invocations    []agentsdk.ConversationToolRequest
}

type conversationEffectCatalogBatchAuthorizer struct {
	host       *conversationEffectSingleHost
	batchCalls int
}

func (authorizer *conversationEffectCatalogBatchAuthorizer) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return authorizer.host.AuthorizeConversationTool(ctx, request)
}

func (authorizer *conversationEffectCatalogBatchAuthorizer) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	authorizer.batchCalls++
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range authorizations {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true}
	}
	return authorizations, make([]error, len(requests)), nil
}

type conversationEffectRetryHost struct {
	conversationEffectSingleHost
	failures int
}

func (host *conversationEffectRetryHost) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.invokeCalls++
	host.invocations = append(host.invocations, request)
	if host.failures > 0 {
		host.failures--
		return agentsdk.ConversationToolResult{}, &toolsdk.Error{Class: toolsdk.ErrorClassUnavailable, Code: "fixture.unavailable", Retryable: true}
	}
	return conversationEffectResult(request.Call.ID), nil
}

type conversationEffectMixedHost struct {
	definitions    []agentsdk.ConversationToolDefinition
	authorizeCalls atomic.Int64
	invokeCalls    atomic.Int64
}

func (host *conversationEffectMixedHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return append([]agentsdk.ConversationToolDefinition(nil), host.definitions...), nil
}

func (host *conversationEffectMixedHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	host.authorizeCalls.Add(1)
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "mixed-v1"}, nil
}

func (host *conversationEffectMixedHost) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.invokeCalls.Add(1)
	return conversationEffectResult(request.Call.ID), nil
}

func (*conversationEffectMixedHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected reconciliation")
}

type conversationCodingEffectRuntime struct {
	requests []agentsdk.ConversationCodingRequest
}

func (runtime *conversationCodingEffectRuntime) ExecuteConversationCoding(_ context.Context, request agentsdk.ConversationCodingRequest) (agentsdk.ConversationToolResult, error) {
	runtime.requests = append(runtime.requests, request)
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"path":"main.go","content":"package main","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","offset":0,"next_offset":12,"complete":true}`)}, nil
}

func (*conversationCodingEffectRuntime) CloseConversationCodingScope(context.Context, agentsdk.ConversationCodingScope) error {
	return nil
}

func (host *conversationEffectSingleHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	host.catalogCalls++
	return []agentsdk.ConversationToolDefinition{host.definition}, nil
}

func (host *conversationEffectSingleHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	host.authorizeCalls++
	return agentsdk.ConversationToolAuthorization{Granted: true}, nil
}

func (host *conversationEffectSingleHost) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.invokeCalls++
	host.invocations = append(host.invocations, request)
	return conversationEffectResult(request.Call.ID), nil
}

func (host *conversationEffectSingleHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected reconciliation")
}

func conversationEffectDefinition() agentsdk.ConversationToolDefinition {
	return agentsdk.ConversationToolDefinition{
		Key: "batch_read", Version: "1", Description: "Read a test item", ActionKey: "test.batch_read",
		Effect: "read", Idempotency: "natural", Parallelism: toolsdk.ToolParallelismIndependentRead,
		InputSchema:   json.RawMessage(`{"type":"object","additionalProperties":false}`),
		OutputSchema:  json.RawMessage(`{"type":"object","properties":{"call_id":{"type":"string"}},"required":["call_id"],"additionalProperties":false}`),
		TimeoutMillis: 1000, MaxOutputBytes: 4096,
	}
}

func conversationEffectResult(callID string) agentsdk.ConversationToolResult {
	content, _ := json.Marshal(map[string]string{"call_id": callID})
	return agentsdk.ConversationToolResult{Status: "completed", Content: content}
}

func newConversationEffectSession(t *testing.T, claim persistence.ConversationClaim) (*execution.RunSession, *conversationEffectCommitStore) {
	return newConversationEffectSessionWithPolicy(t, claim, harness.NoRetryPolicy(), time.UnixMilli(100), nil)
}

func newConversationEffectSessionWithPolicy(t *testing.T, claim persistence.ConversationClaim, retryPolicy harness.RetryPolicy, now time.Time, store *conversationEffectCommitStore) (*execution.RunSession, *conversationEffectCommitStore) {
	t.Helper()
	fence := harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence}
	if store == nil {
		state, err := harness.NewStateWithRetryPolicy(harness.RunID(claim.Run.ID), retryPolicy)
		if err != nil {
			t.Fatal(err)
		}
		store = &conversationEffectCommitStore{current: harness.CommittedState{
			RunNamespace: enterpriseconversation.RunNamespace,
			ScopeKey:     enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID),
			Fence:        fence,
			Digest:       harness.NewDigest([]byte("initial Conversation Effect state")),
			State:        state,
		}}
	}
	stores, err := harnessports.NewRunStores(store, store)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := execution.NewRunRuntime(harness.NewStateMachineKernel(), stores, conversationEffectClock{now: now})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), execution.RunLease{
		Namespace: store.current.RunNamespace, ScopeKey: store.current.ScopeKey, RunID: store.current.State.RunID(), Fence: fence,
	})
	if err != nil {
		t.Fatal(err)
	}
	if session.State().Status() == harness.RunStateQueued {
		if _, err = session.Start(t.Context(), execution.DecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
	}
	return session, store
}

func conversationEffectFixture(t *testing.T, size int, host agentsdk.ConversationToolHost) (*ConversationService, *execution.RunSession, *conversationEffectCommitStore, persistence.ConversationClaim, persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall) {
	t.Helper()
	definition := conversationEffectDefinition()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	claim := persistence.ConversationClaim{
		Authority: authority, Owner: "worker-1", Fence: 1,
		Run: agentsdk.ConversationRun{ID: fmt.Sprintf("run-effect-production-%d", size), ConversationID: "conversation-effect-production", Attempt: 1},
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo: &conversationEffectExecutionRepository{},
		options: ConversationOptions{
			ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{definition}, ExternalCallTimeout: time.Second,
		}},
	})
	if err := service.assembleConversationEffectRuntime(); err != nil {
		t.Fatal(err)
	}
	session, store := newConversationEffectSession(t, claim)
	calls := make([]agentsdk.ConversationToolCall, size)
	for index := range calls {
		calls[index] = agentsdk.ConversationToolCall{ID: fmt.Sprintf("call-%03d", index), Name: definition.Key, Arguments: `{}`}
	}
	step := persistence.ConversationExecutionStep{Number: 2, Input: agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{definition}, MaxParallelTools: 16}}
	return service, session, store, claim, step, calls
}

func TestConversationExecutionUsesOneEffectLifecycleForCurrentModelStep(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			definition := conversationEffectDefinition()
			host := &conversationEffectBatchHost{definition: definition}
			service, session, store, claim, step, calls := conversationEffectFixture(t, size, host)
			before := len(store.commits)
			results, err := service.executeConversationTools(t.Context(), session, claim, step, calls)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(store.commits) - before; got != 2 {
				t.Fatalf("Effect lifecycle commits=%d want=2", got)
			}
			if len(results) != size || len(session.State().Effects()) != size {
				t.Fatalf("results=%d Effects=%d want=%d", len(results), len(session.State().Effects()), size)
			}
			for index, result := range results {
				var payload struct {
					CallID string `json:"call_id"`
				}
				if result.Status != "completed" || json.Unmarshal(result.Content, &payload) != nil || payload.CallID != calls[index].ID {
					t.Fatalf("result %d lost stable association: %+v", index, result)
				}
				if session.State().Effects()[index].State() != harness.EffectStateSucceeded {
					t.Fatalf("Effect %d state=%s", index, session.State().Effects()[index].State())
				}
			}
			if host.catalogCalls != 1 {
				t.Fatalf("catalog calls=%d want=1", host.catalogCalls)
			}
			if size == 1 {
				if host.authorizeCalls != 2 || host.invokeCalls != 1 || host.authorizeBatchCalls != 0 || host.invokeBatchCalls != 0 {
					t.Fatalf("single external calls authorize=%d invoke=%d batch_authorize=%d batch_invoke=%d", host.authorizeCalls, host.invokeCalls, host.authorizeBatchCalls, host.invokeBatchCalls)
				}
			} else if host.authorizeCalls != 0 || host.invokeCalls != 0 || host.authorizeBatchCalls != 2 || host.invokeBatchCalls != 1 {
				t.Fatalf("batch external calls authorize=%d invoke=%d batch_authorize=%d batch_invoke=%d", host.authorizeCalls, host.invokeCalls, host.authorizeBatchCalls, host.invokeBatchCalls)
			}
			dispatchStarted, settled := store.commits[before], store.commits[before+1]
			if dispatchStarted.Decision.Transition.Signal != harness.SignalKindDispatchStarted || len(dispatchStarted.PreparedEffects) != size || len(dispatchStarted.Projections) != 1 || len(settled.Projections) != 1 {
				t.Fatalf("collection commits signal=%s prepared=%d start projections=%d settle projections=%d", dispatchStarted.Decision.Transition.Signal, len(dispatchStarted.PreparedEffects), len(dispatchStarted.Projections), len(settled.Projections))
			}
		})
	}
}

func TestConversationPlannedMultiCallIsRejectedBeforeExternalExecution(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectBatchHost{definition: definition}
	repository := &conversationPlanRejectionRepository{}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repository,
		options: ConversationOptions{
			ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{definition}, ExternalCallTimeout: time.Second,
		}},
	})
	claim := persistence.ConversationClaim{
		Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Run:       agentsdk.ConversationRun{ID: "planned-multi-call", ConversationID: "conversation", Attempt: 1, Plan: &agentsdk.ConversationRunPlan{Key: "ordered"}},
	}
	step := persistence.ConversationExecutionStep{Number: 0, Input: agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{definition}}}
	calls := []agentsdk.ConversationToolCall{
		{ID: "call-one", Name: definition.Key, Arguments: `{}`},
		{ID: "call-two", Name: definition.Key, Arguments: `{}`},
	}
	results, err := service.executeConversationTools(t.Context(), nil, claim, step, calls)
	if err != nil {
		t.Fatal(err)
	}
	if repository.calls != 1 || len(results) != len(calls) {
		t.Fatalf("batch rejection calls=%d results=%d", repository.calls, len(results))
	}
	if host.catalogCalls != 0 || host.authorizeCalls != 0 || host.authorizeBatchCalls != 0 || host.invokeCalls != 0 || host.invokeBatchCalls != 0 {
		t.Fatalf("planned multi-call reached external host: %+v", host)
	}
	for index, result := range results {
		failure, decodeErr := conversationToolErrorPayload(result)
		if decodeErr != nil || failure.Code() != "run_plan_step_unexpected" || failure.Recovery() != harness.ErrorRecoveryFollowPlan {
			t.Fatalf("result %d=%+v failure=%+v err=%v", index, result, failure, decodeErr)
		}
	}
}

func TestConversationExecutionLimitRejectsCollectionWithOnePersistenceCall(t *testing.T) {
	t.Parallel()

	definition := conversationEffectDefinition()
	repository := &conversationPlanRejectionRepository{}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repository}})
	claim := persistence.ConversationClaim{
		Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Run:       agentsdk.ConversationRun{ID: "execution-limit", ConversationID: "conversation", Attempt: 1},
	}
	step := persistence.ConversationExecutionStep{Number: 2, Input: agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{definition}}}
	calls := []agentsdk.ConversationToolCall{
		{ID: "call-one", Name: definition.Key, Arguments: `{}`},
		{ID: "call-two", Name: definition.Key, Arguments: `{}`},
	}
	results, err := service.rejectConversationToolExecutionLimitBatch(t.Context(), claim, step, calls)
	if err != nil {
		t.Fatal(err)
	}
	if repository.calls != 1 || len(results) != len(calls) {
		t.Fatalf("batch rejection calls=%d results=%d", repository.calls, len(results))
	}
	for index, result := range results {
		failure, decodeErr := conversationToolErrorPayload(result)
		if decodeErr != nil || failure.Code() != "execution_limit" || failure.Recovery() != "" {
			t.Fatalf("result %d=%+v failure=%+v err=%v", index, result, failure, decodeErr)
		}
	}
}

func TestConversationPlannedUnexpectedSingleCallIsRejectedBeforeExternalExecution(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectBatchHost{definition: definition}
	repository := &conversationPlanRejectionRepository{}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repository, options: ConversationOptions{ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{definition}}}})
	claim := persistence.ConversationClaim{
		Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Run: agentsdk.ConversationRun{ID: "planned-single-repeat", ConversationID: "conversation", Attempt: 1, Plan: &agentsdk.ConversationRunPlan{Steps: []agentsdk.ConversationRunPlanStep{
			{Key: "read", Status: agentsdk.ConversationRunProgressCompleted, CallID: "original", Binding: agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingTool, Tools: []string{definition.Key}}},
			{Key: "calculate", Status: agentsdk.ConversationRunProgressPlanned, Binding: agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingModel}},
		}}},
	}
	step := persistence.ConversationExecutionStep{Number: 1, Input: agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{definition}}}
	results, err := service.executeConversationTools(t.Context(), nil, claim, step, []agentsdk.ConversationToolCall{{ID: "repeat", Name: definition.Key, Arguments: `{}`}})
	if err != nil || repository.calls != 1 || len(results) != 1 || results[0].ErrorCode != "run_plan_step_unexpected" {
		t.Fatalf("single plan rejection results=%+v calls=%d err=%v", results, repository.calls, err)
	}
	if host.catalogCalls != 0 || host.authorizeCalls != 0 || host.authorizeBatchCalls != 0 || host.invokeCalls != 0 || host.invokeBatchCalls != 0 {
		t.Fatalf("unexpected single call reached external host: %+v", host)
	}
}

func TestConversationRetrySafeToolFailureSchedulesDurableAttemptWithoutInlineReplay(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectRetryHost{conversationEffectSingleHost: conversationEffectSingleHost{definition: definition}, failures: 1}
	service, _, _, claim, step, calls := conversationEffectFixture(t, 1, host)
	claim.Run.CreatedAt = time.Now().UTC()
	retryPolicy, err := harness.NewRetryPolicy(harness.RetryPolicySpec{MaxAttempts: 3, BaseDelayMillis: 10, MaxDelayMillis: 100, MaxElapsedMillis: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	session, store := newConversationEffectSessionWithPolicy(t, claim, retryPolicy, now, nil)
	results, handled, err := service.executeConversationToolEffectBatch(t.Context(), session, claim, step, calls)
	var deferred *conversationRunRetryDeferred
	if !handled || results != nil || !errors.As(err, &deferred) || host.invokeCalls != 1 || session.State().Status() != harness.RunStateRetryScheduled || session.State().RetryAtUnixMilli() != deferred.ReadyAt.UnixMilli() {
		t.Fatalf("first attempt results=%v handled=%v err=%v invokes=%d state=%s retry_at=%d", results, handled, err, host.invokeCalls, session.State().Status(), session.State().RetryAtUnixMilli())
	}
	firstEffects := session.State().Effects()
	if len(firstEffects) != 1 || firstEffects[0].State() != harness.EffectStateFailed || firstEffects[0].Failure() == nil || firstEffects[0].Failure().Class() != harness.FailureClassRetryable {
		t.Fatalf("first Effect settlement=%+v", firstEffects)
	}
	resumedClaim := claim
	resumedClaim.Owner = "worker-2"
	resumedClaim.Fence++
	store.mu.Lock()
	store.current.Fence = harness.LeaseFence{Owner: resumedClaim.Owner, Token: resumedClaim.Fence}
	store.mu.Unlock()
	resumed, _ := newConversationEffectSessionWithPolicy(t, resumedClaim, retryPolicy, deferred.ReadyAt.Add(time.Millisecond), store)
	if _, err = resumed.RetryReady(t.Context(), execution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	results, handled, err = service.executeConversationToolEffectBatch(t.Context(), resumed, resumedClaim, step, calls)
	if err != nil || !handled || len(results) != 1 || results[0].Status != "completed" || host.invokeCalls != 2 {
		t.Fatalf("retry results=%+v handled=%v err=%v invokes=%d", results, handled, err, host.invokeCalls)
	}
	effects := resumed.State().Effects()
	if len(effects) != 2 || effects[0].ID() == effects[1].ID() || effects[0].Request().IdempotencyKey != effects[1].Request().IdempotencyKey || effects[0].Request().Input.Digest() != effects[1].Request().Input.Digest() || effects[1].State() != harness.EffectStateSucceeded || effects[1].Request().Operation == nil || effects[1].Request().Operation.Attempt() != 2 {
		t.Fatalf("durable Tool retry attempts=%+v", effects)
	}
	if len(host.invocations) != 2 || host.invocations[0].LeaseOwner != claim.Owner || host.invocations[0].Fence != claim.Fence || host.invocations[1].LeaseOwner != resumedClaim.Owner || host.invocations[1].Fence != resumedClaim.Fence {
		t.Fatalf("host did not receive current claim per attempt: %+v", host.invocations)
	}
}

func TestConversationExecutionDispatchesMixedHandlersWithoutLegacyFallback(t *testing.T) {
	first := conversationEffectDefinition()
	second := first
	second.Key, second.ActionKey = "second_read", "test.second_read"
	host := &conversationEffectMixedHost{definitions: []agentsdk.ConversationToolDefinition{first, second}}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	claim := persistence.ConversationClaim{
		Authority: authority, Owner: "worker-1", Fence: 1,
		Run: agentsdk.ConversationRun{ID: "run-effect-mixed", ConversationID: "conversation-effect-mixed", Attempt: 1},
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo: &conversationEffectExecutionRepository{},
		options: ConversationOptions{
			ToolHost: host, ToolDefinitions: host.definitions, ExternalCallTimeout: time.Second,
		}},
	})
	if err := service.assembleConversationEffectRuntime(); err != nil {
		t.Fatal(err)
	}
	session, store := newConversationEffectSession(t, claim)
	calls := []agentsdk.ConversationToolCall{
		{ID: "call-first", Name: first.Key, Arguments: `{}`},
		{ID: "call-second", Name: second.Key, Arguments: `{}`},
	}
	step := persistence.ConversationExecutionStep{Number: 0, Input: agentsdk.ConversationStepRequest{Tools: host.definitions, MaxParallelTools: 2}}
	results, err := service.executeConversationTools(t.Context(), session, claim, step, calls)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Status != "completed" || results[1].Status != "completed" || len(store.commits) != 3 {
		t.Fatalf("mixed results=%+v commits=%d", results, len(store.commits))
	}
	// Each immutable Handler owns a different Tool contract, so the Dispatcher
	// invokes each singleton group once; there is no possible same-handler batch.
	if host.authorizeCalls.Load() != 4 || host.invokeCalls.Load() != 2 {
		t.Fatalf("mixed handler calls authorize=%d invoke=%d", host.authorizeCalls.Load(), host.invokeCalls.Load())
	}
}

func TestConversationLifecycleToolStagesRemainInsideEffectJournal(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectSingleHost{definition: definition}
	service, session, store, claim, step, calls := conversationEffectFixture(t, 1, host)
	policyCalls, observerCalls := 0, 0
	policy := &applicationLifecycleExtension{
		definition: applicationLifecycleDefinition("effect-policy", 1, agentsdk.ConversationLifecycleKindPolicy, agentsdk.ConversationLifecycleFailureFailClosed, agentsdk.ConversationLifecycleToolBefore),
		handle:     func(agentsdk.ConversationLifecycleEvent) { policyCalls++ },
	}
	observer := &applicationLifecycleExtension{
		definition: applicationLifecycleDefinition("effect-observer", 2, agentsdk.ConversationLifecycleKindObserver, agentsdk.ConversationLifecycleFailureContinue, agentsdk.ConversationLifecycleToolCompleted),
		handle:     func(agentsdk.ConversationLifecycleEvent) { observerCalls++ },
	}
	policies, observers, manifest, err := prepareConversationLifecycle(
		[]ConversationLifecyclePolicyRegistration{applicationLifecyclePolicy(policy)},
		[]ConversationLifecycleObserverRegistration{applicationLifecycleObserver(observer, harness.ExtensionIdempotent)},
	)
	if err != nil {
		t.Fatal(err)
	}
	service.lifecyclePolicies, service.lifecycleObservers, service.lifecycleManifest = policies, observers, manifest
	service.lifecycleDiagnostics = newConversationLifecycleDiagnosticQueue(8)

	results, err := service.executeConversationTools(t.Context(), session, claim, step, calls)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != "completed" || policyCalls != 1 || observerCalls != 1 || host.invokeCalls != 1 {
		t.Fatalf("results=%+v policy=%d observer=%d invokes=%d", results, policyCalls, observerCalls, host.invokeCalls)
	}
	if len(store.commits) != 3 || len(session.State().Effects()) != 1 || session.State().Effects()[0].State() != harness.EffectStateSucceeded {
		t.Fatalf("commits=%d Effects=%+v", len(store.commits), session.State().Effects())
	}
}

func TestConversationProductAdapterRejectsTopLevelExecution(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectSingleHost{definition: definition}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host}}})
	adapter := conversationProductToolExecutionAdapter{service: conversationDependenciesForTest(service)}
	_, err := adapter.Execute(t.Context(), conversationToolExecutionInput{
		request: agentsdk.ConversationToolRequest{Definition: definition, Call: agentsdk.ConversationToolCall{ID: "top", Name: definition.Key, Arguments: `{}`}},
	})
	if err == nil || err.Error() != "agent.conversation.tool_effect_required" || host.invokeCalls != 0 {
		t.Fatalf("top-level Adapter bypass err=%v invokes=%d", err, host.invokeCalls)
	}
}

func TestConversationEffectBatchCapabilityFailureOccursBeforePrepare(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectSingleHost{definition: definition}
	service, session, store, claim, step, calls := conversationEffectFixture(t, 10, host)
	before := len(store.commits)
	results, handled, err := service.executeConversationToolEffectBatch(t.Context(), session, claim, step, calls)
	if !errors.Is(err, execution.ErrEffectBatchUnsupported) || !handled || results != nil {
		t.Fatalf("unsupported true batch results=%v handled=%v err=%v", results, handled, err)
	}
	if len(store.commits) != before || host.authorizeCalls != 0 || host.invokeCalls != 0 {
		t.Fatalf("fallback crossed Prepare boundary commits=%d authorize=%d invoke=%d", len(store.commits)-before, host.authorizeCalls, host.invokeCalls)
	}
}

func TestConversationInteractionNeverEntersToolEffectRuntime(t *testing.T) {
	definition := conversationEffectDefinition()
	host := &conversationEffectBatchHost{definition: definition}
	service, session, store, claim, step, calls := conversationEffectFixture(t, 1, host)
	registry, err := assembleConversationInteractionRegistry()
	if err != nil {
		t.Fatal(err)
	}
	service.interactionRegistry = registry
	calls[0].Name = "ask_user"
	before := len(store.commits)
	results, handled, err := service.executeConversationToolEffectBatch(t.Context(), session, claim, step, calls)
	if err != nil || handled || results != nil {
		t.Fatalf("Interaction entered Effect runtime results=%v handled=%v err=%v", results, handled, err)
	}
	if len(store.commits) != before || host.authorizeCalls != 0 || host.authorizeBatchCalls != 0 || host.invokeCalls != 0 || host.invokeBatchCalls != 0 {
		t.Fatalf("Interaction crossed Effect boundary commits=%d authorize=%d/%d invoke=%d/%d", len(store.commits)-before, host.authorizeCalls, host.authorizeBatchCalls, host.invokeCalls, host.invokeBatchCalls)
	}
}

func TestConversationCodingUsesGenericEffectLifecycle(t *testing.T) {
	productDefinition := conversationEffectDefinition()
	host := &conversationEffectSingleHost{definition: productDefinition}
	personalAuthorizer := &conversationEffectCatalogBatchAuthorizer{host: host}
	coding := &conversationCodingEffectRuntime{}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	claim := persistence.ConversationClaim{
		Authority: authority, Owner: "worker-1", Fence: 1,
		Run: agentsdk.ConversationRun{ID: "run-coding-effect", ConversationID: "conversation-coding-effect", Attempt: 1},
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo: &conversationEffectExecutionRepository{},
		options: ConversationOptions{
			ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{productDefinition}, PersonalAuthorizer: personalAuthorizer,
			CodingRuntime: coding, ExternalCallTimeout: time.Second,
		}},
	})
	if err := service.assembleConversationEffectRuntime(); err != nil {
		t.Fatal(err)
	}
	session, store := newConversationEffectSession(t, claim)
	definition := agentsdk.ConversationCodingTools()[0]
	step := persistence.ConversationExecutionStep{Number: 2, Input: agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{definition}}}
	call := agentsdk.ConversationToolCall{ID: "coding-call", Name: definition.Key, Arguments: `{"path":"main.go"}`}
	before := len(store.commits)
	results, err := service.executeConversationTools(t.Context(), session, claim, step, []agentsdk.ConversationToolCall{call})
	if err != nil {
		t.Fatalf("Coding Effect failed after %d personal authorizations: %v", host.authorizeCalls, err)
	}
	if len(results) != 1 || results[0].Status != "completed" || len(store.commits)-before != 2 {
		t.Fatalf("Coding Effect results=%+v lifecycle commits=%d", results, len(store.commits)-before)
	}
	if host.invokeCalls != 0 || len(coding.requests) != 1 || coding.requests[0].Tool != definition.Key || coding.requests[0].Reconcile || coding.requests[0].IdempotencyKey == "" {
		t.Fatalf("Coding routing product invokes=%d requests=%+v", host.invokeCalls, coding.requests)
	}
	if host.authorizeCalls != 2 || personalAuthorizer.batchCalls != 1 {
		t.Fatalf("Coding authorization singular/batch calls=%d/%d want 2/1", host.authorizeCalls, personalAuthorizer.batchCalls)
	}
}
