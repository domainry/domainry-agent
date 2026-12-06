package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationPlanSourceBatchProbe struct {
	privatePeerSources
	persistence.ConversationArtifactRepository
	resultRecords       map[dataaccess.ConversationExecutionCallQuery]persistence.ConversationToolExecution
	artifactRecords     map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord
	resultBatchCalls    int
	resultBatchItems    int
	resultSingleCalls   int
	artifactBatchCalls  int
	artifactBatchItems  int
	artifactSingleCalls int
	resultBatchErr      error
}

func (probe *conversationPlanSourceBatchProbe) ConversationResult(context.Context, agentsdk.ConversationResultReference, agentsdk.ConversationAuthority) (persistence.ConversationToolExecution, error) {
	probe.resultSingleCalls++
	return persistence.ConversationToolExecution{}, errors.New("single Conversation Result read must not be used")
}

func (probe *conversationPlanSourceBatchProbe) ConversationExecutionCalls(_ context.Context, queries []dataaccess.ConversationExecutionCallQuery) ([]dataaccess.ConversationExecutionCallResult, error) {
	probe.resultBatchCalls++
	probe.resultBatchItems += len(queries)
	if probe.resultBatchErr != nil {
		return nil, probe.resultBatchErr
	}
	results := make([]dataaccess.ConversationExecutionCallResult, len(queries))
	for index, query := range queries {
		record, found := probe.resultRecords[query]
		results[index] = dataaccess.ConversationExecutionCallResult{Query: query, Record: record}
		if !found {
			results[index].Err = conversationFailure("not_found", "tool_call_not_found")
		}
	}
	return results, nil
}

func (probe *conversationPlanSourceBatchProbe) ArtifactRecord(context.Context, string, int64, agentsdk.ConversationAuthority) (persistence.ConversationArtifactRecord, error) {
	probe.artifactSingleCalls++
	return persistence.ConversationArtifactRecord{}, errors.New("single Artifact record read must not be used")
}

func (probe *conversationPlanSourceBatchProbe) ConversationArtifactRecords(_ context.Context, queries []dataaccess.ConversationArtifactRecordQuery, _ agentsdk.ConversationAuthority) ([]dataaccess.ConversationArtifactRecordResult, error) {
	probe.artifactBatchCalls++
	probe.artifactBatchItems += len(queries)
	results := make([]dataaccess.ConversationArtifactRecordResult, len(queries))
	for index, query := range queries {
		record, found := probe.artifactRecords[query]
		results[index] = dataaccess.ConversationArtifactRecordResult{Query: query, Record: record}
		if !found {
			results[index].Err = conversationFailure("not_found", "artifact_not_found")
		}
	}
	return results, nil
}

func newConversationPlanSourceBatchFixture(count int) (*ConversationService, *conversationPlanSourceBatchProbe, *productSourceReadProbe, *conversationTaskArtifactBatchPolicy, agentsdk.ConversationAuthority, agentsdk.ConversationPlan) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	definition := agentsdk.ConversationToolDefinition{Key: "crm_fixture_read", Version: "1", Effect: "read"}
	repository := &conversationPlanSourceBatchProbe{
		resultRecords:   make(map[dataaccess.ConversationExecutionCallQuery]persistence.ConversationToolExecution, count),
		artifactRecords: make(map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord, count),
	}
	plan := agentsdk.ConversationPlan{TaskID: "task", Version: 1}
	for start := 0; start < count; start += 32 {
		end := min(start+32, count)
		step := agentsdk.ConversationPlanStep{ID: fmt.Sprintf("step-%03d", start/32), Status: agentsdk.ConversationPlanStepCompleted}
		for index := start; index < end; index++ {
			conversationID := fmt.Sprintf("conversation-%03d", index)
			runID := fmt.Sprintf("run-%03d", index)
			callID := fmt.Sprintf("call-%03d", index)
			result := &agentsdk.ConversationToolResult{Status: "completed", Content: []byte(fmt.Sprintf(`{"value":%d}`, index))}
			stepNumber := index % 256
			reference := agentsdk.ConversationResultReference{ConversationID: conversationID, RunID: runID, Step: stepNumber, CallID: callID, SHA256: mustConversationDigest(result)}
			query := dataaccess.ConversationExecutionCallQuery{ConversationID: conversationID, RunID: runID, Step: stepNumber, CallID: callID, Authority: authority}
			repository.resultRecords[query] = persistence.ConversationToolExecution{
				Step: stepNumber, State: "completed", Definition: definition,
				Call: agentsdk.ConversationToolCall{ID: callID, Name: definition.Key, Arguments: `{}`}, Result: result,
			}
			step.Evidence = append(step.Evidence, reference)

			artifactID := fmt.Sprintf("artifact-%03d", index)
			artifactSHA := mustConversationDigest([]any{artifactID, index + 1})
			artifactReference := agentsdk.ConversationArtifactReference{ID: artifactID, Version: int64(index + 1), SHA256: artifactSHA}
			artifactQuery := dataaccess.ConversationArtifactRecordQuery{ArtifactID: artifactID, Version: int64(index + 1)}
			repository.artifactRecords[artifactQuery] = persistence.ConversationArtifactRecord{
				Artifact: agentsdk.ConversationArtifact{ID: artifactID, Version: int64(index + 1), SHA256: artifactSHA},
				Sources:  &agentsdk.ConversationSources{Version: 1},
			}
			step.Artifacts = append(step.Artifacts, artifactReference)
		}
		plan.Steps = append(plan.Steps, step)
	}
	host := &productSourceReadProbe{}
	artifactPolicy := &conversationTaskArtifactBatchPolicy{}
	service := bindConversationServiceForTest(&ConversationService{
		runtimeID: authority.RuntimeID,
		repo:      repository,
		options: ConversationOptions{
			ToolHost:                   host,
			ToolDefinitions:            []agentsdk.ConversationToolDefinition{definition},
			SourceAuthorizationBatcher: host,
			PersonalAuthorizer:         artifactPolicy,
		},
	})
	return service, repository, host, artifactPolicy, authority, plan
}

func TestConversationPlanSourceBatchUsesConstantCollectionCalls(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", count), func(t *testing.T) {
			service, repository, host, artifactPolicy, authority, plan := newConversationPlanSourceBatchFixture(count)
			roots, err := newConversationPlanSourceBatch(service.sourceAudit(authority), authority).Authorize(t.Context(), plan)
			if err != nil {
				t.Fatal(err)
			}
			if len(roots) != count {
				t.Fatalf("roots=%d want=%d", len(roots), count)
			}
			if repository.resultBatchCalls != 1 || repository.resultBatchItems != count || repository.resultSingleCalls != 0 {
				t.Fatalf("result batch_calls=%d batch_items=%d single_calls=%d", repository.resultBatchCalls, repository.resultBatchItems, repository.resultSingleCalls)
			}
			if repository.artifactBatchCalls != 1 || repository.artifactBatchItems != count || repository.artifactSingleCalls != 0 {
				t.Fatalf("Artifact batch_calls=%d batch_items=%d single_calls=%d", repository.artifactBatchCalls, repository.artifactBatchItems, repository.artifactSingleCalls)
			}
			if host.batchCalls != 1 || host.authorizations != count || host.results != count {
				t.Fatalf("source authorization batch_calls=%d authorizations=%d results=%d", host.batchCalls, host.authorizations, host.results)
			}
			if artifactPolicy.batchCalls != 1 || artifactPolicy.singleCalls != 0 {
				t.Fatalf("Artifact authorization batch_calls=%d single_calls=%d", artifactPolicy.batchCalls, artifactPolicy.singleCalls)
			}
		})
	}
}

func TestConversationPlanSourceBatchBoundsLargeCollections(t *testing.T) {
	const count = 300
	service, repository, host, artifactPolicy, authority, plan := newConversationPlanSourceBatchFixture(count)
	roots, err := newConversationPlanSourceBatch(service.sourceAudit(authority), authority).Authorize(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != count || repository.resultBatchCalls != 2 || repository.resultBatchItems != count || repository.resultSingleCalls != 0 {
		t.Fatalf("roots=%d result batch_calls=%d batch_items=%d single_calls=%d", len(roots), repository.resultBatchCalls, repository.resultBatchItems, repository.resultSingleCalls)
	}
	if repository.artifactBatchCalls != 2 || repository.artifactBatchItems != count || repository.artifactSingleCalls != 0 {
		t.Fatalf("Artifact batch_calls=%d batch_items=%d single_calls=%d", repository.artifactBatchCalls, repository.artifactBatchItems, repository.artifactSingleCalls)
	}
	if host.batchCalls != 2 || artifactPolicy.batchCalls != 2 || artifactPolicy.singleCalls != 0 {
		t.Fatalf("authorization source_batches=%d Artifact_batches=%d Artifact_single=%d", host.batchCalls, artifactPolicy.batchCalls, artifactPolicy.singleCalls)
	}
}

func TestConversationPlanSourceBatchReturnsResultReadFailure(t *testing.T) {
	service, repository, host, artifactPolicy, authority, plan := newConversationPlanSourceBatchFixture(10)
	want := errors.New("result batch unavailable")
	repository.resultBatchErr = want
	if _, err := newConversationPlanSourceBatch(service.sourceAudit(authority), authority).Authorize(t.Context(), plan); !errors.Is(err, want) {
		t.Fatalf("Plan source batch error=%v want=%v", err, want)
	}
	if repository.resultBatchCalls != 1 || repository.resultSingleCalls != 0 || repository.artifactBatchCalls != 0 || repository.artifactSingleCalls != 0 || host.batchCalls != 0 || artifactPolicy.batchCalls != 0 {
		t.Fatalf("unexpected work after result failure: result_batch=%d result_single=%d artifact_batch=%d artifact_single=%d source_auth=%d artifact_auth=%d", repository.resultBatchCalls, repository.resultSingleCalls, repository.artifactBatchCalls, repository.artifactSingleCalls, host.batchCalls, artifactPolicy.batchCalls)
	}
}
