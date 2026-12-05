package agent

import (
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationMemoryCandidateBatchPersistsPhysicalLineageAndReplays(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "memory-batch-runtime", TenantID: "tenant", UserID: "user"}
	capturedAt := time.Date(2026, 12, 4, 8, 30, 0, 0, time.UTC)
	writes := make([]agentsdk.ConversationMemoryWrite, 8)
	for index := range writes {
		writes[index] = agentsdk.ConversationMemoryWrite{
			ID: fmt.Sprintf("candidate-memory-%d", index), Kind: agentsdk.ConversationMemoryKindUserPreference,
			Title: fmt.Sprintf("Preference %d", index), Content: "Prefer deterministic batch writes", Enabled: true,
			Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant},
			Importance: 0.6, Confidence: 0.9,
			Source: &agentsdk.ConversationMemorySource{
				Kind: "automatic_candidate", ProviderKey: "conversation", SourceID: "source-run", SourceRevision: "7",
				URI: "conversation://source-conversation/runs/source-run", ConversationID: "source-conversation", MessageID: "source-message",
				RunID: "source-run", TaskID: "source-task", ArtifactID: "source-artifact", ArtifactVersion: 3,
				FeedbackID: "source-feedback", CapturedAt: capturedAt,
			},
		}
	}
	fixture.postgresql.ResetStatementCount()
	created, err := repository.WriteMemoryCandidates(t.Context(), writes, authority)
	if err != nil || len(created) != len(writes) {
		t.Fatalf("created=%d err=%v", len(created), err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 6 {
		t.Fatalf("Memory candidate create PostgreSQL statements=%d want=6", statements)
	}
	var memories, changes int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table("_agent_user_memories")+` WHERE owner_key=$1`, conversationOwner(authority)).Scan(&memories); err != nil || memories != len(writes) {
		t.Fatalf("memory rows=%d err=%v", memories, err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(conversationMemoryChangeTable)+` WHERE owner_key=$1`, conversationOwner(authority)).Scan(&changes); err != nil || changes != len(writes) {
		t.Fatalf("change rows=%d err=%v", changes, err)
	}
	var provider, sourceID, revision, uri, conversationID, messageID, runID, taskID, artifactID, feedbackID string
	var artifactVersion, capturedMillis int64
	if err = database.QueryRowContext(t.Context(), `SELECT source_provider_key,source_id,source_revision,source_uri,source_conversation_id,source_message_id,source_run_id,source_task_id,source_artifact_id,source_artifact_version,source_feedback_id,source_captured_at FROM `+store.Renderer().Table("_agent_user_memories")+` WHERE owner_key=$1 AND memory_id=$2`, conversationOwner(authority), writes[0].ID).
		Scan(&provider, &sourceID, &revision, &uri, &conversationID, &messageID, &runID, &taskID, &artifactID, &artifactVersion, &feedbackID, &capturedMillis); err != nil {
		t.Fatal(err)
	}
	if provider != "conversation" || sourceID != "source-run" || revision != "7" || uri == "" || conversationID != "source-conversation" || messageID != "source-message" || runID != "source-run" || taskID != "source-task" || artifactID != "source-artifact" || artifactVersion != 3 || feedbackID != "source-feedback" || capturedMillis != capturedAt.UnixMilli() {
		t.Fatalf("unexpected physical Memory lineage provider=%q source=%q revision=%q uri=%q conversation=%q message=%q run=%q task=%q artifact=%q/%d feedback=%q captured=%d", provider, sourceID, revision, uri, conversationID, messageID, runID, taskID, artifactID, artifactVersion, feedbackID, capturedMillis)
	}
	fixture.postgresql.ResetStatementCount()
	replayed, err := repository.WriteMemoryCandidates(t.Context(), writes, authority)
	if err != nil || len(replayed) != len(writes) {
		t.Fatalf("replayed=%d err=%v", len(replayed), err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 3 {
		t.Fatalf("Memory candidate replay PostgreSQL statements=%d want=3", statements)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(conversationMemoryChangeTable)+` WHERE owner_key=$1`, conversationOwner(authority)).Scan(&changes); err != nil || changes != len(writes) {
		t.Fatalf("idempotent replay change rows=%d err=%v", changes, err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE `+store.Renderer().Table("_agent_user_memories")+` SET source_run_id='tampered' WHERE owner_key=$1 AND memory_id=$2`, conversationOwner(authority), writes[0].ID); err != nil {
		t.Fatal(err)
	}
	stored, err := repository.Memories(t.Context(), authority)
	if err != nil || len(stored) != len(writes) || stored[0].Source == nil || stored[0].Source.RunID != "tampered" {
		t.Fatalf("physical Memory lineage was not authoritative: memories=%+v err=%v", stored, err)
	}
}
