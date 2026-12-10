package application

import (
	"context"
	"encoding/json"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationTaskProjectionLoad carries collection reads that have already
// crossed the persistence boundary. A list projection must not turn each Task
// into another Run and result-message round trip.
type conversationTaskProjectionLoad struct {
	delegation         *agentsdk.ConversationDelegation
	run                *agentsdk.ConversationRun
	runErr             error
	runLoaded          bool
	message            *agentsdk.ConversationMessage
	messageErr         error
	msgLoaded          bool
	dependencies       []agentsdk.ConversationDependencyState
	dependenciesLoaded bool
	work               *agentsdk.ConversationTaskWorkSummary
	workErr            error
	workLoaded         bool
	artifacts          []agentsdk.ConversationArtifact
	artifactsComplete  bool
	artifactsOmitted   bool
	artifactsLoaded    bool
}

func (s *conversationTaskUseCases) loadConversationTaskListProjection(ctx context.Context, tasks []agentsdk.ConversationTask, delegations []agentsdk.ConversationDelegation, a agentsdk.ConversationAuthority) ([]conversationTaskProjectionLoad, error) {
	if len(tasks) != len(delegations) {
		return nil, fmt.Errorf("Conversation Task list projection input cardinality changed")
	}
	loads := make([]conversationTaskProjectionLoad, len(tasks))
	runTaskIndexes := make([]int, 0, len(tasks))
	runQueries := make([]dataaccess.ConversationSourceSnapshotQuery, 0, len(tasks))
	for index, task := range tasks {
		if task.DelegationID != "" {
			delegation := delegations[index]
			loads[index].delegation = &delegation
		}
		if task.ExecutionRunID == "" {
			continue
		}
		runTaskIndexes = append(runTaskIndexes, index)
		runQueries = append(runQueries, dataaccess.ConversationSourceSnapshotQuery{
			Reference: agentsdk.ConversationRunReference{ConversationID: conversationTaskExecutionConversation(task), RunID: task.ExecutionRunID},
			Authority: a,
		})
	}
	if len(runQueries) > 0 {
		reader := s.repositoryCapabilities().sources.snapshotBatch
		if reader == nil {
			return nil, conversationFailure("unavailable", "task_run_unavailable")
		}
		results, err := reader.ConversationSourceSnapshots(ctx, runQueries)
		if err != nil {
			return nil, fmt.Errorf("read Conversation Task Run collection: %w", err)
		}
		if len(results) != len(runQueries) {
			return nil, fmt.Errorf("Conversation Task Run collection returned %d results for %d queries", len(results), len(runQueries))
		}
		for resultIndex, result := range results {
			taskIndex := runTaskIndexes[resultIndex]
			loads[taskIndex].runLoaded = true
			if result.Query != runQueries[resultIndex] {
				return nil, fmt.Errorf("Conversation Task Run collection changed query identity at index %d", resultIndex)
			}
			if result.Err != nil {
				loads[taskIndex].runErr = result.Err
				continue
			}
			run := result.Snapshot.Run
			if run.ID != tasks[taskIndex].ExecutionRunID || run.ConversationID != conversationTaskExecutionConversation(tasks[taskIndex]) {
				return nil, fmt.Errorf("Conversation Task Run collection changed Run identity at index %d", resultIndex)
			}
			loads[taskIndex].run = &run
		}
	}

	messageTaskIndexes := make([]int, 0, len(tasks))
	messageQueries := make([]dataaccess.ConversationHistoryMessageQuery, 0, len(tasks))
	for index, task := range tasks {
		if task.ResultMessageID == "" || !loads[index].runLoaded || loads[index].runErr != nil {
			continue
		}
		messageTaskIndexes = append(messageTaskIndexes, index)
		messageQueries = append(messageQueries, dataaccess.ConversationHistoryMessageQuery{
			ConversationID: conversationTaskExecutionConversation(task), MessageID: task.ResultMessageID, Authority: a,
		})
	}
	if len(messageQueries) == 0 {
		return s.loadConversationTaskListWork(ctx, loads, a)
	}
	reader := s.repositoryCapabilities().core.historyMessages
	if reader == nil {
		return nil, conversationFailure("unavailable", "task_result_unavailable")
	}
	results, err := reader.ConversationHistoryMessages(ctx, messageQueries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task result collection: %w", err)
	}
	if len(results) != len(messageQueries) {
		return nil, fmt.Errorf("Conversation Task result collection returned %d results for %d queries", len(results), len(messageQueries))
	}
	for resultIndex, result := range results {
		taskIndex := messageTaskIndexes[resultIndex]
		loads[taskIndex].msgLoaded = true
		if result.Query != messageQueries[resultIndex] {
			return nil, fmt.Errorf("Conversation Task result collection changed query identity at index %d", resultIndex)
		}
		if result.Err != nil {
			loads[taskIndex].messageErr = result.Err
			continue
		}
		message := result.Message
		if message.ConversationID != messageQueries[resultIndex].ConversationID || message.ID != tasks[taskIndex].ResultMessageID {
			return nil, fmt.Errorf("Conversation Task result collection changed Message identity at index %d", resultIndex)
		}
		loads[taskIndex].message = &message
	}
	return s.loadConversationTaskListWork(ctx, loads, a)
}

func (s *conversationTaskUseCases) loadConversationTaskListWork(ctx context.Context, loads []conversationTaskProjectionLoad, a agentsdk.ConversationAuthority) ([]conversationTaskProjectionLoad, error) {
	reader := s.repositoryCapabilities().tasks.workBatch
	if reader == nil {
		if s.repositoryCapabilities().tasks.workAccounting != nil {
			return nil, conversationFailure("unavailable", "task_work_batch_unavailable")
		}
		return s.loadConversationTaskListDependencies(ctx, loads, a)
	}
	queries := make([]dataaccess.ConversationTaskWorkQuery, 0, len(loads))
	indexes := make([]int, 0, len(loads))
	for index := range loads {
		if loads[index].delegation == nil {
			continue
		}
		queries = append(queries, dataaccess.ConversationTaskWorkQuery{
			DelegationID: loads[index].delegation.ID, RootConversationID: loads[index].delegation.RootConversationID, Authority: a,
		})
		indexes = append(indexes, index)
	}
	if len(queries) > 0 {
		results, err := reader.ConversationTaskWorkBatch(ctx, queries)
		if err != nil {
			return nil, fmt.Errorf("read Conversation Task work collection: %w", err)
		}
		if len(results) != len(queries) {
			return nil, fmt.Errorf("Conversation Task work collection returned %d results for %d queries", len(results), len(queries))
		}
		for resultIndex, result := range results {
			loadIndex := indexes[resultIndex]
			loads[loadIndex].workLoaded = true
			if result.Query != queries[resultIndex] {
				return nil, fmt.Errorf("Conversation Task work collection changed query identity at index %d", resultIndex)
			}
			if result.Err != nil {
				loads[loadIndex].workErr = result.Err
				continue
			}
			work := result.Work
			loads[loadIndex].work = &work
		}
	}
	return s.loadConversationTaskListDependencies(ctx, loads, a)
}

func (s *conversationTaskUseCases) loadConversationTaskListDependencies(ctx context.Context, loads []conversationTaskProjectionLoad, a agentsdk.ConversationAuthority) ([]conversationTaskProjectionLoad, error) {
	delegations := make([]agentsdk.ConversationDelegation, 0, len(loads))
	indexes := make([]int, 0, len(loads))
	for index := range loads {
		if loads[index].delegation == nil {
			continue
		}
		delegations = append(delegations, *loads[index].delegation)
		indexes = append(indexes, index)
	}
	states, err := s.dependencyStateCollections(ctx, delegations, a)
	if err != nil {
		return nil, err
	}
	for index, loadIndex := range indexes {
		loads[loadIndex].dependencies = states[index]
		loads[loadIndex].dependenciesLoaded = true
	}
	return s.loadConversationTaskListArtifacts(ctx, loads, a)
}

func (s *conversationTaskUseCases) loadConversationTaskListArtifacts(ctx context.Context, loads []conversationTaskProjectionLoad, a agentsdk.ConversationAuthority) ([]conversationTaskProjectionLoad, error) {
	queries := make([]dataaccess.ConversationTaskArtifactQuery, 0, len(loads))
	indexes := make([]int, 0, len(loads))
	requests := make([]agentsdk.ConversationToolRequest, 0, len(loads))
	definition, known := artifactTool("artifact_list")
	ports := s.repositoryCapabilities().content
	for index := range loads {
		if !loads[index].runLoaded || loads[index].run == nil || loads[index].runErr != nil {
			continue
		}
		if !known || ports.artifacts == nil || ports.taskArtifacts == nil || ports.artifactRecords == nil || s.options.PersonalAuthorizer == nil {
			return nil, conversationFailure("unavailable", "artifacts_unavailable")
		}
		queryValue := agentsdk.ConversationArtifactQuery{SourceConversationID: loads[index].run.ConversationID, Limit: 50}
		raw, err := json.Marshal(queryValue)
		if err != nil {
			return nil, fmt.Errorf("encode Conversation Task Artifact list authorization at index %d: %w", index, err)
		}
		requests = append(requests, agentsdk.ConversationToolRequest{Authority: a, Definition: definition, Call: agentsdk.ConversationToolCall{Name: definition.Key, Arguments: string(raw)}})
		queries = append(queries, dataaccess.ConversationTaskArtifactQuery{ConversationID: loads[index].run.ConversationID, RunID: loads[index].run.ID, Authority: a})
		indexes = append(indexes, index)
	}
	if len(queries) == 0 {
		return loads, nil
	}
	authorizer := newConversationTaskArtifactBatch(s.conversationTaskUseCasesDependencies, s.repositoryCapabilities().content, s.options, a)
	for start := 0; start < len(requests); start += conversationTaskArtifactRecordChunk {
		end := min(start+conversationTaskArtifactRecordChunk, len(requests))
		if err := authorizer.authorize(ctx, requests[start:end]); err != nil {
			return nil, fmt.Errorf("authorize Conversation Task Artifact list chunk starting at index %d: %w", start, err)
		}
	}
	results, err := ports.taskArtifacts.ConversationTaskArtifacts(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task Artifact collection: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation Task Artifact collection returned %d results for %d queries", len(results), len(queries))
	}
	collections := make([][]agentsdk.ConversationArtifact, len(results))
	complete := make([]bool, len(results))
	flat := make([]agentsdk.ConversationArtifact, 0)
	for resultIndex, result := range results {
		if result.Query != queries[resultIndex] {
			return nil, fmt.Errorf("Conversation Task Artifact collection changed query identity at index %d", resultIndex)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation Task Artifact collection item %d: %w", resultIndex, result.Err)
		}
		for _, artifact := range result.Items {
			if artifact.SourceConversationID != queries[resultIndex].ConversationID || artifact.SourceRunID != queries[resultIndex].RunID {
				return nil, fmt.Errorf("Conversation Task Artifact collection changed source identity at index %d", resultIndex)
			}
		}
		collections[resultIndex] = append([]agentsdk.ConversationArtifact(nil), result.Items...)
		complete[resultIndex] = result.Complete
		flat = append(flat, result.Items...)
	}
	records := make([]persistence.ConversationArtifactRecord, len(flat))
	recordQueries := make([]dataaccess.ConversationArtifactRecordQuery, len(flat))
	for index, artifact := range flat {
		recordQueries[index] = dataaccess.ConversationArtifactRecordQuery{ArtifactID: artifact.ID, Version: artifact.Version}
	}
	for start := 0; start < len(recordQueries); start += conversationTaskArtifactRecordChunk {
		end := min(start+conversationTaskArtifactRecordChunk, len(recordQueries))
		loaded, loadErr := newConversationArtifactRecordBatch(ports.artifactRecords, a).Load(ctx, recordQueries[start:end])
		if loadErr != nil {
			return nil, fmt.Errorf("read Conversation Task Artifact record chunk starting at index %d: %w", start, loadErr)
		}
		copy(records[start:end], loaded)
	}
	visible, omitted, err := filterConversationTaskArtifactCollections(ctx, s.sourceAudit(a), collections, records)
	if err != nil {
		return nil, err
	}
	for resultIndex, loadIndex := range indexes {
		loads[loadIndex].artifacts = visible[resultIndex]
		loads[loadIndex].artifactsComplete = complete[resultIndex]
		loads[loadIndex].artifactsOmitted = omitted[resultIndex]
		loads[loadIndex].artifactsLoaded = true
	}
	return loads, nil
}

func filterConversationTaskArtifactCollections(ctx context.Context, audit *conversationSourceAudit, collections [][]agentsdk.ConversationArtifact, records []persistence.ConversationArtifactRecord) ([][]agentsdk.ConversationArtifact, []bool, error) {
	visible := make([][]agentsdk.ConversationArtifact, len(collections))
	omitted := make([]bool, len(collections))
	type position struct{ collection, item int }
	positions := make([]position, 0, len(records))
	for collectionIndex, items := range collections {
		visible[collectionIndex] = []agentsdk.ConversationArtifact{}
		for itemIndex := range items {
			positions = append(positions, position{collection: collectionIndex, item: itemIndex})
		}
	}
	if audit == nil || len(positions) != len(records) {
		return nil, nil, conversationFailure("unavailable", "artifact_projection_drift")
	}
	roots := make([]agentsdk.ConversationRunReference, 0, 256)
	seenRoots := make(map[agentsdk.ConversationRunReference]bool, 256)
	eligible := make([]bool, len(records))
	for recordIndex, record := range records {
		position := positions[recordIndex]
		item := collections[position.collection][position.item]
		if mustConversationDigest(record.Artifact) != mustConversationDigest(item) {
			return nil, nil, conversationFailure("unavailable", "artifact_projection_drift")
		}
		if record.Sources == nil || record.Sources.Version != 1 || len(record.Sources.Runs) > 256 || len(record.Sources.Omitted) != 0 {
			omitted[position.collection] = true
			continue
		}
		additional := make([]agentsdk.ConversationRunReference, 0, len(record.Sources.Runs))
		pending := make(map[agentsdk.ConversationRunReference]bool, len(record.Sources.Runs))
		for _, root := range record.Sources.Runs {
			if !seenRoots[root] && !pending[root] {
				pending[root] = true
				additional = append(additional, root)
			}
		}
		if len(roots)+len(additional) > 256 {
			omitted[position.collection] = true
			continue
		}
		eligible[recordIndex] = true
		for _, root := range additional {
			seenRoots[root] = true
			roots = append(roots, root)
		}
	}
	if _, err := audit.sources(ctx, &agentsdk.ConversationSources{Version: 1, Runs: roots}); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		for collectionIndex, items := range collections {
			if len(items) > 0 {
				omitted[collectionIndex] = true
			}
		}
		return visible, omitted, nil
	}
	for recordIndex, allowed := range eligible {
		if !allowed {
			continue
		}
		position := positions[recordIndex]
		visible[position.collection] = append(visible[position.collection], collections[position.collection][position.item])
	}
	return visible, omitted, nil
}
