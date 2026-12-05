package agent

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func contextLineageFragment(t *testing.T, id string, parents ...agentharness.ContextFragment) agentharness.ContextFragment {
	t.Helper()
	scope, err := agentharness.ContextScopeDigest("runtime", "tenant", "user", "conversation")
	if err != nil {
		t.Fatal(err)
	}
	spec := agentharness.ContextFragmentSpec{
		ID: agentharness.FragmentID(id), Kind: agentharness.ContextKindData, Trust: agentharness.ContextTrustUntrustedData,
		Origin: agentharness.ContextOrigin{
			Class: agentharness.ContextOriginExternalData, Locator: "record:" + id, Revision: "revision-" + id,
			Digest: agentharness.NewDigest([]byte("source:" + id)),
		},
		ScopeDigest: scope,
	}
	if len(parents) == 0 {
		fragment, freezeErr := agentharness.FreezeContextFragment(spec, map[string]any{"id": id})
		if freezeErr != nil {
			t.Fatal(freezeErr)
		}
		return fragment
	}
	spec.Kind, spec.Origin.Class = agentharness.ContextKindDerived, agentharness.ContextOriginDerivedData
	fragment, err := agentharness.DeriveContextFragment(spec, map[string]any{"id": id}, parents)
	if err != nil {
		t.Fatal(err)
	}
	return fragment
}

func contextLineageMessages(t *testing.T, fragments ...agentharness.ContextFragment) []agentsdk.ConversationStepMessage {
	t.Helper()
	messages := make([]agentsdk.ConversationStepMessage, len(fragments))
	for index, fragment := range fragments {
		raw, err := json.Marshal(fragment)
		if err != nil {
			t.Fatal(err)
		}
		messages[index] = agentsdk.ConversationStepMessage{Role: agentharness.ContextDataRole, Content: string(raw)}
	}
	return messages
}

func TestContextLineagePersistsPhysicalProjectionAndParentEdgesAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	claim := agentpersistence.ConversationClaim{Authority: authority, Run: agentsdk.ConversationRun{ID: "run_context_lineage", ConversationID: "conversation_context_lineage"}}
	parent := contextLineageFragment(t, "fragment-parent")
	child := contextLineageFragment(t, "fragment-child", parent)
	records, err := collectConversationStepContextLineage(contextLineageMessages(t, parent, child))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.writeContextLineage(t.Context(), tx, claim, 3, conversationContextInputRevision, records); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var sourceRevision, scopeDigest, fragmentDigest string
	if err = database.QueryRowContext(t.Context(), `SELECT source_revision, scope_digest, fragment_digest FROM _agent_context_fragments WHERE run_id=? AND fragment_no=1`, claim.Run.ID).Scan(&sourceRevision, &scopeDigest, &fragmentDigest); err != nil {
		t.Fatal(err)
	}
	if sourceRevision != child.Origin().Revision || scopeDigest != string(child.ScopeDigest()) || fragmentDigest != string(child.Digest()) {
		t.Fatalf("physical projection drifted: revision=%q scope=%q digest=%q", sourceRevision, scopeDigest, fragmentDigest)
	}
	var parentID, parentDigest string
	if err = database.QueryRowContext(t.Context(), `SELECT parent_id, parent_digest FROM _agent_context_fragment_parents WHERE run_id=? AND fragment_no=1 AND parent_no=0`, claim.Run.ID).Scan(&parentID, &parentDigest); err != nil {
		t.Fatal(err)
	}
	if parentID != string(parent.ID()) || parentDigest != string(parent.Digest()) {
		t.Fatalf("parent edge drifted: id=%q digest=%q", parentID, parentDigest)
	}
	queryValue := dataaccess.ConversationContextLineageQuery{Authority: authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: 3, InputRevision: conversationContextInputRevision}
	results, err := repository.ConversationContextLineages(t.Context(), []dataaccess.ConversationContextLineageQuery{queryValue})
	if err != nil || len(results) != 1 || results[0].Err != nil || results[0].Bundle == nil || len(results[0].Bundle.Fragments()) != 2 || !reflect.DeepEqual(results[0].MessageIndexes, []int{0, 1}) {
		t.Fatalf("lineage did not round-trip: %#v err=%v", results, err)
	}
	good := claim
	good.Run.ID = "run_context_lineage_good"
	tx, err = database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.writeContextLineage(t.Context(), tx, good, 3, conversationContextInputRevision, records); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_context_fragments SET source_revision='tampered' WHERE run_id=? AND fragment_no=1`, claim.Run.ID); err != nil {
		t.Fatal(err)
	}
	goodQuery := queryValue
	goodQuery.RunID = good.Run.ID
	results, err = repository.ConversationContextLineages(t.Context(), []dataaccess.ConversationContextLineageQuery{queryValue, goodQuery})
	if err != nil || len(results) != 2 || results[0].Err == nil || results[1].Err != nil || results[1].Bundle == nil {
		t.Fatalf("physical projection drift was not isolated: %#v err=%v", results, err)
	}

	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER reject_context_parent BEFORE INSERT ON _agent_context_fragment_parents BEGIN SELECT RAISE(ABORT, 'parent failure'); END`); err != nil {
		t.Fatal(err)
	}
	failed := claim
	failed.Run.ID = "run_context_lineage_failed"
	tx, err = database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = repository.writeContextLineage(t.Context(), tx, failed, 3, conversationContextInputRevision, records)
	if err == nil || !strings.Contains(err.Error(), "insert context fragment parents") {
		_ = tx.Rollback()
		t.Fatalf("parent write failure was swallowed: %v", err)
	}
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	var partial int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_context_fragments WHERE run_id=?`, failed.Run.ID).Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("fragment half-commit survived failed parent batch: count=%d err=%v", partial, err)
	}
}

func TestConversationContextLineagesUsesTwoBatchQueriesForOneTenAndHundredInputs(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	claim := agentpersistence.ConversationClaim{Authority: authority, Run: agentsdk.ConversationRun{ID: "run_context_batch", ConversationID: "conversation_context_batch"}}
	fragments := make([]agentharness.ContextFragment, 100)
	for index := range fragments {
		fragments[index] = contextLineageFragment(t, fmt.Sprintf("fragment-%03d", index))
	}
	records, err := collectConversationStepContextLineage(contextLineageMessages(t, fragments...))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.writeContextLineage(t.Context(), tx, claim, 0, conversationContextInputRevision, records); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	base := dataaccess.ConversationContextLineageQuery{Authority: authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: 0, InputRevision: conversationContextInputRevision}
	for _, width := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("inputs_%d", width), func(t *testing.T) {
			queries := make([]dataaccess.ConversationContextLineageQuery, width)
			for index := range queries {
				queries[index] = base
			}
			readTx, beginErr := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if beginErr != nil {
				t.Fatal(beginErr)
			}
			t.Cleanup(func() { _ = readTx.Rollback() })
			counting := &countingConversationDB{conversationDB: readTx}
			fixture.postgresql.ResetStatementCount()
			results, readErr := repository.conversationContextLineages(t.Context(), counting, queries)
			if readErr != nil || len(results) != width {
				t.Fatalf("results=%d want=%d err=%v", len(results), width, readErr)
			}
			if statements := fixture.postgresql.StatementCount(); counting.queries != 2 || statements != 2 {
				t.Fatalf("batch width %d used %d SQL reads and %d PostgreSQL statements, want 2", width, counting.queries, statements)
			}
			for index, result := range results {
				if result.Query != queries[index] || result.Err != nil || result.Bundle == nil || len(result.Bundle.Fragments()) != 100 || len(result.MessageIndexes) != 100 {
					t.Fatalf("result %d lost order or lineage: %#v", index, result)
				}
			}
		})
	}
}

func TestModelAndExecutionInputFreezeContextLineageInTheSameTransaction(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "context-lineage-input"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "context-lineage-input-message", Message: "inspect context"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "context-lineage-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}
	fragment := contextLineageFragment(t, "fragment-production-input")
	content := contextLineageMessages(t, fragment)[0].Content
	image := storedImageBlock()
	image.Image.ConversationID = conversation.ID
	model := agentsdk.ConversationModelRequest{
		Messages: []agentsdk.ConversationModelMessage{
			{Role: agentharness.ContextDataRole, Content: content},
			{Role: "user", Content: "inspect image", ContentBlocks: []agentsdk.ConversationContentBlock{{Type: "text", Text: "inspect image"}, image}},
		},
		Sources:           &agentsdk.ConversationSources{Version: 1, Runs: []agentsdk.ConversationRunReference{{ConversationID: conversation.ID, RunID: "source-run"}}},
		Purpose:           "reply",
		IdempotencyKey:    "model-context-lineage",
		ModelCapabilities: agentsdk.ConversationModelCapabilities{ImageInput: true},
		MaxOutputBytes:    1024,
	}
	if _, found, err = repository.ModelInput(t.Context(), claim, &model); err != nil || !found {
		t.Fatalf("freeze model input found=%v err=%v", found, err)
	}
	step := executionStoreInput()
	step.Messages = append(step.Messages, agentsdk.ConversationStepMessage{Role: agentharness.ContextDataRole, Content: content})
	if _, found, err = repository.ExecutionStep(t.Context(), claim, 0, &step); err != nil || !found {
		t.Fatalf("freeze execution input found=%v err=%v", found, err)
	}
	var rows int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_context_fragments WHERE run_id=?`, claim.Run.ID).Scan(&rows); err != nil || rows != 7 {
		t.Fatalf("model and execution lineages=%d want=7 err=%v", rows, err)
	}
	queries := []dataaccess.ConversationContextLineageQuery{
		{Authority: authority, ConversationID: conversation.ID, RunID: claim.Run.ID, Step: -1, InputRevision: conversationContextInputRevision},
		{Authority: authority, ConversationID: conversation.ID, RunID: claim.Run.ID, Step: 0, InputRevision: conversationContextInputRevision},
	}
	results, err := repository.ConversationContextLineages(t.Context(), queries)
	if err != nil || len(results) != 2 {
		t.Fatalf("read frozen lineages: results=%d err=%v", len(results), err)
	}
	wantFragments := []int{4, 3}
	for index, result := range results {
		if result.Err != nil || result.Bundle == nil || len(result.Bundle.Fragments()) != wantFragments[index] || result.Query != queries[index] || result.MessageIndexes[len(result.MessageIndexes)-1] != -1 {
			t.Fatalf("lineage %d did not match frozen input: %#v", index, result)
		}
	}
	epoch := strings.Repeat("e", 64)
	changed, err := repository.AdmitConversationInput(t.Context(), claim, -1, conversationContextInputRevision, epoch)
	if err != nil || !changed {
		t.Fatalf("admit model input changed=%v err=%v", changed, err)
	}
	if changed, err = repository.AdmitConversationInput(t.Context(), claim, -1, conversationContextInputRevision, epoch); err != nil || changed {
		t.Fatalf("exact input admission was not idempotent: changed=%v err=%v", changed, err)
	}
	changed, err = repository.InvalidateConversationInput(t.Context(), claim, -1, conversationContextInputRevision, "source_access_denied")
	if err != nil || !changed {
		t.Fatalf("invalidate model input changed=%v err=%v", changed, err)
	}
	if changed, err = repository.InvalidateConversationInput(t.Context(), claim, -1, conversationContextInputRevision, "source_access_denied"); err != nil || changed {
		t.Fatalf("exact input invalidation was not idempotent: changed=%v err=%v", changed, err)
	}
	if _, _, err = repository.ModelInput(t.Context(), claim, nil); err == nil || !strings.Contains(err.Error(), "input_invalidated") {
		t.Fatalf("invalidated model input was reusable: %v", err)
	}
	changed, err = repository.InvalidateConversationInput(t.Context(), claim, 0, conversationContextInputRevision, "tool_access_denied")
	if err != nil || !changed {
		t.Fatalf("invalidate execution input changed=%v err=%v", changed, err)
	}
	if _, _, err = repository.ExecutionStep(t.Context(), claim, 0, nil); err == nil || !strings.Contains(err.Error(), "input_invalidated") {
		t.Fatalf("invalidated execution input was reusable: %v", err)
	}
	var status, code, savedEpoch string
	var invalidatedAt int64
	if err = database.QueryRowContext(t.Context(), `SELECT input_status, authorization_epoch, invalidated_code, invalidated_at FROM _agent_step_inputs WHERE run_id=? AND step_no=-1`, claim.Run.ID).Scan(&status, &savedEpoch, &code, &invalidatedAt); err != nil || status != "invalidated" || savedEpoch != epoch || code != "source_access_denied" || invalidatedAt <= 0 {
		t.Fatalf("physical invalidation status=%q epoch=%q code=%q at=%d err=%v", status, savedEpoch, code, invalidatedAt, err)
	}
}
