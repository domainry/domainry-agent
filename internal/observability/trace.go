package observability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-foundation/requestcontext"
	"github.com/domainry/domainry-foundation/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	ownerAgent  = "agent"
	moduleAgent = "agent"
)

// ModelResult contains only bounded, non-content facts about one model call.
// Prompts, responses, tool arguments and provider error text never cross this
// boundary.
type ModelResult struct {
	ResponseModel string
	FinishReason  string
	Outcome       string
	ErrorCode     string
	Usage         map[string]any
}

type modelTraceContextKey struct{}
type threadTraceContextKey struct{}

// ModelTrace owns exactly one provider request. Each retry must start another
// ModelTrace so Grafana never presents several billed attempts as one span.
type ModelTrace struct {
	span       trace.Span
	startedAt  time.Time
	firstToken sync.Once
	finished   sync.Once
}

func StartAgent(ctx context.Context, operation, executionID string, attempt int) (context.Context, trace.Span) {
	return start(ctx, operation, "control", "agent", executionID, ContentReference("run", executionID), "", nil, attempt)
}

// StartAgentConsumer continues the HTTP/producer trace captured beside one
// durable Agent run. Every lease attempt gets a distinct CONSUMER span while
// executionID remains stable across recovery.
func StartAgentConsumer(ctx context.Context, operation, executionID string, attempt int, raw json.RawMessage, eligibleAt time.Time) (context.Context, trace.Span) {
	operation = bounded(operation, 128)
	executionID = bounded(executionID, 128)
	attributes := []attribute.KeyValue{
		attribute.String("domainry.owner", ownerAgent),
		attribute.String("domainry.module", moduleAgent),
		attribute.String("domainry.operation.key", operation),
		attribute.String("domainry.operation.kind", "execute"),
		attribute.String("domainry.span.kind", "agent"),
		attribute.String("domainry.execution_id", executionID),
		attribute.String("domainry.content.reference", ContentReference("run", executionID)),
	}
	if attempt > 0 {
		attributes = append(attributes, attribute.Int("domainry.attempt", attempt))
	}
	if !eligibleAt.IsZero() {
		wait := time.Since(eligibleAt)
		if wait < 0 {
			wait = 0
		}
		attributes = append(attributes, attribute.Float64("domainry.queue.wait_ms", float64(wait)/float64(time.Millisecond)))
	}
	if thread, _ := ctx.Value(threadTraceContextKey{}).(string); thread != "" {
		attributes = append(attributes, attribute.String("domainry.thread_id", thread))
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	link := telemetry.ParseAsyncLink(payload)
	if link.OwnerExecutionID == "" {
		link.OwnerExecutionID = executionID
	}
	ctx = requestcontext.WithOwnerExecutionID(ctx, executionID)
	return telemetry.StartAsyncSpan(ctx, "github.com/domainry/domainry-agent/run", operation, link,
		trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(attributes...))
}

// WithThread binds an opaque, stable conversation grouping reference to the
// trace context. The raw conversation identity never crosses into telemetry.
func WithThread(ctx context.Context, conversationID string) context.Context {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return ctx
	}
	digest := sha256.Sum256([]byte("domainry-agent-thread-v1\x00" + conversationID))
	reference := "agentthread_" + hex.EncodeToString(digest[:])
	return context.WithValue(ctx, threadTraceContextKey{}, reference)
}

func StartRetrieval(ctx context.Context, operation, executionID string, attempt int) (context.Context, trace.Span) {
	return start(ctx, operation, "read", "retrieval", executionID, ContentReference("retrieval", executionID), "", nil, attempt)
}

func StartTool(ctx context.Context, operation, executionID, contentReference, tool string, step, attempt int) (context.Context, trace.Span) {
	return start(ctx, operation, "execute", "tool", executionID, contentReference, tool, &step, attempt)
}

func start(ctx context.Context, operation, operationKind, spanKind, executionID, contentReference, tool string, step *int, attempt int) (context.Context, trace.Span) {
	operation = bounded(operation, 128)
	attributes := []attribute.KeyValue{
		attribute.String("domainry.owner", ownerAgent),
		attribute.String("domainry.module", moduleAgent),
		attribute.String("domainry.operation.key", operation),
		attribute.String("domainry.operation.kind", operationKind),
		attribute.String("domainry.span.kind", spanKind),
	}
	if executionID = bounded(executionID, 128); executionID != "" {
		attributes = append(attributes, attribute.String("domainry.execution_id", executionID))
	}
	if contentReference = bounded(contentReference, 128); contentReference != "" {
		attributes = append(attributes, attribute.String("domainry.content.reference", contentReference))
	}
	if tool = bounded(tool, 128); tool != "" {
		attributes = append(attributes, attribute.String("domainry.tool.name", tool))
	}
	if step != nil {
		attributes = append(attributes, attribute.Int("domainry.step", *step))
	}
	if attempt > 0 {
		attributes = append(attributes, attribute.Int("domainry.attempt", attempt))
	}
	if thread, _ := ctx.Value(threadTraceContextKey{}).(string); thread != "" {
		attributes = append(attributes, attribute.String("domainry.thread_id", thread))
	}
	return telemetry.StartUseCase(ctx, operation, attributes...)
}

func StartModel(ctx context.Context, operation, executionID, contentReference, provider, requestModel string, step, attempt int) (context.Context, *ModelTrace) {
	operation = bounded(operation, 128)
	attributes := []attribute.KeyValue{
		attribute.String("domainry.owner", ownerAgent),
		attribute.String("domainry.module", moduleAgent),
		attribute.String("domainry.operation.key", operation),
		attribute.String("domainry.operation.kind", "invoke"),
		attribute.String("domainry.span.kind", "model"),
		attribute.String("gen_ai.operation.name", "generate"),
	}
	if executionID = bounded(executionID, 128); executionID != "" {
		attributes = append(attributes, attribute.String("domainry.execution_id", executionID))
	}
	if contentReference = bounded(contentReference, 128); contentReference != "" {
		attributes = append(attributes, attribute.String("domainry.content.reference", contentReference))
	}
	attributes = append(attributes, attribute.Int("domainry.step", step))
	if provider = bounded(provider, 128); provider != "" {
		attributes = append(attributes, attribute.String("gen_ai.system", provider))
	}
	if requestModel = bounded(requestModel, 128); requestModel != "" {
		attributes = append(attributes, attribute.String("gen_ai.request.model", requestModel))
	}
	if attempt > 0 {
		attributes = append(attributes, attribute.Int("domainry.attempt", attempt))
	}
	if thread, _ := ctx.Value(threadTraceContextKey{}).(string); thread != "" {
		attributes = append(attributes, attribute.String("domainry.thread_id", thread))
	}
	modelCtx, span := telemetry.StartUseCase(ctx, operation, attributes...)
	modelTrace := &ModelTrace{span: span, startedAt: time.Now()}
	return context.WithValue(modelCtx, modelTraceContextKey{}, modelTrace), modelTrace
}

// ContentReference is an opaque, non-reversible selector. Tempo may retain it
// because it discloses no prompt, tool argument, record key, or provider
// credential; the Agent Owner resolves it against workspace-scoped state.
func ContentReference(kind string, parts ...any) string {
	return monitoringmodel.ContentReference(kind, parts...)
}

// RecordFirstToken records the first meaningful streamed model event. Unknown
// first-token latency is omitted rather than represented as zero.
func RecordFirstToken(ctx context.Context) {
	modelTrace, _ := ctx.Value(modelTraceContextKey{}).(*ModelTrace)
	if modelTrace == nil || modelTrace.span == nil {
		return
	}
	modelTrace.firstToken.Do(func() {
		elapsed := time.Since(modelTrace.startedAt)
		if elapsed < 0 {
			return
		}
		modelTrace.span.SetAttributes(attribute.Float64("domainry.gen_ai.first_token_ms", float64(elapsed)/float64(time.Millisecond)))
	})
}

func (modelTrace *ModelTrace) Finish(result ModelResult, err error) {
	if modelTrace == nil || modelTrace.span == nil {
		return
	}
	modelTrace.finished.Do(func() {
		attributes := modelAttributes(result)
		outcome := bounded(result.Outcome, 64)
		if outcome == "" {
			if err != nil {
				outcome = "failed"
			} else {
				outcome = "completed"
			}
		}
		attributes = append(attributes, attribute.String("domainry.outcome", outcome))
		modelTrace.span.SetAttributes(attributes...)
		if err != nil || outcome == "failed" || outcome == "uncertain" {
			modelTrace.span.SetStatus(codes.Error, outcome)
		}
		telemetry.EndUseCase(modelTrace.span, err, outcome)
	})
}

func Finish(span trace.Span, outcome, errorCode string, err error) {
	if span == nil {
		return
	}
	outcome = bounded(outcome, 64)
	if outcome == "" {
		if err != nil {
			outcome = "failed"
		} else {
			outcome = "completed"
		}
	}
	attributes := []attribute.KeyValue{attribute.String("domainry.outcome", outcome)}
	if errorCode = bounded(errorCode, 128); errorCode != "" {
		attributes = append(attributes, attribute.String("domainry.error.code", errorCode))
	}
	span.SetAttributes(attributes...)
	if err != nil || outcome == "failed" || outcome == "uncertain" {
		span.SetStatus(codes.Error, outcome)
	}
	telemetry.EndUseCase(span, err, outcome)
}

func modelAttributes(result ModelResult) []attribute.KeyValue {
	attributes := make([]attribute.KeyValue, 0, 8)
	if model := bounded(result.ResponseModel, 128); model != "" {
		attributes = append(attributes, attribute.String("gen_ai.response.model", model))
	}
	if reason := bounded(result.FinishReason, 64); reason != "" {
		attributes = append(attributes, attribute.String("domainry.finish_reason", reason))
	}
	if code := bounded(result.ErrorCode, 128); code != "" {
		attributes = append(attributes, attribute.String("domainry.error.code", code))
	}
	input, inputKnown := nonNegativeInteger(result.Usage, "input_tokens", "prompt_tokens")
	output, outputKnown := nonNegativeInteger(result.Usage, "output_tokens", "completion_tokens")
	if inputKnown {
		attributes = append(attributes, attribute.Int64("gen_ai.usage.input_tokens", input))
	}
	if outputKnown {
		attributes = append(attributes, attribute.Int64("gen_ai.usage.output_tokens", output))
	}
	if total, known := nonNegativeInteger(result.Usage, "total_tokens"); known {
		attributes = append(attributes, attribute.Int64("gen_ai.usage.total_tokens", total))
	} else if inputKnown && outputKnown && input <= math.MaxInt64-output {
		attributes = append(attributes, attribute.Int64("gen_ai.usage.total_tokens", input+output))
	}
	if cost, known := nonNegativeNumber(result.Usage, "cost_usd"); known {
		attributes = append(attributes, attribute.Float64("gen_ai.usage.cost_usd", cost))
	} else if micros, known := nonNegativeNumber(result.Usage, "cost_micros"); known {
		attributes = append(attributes, attribute.Float64("gen_ai.usage.cost_usd", micros/1_000_000))
	}
	return attributes
}

func nonNegativeInteger(values map[string]any, keys ...string) (int64, bool) {
	value, known := nonNegativeNumber(values, keys...)
	if !known || math.Trunc(value) != value || value > math.MaxInt64 {
		return 0, false
	}
	return int64(value), true
}

func nonNegativeNumber(values map[string]any, keys ...string) (float64, bool) {
	for _, key := range keys {
		value, exists := values[key]
		if !exists || value == nil {
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			continue
		}
		var number float64
		if json.Unmarshal(raw, &number) != nil || number < 0 || math.IsNaN(number) || math.IsInf(number, 0) {
			continue
		}
		return number, true
	}
	return 0, false
}

func bounded(value string, maximum int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maximum {
		value = string(runes[:maximum])
	}
	return value
}
