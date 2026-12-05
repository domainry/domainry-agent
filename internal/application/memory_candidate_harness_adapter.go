package application

import (
	"context"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/logging"
)

type sdkMemoryCandidateSinkCollection struct {
	request agentsdk.AgentMemoryCandidateRequest
	sinks   []agentsdk.AgentMemoryCandidateSink
}

func (collection sdkMemoryCandidateSinkCollection) SubmitMemoryCandidates(ctx context.Context, request harness.CandidateRequest) ([]harness.CandidateReceipt, error) {
	type sinkOutcome struct {
		index    int
		receipts []agentsdk.AgentMemoryCandidateReceipt
		err      error
	}
	outcomes := make(chan sinkOutcome, max(1, len(collection.sinks)))
	if len(collection.sinks) == 1 {
		receipts, err := collection.sinks[0].SubmitMemoryCandidates(ctx, collection.request)
		outcomes <- sinkOutcome{receipts: receipts, err: err}
	} else {
		for index, sink := range collection.sinks {
			index, sink := index, sink
			go func() {
				receipts, err := sink.SubmitMemoryCandidates(ctx, collection.request)
				outcomes <- sinkOutcome{index: index, receipts: receipts, err: err}
			}()
		}
	}
	claimed := make(map[string]agentsdk.AgentMemoryCandidateReceipt, len(request.Candidates))
	sinkFailure := ""
	candidateIDs := make(map[string]bool, len(request.Candidates))
	for _, candidate := range request.Candidates {
		candidateIDs[candidate.ID] = true
	}
	for index := 0; index < len(collection.sinks); index++ {
		outcome := <-outcomes
		if outcome.err != nil {
			sinkFailure = errorCode(outcome.err, "memory_candidate_sink_failed")
			logging.RecordFailure(ctx, "agent_memory_candidate_sink_failed", outcome.err, logging.Failure{Stage: "memory_candidate_delivery", Dependency: fmt.Sprintf("memory_candidate_sink_%d", outcome.index)})
			continue
		}
		if !validMemoryCandidateReceipts(outcome.receipts, candidateIDs) {
			sinkFailure = "memory_candidate_receipt_invalid"
			logging.RecordFailure(ctx, "agent_memory_candidate_receipt_invalid", fmt.Errorf("Memory candidate sink %d returned an invalid receipt collection", outcome.index), logging.Failure{Stage: "memory_candidate_delivery", Dependency: "memory_candidate_sink"})
			continue
		}
		for _, receipt := range outcome.receipts {
			if _, duplicate := claimed[receipt.CandidateID]; duplicate {
				claimed[receipt.CandidateID] = agentsdk.AgentMemoryCandidateReceipt{CandidateID: receipt.CandidateID, Disposition: agentsdk.AgentMemoryCandidateFailed, Reason: "multiple_candidate_owners"}
				continue
			}
			claimed[receipt.CandidateID] = receipt
		}
	}
	out := make([]harness.CandidateReceipt, len(request.Candidates))
	for index, candidate := range request.Candidates {
		receipt, covered := claimed[candidate.ID]
		if !covered && sinkFailure != "" {
			receipt = agentsdk.AgentMemoryCandidateReceipt{CandidateID: candidate.ID, Disposition: agentsdk.AgentMemoryCandidateFailed, Reason: sinkFailure}
		} else if !covered {
			receipt = agentsdk.AgentMemoryCandidateReceipt{CandidateID: candidate.ID, Disposition: agentsdk.AgentMemoryCandidateNotSubmitted, Reason: "no_owning_candidate_sink"}
		}
		out[index] = harness.CandidateReceipt{CandidateID: receipt.CandidateID, Disposition: receipt.Disposition, MemoryID: receipt.MemoryID, Revision: receipt.Revision, Reason: receipt.Reason}
	}
	return out, nil
}

func submitMemoryCandidatesWithHarness(ctx context.Context, request agentsdk.AgentMemoryCandidateRequest, sinks []agentsdk.AgentMemoryCandidateSink) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	if len(request.Candidates) == 0 {
		return nil, fmt.Errorf("Memory candidate collection is empty")
	}
	policy, err := harnessMemoryPolicy(request.Context.Policy, request.Context.Preference)
	if err != nil {
		return nil, err
	}
	attemptID := "memory-candidate:" + strings.TrimSpace(request.Context.RunID)
	harnessRequest := harness.MemoryRequest{
		RequestID: "memory-candidate-context:" + request.Context.RunID, Consumer: request.Context.Consumer,
		RuntimeID: request.Context.RuntimeID, TenantID: request.Context.TenantID, PrincipalID: request.Context.UserID,
		RoleKey: request.Context.RoleKey, AuthorizationRevision: request.Context.AuthorizationRevision,
		Partitions: sdkMemoryPartitions(request.Context), RunID: request.Context.RunID, AttemptID: attemptID, Query: request.Context.Query, Policy: policy,
	}
	candidates := make([]harness.MemoryCandidate, len(request.Candidates))
	for index, candidate := range request.Candidates {
		candidates[index] = harness.MemoryCandidate{
			ID: candidate.ID, ProviderKey: candidate.Source.ProviderKey, Kind: candidate.Kind,
			PartitionKind: candidate.Scope, PartitionKey: candidate.ScopeID, Title: candidate.Title, Content: candidate.Content,
			AppliesTo: append([]string(nil), candidate.AppliesTo...), Confidence: candidate.Confidence,
			Source: harness.MemorySource{
				ProviderKey: candidate.Source.ProviderKey, SourceID: candidate.Source.SourceID, SourceRevision: candidate.Source.SourceRevision,
				Kind: candidate.Source.Kind, URI: candidate.Source.URI, CapturedAt: timeMillis(candidate.Source.CapturedAt),
			},
			RequiresReview: candidate.RequiresReview,
		}
	}
	pipeline, err := execution.NewMemoryCandidatePipeline(sdkMemoryCandidateSinkCollection{request: request, sinks: append([]agentsdk.AgentMemoryCandidateSink(nil), sinks...)})
	if err != nil {
		return nil, err
	}
	receipts, err := pipeline.Submit(ctx, harness.CandidateRequest{RequestID: "memory-candidates:" + request.Context.RunID, Context: harnessRequest, Candidates: candidates})
	if err != nil {
		return nil, err
	}
	out := make([]agentsdk.AgentMemoryCandidateReceipt, len(receipts))
	for index, receipt := range receipts {
		out[index] = agentsdk.AgentMemoryCandidateReceipt{CandidateID: receipt.CandidateID, Disposition: receipt.Disposition, MemoryID: receipt.MemoryID, Revision: receipt.Revision, Reason: receipt.Reason}
	}
	return out, nil
}
