package application

import (
	"context"
	"encoding/json"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// conversationSourceFrontier owns breadth-first immutable ledger prefetch for
// one authorization evaluation. It never grants access: snapshots stay behind
// conversationSourceAudit, whose context-sensitive authorization cache remains
// separate and is evaluated for every traversed reference.
type conversationSourceFrontier struct {
	audit *conversationSourceAudit
	seen  map[sourceSnapshotKey]bool
	total int
}

func newConversationSourceFrontier(audit *conversationSourceAudit) *conversationSourceFrontier {
	return &conversationSourceFrontier{audit: audit, seen: map[sourceSnapshotKey]bool{}}
}

func (frontier *conversationSourceFrontier) Preload(ctx context.Context, roots []sdk.ConversationRunReference) error {
	layer := append([]sdk.ConversationRunReference(nil), roots...)
	for len(layer) > 0 {
		current := frontier.uniqueLayer(layer)
		if len(current) == 0 {
			return nil
		}
		frontier.total += len(current)
		if frontier.total > 256 {
			return conversationFailure("unavailable", "source_limit_exceeded")
		}
		var err error
		ctx, err = frontier.audit.preloadPublicationMetadata(ctx, current)
		if err != nil {
			return err
		}
		if err := frontier.audit.preload(ctx, current); err != nil {
			return err
		}
		candidates := make([]sourceToolRecordCandidate, 0)
		next := make([]sdk.ConversationRunReference, 0)
		dependencies := make([]sdk.ConversationTaskDependency, 0)
		for _, ref := range current {
			key := sourceSnapshotKey{reference: ref, authority: frontier.audit.evidenceAuthority(ref)}
			entry, loaded := frontier.audit.preloaded[key]
			if !loaded || entry.err != nil {
				continue
			}
			if entry.snapshot.Run.BackgroundTask == nil || entry.snapshot.Run.BackgroundTask.DelegationID == "" {
				recordCtx := context.WithValue(ctx, conversationSourceParentKey{}, frontier.audit.evidenceAuthority(ref))
				recordCtx = context.WithValue(recordCtx, conversationAgentContextKey{}, entry.snapshot.Run.Agent)
				frame, frameErr := frontier.audit.sourceCacheKey(recordCtx, sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID})
				if frameErr != nil {
					return frameErr
				}
				for _, record := range entry.snapshot.Calls {
					candidates = append(candidates, sourceToolRecordCandidate{owner: ref, record: record, frame: frame})
				}
			}
			refs, edges, referenceErr := structuralConversationSourceReferences(ref, entry.snapshot)
			if referenceErr != nil {
				return referenceErr
			}
			next = append(next, refs...)
			dependencies = append(dependencies, edges...)
		}
		if err := frontier.audit.preauthorizeProductRecordGroups(ctx, candidates); err != nil {
			return err
		}
		if err := frontier.audit.preloadDependencies(ctx, dependencies); err != nil {
			return err
		}
		layer = next
	}
	return nil
}

func (frontier *conversationSourceFrontier) uniqueLayer(refs []sdk.ConversationRunReference) []sdk.ConversationRunReference {
	unique := make([]sdk.ConversationRunReference, 0, len(refs))
	for _, ref := range refs {
		key := sourceSnapshotKey{reference: ref, authority: frontier.audit.evidenceAuthority(ref)}
		if frontier.seen[key] {
			continue
		}
		frontier.seen[key] = true
		unique = append(unique, ref)
	}
	return unique
}

func structuralConversationSourceReferences(owner sdk.ConversationRunReference, snapshot persistence.ConversationSourceSnapshot) ([]sdk.ConversationRunReference, []sdk.ConversationTaskDependency, error) {
	refs := make([]sdk.ConversationRunReference, 0)
	dependencies := make([]sdk.ConversationTaskDependency, 0)
	appendBlocks := func(blocks []sdk.ConversationContentBlock) {
		for _, block := range blocks {
			if block.Image != nil && block.Image.Source != nil {
				refs = append(refs, *block.Image.Source)
			}
		}
	}
	if snapshot.Input != nil {
		if snapshot.Input.Sources != nil {
			refs = append(refs, snapshot.Input.Sources.Runs...)
		}
		for _, message := range snapshot.Input.Messages {
			appendBlocks(message.ContentBlocks)
		}
	}
	for _, step := range snapshot.Steps {
		for _, message := range step.Input.Messages {
			appendBlocks(message.ContentBlocks)
		}
	}
	if snapshot.FinalMessage != nil {
		appendBlocks(snapshot.FinalMessage.ContentBlocks)
	}
	if task := snapshot.Run.BackgroundTask; task != nil {
		if task.Handoff != nil {
			refs = append(refs, task.Handoff.Runs...)
			if task.Handoff.Source != nil {
				refs = append(refs, *task.Handoff.Source)
			}
		}
		if task.InputSource != nil {
			refs = append(refs, *task.InputSource)
		}
		refs = append(refs, task.Requirements.Sources...)
		dependencies = append(dependencies, task.Dependencies...)
	}
	for _, item := range snapshot.StepSources {
		if owner.BeforeStep > 0 && item.Step+1 > owner.BeforeStep {
			continue
		}
		for _, source := range item.Sources {
			if source.ConversationID == owner.ConversationID && source.RunID == owner.RunID && source.BeforeStep > 0 && (owner.BeforeStep == 0 || source.BeforeStep <= owner.BeforeStep) {
				continue
			}
			refs = append(refs, source)
		}
	}
	for _, message := range snapshot.Peers {
		if (owner.BeforeStep == 0 || message.ConsumedAtStep+1 <= owner.BeforeStep) && message.Source != nil {
			refs = append(refs, *message.Source)
		}
	}
	dynamicRefs, dynamicDependencies, err := dynamicConversationSourceReferences(owner, snapshot.Calls)
	if err != nil {
		return nil, nil, err
	}
	refs = append(refs, dynamicRefs...)
	dependencies = append(dependencies, dynamicDependencies...)
	return mergeConversationSources(refs), dependencies, nil
}

// dynamicConversationSourceReferences performs protocol decoding only. It does
// not authorize or release data; the frontier merely batches immutable reads
// that record() will subsequently validate under the exact publication frame.
func dynamicConversationSourceReferences(owner sdk.ConversationRunReference, calls []persistence.ConversationToolExecution) ([]sdk.ConversationRunReference, []sdk.ConversationTaskDependency, error) {
	refs := make([]sdk.ConversationRunReference, 0)
	dependencies := make([]sdk.ConversationTaskDependency, 0)
	for _, record := range calls {
		if record.Result == nil || record.Result.Status != "completed" {
			continue
		}
		appendOwned := func(ref sdk.ConversationRunReference) {
			if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
				ref.BeforeStep = record.Step + 1
			}
			refs = append(refs, ref)
		}
		switch record.Call.Name {
		case "agent_message":
			var message sdk.ConversationAgentMessage
			if json.Unmarshal(record.Result.Content, &message) != nil {
				return nil, nil, conversationFailure("unavailable", "source_reference_invalid")
			}
			if message.Source != nil {
				appendOwned(*message.Source)
			}
		case "agent_delegate", "delegation_get", "delegation_update":
			var detail sdk.ConversationDelegationDetail
			if json.Unmarshal(record.Result.Content, &detail) != nil {
				return nil, nil, conversationFailure("unavailable", "source_reference_invalid")
			}
			if detail.BriefSource != nil {
				appendOwned(*detail.BriefSource)
			}
			if detail.Handoff != nil {
				for _, ref := range detail.Handoff.Runs {
					appendOwned(ref)
				}
				if detail.Handoff.Source != nil {
					appendOwned(*detail.Handoff.Source)
				}
			}
			for _, assignment := range detail.Assignments {
				if assignment.Source != nil {
					appendOwned(*assignment.Source)
				}
			}
			if detail.InputSource != nil {
				appendOwned(*detail.InputSource)
			}
			for _, message := range detail.Messages {
				if message.Source != nil {
					appendOwned(*message.Source)
				}
			}
			dependencies = append(dependencies, detail.Dependencies...)
		case "history_search":
			var page sdk.ConversationHistorySearchResult
			if json.Unmarshal(record.Result.Content, &page) != nil {
				return nil, nil, conversationFailure("unavailable", "source_reference_invalid")
			}
			for _, hit := range page.Items {
				if hit.Role == "assistant" && hit.RunID != "" {
					appendOwned(sdk.ConversationRunReference{ConversationID: hit.ConversationID, RunID: hit.RunID})
				}
			}
		case "history_read":
			var value struct {
				ConversationID string `json:"conversation_id"`
				RunID          string `json:"run_id"`
				Role           string `json:"role"`
			}
			if json.Unmarshal(record.Result.Content, &value) != nil {
				return nil, nil, conversationFailure("unavailable", "source_reference_invalid")
			}
			if value.Role == "assistant" && value.RunID != "" {
				appendOwned(sdk.ConversationRunReference{ConversationID: value.ConversationID, RunID: value.RunID})
			}
		}
	}
	return mergeConversationSources(refs), dependencies, nil
}
