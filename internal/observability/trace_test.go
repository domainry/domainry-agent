package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-foundation/requestcontext"
	"github.com/domainry/domainry-foundation/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestAgentConsumerContinuesDurableProducerWithPerAttemptQueueWait(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(t.Context())
		otel.SetTracerProvider(previous)
	})

	producerCtx, producer := otel.Tracer("test").Start(t.Context(), "agent.enqueue")
	producerCtx = requestcontext.WithOwnerExecutionID(producerCtx, "run-durable")
	raw, err := json.Marshal(telemetry.CaptureAsyncLink(producerCtx))
	if err != nil {
		t.Fatal(err)
	}
	_, consumer, err := StartAgentConsumer(WithThread(t.Context(), "conversation-durable"), "agent.conversation.run", "run-durable", 2, raw, time.Now().Add(-250*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	Finish(consumer, "completed", "", nil)
	producer.End()

	var observed sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		if span.Name() == "agent.conversation.run" {
			observed = span
			break
		}
	}
	if observed == nil || observed.SpanKind() != trace.SpanKindConsumer || observed.Parent().SpanID() != producer.SpanContext().SpanID() || observed.Parent().TraceID() != producer.SpanContext().TraceID() {
		t.Fatalf("consumer=%v producer=%v", observed, producer.SpanContext())
	}
	attributes := spanAttributes(observed.Attributes())
	wait, ok := attributes["domainry.queue.wait_ms"].(float64)
	if !ok || wait < 0 || wait > 5_000 || attributes["domainry.attempt"] != int64(2) || attributes["domainry.execution_id"] != "run-durable" || attributes["domainry.operation.kind"] != "execute" {
		t.Fatalf("attributes=%v", attributes)
	}
}

func TestAgentConsumerRejectsCorruptDurableTraceContext(t *testing.T) {
	_, span, err := StartAgentConsumer(t.Context(), "agent.conversation.run", "run-corrupt", 1, json.RawMessage(`{"trace":`), time.Time{})
	if err == nil || span != nil || !strings.Contains(err.Error(), "decode durable Agent trace context") {
		t.Fatalf("corrupt durable trace context span=%v err=%v", span, err)
	}
}

func TestAgentModelTracePublishesSafeOperationalFacts(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(t.Context())
		otel.SetTracerProvider(previous)
	})

	ctx, root := StartAgent(WithThread(t.Context(), "conversation-secret"), "agent.conversation.run", "run-1", 2)
	modelCtx, model := StartModel(ctx, "agent.conversation.model", "run-1", ContentReference("model", "run-1", 0, 3), "openai", "gpt-domainry", 0, 3)
	RecordFirstToken(modelCtx)
	model.Finish(ModelResult{
		ResponseModel: "gpt-domainry-2026",
		FinishReason:  "tool_calls",
		Usage: map[string]any{
			"prompt_tokens":     41,
			"completion_tokens": 7,
			"cost_micros":       250,
			"prompt":            "must never be exported",
			"payload":           map[string]any{"secret": true},
		},
	}, nil)
	Finish(root, "completed", "", nil)

	spans := recorder.Ended()
	if len(spans) != 3 {
		t.Fatalf("ended spans=%d", len(spans))
	}
	modelSpan := spans[0]
	stepSpan, rootSpan := spans[1], spans[2]
	if modelSpan.Name() != "agent.conversation.model" || stepSpan.Name() != "agent.conversation.model.step" ||
		modelSpan.Parent().SpanID() != stepSpan.SpanContext().SpanID() || stepSpan.Parent().SpanID() != rootSpan.SpanContext().SpanID() ||
		modelSpan.SpanContext().TraceID() != rootSpan.SpanContext().TraceID() {
		t.Fatalf("Run/Step/Attempt hierarchy is invalid")
	}
	attributes := spanAttributes(modelSpan.Attributes())
	for key, expected := range map[string]any{
		"domainry.owner":             "agent",
		"domainry.module":            "agent",
		"domainry.span.kind":         "model",
		"domainry.execution_id":      "run-1",
		"domainry.thread_id":         "agentthread_7a7035344a3139c332d480c50e2467b5b3bc990e4cd46cdcab7dc1ab9572ff14",
		"domainry.content.reference": ContentReference("model", "run-1", 0, 3),
		"domainry.step":              int64(0),
		"domainry.attempt":           int64(3),
		"domainry.finish_reason":     "tool_calls",
		"gen_ai.system":              "openai",
		"gen_ai.request.model":       "gpt-domainry",
		"gen_ai.response.model":      "gpt-domainry-2026",
		"gen_ai.usage.input_tokens":  int64(41),
		"gen_ai.usage.output_tokens": int64(7),
		"gen_ai.usage.total_tokens":  int64(48),
		"gen_ai.usage.cost_usd":      0.00025,
	} {
		if attributes[key] != expected {
			t.Fatalf("attribute %s=%#v, want %#v", key, attributes[key], expected)
		}
	}
	if _, known := attributes["domainry.gen_ai.first_token_ms"]; !known {
		t.Fatal("first-token latency is missing")
	}
	for _, forbidden := range []string{"prompt", "payload", "arguments", "response", "credential"} {
		if _, found := attributes[forbidden]; found {
			t.Fatalf("unsafe attribute %q was exported", forbidden)
		}
	}
	if strings.Contains(attributes["domainry.thread_id"].(string), "conversation-secret") {
		t.Fatal("raw conversation identity leaked into telemetry")
	}
}

func TestUnknownModelFactsStayUnknown(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(t.Context())
		otel.SetTracerProvider(previous)
	})

	_, model := StartModel(t.Context(), "agent.task.model", "run-1", ContentReference("model", "run-1", 0, 1), "", "", 0, 1)
	model.Finish(ModelResult{Usage: map[string]any{"input_tokens": -1, "output_tokens": 1.5, "cost_micros": "unknown"}, ErrorCode: "provider_busy"}, errors.New("provider failed"))

	attributes := spanAttributes(recorder.Ended()[0].Attributes())
	for _, unknown := range []string{"gen_ai.system", "gen_ai.request.model", "gen_ai.response.model", "domainry.finish_reason", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.total_tokens", "gen_ai.usage.cost_usd", "domainry.gen_ai.first_token_ms"} {
		if _, found := attributes[unknown]; found {
			t.Fatalf("unknown fact %q was fabricated as %#v", unknown, attributes[unknown])
		}
	}
	if attributes["domainry.error.code"] != "provider_busy" || attributes["domainry.outcome"] != "failed" {
		t.Fatalf("failure attributes=%#v", attributes)
	}
}

func TestEffectTraceUsesRunStepEffectHierarchyAndSafeEvidence(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(t.Context())
		otel.SetTracerProvider(previous)
	})

	digest := strings.Repeat("a", 64)
	ctx, err := WithEffectBoundary(t.Context(), "write_tool", "business.workflow.start", digest)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NewTraceEvidence(TraceEvidenceSpec{
		SpecDigest: digest, ToolDigest: strings.Repeat("b", 64), PolicyDigest: strings.Repeat("c", 64),
		SourceLineageDigest: strings.Repeat("d", 64), AuthorizationDecisionID: "authorization_123", Fence: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithTraceEvidence(ctx, evidence)
	ctx, err = WithContextCompaction(ctx, 4096, 1024)
	if err != nil {
		t.Fatal(err)
	}
	_, span := StartTool(ctx, "agent.conversation.tool", "run-1", ContentReference("tool", "run-1", 1), "workflow_start", 1, 1)
	Finish(span, "completed", "", nil)

	spans := recorder.Ended()
	if len(spans) != 2 || spans[0].Name() != "agent.conversation.tool" || spans[1].Name() != "agent.conversation.tool.step" || spans[0].Parent().SpanID() != spans[1].SpanContext().SpanID() {
		t.Fatalf("Step/Effect hierarchy=%v", spans)
	}
	attributes := spanAttributes(spans[0].Attributes())
	if attributes["domainry.effect.resource_pool"] != "write_tool" || attributes["domainry.effect.resource_class"] != "business.workflow.start" || attributes["domainry.effect.authorization_digest"] != digest {
		t.Fatalf("Effect trace attributes=%v", attributes)
	}
	for key, expected := range map[string]any{
		"domainry.spec.digest":                     digest,
		"domainry.tool.digest":                     strings.Repeat("b", 64),
		"domainry.policy.digest":                   strings.Repeat("c", 64),
		"domainry.source.lineage_digest":           strings.Repeat("d", 64),
		"domainry.authorization.decision_id":       "authorization_123",
		"domainry.fence":                           int64(7),
		"domainry.context.compaction.before_bytes": int64(4096),
		"domainry.context.compaction.after_bytes":  int64(1024),
		"domainry.context.compaction.saved_bytes":  int64(3072),
	} {
		if attributes[key] != expected {
			t.Fatalf("safe evidence %s=%v want=%v", key, attributes[key], expected)
		}
	}
	for key, value := range attributes {
		if strings.Contains(strings.ToLower(key), "credential") || strings.Contains(fmt.Sprint(value), "private-credential") {
			t.Fatalf("Effect trace leaked credential material: %s=%v", key, value)
		}
	}
}

func TestTraceEvidenceRejectsPayloadShapedValuesAndRecordsCancellationCode(t *testing.T) {
	if _, err := NewTraceEvidence(TraceEvidenceSpec{AuthorizationDecisionID: "secret value with spaces"}); err == nil {
		t.Fatal("payload-shaped authorization value entered telemetry")
	}
	if _, err := WithEffectBoundary(t.Context(), "write_tool", "business workflow with spaces", "private authorization body"); err == nil {
		t.Fatal("payload-shaped Effect boundary entered telemetry")
	}
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(t.Context())
		otel.SetTracerProvider(previous)
	})
	_, span := StartTool(t.Context(), "agent.task.tool", "run-1", ContentReference("tool", "run-1", 1), "safe_tool", 1, 1)
	Finish(span, "cancelled", "tool_cancelled", context.Canceled)
	attributes := spanAttributes(recorder.Ended()[0].Attributes())
	if attributes["domainry.cancellation.cause"] != "cancelled" {
		t.Fatalf("cancellation attributes=%v", attributes)
	}
}

func spanAttributes(values []attribute.KeyValue) map[string]any {
	result := make(map[string]any, len(values))
	for _, value := range values {
		result[string(value.Key)] = value.Value.AsInterface()
	}
	return result
}
