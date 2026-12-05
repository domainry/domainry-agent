package conversation

import (
	"context"
	"errors"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type toolEffectHostFixture struct {
	definition          agentsdk.ConversationToolDefinition
	authorizeCalls      int
	batchAuthorizeCalls int
	invokeCalls         int
	batchInvokeCalls    int
	reconcileCalls      int
	batchReconcileCalls int
	denyAuthorizeCall   int
	batchItemError      int
	invokeErr           error
	invokeFailures      int
	batchInvokeFailures int
}

func (host *toolEffectHostFixture) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{cloneToolDefinition(host.definition)}, nil
}

func (host *toolEffectHostFixture) AuthorizeConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	host.authorizeCalls++
	granted := host.authorizeCalls != host.denyAuthorizeCall
	return agentsdk.ConversationToolAuthorization{Granted: granted, Revision: fmt.Sprintf("authorization-%d", host.authorizeCalls)}, nil
}

func (host *toolEffectHostFixture) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.invokeCalls++
	if host.invokeCalls <= host.invokeFailures {
		return agentsdk.ConversationToolResult{}, &agentsdk.Error{Class: agentsdk.ErrorClassUnavailable, Code: "transient_read", Retryable: true}
	}
	if host.invokeErr != nil {
		return agentsdk.ConversationToolResult{}, host.invokeErr
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: []byte(fmt.Sprintf(`{"call_id":%q}`, request.Call.ID))}, nil
}

func (host *toolEffectHostFixture) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.reconcileCalls++
	return agentsdk.ConversationToolResult{Status: "completed", Content: []byte(fmt.Sprintf(`{"call_id":%q}`, request.Call.ID))}, nil
}

func (host *toolEffectHostFixture) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	host.batchAuthorizeCalls++
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	itemErrors := make([]error, len(requests))
	for index := range requests {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: fmt.Sprintf("batch-authorization-%d-%d", host.batchAuthorizeCalls, index)}
		if index == host.batchItemError {
			itemErrors[index] = errors.New("batch authorization source unavailable")
		}
	}
	return authorizations, itemErrors, nil
}

func (host *toolEffectHostFixture) InvokeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	host.batchInvokeCalls++
	results := make([]agentsdk.ConversationToolResult, len(requests))
	itemErrors := make([]error, len(requests))
	for index, request := range requests {
		results[index] = agentsdk.ConversationToolResult{Status: "completed", Content: []byte(fmt.Sprintf(`{"call_id":%q}`, request.Call.ID))}
		if host.batchInvokeCalls <= host.batchInvokeFailures && index%2 == 0 {
			itemErrors[index] = &agentsdk.Error{Class: agentsdk.ErrorClassUnavailable, Code: "transient_read", Retryable: true}
		}
	}
	return results, itemErrors, nil
}

func TestToolEffectHandlerDoesNotRetryInsideHandlerAndKeepsBatchCallsBatched(t *testing.T) {
	definition := toolEffectTestDefinition()
	singleHost := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: -1, invokeFailures: 1}
	single, err := NewToolEffectHandler(definition, singleHost, singleHost)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := NewToolEffectRequest("effect-read-retry", "tool:read-retry", toolEffectTestRequest(definition, 0))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := single.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = single.Execute(t.Context(), prepared); err == nil || singleHost.invokeCalls != 1 {
		t.Fatalf("single retry calls=%d err=%v", singleHost.invokeCalls, err)
	}

	batchHost := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: -1, batchInvokeFailures: 1}
	batchHandler, err := NewToolEffectHandler(definition, batchHost, batchHost)
	if err != nil {
		t.Fatal(err)
	}
	batch := batchHandler.(harnessports.EffectBatchExecutor)
	preparedBatch := make([]harness.PreparedEffect, 10)
	for index := range preparedBatch {
		request, requestErr := NewToolEffectRequest(harness.EffectID(fmt.Sprintf("effect-read-retry-%d", index)), fmt.Sprintf("tool:read-retry:%d", index), toolEffectTestRequest(definition, index))
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		preparedBatch[index], requestErr = batchHandler.Prepare(t.Context(), request)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
	}
	outcomes, err := batch.ExecuteBatch(t.Context(), preparedBatch)
	if err != nil || len(outcomes) != 10 || batchHost.batchInvokeCalls != 1 || batchHost.invokeCalls != 0 {
		t.Fatalf("batch outcomes=%d batch_calls=%d single_calls=%d err=%v", len(outcomes), batchHost.batchInvokeCalls, batchHost.invokeCalls, err)
	}
	for index, outcome := range outcomes {
		failed := index%2 == 0
		usage := outcome.Result.Usage()
		if outcome.Index != index || failed != (outcome.Err != nil) || !failed && (outcome.Result.Outcome() != harness.EffectOutcomeSucceeded || usage == nil || usage.ToolCalls() != 1) {
			t.Fatalf("batch outcome %d=%+v", index, outcome)
		}
	}

	write := definition
	write.Effect, write.Idempotency = "write", "key"
	writeHost := &toolEffectHostFixture{definition: write, denyAuthorizeCall: -1, batchItemError: -1, invokeFailures: 1}
	writeHandler, err := NewToolEffectHandler(write, writeHost, writeHost)
	if err != nil {
		t.Fatal(err)
	}
	writeEffect, err := NewToolEffectRequest("effect-write-no-retry", "tool:write-no-retry", toolEffectTestRequest(write, 0))
	if err != nil {
		t.Fatal(err)
	}
	writePrepared, err := writeHandler.Prepare(t.Context(), writeEffect)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writeHandler.Execute(t.Context(), writePrepared); err == nil || writeHost.invokeCalls != 1 {
		t.Fatalf("write calls=%d err=%v", writeHost.invokeCalls, err)
	}
}

func (host *toolEffectHostFixture) ReconcileConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	host.batchReconcileCalls++
	results := make([]agentsdk.ConversationToolResult, len(requests))
	for index, request := range requests {
		results[index] = agentsdk.ConversationToolResult{Status: "completed", Content: []byte(fmt.Sprintf(`{"call_id":%q}`, request.Call.ID))}
	}
	return results, make([]error, len(requests)), nil
}

func toolEffectTestDefinition() agentsdk.ConversationToolDefinition {
	return agentsdk.ConversationToolDefinition{
		Key: "records_read", Version: "1", ActionKey: "records.read", Effect: "read", Idempotency: "natural",
		InputSchema:  []byte(`{"type":"object","properties":{"index":{"type":"integer"}},"required":["index"],"additionalProperties":false}`),
		OutputSchema: []byte(`{"type":"object","properties":{"call_id":{"type":"string"}},"required":["call_id"],"additionalProperties":false}`), TimeoutMillis: 1000, MaxOutputBytes: 4096,
	}
}

func toolEffectTestRequest(definition agentsdk.ConversationToolDefinition, index int) agentsdk.ConversationToolRequest {
	return agentsdk.ConversationToolRequest{
		Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		ConversationID: "conversation", RunID: "run", Step: 2,
		Call:       agentsdk.ConversationToolCall{ID: fmt.Sprintf("call-%03d", index), Name: definition.Key, Arguments: fmt.Sprintf(`{"index":%d}`, index)},
		Definition: definition, LeaseOwner: "worker", Fence: 7,
		SourceAttachments: []agentsdk.ConversationSourceAttachment{{ConversationID: "conversation", AttachmentID: fmt.Sprintf("attachment-%03d", index), Revision: 1}},
	}
}

func TestToolEffectHandlerCompilerPreservesOneTenAndHundredItems(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			definitions := make([]agentsdk.ConversationToolDefinition, size)
			for index := range definitions {
				definitions[index] = toolEffectTestDefinition()
				definitions[index].Key = fmt.Sprintf("records_read_%03d", index)
				definitions[index].ActionKey = fmt.Sprintf("records.read.%03d", index)
			}
			host := &toolEffectHostFixture{definition: definitions[0], denyAuthorizeCall: -1, batchItemError: -1}
			results := CompileToolEffectHandlers(definitions, host, host)
			if len(results) != size {
				t.Fatalf("batch compilation count = %d, want %d", len(results), size)
			}
			for index, result := range results {
				if result.Index != index || result.ToolKey != definitions[index].Key || result.Handler == nil || result.Err != nil {
					t.Fatalf("batch result[%d] = %+v", index, result)
				}
			}
		})
	}
}

func TestToolEffectHandlerCompilerReportsEveryInvalidItem(t *testing.T) {
	definitions := []agentsdk.ConversationToolDefinition{toolEffectTestDefinition(), toolEffectTestDefinition()}
	definitions[0].InputSchema = []byte(`{`)
	definitions[1].OutputSchema = []byte(`{`)
	host := &toolEffectHostFixture{definition: definitions[0], denyAuthorizeCall: -1, batchItemError: -1}
	results := CompileToolEffectHandlers(definitions, host, host)
	if len(results) != 2 || results[0].Err == nil || results[1].Err == nil {
		t.Fatalf("invalid batch diagnostics = %+v", results)
	}
}

func TestToolEffectHandlerUsesSingleImmediatelyAndTrueBatchForCollections(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			definition := toolEffectTestDefinition()
			host := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: -1}
			handler, err := NewToolEffectHandler(definition, host, host)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := harnessports.NewEffectRegistry(handler)
			if err != nil {
				t.Fatal(err)
			}
			dispatcher, err := execution.NewEffectDispatcher(registry)
			if err != nil {
				t.Fatal(err)
			}
			effects := make([]harness.EffectRequest, size)
			for index := range effects {
				request := toolEffectTestRequest(definition, index)
				effects[index], err = NewToolEffectRequest(harness.EffectID(fmt.Sprintf("effect-%03d", index)), fmt.Sprintf("tool:%03d", index), request)
				if err != nil {
					t.Fatal(err)
				}
			}
			preparation, err := dispatcher.PrepareBatch(t.Context(), effects)
			if err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			for index, outcome := range preparation {
				if outcome.Index != index || outcome.EffectID != effects[index].ID || outcome.Err != nil || !outcome.Prepared.Valid() {
					t.Fatalf("preparation %d=%+v", index, outcome)
				}
				prepared[index] = outcome.Prepared
			}
			executed, err := dispatcher.ExecuteBatch(t.Context(), prepared)
			if err != nil {
				t.Fatal(err)
			}
			for index, outcome := range executed {
				if outcome.Index != index || outcome.EffectID != effects[index].ID || outcome.Err != nil || outcome.Result.Outcome() != harness.EffectOutcomeSucceeded {
					t.Fatalf("execution %d=%+v", index, outcome)
				}
			}
			if size == 1 {
				if host.authorizeCalls != 2 || host.invokeCalls != 1 || host.batchAuthorizeCalls != 0 || host.batchInvokeCalls != 0 {
					t.Fatalf("single calls authorize=%d invoke=%d batch_authorize=%d batch_invoke=%d", host.authorizeCalls, host.invokeCalls, host.batchAuthorizeCalls, host.batchInvokeCalls)
				}
			} else if host.authorizeCalls != 0 || host.invokeCalls != 0 || host.batchAuthorizeCalls != 2 || host.batchInvokeCalls != 1 {
				t.Fatalf("batch calls authorize=%d invoke=%d batch_authorize=%d batch_invoke=%d", host.authorizeCalls, host.invokeCalls, host.batchAuthorizeCalls, host.batchInvokeCalls)
			}
		})
	}
}

func TestToolEffectHandlerReauthorizesBeforeInvokeAndPreservesDenialCause(t *testing.T) {
	definition := toolEffectTestDefinition()
	host := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: 2, batchItemError: -1}
	handler, err := NewToolEffectHandler(definition, host, host)
	if err != nil {
		t.Fatal(err)
	}
	request := toolEffectTestRequest(definition, 0)
	effect, err := NewToolEffectRequest("effect-denied", "tool:denied", request)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	_, err = handler.Execute(t.Context(), prepared)
	if !errors.Is(err, ErrToolEffectAuthorizationDenied) || host.invokeCalls != 0 {
		t.Fatalf("reauthorization err=%v invoke_calls=%d", err, host.invokeCalls)
	}
	var classified harnessports.EffectExecutionError
	if !errors.As(err, &classified) || classified.EffectFailure().Class() != harness.FailureClassAuthorization || classified.EffectFailure().Code() != "tool_access_denied" {
		t.Fatalf("classified denial=%v", err)
	}
}

func TestToolEffectHandlerKeepsBatchItemFailureAttachedToOriginalEffect(t *testing.T) {
	definition := toolEffectTestDefinition()
	host := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: 1}
	handler, err := NewToolEffectHandler(definition, host, host)
	if err != nil {
		t.Fatal(err)
	}
	batch, ok := handler.(harnessports.EffectBatchPreparer)
	if !ok {
		t.Fatal("batch Handler capability missing")
	}
	effects := make([]harness.EffectRequest, 3)
	for index := range effects {
		effects[index], err = NewToolEffectRequest(harness.EffectID(fmt.Sprintf("effect-%d", index)), fmt.Sprintf("tool:%d", index), toolEffectTestRequest(definition, index))
		if err != nil {
			t.Fatal(err)
		}
	}
	outcomes, err := batch.PrepareBatch(t.Context(), effects)
	if err != nil || outcomes[0].Err != nil || outcomes[2].Err != nil || outcomes[1].Err == nil || outcomes[1].Index != 1 || outcomes[1].EffectID != effects[1].ID {
		t.Fatalf("batch preparation outcomes=%+v err=%v", outcomes, err)
	}
}

func TestToolEffectHandlerClassifiesWriteInvocationErrorAsUncertain(t *testing.T) {
	definition := toolEffectTestDefinition()
	definition.Effect, definition.Idempotency = "write", "key"
	want := errors.New("connection lost after request send")
	host := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: -1, invokeErr: want}
	handler, err := NewToolEffectHandler(definition, host, host)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := NewToolEffectRequest("effect-write-uncertain", "tool:write-uncertain", toolEffectTestRequest(definition, 0))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	_, err = handler.Execute(t.Context(), prepared)
	var classified harnessports.EffectExecutionError
	if !errors.Is(err, want) || !errors.As(err, &classified) || classified.EffectOutcome() != harness.EffectOutcomeUncertain || classified.EffectFailure().Class() != harness.FailureClassUncertain || classified.EffectFailure().Code() != "external_result_unknown" {
		t.Fatalf("write invocation classification=%v", err)
	}
}

func TestToolEffectHandlerUsesTrueBatchReconciliationForRecoveredCollections(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			definition := toolEffectTestDefinition()
			definition.Effect, definition.Idempotency = "write", "reconcile"
			host := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: -1}
			handler, err := NewToolEffectHandler(definition, host, host)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := harnessports.NewEffectRegistry(handler)
			if err != nil {
				t.Fatal(err)
			}
			dispatcher, err := execution.NewEffectDispatcher(registry)
			if err != nil {
				t.Fatal(err)
			}
			effects := make([]harness.EffectRequest, size)
			for index := range effects {
				effects[index], err = NewToolEffectRequest(harness.EffectID(fmt.Sprintf("effect-reconcile-%03d", index)), fmt.Sprintf("tool:reconcile:%03d", index), toolEffectTestRequest(definition, index))
				if err != nil {
					t.Fatal(err)
				}
			}
			preparation, err := dispatcher.PrepareBatch(t.Context(), effects)
			if err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			for index, outcome := range preparation {
				if outcome.Err != nil {
					t.Fatal(outcome.Err)
				}
				prepared[index] = outcome.Prepared
			}
			outcomes, err := dispatcher.ReconcileBatch(t.Context(), prepared)
			if err != nil || len(outcomes) != size {
				t.Fatalf("reconcile outcomes=%d err=%v", len(outcomes), err)
			}
			if size == 1 {
				if host.reconcileCalls != 1 || host.batchReconcileCalls != 0 || host.authorizeCalls != 2 || host.batchAuthorizeCalls != 0 {
					t.Fatalf("single reconcile=%d batch=%d authorize=%d batch_authorize=%d", host.reconcileCalls, host.batchReconcileCalls, host.authorizeCalls, host.batchAuthorizeCalls)
				}
			} else if host.reconcileCalls != 0 || host.batchReconcileCalls != 1 || host.authorizeCalls != 0 || host.batchAuthorizeCalls != 2 {
				t.Fatalf("batch reconcile=%d batch=%d authorize=%d batch_authorize=%d", host.reconcileCalls, host.batchReconcileCalls, host.authorizeCalls, host.batchAuthorizeCalls)
			}
		})
	}
}
