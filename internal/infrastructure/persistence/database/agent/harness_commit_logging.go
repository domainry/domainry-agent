package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

// harnessCommitCorrelation contains only bounded, irreversible references.
// Product identifiers, lease-owner values and Effect IDs may contain tenant
// data, so the logging boundary never emits them verbatim.
type harnessCommitCorrelatedError struct {
	cause       error
	correlation agentexecution.CommitFailureCorrelation
}

func (failure *harnessCommitCorrelatedError) Error() string {
	if failure == nil || failure.cause == nil {
		return "Harness commit failed"
	}
	return failure.cause.Error()
}

func (failure *harnessCommitCorrelatedError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func (failure *harnessCommitCorrelatedError) HarnessCommitFailureCorrelation() agentexecution.CommitFailureCorrelation {
	if failure == nil {
		return agentexecution.CommitFailureCorrelation{}
	}
	return failure.correlation
}

func newHarnessCommitCorrelation(request harness.CommitRequest) agentexecution.CommitFailureCorrelation {
	runID := request.Decision.Transition.After.RunID()
	correlation := agentexecution.CommitFailureCorrelation{
		RunRef:        harnessLogReference("run", request.RunNamespace+"\x00"+request.ScopeKey+"\x00"+string(runID)),
		LeaseOwnerRef: harnessLogReference("owner", request.Fence.Owner),
		Signal:        request.Decision.Transition.Signal,
		Fence:         request.Fence.Token,
	}
	if digest, err := request.Decision.Digest(); err == nil {
		correlation.DecisionDigest = digest
	}
	effectIDs := changedHarnessEffectIDs(request.Decision)
	correlation.EffectCount = len(effectIDs)
	switch len(effectIDs) {
	case 0:
	case 1:
		correlation.EffectRef = harnessLogReference("effect", string(effectIDs[0]))
	default:
		values := make([]string, len(effectIDs))
		for index, effectID := range effectIDs {
			values[index] = string(effectID)
		}
		correlation.EffectBatchRef = harnessLogReference("effect_batch", strings.Join(values, "\x00"))
	}
	return correlation
}

func changedHarnessEffectIDs(decision harness.Decision) []harness.EffectID {
	before := decision.Transition.Before.Effects()
	beforeByID := make(map[harness.EffectID]harness.EffectSnapshot, len(before))
	for _, effect := range before {
		beforeByID[effect.ID()] = effect
	}
	changed := make([]harness.EffectID, 0, len(decision.Effects))
	for _, effect := range decision.Transition.After.Effects() {
		previous, found := beforeByID[effect.ID()]
		if !found || !previous.Equal(effect) {
			changed = append(changed, effect.ID())
		}
	}
	sort.Slice(changed, func(left, right int) bool { return changed[left] < changed[right] })
	return changed
}

func harnessLogReference(kind, value string) string {
	kind, value = strings.TrimSpace(kind), strings.TrimSpace(value)
	if kind == "" || value == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(kind + "\x00" + value))
	return kind + ":" + hex.EncodeToString(digest[:])
}

func correlateHarnessCommitError(err error, correlation agentexecution.CommitFailureCorrelation) error {
	if err == nil {
		return nil
	}
	return &harnessCommitCorrelatedError{cause: err, correlation: correlation}
}

func harnessCommitCorrelationFromError(err error, fallback agentexecution.CommitFailureCorrelation) agentexecution.CommitFailureCorrelation {
	var failure agentexecution.CommitFailure
	if errors.As(err, &failure) && failure != nil {
		return failure.HarnessCommitFailureCorrelation()
	}
	return fallback
}

func harnessCommitBatchCorrelation(requests []harness.CommitRequest) agentexecution.CommitFailureCorrelation {
	if len(requests) == 0 {
		return agentexecution.CommitFailureCorrelation{}
	}
	items := make([]string, len(requests))
	for index, request := range requests {
		correlation := newHarnessCommitCorrelation(request)
		items[index] = fmt.Sprintf("%s\x00%s\x00%s\x00%d", correlation.RunRef, correlation.DecisionDigest, correlation.LeaseOwnerRef, correlation.Fence)
	}
	sort.Strings(items)
	return agentexecution.CommitFailureCorrelation{
		BatchRef: harnessLogReference("commit_batch", strings.Join(items, "\x00")),
		RunCount: len(requests),
	}
}
