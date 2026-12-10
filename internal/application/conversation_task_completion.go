package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
)

// conversationTaskCompletionSubmitDefinition binds the generic internal tool
// to the exact data contract frozen on this run. Without a program data rule,
// the model must not submit an unconstrained data value.
func conversationTaskCompletionSubmitDefinition(schema json.RawMessage) (agentsdk.ConversationToolDefinition, error) {
	definition, err := agentsdk.ConversationTaskCompletionSubmitToolForData(schema)
	if err != nil {
		return agentsdk.ConversationToolDefinition{}, err
	}
	if _, err = compileConversationSchema(definition.InputSchema); err != nil {
		return agentsdk.ConversationToolDefinition{}, fmt.Errorf("completion_submit data schema is invalid: %w", err)
	}
	return definition, nil
}

func conversationTaskCompletionSubmitContract(run agentsdk.ConversationRun) (execution.TaskCompletionSubmitContract, error) {
	contract, err := execution.NewTaskCompletionSubmitContract(run)
	if err != nil {
		return execution.TaskCompletionSubmitContract{}, err
	}
	if _, err = compileConversationSchema(contract.Definition().InputSchema); err != nil {
		return execution.TaskCompletionSubmitContract{}, fmt.Errorf("completion_submit data schema is invalid: %w", err)
	}
	return contract, nil
}

func (s *conversationTaskUseCases) prepareConversationTaskCompletion(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationTaskCompletionRecord, error) {
	if in.Call.Name != "completion_submit" {
		return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("bad_request", "task_completion_invalid")
	}
	if s.repositoryCapabilities().tasks.completions == nil {
		return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("unavailable", "task_completion_unavailable")
	}
	run, err := s.repo.Run(ctx, in.ConversationID, in.RunID, in.Authority)
	if err != nil || run.BackgroundTask == nil || run.BackgroundTask.TaskID == "" {
		return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("conflict", "task_completion_run_invalid")
	}
	task, err := s.conversationTaskRecord(ctx, run.BackgroundTask.TaskID, in.Authority)
	if err != nil {
		return agentsdk.ConversationTaskCompletionRecord{}, err
	}
	currentRevision := int64(0)
	if task.Completion != nil {
		currentRevision = task.Completion.Revision
	}
	contract, err := conversationTaskCompletionSubmitContract(run)
	if err != nil {
		return agentsdk.ConversationTaskCompletionRecord{}, errors.Join(conversationFailure("conflict", "task_completion_schema_invalid"), fmt.Errorf("compile run-bound completion_submit contract: %w", err))
	}
	submit, err := contract.Bind([]byte(in.Call.Arguments), in.Call.ID, currentRevision, max(1, task.AgreementRevision))
	if err != nil {
		return agentsdk.ConversationTaskCompletionRecord{}, errors.Join(conversationFailure("bad_request", "task_completion_invalid"), fmt.Errorf("bind run-bound completion_submit arguments: %w", err))
	}
	if !conversationKey(submit.ClientID) || submit.ExpectedRevision < 0 || submit.AgreementRevision < 1 || !conversationText(submit.Summary, 8192, true) || len(submit.Data) > 65536 || len(submit.Data) > 0 && !json.Valid(submit.Data) || len(submit.Artifacts) > 32 {
		return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("bad_request", "task_completion_invalid")
	}
	if len(run.BackgroundTask.CompletionDataSchema) == 0 {
		if len(submit.Data) != 0 {
			return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("bad_request", "task_completion_data_invalid")
		}
	} else {
		dataSchema, schemaErr := compileConversationSchema(run.BackgroundTask.CompletionDataSchema)
		if schemaErr != nil {
			return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("conflict", "task_completion_schema_invalid")
		}
		if len(submit.Data) == 0 || validateToolJSON(dataSchema, submit.Data) != nil {
			return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("bad_request", "task_completion_data_invalid")
		}
	}
	executionConversationID := conversationTaskExecutionConversation(task)
	if task.CompletionMode != agentsdk.ConversationTaskCompletionModeAssessed || run.BackgroundTask.CompletionMode != agentsdk.ConversationTaskCompletionModeAssessed || task.DelegationID != "" || task.FollowUp != nil || task.Status != agentsdk.ConversationTaskStatusRunning || task.ExecutionRunID != in.RunID || executionConversationID != in.ConversationID || submit.ExpectedRevision != currentRevision || submit.AgreementRevision != max(1, task.AgreementRevision) || max(1, run.BackgroundTask.AgreementRevision) != submit.AgreementRevision || task.Brief == nil || len(submit.Conditions) != len(task.Brief.CompletionConditions) {
		return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("conflict", "task_completion_changed")
	}
	if err = s.checkCompletionAssessments(ctx, *task.Brief, submit.Conditions, in.Authority, in.ConversationID); err != nil {
		return agentsdk.ConversationTaskCompletionRecord{}, err
	}
	for _, ref := range submit.Conditions {
		for _, receipt := range ref.Receipts {
			if receipt.ConversationID == in.ConversationID && receipt.RunID == in.RunID && receipt.Step >= in.Step {
				return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("bad_request", "task_completion_evidence_invalid")
			}
		}
	}
	seenArtifacts := map[string]bool{}
	for _, ref := range submit.Artifacts {
		key := ref.ID + ":" + strconv.FormatInt(ref.Version, 10)
		if !conversationKey(ref.ID) || ref.Version < 1 || len(ref.SHA256) != 64 || seenArtifacts[key] {
			return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("bad_request", "task_completion_artifact_invalid")
		}
		seenArtifacts[key] = true
		artifact, readErr := s.Artifact(ctx, ref.ID, ref.Version, in.Authority)
		if readErr != nil {
			return agentsdk.ConversationTaskCompletionRecord{}, readErr
		}
		if artifact.Artifact.Version != ref.Version || artifact.Artifact.SHA256 != ref.SHA256 {
			return agentsdk.ConversationTaskCompletionRecord{}, conversationFailure("conflict", "task_completion_artifact_changed")
		}
	}
	source := agentsdk.ConversationRunReference{ConversationID: in.ConversationID, RunID: in.RunID, BeforeStep: in.Step + 1}
	return agentsdk.ConversationTaskCompletionRecord{
		Revision: currentRevision + 1,
		Kind:     "agent_assessment",
		Submission: agentsdk.ConversationTaskCompletionSubmission{
			AgreementRevision: submit.AgreementRevision,
			Summary:           strings.TrimSpace(submit.Summary), Data: append(json.RawMessage(nil), submit.Data...),
			Conditions: append([]agentsdk.ConversationConditionAssessment{}, submit.Conditions...), Artifacts: append([]agentsdk.ConversationArtifactReference{}, submit.Artifacts...), Source: &source,
		},
	}, nil
}

func (s *conversationTaskUseCases) ReviewConversationTaskCompletion(ctx context.Context, id string, in agentsdk.ConversationTaskCompletionReviewRequest, a agentsdk.ConversationAuthority) (agentsdk.ConversationTaskDetail, error) {
	return s.reviewConversationTaskCompletion(ctx, id, in, a, true)
}

func (s *conversationTaskUseCases) checkConversationTaskCompletionSources(ctx context.Context, completion agentsdk.ConversationTaskCompletionRecord, a agentsdk.ConversationAuthority) error {
	return s.checkConversationTaskCompletionSourcesBatch(ctx, []agentsdk.ConversationTaskCompletionRecord{completion}, a)
}

func (s *conversationTaskUseCases) checkConversationTaskCompletionSourcesBatch(ctx context.Context, completions []agentsdk.ConversationTaskCompletionRecord, a agentsdk.ConversationAuthority) error {
	refs := make([]agentsdk.ConversationRunReference, 0, len(completions)*2)
	receipts := make([]agentsdk.ConversationResultReference, 0, len(completions)*2)
	artifactRefs := make([]agentsdk.ConversationArtifactReference, 0, len(completions))
	artifactItems := make([]agentsdk.ConversationArtifact, 0, len(completions))
	for _, completion := range completions {
		if completion.Submission.Source != nil {
			refs = append(refs, *completion.Submission.Source)
		}
		if completion.Verification.Source != nil {
			refs = append(refs, *completion.Verification.Source)
		}
		receipts = append(receipts, completionCheckReceipts(completion.Verification.Checks)...)
		receipts = append(receipts, conditionAssessmentReceipts(completion.Submission.Conditions)...)
		for _, ref := range completion.Submission.Artifacts {
			artifactRefs = append(artifactRefs, ref)
			artifactItems = append(artifactItems, agentsdk.ConversationArtifact{ID: ref.ID, Version: ref.Version})
		}
	}
	if len(artifactItems) > 0 {
		records, err := newConversationTaskArtifactBatch(s.conversationTaskUseCasesDependencies, s.repositoryCapabilities().content, s.options, a).Load(ctx, artifactItems)
		if err != nil {
			return err
		}
		if err = newConversationArtifactContentBatch(s.options.ArtifactStorage, a).Validate(ctx, records); err != nil {
			return err
		}
		for index, record := range records {
			if record.Artifact.Version != artifactRefs[index].Version || record.Artifact.SHA256 != artifactRefs[index].SHA256 {
				return conversationFailure("conflict", "task_completion_artifact_changed")
			}
			if record.Sources == nil || record.Sources.Version != 1 || len(record.Sources.Runs) > 256 || len(record.Sources.Omitted) != 0 {
				return conversationFailure("unavailable", "artifact_sources_invalid")
			}
			refs = append(refs, record.Sources.Runs...)
		}
	}
	if err := s.checkRunSourcesBatch(ctx, refs, a); err != nil {
		return err
	}
	if err := s.checkCompletionReceipts(ctx, receipts, a, ""); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *conversationTaskUseCases) reviewConversationTaskCompletion(ctx context.Context, id string, in agentsdk.ConversationTaskCompletionReviewRequest, a agentsdk.ConversationAuthority, authorize bool) (agentsdk.ConversationTaskDetail, error) {
	if authorize {
		if err := s.authorizeConversationTaskControl(ctx, id, "task_review", a); err != nil {
			return agentsdk.ConversationTaskDetail{}, err
		}
	}
	if !conversationKey(id) || !conversationKey(in.ClientID) || in.ExpectedRevision < 1 || !conversationText(in.Reason, 4096, true) || len(in.Review.DeliveryDigest) != 64 {
		return agentsdk.ConversationTaskDetail{}, conversationFailure("bad_request", "task_completion_review_invalid")
	}
	task, err := s.conversationTaskRecord(ctx, id, a)
	if err != nil {
		return agentsdk.ConversationTaskDetail{}, err
	}
	for _, operation := range []string{"manage", "execution_read"} {
		if err = s.authorizeCollaborationTask(ctx, task, operation, a); err != nil {
			return agentsdk.ConversationTaskDetail{}, err
		}
	}
	if task.Brief == nil || task.Completion == nil || len(in.Review.Conditions) != len(task.Brief.CompletionConditions) {
		return agentsdk.ConversationTaskDetail{}, conversationFailure("conflict", "task_completion_missing")
	}
	if err = s.checkConversationTaskCompletionSources(ctx, *task.Completion, a); err != nil {
		return agentsdk.ConversationTaskDetail{}, err
	}
	if err = s.checkCompletionAssessments(ctx, *task.Brief, in.Review.Conditions, a, ""); err != nil {
		return agentsdk.ConversationTaskDetail{}, err
	}
	repo := s.repositoryCapabilities().tasks.completions
	if repo == nil {
		return agentsdk.ConversationTaskDetail{}, conversationFailure("unavailable", "task_completion_unavailable")
	}
	task, _, err = repo.ReviewConversationTaskCompletion(ctx, id, in, a)
	if err != nil {
		return agentsdk.ConversationTaskDetail{}, err
	}
	return s.projectConversationTask(ctx, task, a, true)
}

func (s *conversationTaskUseCases) ConversationTaskCompletionHistory(ctx context.Context, id string, before int64, a agentsdk.ConversationAuthority) (agentsdk.ConversationTaskCompletionHistory, error) {
	if before < 0 {
		return agentsdk.ConversationTaskCompletionHistory{}, conversationFailure("bad_request", "task_completion_query_invalid")
	}
	if _, err := s.ConversationTask(ctx, id, a); err != nil {
		return agentsdk.ConversationTaskCompletionHistory{}, err
	}
	repo := s.repositoryCapabilities().tasks.completions
	if repo == nil {
		return agentsdk.ConversationTaskCompletionHistory{}, conversationFailure("unavailable", "task_completion_unavailable")
	}
	history, err := repo.ConversationTaskCompletionHistory(ctx, id, before, a)
	if err != nil {
		return agentsdk.ConversationTaskCompletionHistory{}, err
	}
	if err = s.checkConversationTaskCompletionSourcesBatch(ctx, history.Items, a); err != nil {
		return agentsdk.ConversationTaskCompletionHistory{}, err
	}
	return history, nil
}

var _ agentsdk.ConversationTaskCompletionService = (*ConversationService)(nil)
