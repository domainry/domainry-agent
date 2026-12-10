package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func taskResultReadDefinition(key string) (sdk.ConversationToolDefinition, bool) {
	switch key {
	case "task_start", "task_get", "task_list", "task_cancel", "task_resume", "task_update", "task_review":
		for _, definition := range agentPersonalConversationTools() {
			if definition.Key == key {
				return definition, true
			}
		}
	}
	return sdk.ConversationToolDefinition{}, false
}

type conversationTaskResultMessageKey struct {
	conversationID string
	messageID      string
}

type conversationTaskCompletionKey struct {
	taskID   string
	revision int64
}

func taskCompletionAtRevision(ctx context.Context, repo persistence.ConversationTaskCompletionRepository, taskID string, revision int64, a sdk.ConversationAuthority) (sdk.ConversationTaskCompletionRecord, error) {
	if revision < 1 {
		return sdk.ConversationTaskCompletionRecord{}, invalidPersonalReceipt()
	}
	before := int64(0)
	for read := 0; read < 256; {
		history, err := repo.ConversationTaskCompletionHistory(ctx, taskID, before, a)
		if err != nil {
			return sdk.ConversationTaskCompletionRecord{}, err
		}
		for _, item := range history.Items {
			read++
			if item.Revision == revision {
				return item, nil
			}
		}
		if history.Complete {
			break
		}
		if history.NextBefore < 1 || history.NextBefore == before || len(history.Items) == 0 {
			return sdk.ConversationTaskCompletionRecord{}, invalidPersonalReceipt()
		}
		before = history.NextBefore
	}
	return sdk.ConversationTaskCompletionRecord{}, invalidPersonalReceipt()
}

func (audit *conversationSourceAudit) taskCompletionToolRecord(ctx context.Context, owner sdk.ConversationRunReference, record persistence.ConversationToolExecution) ([]sdk.ConversationRunReference, error) {
	run, err := audit.state.repo.Run(ctx, owner.ConversationID, owner.RunID, audit.a)
	if err != nil {
		return nil, err
	}
	if run.BackgroundTask == nil || run.BackgroundTask.TaskID == "" {
		return nil, fmt.Errorf("task completion run: %w", invalidPersonalReceipt())
	}
	contract, err := conversationTaskCompletionSubmitContract(run)
	if err != nil {
		return nil, fmt.Errorf("task completion source definition: %w", invalidPersonalReceipt())
	}
	definition := contract.Definition()
	if record.Call.Name != definition.Key || !sameConversationToolDefinition(definition, record.Definition) || record.Result == nil || record.Result.Status != "completed" {
		return nil, fmt.Errorf("task completion source definition: %w", invalidPersonalReceipt())
	}
	var out struct {
		Completion sdk.ConversationTaskCompletionRecord `json:"completion"`
	}
	if decodePersonalReceipt(record.Result.Content, &out) != nil || out.Completion.Submission.Source == nil || out.Completion.Submission.Source.ConversationID != owner.ConversationID || out.Completion.Submission.Source.RunID != owner.RunID || out.Completion.Submission.Source.BeforeStep != record.Step+1 {
		return nil, fmt.Errorf("task completion result: %w", invalidPersonalReceipt())
	}
	if record.Result.ResourceID != run.BackgroundTask.TaskID {
		return nil, fmt.Errorf("task completion identity: %w", invalidPersonalReceipt())
	}
	repo := audit.state.repositoryCapabilities().tasks.completions
	if repo == nil {
		return nil, conversationFailure("unavailable", "task_completion_unavailable")
	}
	saved, err := taskCompletionAtRevision(ctx, repo, run.BackgroundTask.TaskID, out.Completion.Revision, audit.a)
	if err != nil {
		return nil, err
	}
	if mustConversationDigest(saved) != mustConversationDigest(out.Completion) {
		return nil, fmt.Errorf("task completion revision: %w", invalidPersonalReceipt())
	}
	if err = audit.s.checkConversationTaskCompletionSources(ctx, saved, audit.a); err != nil {
		return nil, err
	}
	return []sdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}, ctx.Err()
}

func (audit *conversationSourceAudit) deliveryTaskToolResult(ctx context.Context, owner sdk.ConversationRunReference, record persistence.ConversationToolExecution) (bool, []sdk.ConversationRunReference, error) {
	definition, ok := taskResultReadDefinition(record.Call.Name)
	if !ok {
		return false, nil, nil
	}
	handled, err := audit.attestDeliveryPersonalRecord(ctx, owner, record, definition)
	if !handled || err != nil {
		if err != nil {
			err = fmt.Errorf("task source attestation: %w", err)
		}
		return handled, nil, err
	}
	roots, err := audit.taskToolRecord(ctx, owner, record)
	if err == nil {
		err = ctx.Err()
	}
	return true, roots, err
}

// Task controls return task projections, which can contain private input,
// waiting questions, execution previews and artifact metadata. Delivery access
// removes the need to execute a control again, never the source read checks.
func (audit *conversationSourceAudit) taskToolRecord(ctx context.Context, owner sdk.ConversationRunReference, record persistence.ConversationToolExecution) ([]sdk.ConversationRunReference, error) {
	ctx, cancel := audit.s.sourceAccessContext(ctx)
	defer cancel()
	ctx, audit = audit.rawExecutionSourceAudit(ctx)
	definition, known := taskResultReadDefinition(record.Call.Name)
	if !known || !sameConversationToolDefinition(definition, record.Definition) || record.Result == nil {
		return nil, fmt.Errorf("task source definition: %w", invalidPersonalReceipt())
	}
	repo := audit.state.repositoryCapabilities().tasks.reads
	if repo == nil {
		return nil, conversationFailure("unavailable", "tasks_unavailable")
	}
	var views []sdk.ConversationTaskDetail
	compactViews := map[string]conversationTaskToolView{}
	updates := map[string]conversationTaskAgreementToolInput{}
	var receipt *sdk.ConversationTaskReceipt
	switch record.Call.Name {
	case "task_start":
		var out struct {
			Task sdk.ConversationTaskReceipt `json:"task"`
		}
		if decodePersonalReceipt(record.Result.Content, &out) != nil || record.Result.Completion != "accepted" || record.Result.ResourceID != out.Task.ID || out.Task.SourceConversationID != owner.ConversationID || out.Task.SourceRunID != owner.RunID {
			return nil, invalidPersonalReceipt()
		}
		receipt = &out.Task
		views = []sdk.ConversationTaskDetail{{ConversationTaskSummary: sdk.ConversationTaskSummary{ID: out.Task.ID, SourceConversationID: out.Task.SourceConversationID, SourceRunID: out.Task.SourceRunID, CreatedAt: out.Task.CreatedAt}}}
	case "task_list":
		var page sdk.ConversationTaskPage
		if decodePersonalReceipt(record.Result.Content, &page) != nil || len(page.Items) > 20 {
			return nil, fmt.Errorf("task list result: %w", invalidPersonalReceipt())
		}
		for _, item := range page.Items {
			views = append(views, sdk.ConversationTaskDetail{ConversationTaskSummary: item})
		}
	default:
		var id string
		if record.Call.Name == "task_update" {
			var args conversationTaskAgreementToolInput
			if decodePersonalReceipt([]byte(record.Call.Arguments), &args) != nil {
				return nil, fmt.Errorf("task update arguments: %w", invalidPersonalReceipt())
			}
			id = args.ID
			updates[id] = args
		} else {
			var args struct {
				ID string `json:"id"`
			}
			if decodePersonalReceipt([]byte(record.Call.Arguments), &args) != nil {
				return nil, fmt.Errorf("task control arguments: %w", invalidPersonalReceipt())
			}
			id = args.ID
		}
		var out struct {
			Task conversationTaskToolView `json:"task"`
		}
		if decodePersonalReceipt(record.Result.Content, &out) != nil || out.Task.ID != id {
			return nil, fmt.Errorf("task control result: %w", invalidPersonalReceipt())
		}
		compactViews[out.Task.ID] = out.Task
		views = []sdk.ConversationTaskDetail{{ConversationTaskSummary: sdk.ConversationTaskSummary{ID: out.Task.ID}}}
	}
	seen := make(map[string]bool, len(views))
	queries := make([]dataaccess.ConversationTaskQuery, len(views))
	for index, saved := range views {
		if saved.ID == "" || seen[saved.ID] || saved.Progress.Steps < 0 || saved.Progress.Steps > 256 || len(saved.Artifacts) > 50 {
			return nil, fmt.Errorf("task summary shape: %w", invalidPersonalReceipt())
		}
		seen[saved.ID] = true
		queries[index] = dataaccess.ConversationTaskQuery{TaskID: saved.ID, Authority: audit.a}
	}
	var currentTasks []sdk.ConversationTask
	if batchReader := audit.state.repositoryCapabilities().tasks.readBatch; batchReader != nil {
		var err error
		currentTasks, err = newConversationTaskBatch(batchReader).Load(ctx, queries)
		if err != nil {
			return nil, err
		}
	} else if len(queries) == 1 {
		current, err := repo.ConversationTask(ctx, queries[0].TaskID, audit.a)
		if err != nil {
			return nil, err
		}
		currentTasks = []sdk.ConversationTask{current}
	} else {
		return nil, conversationFailure("unavailable", "tasks_unavailable")
	}
	normalizedViews := make([]sdk.ConversationTaskDetail, len(views))
	for index, saved := range views {
		current := currentTasks[index]
		if compact, ok := compactViews[saved.ID]; ok {
			if compact.ID != current.ID {
				return nil, fmt.Errorf("task summary identity: %w", invalidPersonalReceipt())
			}
			saved = sdk.ConversationTaskDetail{ConversationTaskSummary: sdk.ConversationTaskSummary{
				ID: current.ID, Status: compact.Status, Goal: current.Goal, Brief: compact.Brief, AgreementRevision: compact.AgreementRevision, GoalProgress: compact.GoalProgress, Plan: compact.Plan,
				SourceConversationID: current.SourceConversationID, SourceRunID: current.SourceRunID, DelegationID: current.DelegationID, ExecutionConversationID: current.ExecutionConversationID,
				ExecutionRunID: compact.ExecutionRunID, PreviousExecutionRuns: compact.PreviousExecutionRuns, Progress: compact.Progress, Work: compact.Work, Diagnostic: compact.Diagnostic, Waiting: compact.Waiting,
				Result: compact.Result, Artifacts: compact.Artifacts, CompletionMode: compact.CompletionMode, Completion: compact.Completion, CompletionEventID: compact.CompletionEventID, CompletionEventSeq: current.CompletionEventSeq, ErrorCode: compact.ErrorCode,
				CreatedAt: current.CreatedAt, UpdatedAt: current.UpdatedAt,
			}}
		} else if current.ID != saved.ID || current.SourceConversationID != saved.SourceConversationID || current.SourceRunID != saved.SourceRunID || !current.CreatedAt.Equal(saved.CreatedAt) {
			return nil, fmt.Errorf("task summary identity: %w", invalidPersonalReceipt())
		}
		if update, ok := updates[saved.ID]; ok && (update.ExpectedRevision+1 != saved.AgreementRevision || mustConversationDigest(update.Brief) != mustConversationDigest(saved.Brief)) {
			return nil, fmt.Errorf("task update agreement: %w", invalidPersonalReceipt())
		}
		normalizedViews[index] = saved
	}
	conversationIDs := make([]string, 0, len(currentTasks)*2)
	conversationSeen := make(map[string]bool, len(currentTasks)*2)
	for _, task := range currentTasks {
		for _, id := range []string{task.SourceConversationID, conversationTaskExecutionConversation(task)} {
			if !conversationSeen[id] {
				conversationSeen[id] = true
				conversationIDs = append(conversationIDs, id)
			}
		}
	}
	conversationQueries := make([]dataaccess.ConversationRecordQuery, len(conversationIDs))
	for index, id := range conversationIDs {
		conversationQueries[index] = dataaccess.ConversationRecordQuery{ConversationID: id, Authority: audit.a}
	}
	var conversationRecords []sdk.Conversation
	if batchReader := audit.state.repositoryCapabilities().core.conversations; batchReader != nil {
		var err error
		conversationRecords, err = newConversationRecordBatch(batchReader).Load(ctx, conversationQueries)
		if err != nil {
			return nil, err
		}
	} else if len(conversationQueries) == 1 {
		conversation, err := audit.state.repo.Get(ctx, conversationQueries[0].ConversationID, audit.a)
		if err != nil {
			return nil, err
		}
		conversationRecords = []sdk.Conversation{conversation}
	} else {
		return nil, conversationFailure("unavailable", "conversation_read_unavailable")
	}
	conversations := make(map[string]sdk.Conversation, len(conversationRecords))
	for _, conversation := range conversationRecords {
		conversations[conversation.ID] = conversation
	}
	runReferences := make([]sdk.ConversationRunReference, 0, len(currentTasks)*2)
	for index, current := range currentTasks {
		if current.SourceRunID != "" {
			ref := sdk.ConversationRunReference{ConversationID: current.SourceConversationID, RunID: current.SourceRunID}
			if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
				ref.BeforeStep = record.Step + 1
			}
			runReferences = append(runReferences, ref)
		}
		executionRunID := normalizedViews[index].ExecutionRunID
		executionSteps := normalizedViews[index].Progress.Steps
		if executionRunID != "" {
			runReferences = append(runReferences, sdk.ConversationRunReference{
				ConversationID: conversationTaskExecutionConversation(current),
				RunID:          executionRunID,
				BeforeStep:     executionSteps + 1,
			})
		}
	}
	runReferences = mergeConversationSources(runReferences)
	if err := audit.preloadGraph(ctx, runReferences); err != nil {
		return nil, err
	}
	messageQueries := make([]dataaccess.ConversationHistoryMessageQuery, 0, len(normalizedViews))
	completionQueries := make([]dataaccess.ConversationTaskCompletionQuery, 0, len(normalizedViews))
	artifactItems := make([]sdk.ConversationArtifact, 0, len(normalizedViews))
	artifactIndexes := make([][]int, len(normalizedViews))
	for index, saved := range normalizedViews {
		if saved.ExecutionRunID != "" && saved.Result != nil {
			messageQueries = append(messageQueries, dataaccess.ConversationHistoryMessageQuery{
				ConversationID: conversationTaskExecutionConversation(currentTasks[index]),
				MessageID:      saved.Result.MessageID,
				Authority:      audit.a,
			})
		}
		if saved.Completion != nil {
			completionQueries = append(completionQueries, dataaccess.ConversationTaskCompletionQuery{
				TaskID: saved.ID, Revision: saved.Completion.Revision, Authority: audit.a,
			})
		}
		artifactIndexes[index] = make([]int, len(saved.Artifacts))
		for artifactIndex, meta := range saved.Artifacts {
			artifactIndexes[index][artifactIndex] = len(artifactItems)
			artifactItems = append(artifactItems, meta)
		}
	}
	completionRecords := make(map[conversationTaskCompletionKey]sdk.ConversationTaskCompletionRecord, len(completionQueries))
	if len(completionQueries) > 0 {
		var completions []sdk.ConversationTaskCompletionRecord
		if batchReader := audit.state.repositoryCapabilities().tasks.completionReads; batchReader != nil {
			var err error
			completions, err = newConversationTaskCompletionBatch(batchReader).Load(ctx, completionQueries)
			if err != nil {
				return nil, err
			}
		} else if len(completionQueries) == 1 {
			repository := audit.state.repositoryCapabilities().tasks.completions
			if repository == nil {
				return nil, conversationFailure("unavailable", "task_completion_unavailable")
			}
			completion, err := taskCompletionAtRevision(ctx, repository, completionQueries[0].TaskID, completionQueries[0].Revision, audit.a)
			if err != nil {
				return nil, err
			}
			completions = []sdk.ConversationTaskCompletionRecord{completion}
		} else {
			return nil, conversationFailure("unavailable", "task_completion_unavailable")
		}
		for index, completion := range completions {
			query := completionQueries[index]
			completionRecords[conversationTaskCompletionKey{taskID: query.TaskID, revision: query.Revision}] = completion
		}
		if err := audit.s.checkConversationTaskCompletionSourcesBatch(ctx, completions, audit.a); err != nil {
			return nil, err
		}
	}
	resultMessages := make(map[conversationTaskResultMessageKey]sdk.ConversationMessage, len(messageQueries))
	if len(messageQueries) > 0 {
		var messages []sdk.ConversationMessage
		if batchReader := audit.state.repositoryCapabilities().core.historyMessages; batchReader != nil {
			var err error
			messages, err = newConversationHistoryMessageBatch(batchReader).Load(ctx, messageQueries)
			if err != nil {
				return nil, err
			}
		} else if len(messageQueries) == 1 {
			history := audit.state.repositoryCapabilities().core.history
			if history == nil {
				return nil, conversationFailure("unavailable", "task_result_unavailable")
			}
			message, err := history.HistoryMessage(ctx, messageQueries[0].ConversationID, messageQueries[0].MessageID, audit.a)
			if err != nil {
				return nil, err
			}
			messages = []sdk.ConversationMessage{message}
		} else {
			return nil, conversationFailure("unavailable", "task_result_unavailable")
		}
		for index, message := range messages {
			query := messageQueries[index]
			resultMessages[conversationTaskResultMessageKey{conversationID: query.ConversationID, messageID: query.MessageID}] = message
		}
	}
	var artifactRecords []persistence.ConversationArtifactRecord
	if len(artifactItems) > 0 {
		if err := audit.connectedTool(ctx, "artifact_read"); err != nil {
			return nil, err
		}
		var err error
		artifactRecords, err = newConversationTaskArtifactBatch(audit.s, audit.state.repositoryCapabilities().content, audit.state.options, audit.a).Load(ctx, artifactItems)
		if err != nil {
			return nil, err
		}
		artifactRoots := make([]sdk.ConversationRunReference, 0, len(artifactRecords))
		for index, artifact := range artifactRecords {
			if artifact.Sources == nil || artifact.Sources.Version != 1 || len(artifact.Sources.Runs) > 256 || len(artifact.Sources.Omitted) != 0 {
				return nil, fmt.Errorf("Task Artifact sources at index %d: %w", index, conversationFailure("unavailable", "artifact_sources_invalid"))
			}
			artifactRoots = mergeConversationSources(artifactRoots, artifact.Sources.Runs)
		}
		if _, err = audit.sources(ctx, &sdk.ConversationSources{Version: 1, Runs: artifactRoots}); err != nil {
			return nil, fmt.Errorf("authorize Task Artifact source batch: %w", err)
		}
	}
	roots := []sdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}
	readRun := func(ref sdk.ConversationRunReference) error {
		if ref.RunID == "" {
			return nil
		}
		if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
			// The task's source may be the run which created/read it. Its input
			// depends only on the prefix before this call, not on this receipt.
			ref.BeforeStep = record.Step + 1
		}
		part, err := audit.run(ctx, ref)
		if err == nil {
			roots = mergeConversationSources(roots, part)
		}
		return err
	}
	for index, saved := range normalizedViews {
		current := currentTasks[index]
		if err := audit.s.authorizeCollaborationTask(ctx, current, "execution_read", audit.a); err != nil {
			return nil, err
		}
		if saved.Completion != nil {
			recorded, found := completionRecords[conversationTaskCompletionKey{taskID: saved.ID, revision: saved.Completion.Revision}]
			if !found {
				return nil, conversationFailure("unavailable", "task_completion_unavailable")
			}
			if mustConversationDigest(recorded) != mustConversationDigest(*saved.Completion) {
				return nil, fmt.Errorf("task completion revision: %w", invalidPersonalReceipt())
			}
		}
		// Even same-delegation raw task input/details require execution_read.
		// Do not use the narrower provenance-only delivery permission here.
		for _, id := range []string{current.SourceConversationID, conversationTaskExecutionConversation(current)} {
			conversation, found := conversations[id]
			if !found {
				return nil, conversationFailure("not_found", "not_found")
			}
			if err := audit.s.authorizeCollaborationConversationRecord(ctx, conversation, "execution_read", audit.a); err != nil {
				return nil, err
			}
		}
		if receipt != nil {
			if mustConversationDigest(receipt.AllowedTools) != mustConversationDigest(conversationTaskAllowedTools(current)) || receipt.Budget != current.Budget {
				return nil, invalidPersonalReceipt()
			}
		} else if saved.DelegationID != current.DelegationID || saved.ExecutionConversationID != current.ExecutionConversationID {
			return nil, fmt.Errorf("task summary collaboration: %w", invalidPersonalReceipt())
		}
		if err := readRun(sdk.ConversationRunReference{ConversationID: current.SourceConversationID, RunID: current.SourceRunID}); err != nil {
			return nil, err
		}
		if saved.ExecutionRunID != "" {
			id := conversationTaskExecutionConversation(current)
			executionRef := sdk.ConversationRunReference{ConversationID: id, RunID: saved.ExecutionRunID, BeforeStep: saved.Progress.Steps + 1}
			var run sdk.ConversationRun
			if audit.state.sourceSnapshots != nil {
				entry, loaded := audit.preloaded[sourceSnapshotKey{reference: executionRef, authority: audit.evidenceAuthority(executionRef)}]
				if !loaded {
					return nil, fmt.Errorf("Task execution snapshot %s/%s before step %d: %w", executionRef.ConversationID, executionRef.RunID, executionRef.BeforeStep, conversationFailure("unavailable", "source_read_unavailable"))
				}
				if entry.err != nil {
					return nil, fmt.Errorf("read Task execution snapshot %s/%s: %w", executionRef.ConversationID, executionRef.RunID, entry.err)
				}
				run = entry.snapshot.Run
			} else {
				var err error
				run, err = audit.state.repo.Run(ctx, id, saved.ExecutionRunID, audit.a)
				if err != nil {
					return nil, err
				}
			}
			if run.BackgroundTask == nil || run.BackgroundTask.TaskID != saved.ID {
				return nil, fmt.Errorf("task execution identity: %w", invalidPersonalReceipt())
			}
			if saved.Progress.Steps > len(run.Steps) {
				return nil, fmt.Errorf("task execution progress: %w", invalidPersonalReceipt())
			}
			if err := readRun(executionRef); err != nil {
				return nil, err
			}
			if saved.Result != nil {
				message, found := resultMessages[conversationTaskResultMessageKey{conversationID: id, messageID: saved.Result.MessageID}]
				if !found {
					return nil, conversationFailure("unavailable", "task_result_unavailable")
				}
				preview := truncateUTF8(message.Content, 4096)
				if message.RunID != saved.ExecutionRunID || message.Role != "assistant" || message.BackgroundTaskID != saved.ID || saved.Result.Preview != preview || saved.Result.Bytes != len(message.Content) || saved.Result.Complete != (len(preview) == len(message.Content)) {
					return nil, fmt.Errorf("task result identity: %w", invalidPersonalReceipt())
				}
			}
		} else if saved.Result != nil || len(saved.Steps) > 0 || saved.Waiting != nil || saved.Interaction != nil || len(saved.Artifacts) > 0 {
			return nil, fmt.Errorf("task execution omitted: %w", invalidPersonalReceipt())
		}
		for artifactIndex, meta := range saved.Artifacts {
			artifact := artifactRecords[artifactIndexes[index][artifactIndex]]
			if meta.Version < 1 || meta.SourceConversationID != conversationTaskExecutionConversation(current) || meta.SourceRunID != saved.ExecutionRunID || mustConversationDigest(artifact.Artifact) != mustConversationDigest(meta) {
				return nil, invalidPersonalReceipt()
			}
		}
	}
	return roots, ctx.Err()
}
