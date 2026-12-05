package agent

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
)

func TestEnterpriseMemoryDerivedTaskSourcesUseTwoFixedSetReads(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	now := time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)
	values := make([]enterprisememory.SourceLineage, 100)
	for index := range values {
		id := fmt.Sprintf("memory-source-task-%03d", index)
		values[index] = enterprisememory.SourceLineage{TaskID: id, RunID: id}
		if _, err := database.ExecContext(t.Context(), `INSERT INTO `+store.Renderer().Table(agentRunTable)+`(run_kind,scope_key,tenant_id,run_id,idempotency_key,runtime_id,authority_tenant_id,user_id,role_key,status,payload_json,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, agentRunKindTask, conversationStringsHash(authority.TenantID), authority.TenantID, id, "request-"+id, authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey, "completed", `{}`, now.UnixMilli(), now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	counting := &countingConversationDB{conversationDB: readTx}
	fixture.postgresql.ResetStatementCount()
	agentTasks, conversationTasks, _, _, _, err := repository.readMemoryDerivedSources(t.Context(), counting, authority, values)
	if statements := fixture.postgresql.StatementCount(); err != nil || counting.queries != 2 || statements != 2 || len(agentTasks) != len(values) || len(conversationTasks) != 0 {
		t.Fatalf("Agent Tasks=%d Conversation Tasks=%d SQL=%d PostgreSQL statements=%d err=%v", len(agentTasks), len(conversationTasks), counting.queries, statements, err)
	}
	if err = readTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	fixture.postgresql.ResetStatementCount()
	results, err := repository.ConversationMemoryDerivedSources(t.Context(), authority, values)
	if err != nil || len(results) != len(values) {
		t.Fatalf("results=%d err=%v", len(results), err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 4 {
		t.Fatalf("Memory derived source PostgreSQL statements=%d want=4 including transaction boundaries", statements)
	}
	for index, result := range results {
		if result.Err != nil || result.Query != values[index] || !result.Upstream.Empty() {
			t.Fatalf("result[%d]=%+v", index, result)
		}
	}
}

func TestCapabilityFeedbackKeepsLineagePhysicalAndBodyCold(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	now := time.Date(2026, 12, 4, 13, 30, 0, 0, time.UTC)
	prepared := agentsdk.ConversationCapabilityFeedback{
		ID: "feedback-physical", TaskID: "task-physical", RunID: "run-physical",
		ArtifactID: "artifact-physical", ArtifactVersion: 7, Outcome: "revised", Reason: "Reviewed correction",
		AgentID: "agent-physical", AgentRevision: 3, AgentPromptVersion: "prompt-2",
		TargetSkillKeys: []string{"report"}, SkillVersions: map[string]string{"report": "4"}, CreatedAt: now,
	}
	request := agentsdk.ConversationCapabilityFeedbackCreate{ClientID: "feedback-client", TaskID: prepared.TaskID, ArtifactID: prepared.ArtifactID, ArtifactVersion: prepared.ArtifactVersion, Outcome: prepared.Outcome, Reason: prepared.Reason}
	created, err := repository.CreateConversationCapabilityFeedback(t.Context(), request.ClientID, prepared, request, authority)
	if err != nil || created.ID != prepared.ID {
		t.Fatalf("created=%+v err=%v", created, err)
	}
	var taskID, runID, artifactID string
	var artifactVersion int64
	var raw string
	if err = database.QueryRowContext(t.Context(), `SELECT task_id,run_id,artifact_id,artifact_version,payload_json FROM _agent_capability_feedback WHERE owner_key=? AND feedback_id=?`, conversationOwner(authority), prepared.ID).Scan(&taskID, &runID, &artifactID, &artifactVersion, &raw); err != nil {
		t.Fatal(err)
	}
	if taskID != prepared.TaskID || runID != prepared.RunID || artifactID != prepared.ArtifactID || artifactVersion != prepared.ArtifactVersion {
		t.Fatalf("physical lineage=%q/%q/%q/%d", taskID, runID, artifactID, artifactVersion)
	}
	for _, forbidden := range []string{`"task_id"`, `"run_id"`, `"artifact_id"`, `"artifact_version"`, `"feedback_id"`, `"created_at"`} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("cold feedback payload duplicated hot fact %s: %s", forbidden, raw)
		}
	}
	loaded, err := repository.ConversationCapabilityFeedbacks(t.Context(), []string{prepared.ID}, authority)
	if err != nil || len(loaded) != 1 || loaded[0].TaskID != prepared.TaskID || loaded[0].Reason != prepared.Reason || !loaded[0].CreatedAt.Equal(now) {
		t.Fatalf("loaded=%+v err=%v", loaded, err)
	}
}
