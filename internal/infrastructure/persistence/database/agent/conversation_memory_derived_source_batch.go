package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-orm/query"
)

const conversationMemoryDerivedSourceBatchLimit = 256

type memoryDerivedConversationTask struct {
	sourceConversationID, sourceRunID       string
	executionConversationID, executionRunID string
}

type memoryDerivedArtifact struct {
	version                     int64
	sourceConversationID, runID string
}

type memoryDerivedFeedback struct {
	taskID, runID, artifactID string
	artifactVersion           int64
}

type memoryDerivedArtifactVersion struct {
	id      string
	version int64
}

// ConversationMemoryDerivedSources validates all Task, Artifact and Feedback
// lineage through physical identity columns. Each non-empty source kind adds a
// fixed set read; the implementation never invokes a singular repository
// method per item and never decodes payload_json.
func (s *ConversationStore) ConversationMemoryDerivedSources(ctx context.Context, authority agentsdk.ConversationAuthority, values []enterprisememory.SourceLineage) ([]enterprisememory.DerivedSourceResult, error) {
	if err := conversationAuthority(authority); err != nil {
		return nil, err
	}
	if len(values) > conversationMemoryDerivedSourceBatchLimit {
		return nil, conversationError("bad_request", "memory_derived_source_batch_limit_exceeded")
	}
	results := make([]enterprisememory.DerivedSourceResult, len(values))
	for index, value := range values {
		results[index].Query = value
		if !validMemoryDerivedSource(value) {
			results[index].Err = conversationError("bad_request", "memory_derived_source_invalid")
		}
	}
	if len(values) == 0 {
		return results, nil
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	agentTasks, conversationTasks, artifacts, artifactVersions, feedbacks, readErr := s.readMemoryDerivedSources(ctx, tx, authority, values)
	if readErr != nil {
		return nil, errors.Join(readErr, tx.Rollback())
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	for index, value := range values {
		if results[index].Err != nil {
			continue
		}
		upstream, validateErr := validateMemoryDerivedSource(value, agentTasks, conversationTasks, artifacts, artifactVersions, feedbacks)
		results[index].Upstream, results[index].Err = upstream, validateErr
	}
	return results, nil
}

func (s *ConversationStore) readMemoryDerivedSources(ctx context.Context, db conversationDB, authority agentsdk.ConversationAuthority, values []enterprisememory.SourceLineage) (map[string]string, map[string]memoryDerivedConversationTask, map[string]memoryDerivedArtifact, map[memoryDerivedArtifactVersion]bool, map[string]memoryDerivedFeedback, error) {
	taskIDs, artifactIDs, feedbackIDs := distinctMemoryDerivedIDs(values)
	agentTasks := map[string]string{}
	conversationTasks := map[string]memoryDerivedConversationTask{}
	artifacts := map[string]memoryDerivedArtifact{}
	artifactVersions := map[memoryDerivedArtifactVersion]bool{}
	feedbacks := map[string]memoryDerivedFeedback{}
	if len(taskIDs) != 0 {
		ids := stringInterfaces(taskIDs)
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
			Columns("run_id", "status").Where(query.And(
			query.Equal("run_kind", agentRunKindTask), query.Equal("tenant_id", authority.TenantID),
			query.Equal("runtime_id", authority.RuntimeID), query.Equal("authority_tenant_id", authority.TenantID),
			query.Equal("user_id", authority.UserID), query.Equal("role_key", authority.RoleKey), query.In("run_id", ids...),
		)).Build()
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		rows, err := db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for rows.Next() {
			var id, status string
			if err = rows.Scan(&id, &status); err != nil {
				return nil, nil, nil, nil, nil, errorsJoinClose(err, rows)
			}
			if _, duplicate := agentTasks[id]; duplicate {
				return nil, nil, nil, nil, nil, errorsJoinClose(conversationError("conflict", "memory_task_source_ambiguous"), rows)
			}
			agentTasks[id] = status
		}
		if err = closeMemoryDerivedRows(rows); err != nil {
			return nil, nil, nil, nil, nil, err
		}

		statement, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
			Columns("task_id", "source_conversation_id", "source_run_id", "execution_conversation_id", "execution_run_id").
			Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("owner_key", conversationOwner(authority)), query.In("task_id", ids...))).Build()
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		rows, err = db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for rows.Next() {
			var id string
			var value memoryDerivedConversationTask
			if err = rows.Scan(&id, &value.sourceConversationID, &value.sourceRunID, &value.executionConversationID, &value.executionRunID); err != nil {
				return nil, nil, nil, nil, nil, errorsJoinClose(err, rows)
			}
			if _, duplicate := conversationTasks[id]; duplicate {
				return nil, nil, nil, nil, nil, errorsJoinClose(conversationError("conflict", "memory_task_source_ambiguous"), rows)
			}
			conversationTasks[id] = value
		}
		if err = closeMemoryDerivedRows(rows); err != nil {
			return nil, nil, nil, nil, nil, err
		}
	}
	if len(artifactIDs) != 0 {
		ids := stringInterfaces(artifactIDs)
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_artifacts").
			Columns("artifact_id", "version", "source_conversation_id", "source_run_id").
			Where(query.And(query.Equal("owner_key", conversationOwner(authority)), query.In("artifact_id", ids...))).Build()
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		rows, err := db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for rows.Next() {
			var id string
			var value memoryDerivedArtifact
			if err = rows.Scan(&id, &value.version, &value.sourceConversationID, &value.runID); err != nil {
				return nil, nil, nil, nil, nil, errorsJoinClose(err, rows)
			}
			if _, duplicate := artifacts[id]; duplicate {
				return nil, nil, nil, nil, nil, errorsJoinClose(conversationError("conflict", "memory_artifact_source_ambiguous"), rows)
			}
			artifacts[id] = value
		}
		if err = closeMemoryDerivedRows(rows); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		predicates := make([]query.Predicate, 0, len(values))
		seen := map[memoryDerivedArtifactVersion]bool{}
		for _, value := range values {
			key := memoryDerivedArtifactVersion{id: value.ArtifactID, version: value.ArtifactVersion}
			if key.id == "" || seen[key] {
				continue
			}
			seen[key] = true
			predicates = append(predicates, query.And(query.Equal("owner_key", conversationOwner(authority)), query.Equal("artifact_id", key.id), query.Equal("version", key.version)))
		}
		statement, args, err = query.NewSelectBuilder(s.store.Renderer(), "_agent_artifact_versions").
			Columns("artifact_id", "version").Where(query.Or(predicates...)).Build()
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		rows, err = db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for rows.Next() {
			var key memoryDerivedArtifactVersion
			if err = rows.Scan(&key.id, &key.version); err != nil {
				return nil, nil, nil, nil, nil, errorsJoinClose(err, rows)
			}
			if artifactVersions[key] {
				return nil, nil, nil, nil, nil, errorsJoinClose(conversationError("conflict", "memory_artifact_version_ambiguous"), rows)
			}
			artifactVersions[key] = true
		}
		if err = closeMemoryDerivedRows(rows); err != nil {
			return nil, nil, nil, nil, nil, err
		}
	}
	if len(feedbackIDs) != 0 {
		ids := stringInterfaces(feedbackIDs)
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationCapabilityFeedbackTable).
			Columns("feedback_id", "task_id", "run_id", "artifact_id", "artifact_version").
			Where(query.And(query.Equal("owner_key", conversationOwner(authority)), query.In("feedback_id", ids...))).Build()
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		rows, err := db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for rows.Next() {
			var id string
			var value memoryDerivedFeedback
			if err = rows.Scan(&id, &value.taskID, &value.runID, &value.artifactID, &value.artifactVersion); err != nil {
				return nil, nil, nil, nil, nil, errorsJoinClose(err, rows)
			}
			if _, duplicate := feedbacks[id]; duplicate {
				return nil, nil, nil, nil, nil, errorsJoinClose(conversationError("conflict", "memory_feedback_source_ambiguous"), rows)
			}
			feedbacks[id] = value
		}
		if err = closeMemoryDerivedRows(rows); err != nil {
			return nil, nil, nil, nil, nil, err
		}
	}
	return agentTasks, conversationTasks, artifacts, artifactVersions, feedbacks, nil
}

func validateMemoryDerivedSource(value enterprisememory.SourceLineage, agentTasks map[string]string, conversationTasks map[string]memoryDerivedConversationTask, artifacts map[string]memoryDerivedArtifact, artifactVersions map[memoryDerivedArtifactVersion]bool, feedbacks map[string]memoryDerivedFeedback) (enterprisememory.SourceLineage, error) {
	var upstream enterprisememory.SourceLineage
	if value.TaskID != "" {
		agentStatus, agentFound := agentTasks[value.TaskID]
		conversationTask := conversationTasks[value.TaskID]
		agentMatches := agentFound && value.RunID == value.TaskID && value.ConversationID == "" && agentStatus == "completed"
		conversationUpstream, conversationMatches := memoryConversationTaskUpstream(conversationTask, value)
		if agentMatches == conversationMatches {
			return upstream, fmt.Errorf("Task source %q is missing or ambiguous", value.TaskID)
		}
		if conversationMatches {
			upstream = conversationUpstream
		}
	}
	if value.ArtifactID != "" {
		artifact, found := artifacts[value.ArtifactID]
		versionFound := artifactVersions[memoryDerivedArtifactVersion{id: value.ArtifactID, version: value.ArtifactVersion}]
		if !found || !versionFound || artifact.version < value.ArtifactVersion {
			return upstream, fmt.Errorf("Artifact source %q revision %d is missing", value.ArtifactID, value.ArtifactVersion)
		}
		candidate := enterprisememory.SourceLineage{ConversationID: artifact.sourceConversationID, RunID: artifact.runID}
		if err := mergeMemoryDerivedUpstream(&upstream, candidate); err != nil {
			return upstream, err
		}
	}
	if value.FeedbackID != "" {
		feedback, found := feedbacks[value.FeedbackID]
		if !found || feedback.taskID != value.TaskID || value.RunID != "" && feedback.runID != value.RunID || value.ArtifactID != "" && (feedback.artifactID != value.ArtifactID || feedback.artifactVersion != value.ArtifactVersion) {
			return upstream, fmt.Errorf("Feedback source %q no longer matches its lineage", value.FeedbackID)
		}
	}
	if value.ConversationID != "" && upstream.ConversationID != "" && value.ConversationID != upstream.ConversationID || value.ConversationID != "" && upstream.ConversationID == "" {
		return upstream, fmt.Errorf("derived source Conversation lineage changed")
	}
	if value.ConversationID != "" && value.RunID != "" && upstream.RunID != "" && value.RunID != upstream.RunID {
		return upstream, fmt.Errorf("derived source Run lineage changed")
	}
	return upstream, nil
}

func memoryConversationTaskUpstream(task memoryDerivedConversationTask, value enterprisememory.SourceLineage) (enterprisememory.SourceLineage, bool) {
	if value.RunID != "" && value.RunID == task.executionRunID && task.executionConversationID != "" {
		return enterprisememory.SourceLineage{ConversationID: task.executionConversationID, RunID: task.executionRunID}, value.ConversationID == "" || value.ConversationID == task.executionConversationID
	}
	if task.sourceConversationID == "" || task.sourceRunID == "" || value.RunID != "" && value.RunID != task.sourceRunID {
		return enterprisememory.SourceLineage{}, false
	}
	return enterprisememory.SourceLineage{ConversationID: task.sourceConversationID, RunID: task.sourceRunID}, value.ConversationID == "" || value.ConversationID == task.sourceConversationID
}

func mergeMemoryDerivedUpstream(current *enterprisememory.SourceLineage, candidate enterprisememory.SourceLineage) error {
	if candidate.RunID == "" {
		return nil
	}
	if candidate.ConversationID == "" {
		return fmt.Errorf("derived source has a Run without a Conversation")
	}
	if current.RunID != "" && (current.RunID != candidate.RunID || current.ConversationID != candidate.ConversationID) {
		return fmt.Errorf("derived source upstream lineage is inconsistent")
	}
	*current = candidate
	return nil
}

func validMemoryDerivedSource(value enterprisememory.SourceLineage) bool {
	return (value.TaskID != "" || value.ArtifactID != "" || value.FeedbackID != "") &&
		len(value.ConversationID) <= 96 && len(value.RunID) <= 255 && len(value.TaskID) <= 255 && len(value.ArtifactID) <= 96 && value.ArtifactVersion >= 0 && len(value.FeedbackID) <= 96 &&
		(value.ArtifactID == "") == (value.ArtifactVersion == 0) && (value.FeedbackID == "" || value.TaskID != "")
}

func distinctMemoryDerivedIDs(values []enterprisememory.SourceLineage) (tasks, artifacts, feedbacks []string) {
	taskSet, artifactSet, feedbackSet := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, value := range values {
		if value.TaskID != "" && !taskSet[value.TaskID] {
			taskSet[value.TaskID], tasks = true, append(tasks, value.TaskID)
		}
		if value.ArtifactID != "" && !artifactSet[value.ArtifactID] {
			artifactSet[value.ArtifactID], artifacts = true, append(artifacts, value.ArtifactID)
		}
		if value.FeedbackID != "" && !feedbackSet[value.FeedbackID] {
			feedbackSet[value.FeedbackID], feedbacks = true, append(feedbacks, value.FeedbackID)
		}
	}
	return tasks, artifacts, feedbacks
}

func stringInterfaces(values []string) []any {
	out := make([]any, len(values))
	for index, value := range values {
		out[index] = value
	}
	return out
}

func closeMemoryDerivedRows(rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		return errorsJoinClose(err, rows)
	}
	return rows.Close()
}

var _ enterprisememory.DerivedSourceBatchReader = (*ConversationStore)(nil)
