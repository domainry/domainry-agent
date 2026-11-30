package integration_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	application "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	"github.com/domainry/domainry-foundation/telemetry"
	"go.opentelemetry.io/otel"
)

// TestMonitoringTraceAcceptance is an opt-in black-box acceptance for the
// Agent/model/tool trace contract. It uses the real durable conversation
// execution path and a source-owned ToolHost, but requires an explicit local
// OTLP target so ordinary tests never write to an external collector.
func TestMonitoringTraceAcceptance(t *testing.T) {
	if os.Getenv("AGENT_MONITORING_TRACE_ACCEPTANCE") != "1" {
		t.Skip("set AGENT_MONITORING_TRACE_ACCEPTANCE=1 to export the trace acceptance run")
	}
	endpoint := strings.TrimSpace(os.Getenv("AGENT_MONITORING_OTLP_ENDPOINT"))
	if endpoint == "" {
		t.Fatal("AGENT_MONITORING_OTLP_ENDPOINT is required")
	}

	previousProvider := otel.GetTracerProvider()
	shutdown, err := telemetry.Initialize(t.Context(), telemetry.Config{
		ServiceName:    "domainry-agent",
		ServiceVersion: "trace-acceptance",
		Exporter:       telemetry.ExporterOTLPHTTP,
		Endpoint:       endpoint,
		Insecure:       true,
		SampleRatio:    1,
		ExportTimeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := shutdown(context.Background()); err != nil {
			t.Error(err)
		}
		otel.SetTracerProvider(previousProvider)
	}()

	repository := conversationRepository(t)
	host := &executionHost{allowed: true}
	model := &executionModel{}
	model.step = func(number int, input agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			time.Sleep(20 * time.Millisecond)
			result := model.callResult(`{"title":"trace acceptance"}`)
			result.Usage = map[string]any{"input_tokens": 11, "output_tokens": 4, "total_tokens": 15, "cost_micros": 110}
			return result, nil
		}
		time.Sleep(40 * time.Millisecond)
		result := model.answerResult(input)
		result.Usage = map[string]any{"input_tokens": 18, "output_tokens": 6, "total_tokens": 24, "cost_micros": 180}
		return result, nil
	}
	service, err := conversationassembly.NewService(repository, model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	authority := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "monitoring-trace-acceptance"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "monitoring-trace-send", Message: "Create one acceptance item"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, conversation.ID, run.ID)
	if final.Status != "completed" || final.Attempt != 1 || len(final.Steps) != 2 || len(final.Steps[0].Calls) != 1 || final.Steps[0].Calls[0].Status != "completed" {
		t.Fatalf("trace acceptance run did not exercise the complete model/tool path: %+v", final)
	}
	host.mu.Lock()
	invocations := host.invokes
	host.mu.Unlock()
	if invocations != 1 {
		t.Fatalf("tool invocations=%d", invocations)
	}
	t.Logf("monitoring trace acceptance execution_id=%s model_calls=2 tool_calls=%d", final.ID, invocations)
}
