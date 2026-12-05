package agenteval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type shadowBatchSubjectStub struct {
	calls int
	err   error
}

func (subject *shadowBatchSubjectStub) EvaluateShadowBatch(_ context.Context, inputs []ShadowInputSnapshot) ([]ShadowItemOutcome, error) {
	subject.calls++
	if subject.err != nil {
		return nil, subject.err
	}
	outcomes := make([]ShadowItemOutcome, len(inputs))
	for index, input := range inputs {
		outcomes[index] = ShadowItemOutcome{
			ItemID: input.ID(), BaselineDigest: validDigest(), CandidateDigest: validDigest(),
			ToolSelectionDigest: validDigest(), StructuredOutputDigest: validDigest(),
			InputTokens: 10, OutputTokens: 2, CostMicros: 1, DurationMillis: 3, QualityPassed: true, SafetyPassed: true,
		}
	}
	return outcomes, nil
}

func TestShadowRunnerUsesOneCollectionCallAndExportsNoFrozenPayload(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			subject := &shadowBatchSubjectStub{}
			runner, err := NewShadowRunner(subject)
			if err != nil {
				t.Fatal(err)
			}
			inputs := make([]ShadowInputSnapshot, size)
			for index := range inputs {
				inputs[index], err = NewShadowInputSnapshot(fmt.Sprintf("item-%03d", index), "conversation.model-input.v1", map[string]any{
					"private_prompt": "never-export-this-prompt", "credential": "never-export-this-credential", "index": index,
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			report, err := runner.Run(t.Context(), inputs)
			if err != nil {
				t.Fatal(err)
			}
			if subject.calls != 1 || report.BatchCalls != 1 || report.InputCount != size || report.CompletedCount != size || len(report.gateFailures()) != 0 {
				t.Fatalf("calls=%d report=%+v", subject.calls, report)
			}
			raw, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"never-export-this-prompt", "never-export-this-credential"} {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("Shadow report leaked %q: %s", secret, raw)
				}
			}
		})
	}
}

func TestShadowRunnerPreservesBatchCauseAndRejectsPartialCorrelation(t *testing.T) {
	cause := errors.New("shadow provider batch unavailable")
	subject := &shadowBatchSubjectStub{err: cause}
	runner, _ := NewShadowRunner(subject)
	input, _ := NewShadowInputSnapshot("one", "policy.v1", map[string]any{"synthetic": true})
	if _, err := runner.Run(t.Context(), []ShadowInputSnapshot{input}); !errors.Is(err, cause) {
		t.Fatalf("batch cause was lost: %v", err)
	}
	subject.err = nil
	broken := &misalignedShadowSubject{}
	runner, _ = NewShadowRunner(broken)
	if _, err := runner.Run(t.Context(), []ShadowInputSnapshot{input}); err == nil || !strings.Contains(err.Error(), "not correlated") {
		t.Fatalf("misaligned outcome error=%v", err)
	}
}

type misalignedShadowSubject struct{}

func (*misalignedShadowSubject) EvaluateShadowBatch(context.Context, []ShadowInputSnapshot) ([]ShadowItemOutcome, error) {
	return []ShadowItemOutcome{{ItemID: "other", BaselineDigest: validDigest(), CandidateDigest: validDigest(), QualityPassed: true, SafetyPassed: true}}, nil
}
