package observability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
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
type effectBoundaryTraceContextKey struct{}
type traceEvidenceContextKey struct{}
type contextCompactionTraceContextKey struct{}

type effectBoundaryTraceContext struct {
	resourcePool, resourceClass, authorizationDigest string
}

// TraceEvidenceSpec is the complete allowlist of durable control-plane facts
// that may enter Agent telemetry. Every digest is validated before it can be
// attached; there is intentionally no generic map/attribute escape hatch.
type TraceEvidenceSpec struct {
	SpecDigest, ModelDigest, ToolDigest, PolicyDigest, SourceLineageDigest string
	AuthorizationDecisionID, CancellationCause                             string
	Fence                                                                  int64
}

// TraceEvidence is an immutable, validated value object. It contains no
// prompt, business field, file name, Tool payload, credential or provider
// error text.
type TraceEvidence struct {
	specDigest, modelDigest, toolDigest, policyDigest, sourceLineageDigest string
	authorizationDecisionID, cancellationCause                             string
	fence                                                                  int64
}

func NewTraceEvidence(spec TraceEvidenceSpec) (TraceEvidence, error) {
	value := TraceEvidence{
		specDigest: spec.SpecDigest, modelDigest: spec.ModelDigest, toolDigest: spec.ToolDigest,
		policyDigest: spec.PolicyDigest, sourceLineageDigest: spec.SourceLineageDigest,
		authorizationDecisionID: strings.TrimSpace(spec.AuthorizationDecisionID),
		cancellationCause:       strings.TrimSpace(spec.CancellationCause), fence: spec.Fence,
	}
	for name, digest := range map[string]string{
		"spec": value.specDigest, "model": value.modelDigest, "tool": value.toolDigest,
		"policy": value.policyDigest, "source lineage": value.sourceLineageDigest,
	} {
		if digest != "" && !safeDigest(digest) {
			return TraceEvidence{}, fmt.Errorf("invalid %s digest", name)
		}
	}
	if value.fence < 0 || !safeControlToken(value.authorizationDecisionID, 128) || !safeControlToken(value.cancellationCause, 64) {
		return TraceEvidence{}, errors.New("invalid Agent trace evidence")
	}
	return value, nil
}

// WithTraceEvidence merges separately compiled Run and Effect evidence. Empty
// fields mean unknown and never erase a fact already established upstream.
func WithTraceEvidence(ctx context.Context, evidence TraceEvidence) context.Context {
	current, _ := ctx.Value(traceEvidenceContextKey{}).(TraceEvidence)
	if evidence.specDigest != "" {
		current.specDigest = evidence.specDigest
	}
	if evidence.modelDigest != "" {
		current.modelDigest = evidence.modelDigest
	}
	if evidence.toolDigest != "" {
		current.toolDigest = evidence.toolDigest
	}
	if evidence.policyDigest != "" {
		current.policyDigest = evidence.policyDigest
	}
	if evidence.sourceLineageDigest != "" {
		current.sourceLineageDigest = evidence.sourceLineageDigest
	}
	if evidence.authorizationDecisionID != "" {
		current.authorizationDecisionID = evidence.authorizationDecisionID
	}
	if evidence.cancellationCause != "" {
		current.cancellationCause = evidence.cancellationCause
	}
	if evidence.fence > 0 {
		current.fence = evidence.fence
	}
	trace.SpanFromContext(ctx).SetAttributes(traceEvidenceAttributes(current)...)
	return context.WithValue(ctx, traceEvidenceContextKey{}, current)
}

type contextCompactionTraceContext struct {
	beforeBytes, afterBytes int64
}

func WithContextCompaction(ctx context.Context, beforeBytes, afterBytes int) (context.Context, error) {
	if beforeBytes <= 0 || afterBytes < 0 || afterBytes >= beforeBytes {
		return nil, errors.New("invalid Agent context compaction telemetry")
	}
	return context.WithValue(ctx, contextCompactionTraceContextKey{}, contextCompactionTraceContext{beforeBytes: int64(beforeBytes), afterBytes: int64(afterBytes)}), nil
}

// WithEffectBoundary carries only bounded, non-secret control-plane evidence.
// Raw authorization snapshots and credentials are deliberately not accepted by
// this API, so nested Tool/Model spans cannot accidentally record them.
func WithEffectBoundary(ctx context.Context, resourcePool, resourceClass, authorizationDigest string) (context.Context, error) {
	value := effectBoundaryTraceContext{
		resourcePool: bounded(resourcePool, 32), resourceClass: bounded(resourceClass, 128), authorizationDigest: bounded(authorizationDigest, 64),
	}
	if !safeControlToken(value.resourcePool, 32) || value.resourcePool == "" || !safeControlToken(value.resourceClass, 128) || value.resourceClass == "" || value.authorizationDigest != "" && !safeDigest(value.authorizationDigest) {
		return nil, errors.New("invalid Agent Effect trace boundary")
	}
	attributes := []attribute.KeyValue{
		attribute.String("domainry.effect.resource_pool", value.resourcePool),
		attribute.String("domainry.effect.resource_class", value.resourceClass),
	}
	if value.authorizationDigest != "" {
		attributes = append(attributes, attribute.String("domainry.effect.authorization_digest", value.authorizationDigest))
	}
	trace.SpanFromContext(ctx).SetAttributes(attributes...)
	return context.WithValue(ctx, effectBoundaryTraceContextKey{}, value), nil
}

func appendEffectBoundaryAttributes(ctx context.Context, attributes []attribute.KeyValue) []attribute.KeyValue {
	value, _ := ctx.Value(effectBoundaryTraceContextKey{}).(effectBoundaryTraceContext)
	if value.resourcePool == "" || value.resourceClass == "" {
		return attributes
	}
	attributes = append(attributes,
		attribute.String("domainry.effect.resource_pool", value.resourcePool),
		attribute.String("domainry.effect.resource_class", value.resourceClass),
	)
	if value.authorizationDigest != "" {
		attributes = append(attributes, attribute.String("domainry.effect.authorization_digest", value.authorizationDigest))
	}
	return attributes
}

func appendTraceEvidenceAttributes(ctx context.Context, attributes []attribute.KeyValue) []attribute.KeyValue {
	value, _ := ctx.Value(traceEvidenceContextKey{}).(TraceEvidence)
	attributes = append(attributes, traceEvidenceAttributes(value)...)
	if compaction, ok := ctx.Value(contextCompactionTraceContextKey{}).(contextCompactionTraceContext); ok {
		attributes = append(attributes,
			attribute.Int64("domainry.context.compaction.before_bytes", compaction.beforeBytes),
			attribute.Int64("domainry.context.compaction.after_bytes", compaction.afterBytes),
			attribute.Int64("domainry.context.compaction.saved_bytes", compaction.beforeBytes-compaction.afterBytes),
		)
	}
	return attributes
}

func traceEvidenceAttributes(value TraceEvidence) []attribute.KeyValue {
	attributes := make([]attribute.KeyValue, 0, 8)
	for key, digest := range map[string]string{
		"domainry.spec.digest": value.specDigest, "domainry.model.digest": value.modelDigest,
		"domainry.tool.digest": value.toolDigest, "domainry.policy.digest": value.policyDigest,
		"domainry.source.lineage_digest": value.sourceLineageDigest,
	} {
		if digest != "" {
			attributes = append(attributes, attribute.String(key, digest))
		}
	}
	if value.authorizationDecisionID != "" {
		attributes = append(attributes, attribute.String("domainry.authorization.decision_id", value.authorizationDecisionID))
	}
	if value.fence > 0 {
		attributes = append(attributes, attribute.Int64("domainry.fence", value.fence))
	}
	if value.cancellationCause != "" {
		attributes = append(attributes, attribute.String("domainry.cancellation.cause", value.cancellationCause))
	}
	return attributes
}

// ModelTrace owns exactly one provider request. Each retry must start another
// ModelTrace so Grafana never presents several billed attempts as one span.
type ModelTrace struct {
	span       trace.Span
	stepSpan   trace.Span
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
func StartAgentConsumer(ctx context.Context, operation, executionID string, attempt int, raw json.RawMessage, eligibleAt time.Time) (context.Context, trace.Span, error) {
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
	attributes = appendEffectBoundaryAttributes(ctx, attributes)
	attributes = appendTraceEvidenceAttributes(ctx, attributes)
	var payload map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, nil, fmt.Errorf("decode durable Agent trace context: %w", err)
		}
	}
	link := telemetry.ParseAsyncLink(payload)
	if link.OwnerExecutionID == "" {
		link.OwnerExecutionID = executionID
	}
	ctx = requestcontext.WithOwnerExecutionID(ctx, executionID)
	spanCtx, span := telemetry.StartAsyncSpan(ctx, "github.com/domainry/domainry-agent/run", operation, link,
		trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(attributes...))
	return spanCtx, span, nil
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
	stepCtx, stepSpan := startStep(ctx, operation, executionID, step)
	toolCtx, toolSpan := start(stepCtx, operation, "execute", "effect", executionID, contentReference, tool, &step, attempt)
	return toolCtx, &childSpan{Span: toolSpan, step: stepSpan}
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
		attributes = append(attributes, attribute.Int("domainry.attempt", attempt), attribute.Bool("domainry.retry", attempt > 1))
	}
	if thread, _ := ctx.Value(threadTraceContextKey{}).(string); thread != "" {
		attributes = append(attributes, attribute.String("domainry.thread_id", thread))
	}
	attributes = appendEffectBoundaryAttributes(ctx, attributes)
	attributes = appendTraceEvidenceAttributes(ctx, attributes)
	return telemetry.StartUseCase(ctx, operation, attributes...)
}

func startStep(ctx context.Context, operation, executionID string, step int) (context.Context, trace.Span) {
	attributes := []attribute.KeyValue{
		attribute.String("domainry.owner", ownerAgent), attribute.String("domainry.module", moduleAgent),
		attribute.String("domainry.operation.key", bounded(operation, 128)+".step"),
		attribute.String("domainry.operation.kind", "control"), attribute.String("domainry.span.kind", "step"),
		attribute.Int("domainry.step", step),
	}
	if executionID = bounded(executionID, 128); executionID != "" {
		attributes = append(attributes, attribute.String("domainry.execution_id", executionID))
	}
	if thread, _ := ctx.Value(threadTraceContextKey{}).(string); thread != "" {
		attributes = append(attributes, attribute.String("domainry.thread_id", thread))
	}
	attributes = appendTraceEvidenceAttributes(ctx, attributes)
	return telemetry.StartUseCase(ctx, bounded(operation, 128)+".step", attributes...)
}

type childSpan struct {
	trace.Span
	step trace.Span
	once sync.Once
}

func (span *childSpan) End(options ...trace.SpanEndOption) {
	if span == nil {
		return
	}
	span.once.Do(func() {
		span.Span.End(options...)
		span.step.End(options...)
	})
}

func (span *childSpan) SetStatus(code codes.Code, description string) {
	if span == nil {
		return
	}
	span.Span.SetStatus(code, description)
	span.step.SetStatus(code, description)
}

func StartModel(ctx context.Context, operation, executionID, contentReference, provider, requestModel string, step, attempt int) (context.Context, *ModelTrace) {
	stepCtx, stepSpan := startStep(ctx, operation, executionID, step)
	ctx = stepCtx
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
		attributes = append(attributes, attribute.Int("domainry.attempt", attempt), attribute.Bool("domainry.retry", attempt > 1))
	}
	if thread, _ := ctx.Value(threadTraceContextKey{}).(string); thread != "" {
		attributes = append(attributes, attribute.String("domainry.thread_id", thread))
	}
	attributes = appendEffectBoundaryAttributes(ctx, attributes)
	attributes = appendTraceEvidenceAttributes(ctx, attributes)
	modelCtx, span := telemetry.StartUseCase(ctx, operation, attributes...)
	modelTrace := &ModelTrace{span: span, stepSpan: stepSpan, startedAt: time.Now()}
	return context.WithValue(modelCtx, modelTraceContextKey{}, modelTrace), modelTrace
}

// ContentReference is an opaque, non-reversible selector. Tempo may retain it
// because it discloses no prompt, tool argument, record key, or provider
// credential; the Agent Owner resolves it against tenant-scoped state.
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
			modelTrace.stepSpan.SetStatus(codes.Error, outcome)
		}
		if cause := cancellationCause(err); cause != "" {
			modelTrace.span.SetAttributes(attribute.String("domainry.cancellation.cause", cause))
		}
		telemetry.EndUseCase(modelTrace.span, err, outcome)
		telemetry.EndUseCase(modelTrace.stepSpan, err, outcome)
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
	if cause := cancellationCause(err); cause != "" {
		attributes = append(attributes, attribute.String("domainry.cancellation.cause", cause))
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
		number, ok := numericValue(value)
		if !ok || number < 0 || math.IsNaN(number) || math.IsInf(number, 0) {
			continue
		}
		return number, true
	}
	return 0, false
}

func numericValue(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int8:
		return float64(typed), true
	case int16:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint:
		return float64(typed), true
	case uint8:
		return float64(typed), true
	case uint16:
		return float64(typed), true
	case uint32:
		return float64(typed), true
	case uint64:
		if typed > 1<<53 {
			return 0, false
		}
		return float64(typed), true
	case float32:
		return float64(typed), true
	case float64:
		return typed, true
	case json.Number:
		number, err := strconv.ParseFloat(string(typed), 64)
		return number, err == nil
	default:
		return 0, false
	}
}

func cancellationCause(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return ""
	}
}

func safeDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func safeControlToken(value string, maximum int) bool {
	if value == "" {
		return true
	}
	if len(value) > maximum {
		return false
	}
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune("._:-", char) {
			continue
		}
		return false
	}
	return true
}

func bounded(value string, maximum int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maximum {
		value = string(runes[:maximum])
	}
	return value
}
