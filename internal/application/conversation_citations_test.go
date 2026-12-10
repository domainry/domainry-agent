package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationCitationsRequireAnExactCompletedResultMarker(t *testing.T) {
	citation := agentsdk.ConversationCitation{ID: "crm-activity-1-v3", Source: "aurora_crm", Operation: "crm_search_customer_memory", ObjectKey: "activity", RecordID: "activity-1", Excerpt: "客户担心迁移窗口"}
	run := agentsdk.ConversationRun{Steps: []agentsdk.ConversationStepView{{Calls: []agentsdk.ConversationToolView{{Status: "completed", Citations: []agentsdk.ConversationCitation{citation}}}}}}
	if !conversationHasCitableEvidence(run) {
		t.Fatal("completed source-backed result was not recognized")
	}
	if got := conversationCitations(run, "客户担心迁移窗口"); len(got) != 0 {
		t.Fatalf("uncited answer projected citations: %#v", got)
	}
	if err := requireConversationAnswerCitation(run, "客户担心迁移窗口"); conversationModelFailureCode(err, "") != "answer_citation_required" {
		t.Fatalf("uncited source-backed answer error=%v", err)
	}
	got := conversationCitations(run, "客户担心迁移窗口。[[cite:crm-activity-1-v3]]")
	if len(got) != 1 || got[0].ID != citation.ID || got[0].RecordID != citation.RecordID {
		t.Fatalf("exact cited answer=%#v", got)
	}
	if err := requireConversationAnswerCitation(run, "客户担心迁移窗口。[[cite:crm-activity-1-v3]]"); err != nil {
		t.Fatalf("valid cited answer rejected: %v", err)
	}
	run.Steps[0].Calls[0].Status = "failed"
	if conversationHasCitableEvidence(run) {
		t.Fatal("failed result was promoted to citable evidence")
	}
}

type messageCitationBatchProbe struct {
	privatePeerSources
	messages   []agentsdk.ConversationMessage
	batchCalls int
	runCalls   int
	batchErr   error
}

func (probe *messageCitationBatchProbe) Messages(context.Context, string, agentsdk.ConversationMessageQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationMessagePage, error) {
	return agentsdk.ConversationMessagePage{Items: append([]agentsdk.ConversationMessage(nil), probe.messages...)}, nil
}

func (probe *messageCitationBatchProbe) Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	probe.runCalls++
	return agentsdk.ConversationRun{}, errors.New("single Run read must not be used for message citations")
}

func (probe *messageCitationBatchProbe) ConversationSourceSnapshots(_ context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	probe.batchCalls++
	if probe.batchErr != nil {
		return nil, probe.batchErr
	}
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(queries))
	for index, query := range queries {
		citation := agentsdk.ConversationCitation{ID: fmt.Sprintf("citation-%03d", index), Source: "fixture"}
		results[index] = dataaccess.ConversationSourceSnapshotResult{Query: query}
		results[index].Snapshot.Run = agentsdk.ConversationRun{
			ID: query.Reference.RunID, ConversationID: query.Reference.ConversationID,
			Steps: []agentsdk.ConversationStepView{{Calls: []agentsdk.ConversationToolView{{Status: "completed", Citations: []agentsdk.ConversationCitation{citation}}}}},
		}
	}
	return results, nil
}

func TestConversationMessagesProjectsCitationsWithOneBatchRead(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	repository := &messageCitationBatchProbe{}
	for index := 0; index < 100; index++ {
		repository.messages = append(repository.messages, agentsdk.ConversationMessage{
			ID: fmt.Sprintf("message-%03d", index), ConversationID: "conversation", RunID: fmt.Sprintf("run-%03d", index), Role: "assistant",
			Content: fmt.Sprintf("answer [[cite:citation-%03d]]", index),
		})
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, sourceSnapshots: repository,
		options: ConversationOptions{CollaborationAuthorizer: allowCollaborationTestPolicy{}}},
	})
	page, err := service.Messages(t.Context(), "conversation", agentsdk.ConversationMessageQuery{Limit: 100}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if repository.batchCalls != 1 || repository.runCalls != 0 || len(page.Items) != 100 {
		t.Fatalf("batch_calls=%d run_calls=%d messages=%d", repository.batchCalls, repository.runCalls, len(page.Items))
	}
	for index, message := range page.Items {
		if len(message.Citations) != 1 || message.Citations[0].ID != fmt.Sprintf("citation-%03d", index) {
			t.Fatalf("message %d citations=%+v", index, message.Citations)
		}
	}
}

func TestConversationMessagesReturnsBatchCitationError(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	want := errors.New("batch unavailable")
	repository := &messageCitationBatchProbe{batchErr: want, messages: []agentsdk.ConversationMessage{{
		ID: "message", ConversationID: "conversation", RunID: "run", Role: "assistant", Content: "answer",
	}}}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repository, sourceSnapshots: repository,
		options: ConversationOptions{CollaborationAuthorizer: allowCollaborationTestPolicy{}}},
	})
	if _, err := service.Messages(t.Context(), "conversation", agentsdk.ConversationMessageQuery{}, authority); !errors.Is(err, want) {
		t.Fatalf("message citation batch error=%v want=%v", err, want)
	}
}
