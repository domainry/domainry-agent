package application

import (
	"context"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-agent/internal/execution"
)

func (s *conversationContentUseCases) checkCompletionReceipts(ctx context.Context, refs []sdk.ConversationResultReference, a sdk.ConversationAuthority, consumer string) error {
	if len(refs) == 0 {
		return nil
	}
	ports := s.repositoryCapabilities().execution
	if ports.read == nil {
		return conversationFailure("unavailable", "execution_read_unavailable")
	}
	audit := s.sourceAudit(a, consumer)
	type sourceRun struct {
		conversationID string
		runID          string
	}
	// A source snapshot at the largest referenced prefix already includes and
	// reauthorizes every earlier completed call in that immutable run. Audit it
	// once, then retain the exact state and digest check for every receipt.
	largestPrefix := make(map[sourceRun]sdk.ConversationRunReference, len(refs))
	for _, ref := range refs {
		key := sourceRun{conversationID: ref.ConversationID, runID: ref.RunID}
		prefix := sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID, BeforeStep: ref.Step + 2}
		if current, found := largestPrefix[key]; !found || prefix.BeforeStep > current.BeforeStep {
			largestPrefix[key] = prefix
		}
	}
	prefixes := make([]sdk.ConversationRunReference, 0, len(largestPrefix))
	for _, prefix := range largestPrefix {
		prefixes = append(prefixes, prefix)
	}
	prefixes = mergeConversationSources(prefixes)
	if _, err := audit.sources(ctx, &sdk.ConversationSources{Version: 1, Runs: prefixes}); err != nil {
		return err
	}
	queries := make([]dataaccess.ConversationExecutionCallQuery, len(refs))
	for index, ref := range refs {
		producer, found := audit.authorities[sourceLedgerKey{conversationID: ref.ConversationID, runID: ref.RunID}]
		if !found {
			return conversationFailure("unavailable", "source_read_unavailable")
		}
		queries[index] = dataaccess.ConversationExecutionCallQuery{ConversationID: ref.ConversationID, RunID: ref.RunID, Step: ref.Step, CallID: ref.CallID, Authority: producer}
	}
	var records []persistence.ConversationToolExecution
	var err error
	if ports.callBatch != nil {
		records, err = newConversationExecutionCallBatch(ports.callBatch).Load(ctx, queries)
	} else if len(queries) == 1 {
		record, readErr := ports.read.ReadExecutionCall(ctx, queries[0].ConversationID, queries[0].RunID, queries[0].Step, queries[0].CallID, queries[0].Authority)
		records, err = []persistence.ConversationToolExecution{record}, readErr
	} else {
		return conversationFailure("unavailable", "execution_read_unavailable")
	}
	if err != nil {
		return err
	}
	for index, ref := range refs {
		record := records[index]
		if record.State != "completed" || record.Result == nil || mustConversationDigest(record.Result) != ref.SHA256 {
			return conversationFailure("conflict", "completion_evidence_changed")
		}
	}
	return nil
}

func (s *conversationContentUseCases) checkCompletionAssessments(ctx context.Context, brief sdk.ConversationTaskBrief, entries []sdk.ConversationConditionAssessment, a sdk.ConversationAuthority, consumer string) error {
	if err := execution.ValidateConditionAssessments(brief, entries); err != nil {
		return conversationFailure("bad_request", "completion_assessment_invalid")
	}
	return s.checkCompletionReceipts(ctx, conditionAssessmentReceipts(entries), a, consumer)
}

func conditionAssessmentReceipts(entries []sdk.ConversationConditionAssessment) []sdk.ConversationResultReference {
	var refs []sdk.ConversationResultReference
	for _, entry := range entries {
		refs = append(refs, entry.Receipts...)
	}
	return refs
}

func completionCheckReceipts(checks []sdk.ConversationCompletionCheck) []sdk.ConversationResultReference {
	var refs []sdk.ConversationResultReference
	for _, check := range checks {
		refs = append(refs, check.Receipts...)
	}
	return refs
}

func (s *conversationContentUseCases) checkVerificationSources(ctx context.Context, report *sdk.ConversationDeliveryVerification, a sdk.ConversationAuthority, consumer string) error {
	if report == nil {
		return nil
	}
	if report.Source != nil {
		if _, err := s.sourceAudit(a, consumer).run(ctx, *report.Source); err != nil {
			return err
		}
	}
	if err := s.checkCompletionReceipts(ctx, completionCheckReceipts(report.Checks), a, consumer); err != nil {
		return err
	}
	return nil
}

func (s *conversationContentUseCases) ConversationDeliveryHistory(ctx context.Context, id string, before int64, a sdk.ConversationAuthority) (sdk.ConversationDeliveryHistory, error) {
	var out sdk.ConversationDeliveryHistory
	if err := s.authorizeCollaborationID(ctx, id, "delivery_read", a); err != nil {
		return out, err
	}
	repo := s.repositoryCapabilities().collaboration.deliveryVerification
	if repo == nil {
		return out, conversationFailure("unavailable", "collaboration_unavailable")
	}
	value, err := repo.ConversationDeliveryHistory(ctx, id, before, a)
	if err != nil {
		return out, err
	}
	base, err := s.collaborationRepository()
	if err != nil {
		return out, err
	}
	d, err := base.ConversationDelegation(ctx, id, a)
	if err != nil {
		return out, err
	}
	for _, entry := range value.Items {
		recorded := d
		recorded.Delivery, recorded.Verification = &entry.Delivery, &entry.Verification
		entryCtx, err := s.delegationDeliverySourceContext(ctx, recorded, a)
		if err != nil {
			return out, err
		}
		entryCtx = context.WithValue(entryCtx, conversationDeliveryHistorySourceKey{}, true)
		if err = s.checkVerificationSources(entryCtx, &entry.Verification, a, ""); err != nil {
			return out, err
		}
		for _, ref := range entry.Delivery.Evidence {
			if _, err = s.sourceAudit(a).run(entryCtx, ref); err != nil {
				return out, err
			}
		}
		if err = s.checkCompletionReceipts(entryCtx, conditionAssessmentReceipts(entry.Delivery.Conditions), a, ""); err != nil {
			return out, err
		}
	}
	return value, nil
}
