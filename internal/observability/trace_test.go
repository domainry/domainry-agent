package observability

import (
	"encoding/json"
	"errors"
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
	_, consumer := StartAgentConsumer(WithThread(t.Context(), "conversation-durable"), "agent.conversation.run", "run-durable", 2, raw, time.Now().Add(-250*time.Millisecond))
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
	if len(spans) != 2 {
		t.Fatalf("ended spans=%d", len(spans))
	}
	modelSpan := spans[0]
	if modelSpan.Name() != "agent.conversation.model" || modelSpan.Parent().SpanID() != spans[1].SpanContext().SpanID() || modelSpan.SpanContext().TraceID() != spans[1].SpanContext().TraceID() {
		t.Fatalf("model/root hierarchy is invalid")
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

func spanAttributes(values []attribute.KeyValue) map[string]any {
	result := make(map[string]any, len(values))
	for _, value := range values {
		result[string(value.Key)] = value.Value.AsInterface()
	}
	return result
}
