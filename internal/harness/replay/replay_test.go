package replay

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

func TestReplayValidatesJournalDigestsAndExportsOnlyStructure(t *testing.T) {
	trace, entries := replayFixture(t)
	replayer, err := NewReplayer(harness.NewStateMachineKernel())
	if err != nil {
		t.Fatal(err)
	}
	report, err := replayer.Replay(trace, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Complete() || report.Revision() != uint64(len(entries)) || report.Status() != harness.RunStateCompleted || len(report.Steps()) != len(entries) || !report.StateDigest().Valid() {
		t.Fatalf("report=%+v", report)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private prompt value", "private tool result", "authorization-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("default Replay report leaked %q: %s", secret, raw)
		}
	}
}

func TestReplayRejectsTamperedDecisionAndCommitDigests(t *testing.T) {
	trace, entries := replayFixture(t)
	replayer, _ := NewReplayer(harness.NewStateMachineKernel())

	decisionTampered := append([]JournalEntry(nil), entries...)
	spec := journalSpec(decisionTampered[1])
	spec.DecisionDigest = harness.NewDigest([]byte("tampered-decision"))
	decisionTampered[1], _ = NewJournalEntry(spec)
	tamperedTrace, err := NewTrace(trace.snapshot, decisionTampered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = replayer.Replay(tamperedTrace, nil); !errors.Is(err, ErrDecisionDigestMismatch) {
		t.Fatalf("decision tamper error=%v", err)
	}

	commitTampered := append([]JournalEntry(nil), entries...)
	spec = journalSpec(commitTampered[1])
	spec.CommitDigest = harness.NewDigest([]byte("tampered-commit"))
	commitTampered[1], _ = NewJournalEntry(spec)
	tamperedTrace, err = NewTrace(trace.snapshot, commitTampered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = replayer.Replay(tamperedTrace, nil); !errors.Is(err, ErrCommitDigestMismatch) {
		t.Fatalf("commit tamper error=%v", err)
	}
}

func TestReplayInjectsFailuresAtEveryEffectBoundaryWithoutExternalCalls(t *testing.T) {
	trace, _ := replayFixture(t)
	replayer, _ := NewReplayer(harness.NewStateMachineKernel())
	for _, sequence := range []uint64{2, 3, 4} {
		for _, injection := range []Injection{
			{Kind: InjectionCrash, Position: InjectionBeforeCommit, Sequence: sequence},
			{Kind: InjectionCrash, Position: InjectionAfterCommit, Sequence: sequence},
			{Kind: InjectionLeaseLost, Position: InjectionAfterCommit, Sequence: sequence},
		} {
			report, err := replayer.Replay(trace, &injection)
			if err != nil || report.Complete() || report.Injection() == nil || report.Injection().Kind != injection.Kind {
				t.Fatalf("sequence=%d injection=%+v report=%+v err=%v", sequence, injection, report, err)
			}
		}
	}

	timeout := Injection{Kind: InjectionTimeout, Position: InjectionAfterCommit, Sequence: 2, OccurredAt: 50}
	timedOut, err := replayer.Replay(trace, &timeout)
	if err != nil || timedOut.Complete() || timedOut.Status() != harness.RunStateFailed || timedOut.Injection() == nil || !timedOut.Injection().SyntheticDecisionDigest.Valid() {
		t.Fatalf("timeout report=%+v err=%v", timedOut, err)
	}

	duplicate := Injection{Kind: InjectionDuplicateDelivery, Position: InjectionAfterCommit, Sequence: 4}
	replayed, err := replayer.Replay(trace, &duplicate)
	if err != nil || !replayed.Complete() || replayed.Revision() != 5 || replayed.Injection() == nil || replayed.Injection().Kind != InjectionDuplicateDelivery {
		t.Fatalf("duplicate report=%+v err=%v", replayed, err)
	}
}

func replayFixture(t *testing.T) (Trace, []JournalEntry) {
	t.Helper()
	kernel := harness.NewStateMachineKernel()
	state, err := harness.NewState("replay-run")
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "worker", Token: 7}
	requests := []harness.EffectRequest{
		replayEffectRequest(t, "effect-model", harness.EffectKindModel, "private prompt value"),
		replayEffectRequest(t, "effect-tool", harness.EffectKindTool, "authorization-secret"),
	}
	signals := []harness.Signal{
		harness.StartSignal{Sequence: 1, OccurredAt: 10},
		harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: requests},
		harness.EffectsStartedSignal{Sequence: 3, OccurredAt: 30, EffectIDs: []harness.EffectID{requests[0].ID, requests[1].ID}},
		harness.EffectsSettledSignal{Sequence: 4, OccurredAt: 40, Settlements: []harness.EffectSettlement{
			replaySettlement(t, requests[0].ID, "private tool result"), replaySettlement(t, requests[1].ID, "private tool result"),
		}},
		harness.CompleteSignal{Sequence: 5, OccurredAt: 50},
	}
	entries := make([]JournalEntry, len(signals))
	var lastDigest harness.Digest
	for index, signal := range signals {
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			t.Fatal(advanceErr)
		}
		request := harness.CommitRequest{
			RunNamespace: "conversation", ScopeKey: "tenant", ExpectedRevision: state.Sequence(), Fence: fence, Decision: decision,
		}
		if decision.Transition.Signal == harness.SignalKindDispatch {
			request.PreparedEffects = make([]harness.PreparedEffect, len(decision.Effects))
			for effectIndex, effect := range decision.Effects {
				prepared, prepareErr := harness.NewPreparedEffect(effect, harness.NewDigest([]byte(effect.HandlerKey+"@"+effect.HandlerVersion)), effect.Input, effect.Input)
				if prepareErr != nil {
					t.Fatal(prepareErr)
				}
				request.PreparedEffects[effectIndex] = prepared
			}
		}
		decisionDigest, digestErr := decision.Digest()
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		lastDigest, digestErr = request.Digest()
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		entry, entryErr := NewJournalEntry(JournalEntrySpec{
			RunNamespace: "conversation", ScopeKey: "tenant", RunID: state.RunID(), Sequence: uint64(index + 1),
			Signal: decision.Transition.Signal, DecisionDigest: decisionDigest, CommitDigest: lastDigest,
			OccurredAt: decision.Transition.OccurredAt, Request: request,
		})
		if entryErr != nil {
			t.Fatal(entryErr)
		}
		entries[index] = entry
		state = decision.Transition.After
	}
	snapshot := harness.CommittedState{RunNamespace: "conversation", ScopeKey: "tenant", Revision: state.Sequence(), Fence: fence, Digest: lastDigest, State: state}
	trace, err := NewTrace(snapshot, entries)
	if err != nil {
		t.Fatal(err)
	}
	return trace, entries
}

func replayEffectRequest(t *testing.T, id string, kind harness.EffectKind, secret string) harness.EffectRequest {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("test.replay.input", 1, map[string]any{"secret": secret})
	if err != nil {
		t.Fatal(err)
	}
	return harness.EffectRequest{ID: harness.EffectID(id), IdempotencyKey: "replay:" + id, Kind: kind, HandlerKey: string(kind), HandlerVersion: "1", Input: input}
}

func replaySettlement(t *testing.T, id harness.EffectID, secret string) harness.EffectSettlement {
	t.Helper()
	result, err := harness.FreezeInputSnapshot("test.replay.result", 1, map[string]any{"secret": secret})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	return harness.EffectSettlement{EffectID: id, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
}

func journalSpec(entry JournalEntry) JournalEntrySpec {
	return JournalEntrySpec{
		RunNamespace: entry.runNamespace, ScopeKey: entry.scopeKey, RunID: entry.runID, Sequence: entry.sequence,
		Signal: entry.signal, DecisionDigest: entry.decisionDigest, CommitDigest: entry.commitDigest,
		OccurredAt: entry.occurredAt, Request: entry.request,
	}
}
