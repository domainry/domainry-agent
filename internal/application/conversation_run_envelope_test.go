package application

import (
	"bytes"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestCompileBackgroundConversationRunFreezesTaskWithoutDuplicatingBody(t *testing.T) {
	identity := agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "model-v3"}
	model := &capabilityTestModel{identity: identity}
	registry, err := compileConversationModelRegistry(nil, nil, map[string]agentsdk.ConversationModel{"reasoner": model}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runCompiler: enterpriseconversation.NewRunCompiler(),
		models:        registry,
		handlerDigest: harness.NewDigest([]byte("test-conversation-handlers")),
		options: ConversationOptions{
			MaxSteps: 12, MaxToolCalls: 8, MaxArgumentBytes: 4096, MaxParallelTools: 2,
			ContextBytes: 65536, MaxInputBytes: 32768, MaxOutputBytes: 8192, SummaryBytes: 4096,
			MaxModelAttempts: 3, RunTimeout: time.Minute, ExternalCallTimeout: 10 * time.Second, InteractionTTL: time.Hour,
		}},
	})
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	task := agentsdk.ConversationTask{
		ID: "task-1", Goal: "review", Input: "private-task-body", SourceConversationID: "conversation-source", SourceRunID: "crun-source",
		Brief: &agentsdk.ConversationTaskBrief{Version: 1}, AgreementRevision: 3, CompletionMode: agentsdk.ConversationTaskCompletionModeAssessed,
		Budget:    agentsdk.ConversationTaskBudget{MaxSteps: 4, MaxToolCalls: 2, MaxOutputBytes: 2048, TimeoutSeconds: 30},
		Agent:     &agentsdk.ConversationAgentSnapshot{ID: "reviewer", Revision: 7},
		Model:     &agentsdk.ConversationModelSelection{Key: "reasoner", Identity: identity},
		ToolScope: []agentsdk.ConversationTaskToolScope{{Key: "lookup", Version: "2", ActionKey: "lookup.read", DefinitionHash: "definition-v2"}},
	}
	run := agentsdk.ConversationRun{
		ID: "crun-background", ConversationID: "conversation-execution", ClientMessageID: "background_task-1", WriteScope: &agentsdk.ConversationWriteScope{BackgroundTasks: true},
		BackgroundTask: &agentsdk.ConversationTaskExecution{TaskID: task.ID},
	}
	message := agentsdk.ConversationMessage{ID: "message-1", RunID: run.ID, ConversationID: run.ConversationID, Content: "server task prompt"}
	envelope, err := service.CompileBackgroundConversationRun(t.Context(), enterpriseconversation.BackgroundRunAdmission{Task: task, Run: run, Message: message, Authority: authority})
	if err != nil {
		t.Fatal(err)
	}
	if envelope.ID() != harness.RunID(run.ID) || envelope.Mode() != harness.RunModeBackground || envelope.Spec().Agent().Key != task.Agent.ID || envelope.Spec().Model().Key != task.Model.Key {
		t.Fatalf("unexpected Background envelope: id=%s mode=%s agent=%s model=%s", envelope.ID(), envelope.Mode(), envelope.Spec().Agent().Key, envelope.Spec().Model().Key)
	}
	parent := envelope.Parent()
	if parent == nil || parent.Kind != harness.RunRelationSource || parent.Supervision != nil || parent.RunID != harness.RunID(task.SourceRunID) || parent.EffectID != harness.EffectID("background-task:"+task.ID) {
		t.Fatalf("source Run was not frozen as the parent Effect: %+v", parent)
	}
	if bytes.Contains(envelope.Input().Payload(), []byte(task.Input)) {
		t.Fatal("large/private Task body was duplicated into the Harness locator snapshot")
	}
	retryPolicy := envelope.Policy().RetryPolicy()
	if retryPolicy.MaxAttempts() != 3 || retryPolicy.BaseDelayMillis() != 250 || retryPolicy.MaxDelayMillis() != 30_000 || retryPolicy.JitterBasisPoints() != 2_000 || retryPolicy.MaxElapsedMillis() != 60_000 {
		t.Fatalf("Conversation retry policy was not frozen on the Harness Run: %+v", retryPolicy)
	}
	if bytes.Contains(envelope.Policy().Snapshot().Payload(), []byte("max_model_attempts")) {
		t.Fatal("Conversation Enterprise policy duplicated the generic Harness retry policy")
	}

	task.DelegationID = "delegation-1"
	delegated, err := service.CompileBackgroundConversationRun(t.Context(), enterpriseconversation.BackgroundRunAdmission{Task: task, Run: run, Message: message, Authority: authority})
	if err != nil || delegated.Mode() != harness.RunModeDelegated || delegated.Input().Digest() == envelope.Input().Digest() {
		t.Fatalf("Delegation mode or business digest was not frozen: mode=%s err=%v", delegated.Mode(), err)
	}
}

func TestCompilePeerConversationRunFreezesDelegationAndParent(t *testing.T) {
	identity := agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "model-v4"}
	model := &capabilityTestModel{identity: identity}
	registry, err := compileConversationModelRegistry(nil, nil, map[string]agentsdk.ConversationModel{"reasoner": model}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runCompiler: enterpriseconversation.NewRunCompiler(),
		models:        registry,
		handlerDigest: harness.NewDigest([]byte("test-conversation-handlers")),
		options:       ConversationOptions{MaxSteps: 8, MaxToolCalls: 4, MaxArgumentBytes: 4096, MaxParallelTools: 2, ContextBytes: 32768, MaxInputBytes: 16384, MaxOutputBytes: 4096, SummaryBytes: 2048, MaxModelAttempts: 2, RunTimeout: time.Minute, ExternalCallTimeout: 10 * time.Second, InteractionTTL: time.Hour}},
	})
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	agent := &agentsdk.ConversationAgentSnapshot{
		ID: "reviewer", Revision: 4, ModelKey: "reasoner", ModelIdentity: identity,
		Profile: agentsdk.AgentSchema{Key: "reviewer", Version: "4", Tools: []string{"lookup"}},
	}
	delegation := agentsdk.ConversationDelegation{ID: "delegation-1", SourceRunID: "crun-parent", AgreementRevision: 5}
	peer := agentsdk.ConversationAgentMessage{ID: "peer-1", DelegationID: delegation.ID, AfterRunID: "crun-after"}
	run := agentsdk.ConversationRun{ID: "crun-peer", ConversationID: "conversation-1", ClientMessageID: "peer_peer-1", Agent: agent}
	message := agentsdk.ConversationMessage{ID: "message-1", RunID: run.ID, ConversationID: run.ConversationID, Content: "server peer event"}
	envelope, err := service.CompilePeerConversationRun(t.Context(), enterpriseconversation.PeerRunAdmission{Delegation: delegation, Peer: peer, Run: run, Message: message, Authority: authority})
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Mode() != harness.RunModeDelegated || envelope.ID() != harness.RunID(run.ID) || envelope.Spec().Agent().Key != agent.ID || envelope.Spec().Model().Key != agent.ModelKey {
		t.Fatalf("unexpected Peer envelope: id=%s mode=%s agent=%s model=%s", envelope.ID(), envelope.Mode(), envelope.Spec().Agent().Key, envelope.Spec().Model().Key)
	}
	parent := envelope.Parent()
	if parent == nil || parent.Kind != harness.RunRelationSource || parent.Supervision != nil || parent.RunID != harness.RunID(peer.AfterRunID) || parent.EffectID != harness.EffectID("peer-message:"+peer.ID) {
		t.Fatalf("Peer parent relation was not frozen: %+v", parent)
	}
}
