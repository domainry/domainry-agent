package agenteval

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type externalRecorderFixtureModel struct{ *fixtureBaseModel }

type externalRecorderNonStreamingModel struct{ *fixtureBaseModel }

type pricedExternalRecorderFixtureModel struct{ *externalRecorderFixtureModel }

type missingServedModelFixtureModel struct{ *externalRecorderFixtureModel }

type chatExternalRecorderFixtureModel struct{ *externalRecorderFixtureModel }

type chatMissingTokenFieldFixtureModel struct{ *externalRecorderFixtureModel }

func (*chatExternalRecorderFixtureModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "gateway", Protocol: "chat_completions", Model: "frontier", Fingerprint: "frontier-chat-v1"}
}

func (*chatExternalRecorderFixtureModel) ConversationModelChatMaxOutputTokensField() string {
	return "max_tokens"
}

func (*chatMissingTokenFieldFixtureModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "gateway", Protocol: "chat_completions", Model: "frontier", Fingerprint: "frontier-chat-v1"}
}

func (*missingServedModelFixtureModel) GenerateConversation(_ context.Context, _ agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{Content: "missing identity", Usage: map[string]any{"input_tokens": 1, "output_tokens": 1}}, nil
}

func (*pricedExternalRecorderFixtureModel) ConversationModelPriceCatalogSHA256() string {
	return strings.Repeat("c", 64)
}

func (*pricedExternalRecorderFixtureModel) ConversationModelPriceRateKey() string {
	return "provider/frontier/standard"
}

func (*externalRecorderFixtureModel) StreamConversation(_ context.Context, _ agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
	if err := emit("streamed"); err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	return agentsdk.ConversationModelResult{Content: "streamed", Model: "frontier", Usage: map[string]any{"input_tokens": 13, "output_tokens": 4}}, nil
}

func (*externalRecorderFixtureModel) ConversationModelFactoryVersion() string {
	return "external-recorder-test.v1"
}

func (*externalRecorderFixtureModel) ConversationModelExternalEndpointSHA256() string {
	return validDigest()
}

func (*externalRecorderFixtureModel) ConversationModelChatMaxOutputTokensField() string { return "" }

func (*externalRecorderFixtureModel) ConversationModelNoToolReasoningEffort() string { return "high" }
func (*externalRecorderFixtureModel) ConversationModelNoToolMaxOutputTokens() int    { return 1024 }

func (*externalRecorderNonStreamingModel) ConversationModelFactoryVersion() string {
	return "external-recorder-test.v1"
}

func (*externalRecorderNonStreamingModel) ConversationModelExternalEndpointSHA256() string {
	return validDigest()
}

func (*externalRecorderNonStreamingModel) ConversationModelChatMaxOutputTokensField() string {
	return ""
}

func testChatMaxOutputTokensField(protocol string) string {
	if protocol == "chat_completions" {
		return "max_tokens"
	}
	return ""
}

func TestExternalProviderRecorderBuildsRedactedImmutableBatch(t *testing.T) {
	base := &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}}
	recorder, err := NewExternalProviderRecorder(base)
	if err != nil {
		t.Fatal(err)
	}
	generate := agentsdk.ConversationModelRequest{
		Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "private-generate-prompt"}},
		Purpose:  "summary", IdempotencyKey: "private-generate-key", MaxOutputBytes: 4096,
	}
	if _, err = recorder.GenerateConversation(t.Context(), generate); err != nil {
		t.Fatal(err)
	}
	if _, err = recorder.StreamConversation(t.Context(), generate, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	step := agentsdk.ConversationStepRequest{
		Messages:      []agentsdk.ConversationStepMessage{{Role: "user", Content: "private-step-prompt"}},
		ModelIdentity: recorder.ConversationModelIdentity(), ReasoningEffort: "high", IdempotencyKey: "private-step-key",
		MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4,
		Tools: []agentsdk.ConversationToolDefinition{{Key: "read"}}, RequireToolCall: true,
	}
	if _, err = recorder.StreamConversationStep(t.Context(), step, func(agentsdk.ConversationModelEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	scope := ExternalProviderCallScope{SuiteID: "suite", Split: "development", CaseID: "case", Arm: ArmDomainry, Workload: ProviderWorkloadExecution}
	batch, err := recorder.Batch(scope)
	if err != nil {
		t.Fatal(err)
	}
	if batch.Version != ExternalProviderCallBatchVersion || batch.ServedModel != "frontier" || len(batch.Calls) != 3 || !validSHA256(batch.SHA256) || !batch.Calls[0].Succeeded || !batch.Calls[1].Succeeded || !batch.Calls[2].Succeeded || batch.Calls[0].ServedModel != batch.ServedModel || batch.Calls[1].ServedModel != batch.ServedModel || batch.Calls[2].ServedModel != batch.ServedModel || batch.Calls[1].FirstTokenMicros < 1 || batch.Calls[2].FirstTokenMicros < 1 {
		t.Fatalf("batch=%+v", batch)
	}
	for index, call := range batch.Calls[:2] {
		if call.ReasoningEffort != "high" || call.MaxOutputTokens != 8192 || call.RequireToolCall || call.ToolCount != 0 {
			t.Fatalf("call %d did not retain the explicit request profile: %+v", index, call)
		}
	}
	if call := batch.Calls[2]; call.ReasoningEffort != "high" || call.MaxOutputTokens != 8192 || !call.RequireToolCall || call.ToolCount != 1 {
		t.Fatalf("step call did not retain its Tool profile: %+v", call)
	}
	if recorder.ConversationModelNoToolReasoningEffort() != "high" || recorder.ConversationModelNoToolMaxOutputTokens() != 1024 {
		t.Fatal("recorder did not preserve the model step policy")
	}
	if batch.Calls[0].InputTokens != 11 || batch.Calls[0].OutputTokens != 3 || batch.Calls[1].InputTokens != 13 || batch.Calls[1].OutputTokens != 4 || batch.Calls[2].InputTokens != 17 || batch.Calls[2].OutputTokens != 2 {
		t.Fatalf("normalized usage was not recorded: %+v", batch.Calls)
	}
	source, err := batch.Source()
	if err != nil || source.validate() != nil {
		t.Fatalf("source=%+v err=%v", source, err)
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-generate-prompt", "private-step-prompt", "private-generate-key", "private-step-key", `{"label":"plan"}`, "done"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("redacted Provider batch leaked %q: %s", secret, raw)
		}
	}
	tampered := batch
	tampered.Calls = append([]ExternalProviderCallRecord(nil), batch.Calls...)
	tampered.Calls[0].DurationMicros++
	if _, err = tampered.Source(); err == nil || !strings.Contains(err.Error(), "digest is invalid") {
		t.Fatalf("tampered batch accepted: %v", err)
	}
	drifted := batch
	drifted.Calls = append([]ExternalProviderCallRecord(nil), batch.Calls...)
	drifted.Calls[1].ServedModel = "another-deployment"
	drifted.SHA256 = ""
	drifted.SHA256, err = providerRecordDigest(drifted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = drifted.Source(); err == nil || !strings.Contains(err.Error(), "changed served model") {
		t.Fatalf("served-model drift was accepted: %v", err)
	}
}

func TestExternalProviderRecorderAttestsChatOutputTokenFieldOncePerBatch(t *testing.T) {
	base := &chatExternalRecorderFixtureModel{externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}}}
	recorder, err := NewExternalProviderRecorder(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = recorder.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{Purpose: "summary", MaxOutputBytes: 1024}); err != nil {
		t.Fatal(err)
	}
	batch, err := recorder.Batch(ExternalProviderCallScope{SuiteID: "suite", Split: "development", CaseID: "case", Arm: ArmDomainry, Workload: ProviderWorkloadExecution})
	if err != nil {
		t.Fatal(err)
	}
	if batch.ChatMaxOutputTokensField != "max_tokens" || len(batch.Calls) != 1 {
		t.Fatalf("chat output-token attestation=%+v", batch)
	}
	tampered := batch
	tampered.ChatMaxOutputTokensField = ""
	tampered.SHA256 = ""
	tampered.SHA256, err = providerRecordDigest(tampered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tampered.Source(); err == nil || !strings.Contains(err.Error(), "identity is invalid") {
		t.Fatalf("missing chat output-token attestation was accepted: %v", err)
	}

	missing := &chatMissingTokenFieldFixtureModel{externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}}}
	if _, err = NewExternalProviderRecorder(missing); err == nil || !strings.Contains(err.Error(), "output-token field attestation") {
		t.Fatalf("chat recorder accepted missing wire attestation: %v", err)
	}
}

func TestExternalProviderRecorderFailsClosedWhenProviderOmitsServedModel(t *testing.T) {
	base := &missingServedModelFixtureModel{externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}}}
	recorder, err := NewExternalProviderRecorder(base)
	if err != nil {
		t.Fatal(err)
	}
	_, err = recorder.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{Purpose: "identity", MaxOutputBytes: 1024})
	if err == nil || !strings.Contains(err.Error(), "served model identity") {
		t.Fatalf("missing served model was accepted: %v", err)
	}
	batch, batchErr := recorder.Batch(ExternalProviderCallScope{SuiteID: "suite", Split: "development", CaseID: "case", Arm: ArmDomainry, Workload: ProviderWorkloadExecution})
	if batchErr != nil || len(batch.Calls) != 1 || batch.Calls[0].Succeeded || batch.ServedModel != "" {
		t.Fatalf("batch=%+v err=%v", batch, batchErr)
	}
}

func TestExternalProviderRecorderBindsPriceCatalogAndRate(t *testing.T) {
	base := &pricedExternalRecorderFixtureModel{externalRecorderFixtureModel: &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{}}}
	recorder, err := NewExternalProviderRecorder(base)
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "priced"}}, ModelIdentity: recorder.ConversationModelIdentity(),
		ReasoningEffort: "high", IdempotencyKey: "priced-call", MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4,
	}
	if _, err = recorder.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	batch, err := recorder.Batch(ExternalProviderCallScope{SuiteID: "suite", Split: "development", CaseID: "case", Arm: ArmDomainry, Workload: ProviderWorkloadExecution})
	if err != nil {
		t.Fatal(err)
	}
	if batch.PriceCatalogSHA256 != strings.Repeat("c", 64) || batch.PriceRateKey != "provider/frontier/standard" {
		t.Fatalf("price attestation=%+v", batch)
	}
	tampered := batch
	tampered.PriceRateKey = ""
	if _, err = tampered.Source(); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("partial price attestation accepted: %v", err)
	}
}

func TestExternalProviderRecorderPreservesClassifiedFailureWithoutErrorText(t *testing.T) {
	base := &externalRecorderFixtureModel{fixtureBaseModel: &fixtureBaseModel{failStep: true}}
	recorder, err := NewExternalProviderRecorder(base)
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ConversationStepRequest{
		Messages:      []agentsdk.ConversationStepMessage{{Role: "user", Content: "sensitive failure prompt"}},
		ModelIdentity: recorder.ConversationModelIdentity(), ReasoningEffort: "high", IdempotencyKey: "failure-key",
		MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4,
	}
	if _, err = recorder.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil }); err == nil {
		t.Fatal("Provider failure was swallowed")
	}
	batch, err := recorder.Batch(ExternalProviderCallScope{SuiteID: "suite", Split: "development", CaseID: "case", Arm: ArmDomainry, Workload: ProviderWorkloadExecution})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Calls) != 1 || batch.Calls[0].Succeeded || batch.Calls[0].ErrorCode != "provider_busy" || !batch.Calls[0].Retryable || batch.Calls[0].ResponseSHA256 != "" {
		t.Fatalf("batch=%+v", batch)
	}
	if batch.Calls[0].InputTokens != 5 || batch.Calls[0].OutputTokens != 0 {
		t.Fatalf("failed-call usage was not retained: %+v", batch.Calls[0])
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "temporary failure") || strings.Contains(string(raw), "sensitive failure prompt") {
		t.Fatalf("failure batch leaked private data: %s", raw)
	}
}

func TestExternalProviderRecorderRejectsInProcessModelWithoutTransportAttestation(t *testing.T) {
	if _, err := NewExternalProviderRecorder(&fixtureBaseModel{}); err == nil || !strings.Contains(err.Error(), "transport boundary") {
		t.Fatalf("unattested model accepted: %v", err)
	}
}

func TestExternalProviderRecorderRejectsModelThatWouldLoseStreamingEvidence(t *testing.T) {
	model := &externalRecorderNonStreamingModel{fixtureBaseModel: &fixtureBaseModel{}}
	if _, err := NewExternalProviderRecorder(model); err == nil || !strings.Contains(err.Error(), "complete production model") {
		t.Fatalf("non-streaming external model accepted: %v", err)
	}
}
