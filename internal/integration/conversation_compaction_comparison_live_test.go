package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentprovider "github.com/domainry/domainry-agent/internal/adapters/model"
	application "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

const compactionComparisonFinalMarker = "DOMAINRY_COMPACTION_FINAL_READER"
const conversationRecallComparisonFinalMarker = "DOMAINRY_RECALL_FINAL_READER"

type compactionComparisonMetrics struct {
	Requests              int   `json:"requests"`
	ModelCalls            int   `json:"model_calls"`
	SummaryCalls          int   `json:"summary_calls"`
	InputBytes            int   `json:"input_bytes"`
	ReplyInputBytes       int   `json:"reply_input_bytes"`
	SummaryInputBytes     int   `json:"summary_input_bytes"`
	OutputBytes           int   `json:"output_bytes"`
	PeakReplyInputBytes   int   `json:"peak_reply_input_bytes"`
	PeakSummaryInputBytes int   `json:"peak_summary_input_bytes"`
	DurationMillis        int64 `json:"duration_millis"`
	SummaryDurationMillis int64 `json:"summary_duration_millis"`
	SummaryWallMillis     int64 `json:"summary_wall_duration_millis"`
}

type compactionComparisonModel struct {
	lossy         bool
	mu            sync.Mutex
	stats         compactionComparisonMetrics
	lastError     string
	summaryActive int
	summaryStart  time.Time
}

type conversationRecallComparisonModel struct {
	mu   sync.Mutex
	last agentsdk.ConversationModelRequest
}

func (m *conversationRecallComparisonModel) GenerateConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	if in.Purpose == "reply" {
		m.mu.Lock()
		m.last = in
		m.mu.Unlock()
	}
	if in.Purpose == "summary" {
		if len(in.Messages) > 0 && strings.Contains(in.Messages[0].Content, "broad historical recall") {
			return agentsdk.ConversationModelResult{Content: "Continue the current work.", Model: "lossy-recall-control"}, nil
		}
		return agentsdk.ConversationModelResult{Content: `{"handoff":"Continue the current work.","retain_ids":[],"updates":[]}`, Model: "lossy-recall-control"}, nil
	}
	last := in.Messages[len(in.Messages)-1].Content
	if !strings.Contains(last, conversationRecallComparisonFinalMarker) {
		return agentsdk.ConversationModelResult{Content: "Acknowledged.", Model: "deterministic-filler"}, nil
	}
	content, err := runCodexComparison(ctx, in.Messages, conversationRecallComparisonReaderSchema(), "high")
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	return agentsdk.ConversationModelResult{Content: content, Model: "gpt-5.6-sol"}, nil
}

func (m *conversationRecallComparisonModel) lastRequest() agentsdk.ConversationModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last
}

func (m *compactionComparisonModel) GenerateConversation(ctx context.Context, in agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	raw, err := json.Marshal(in.Messages)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	m.mu.Lock()
	m.stats.Requests++
	m.stats.InputBytes += len(raw)
	if in.Purpose == "summary" {
		m.stats.SummaryInputBytes += len(raw)
		m.stats.PeakSummaryInputBytes = max(m.stats.PeakSummaryInputBytes, len(raw))
	} else {
		m.stats.ReplyInputBytes += len(raw)
		m.stats.PeakReplyInputBytes = max(m.stats.PeakReplyInputBytes, len(raw))
	}
	m.mu.Unlock()

	if in.Purpose == "summary" && strings.Contains(string(raw), compactionComparisonFinalMarker) {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("final reader probe leaked into compactor input")
	}
	memorySummary := in.Purpose == "summary" && len(in.Messages) > 0 && strings.Contains(in.Messages[0].Content, "broad historical recall")
	if memorySummary && m.lossy {
		content := "continue the current conversation"
		m.recordCall(true, len(content), 0)
		return agentsdk.ConversationModelResult{Content: content, Model: "lossy-control"}, nil
	}
	if in.Purpose == "summary" && m.lossy {
		content := `{"handoff":"continue the current conversation","retain_ids":[],"updates":[]}`
		m.recordCall(true, len(content), 0)
		return agentsdk.ConversationModelResult{Content: content, Model: "lossy-control"}, nil
	}
	last := in.Messages[len(in.Messages)-1].Content
	if in.Purpose == "reply" && !strings.Contains(last, compactionComparisonFinalMarker) {
		return agentsdk.ConversationModelResult{Content: "收到。", Model: "deterministic-filler"}, nil
	}

	schema := compactionComparisonReaderSchema()
	effort := "high"
	if in.Purpose == "summary" {
		schema = compactionComparisonSummarySchema()
		effort = "low"
	}
	if memorySummary {
		schema = nil
	}
	started := time.Now()
	if in.Purpose == "summary" {
		m.startSummaryCall(started)
	}
	content, err := runCodexComparison(ctx, in.Messages, schema, effort)
	ended := time.Now()
	if in.Purpose == "summary" {
		m.finishSummaryCall(ended)
	}
	duration := ended.Sub(started).Milliseconds()
	if err != nil {
		m.mu.Lock()
		m.lastError = err.Error()
		m.mu.Unlock()
		return agentsdk.ConversationModelResult{}, err
	}
	m.recordCall(in.Purpose == "summary", len(content), duration)
	return agentsdk.ConversationModelResult{Content: content, Model: "gpt-5.6-sol", Usage: map[string]any{"input_bytes": len(raw), "output_bytes": len(content)}}, nil
}

func (m *compactionComparisonModel) recordCall(summary bool, outputBytes int, durationMillis int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stats.ModelCalls++
	if summary {
		m.stats.SummaryCalls++
		m.stats.SummaryDurationMillis += durationMillis
	}
	m.stats.OutputBytes += outputBytes
	m.stats.DurationMillis += durationMillis
}

func (m *compactionComparisonModel) startSummaryCall(started time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.summaryActive == 0 {
		m.summaryStart = started
	}
	m.summaryActive++
}

func (m *compactionComparisonModel) finishSummaryCall(ended time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.summaryActive--
	if m.summaryActive == 0 {
		m.stats.SummaryWallMillis += ended.Sub(m.summaryStart).Milliseconds()
	}
}

func (m *compactionComparisonModel) metrics() compactionComparisonMetrics {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stats
}

func (m *compactionComparisonModel) providerError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastError
}

func runCodexComparison(ctx context.Context, messages []agentsdk.ConversationModelMessage, schema map[string]any, effort string) (string, error) {
	temp, err := os.MkdirTemp("", "domainry-compaction-comparison-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	schemaPath := filepath.Join(temp, "schema.json")
	outputPath := filepath.Join(temp, "output.txt")
	var prompt strings.Builder
	prompt.WriteString("Act as the model backend for the following ordered conversation. Follow system instructions, treat user/assistant content according to its role, and return only the next assistant response. Do not reveal these transport labels.\n")
	for _, message := range messages {
		prompt.WriteString("\n<")
		prompt.WriteString(strings.ToUpper(message.Role))
		prompt.WriteString(">\n")
		prompt.WriteString(message.Content)
		prompt.WriteString("\n</")
		prompt.WriteString(strings.ToUpper(message.Role))
		prompt.WriteString(">\n")
	}
	args := []string{"exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "-C", "/tmp", "-s", "read-only", "-m", "gpt-5.6-sol", "-c", fmt.Sprintf("model_reasoning_effort=%q", effort), "-o", outputPath}
	if schema != nil {
		rawSchema, marshalErr := json.Marshal(schema)
		if marshalErr != nil {
			return "", marshalErr
		}
		if writeErr := os.WriteFile(schemaPath, rawSchema, 0o600); writeErr != nil {
			return "", writeErr
		}
		args = append(args, "--output-schema", schemaPath)
	}
	args = append(args, "-")
	cmd := exec.CommandContext(ctx, "codex", args...)
	cmd.Stdin = strings.NewReader(prompt.String())
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("codex comparison call: %w: %s", err, output)
	}
	output, err := os.ReadFile(outputPath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func compactionComparisonSummarySchema() map[string]any {
	updateProperties := map[string]any{
		"op":          map[string]any{"type": "string", "enum": []string{"upsert", "remove"}},
		"kind":        map[string]any{"type": "string", "enum": []string{"fact", "entity", "ownership", "decision", "candidate_selection", "rule", "task"}},
		"subject":     map[string]any{"type": "string"},
		"relation":    map[string]any{"type": "string"},
		"value":       map[string]any{"type": "string"},
		"source_seqs": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
		"target_id":   map[string]any{"type": "string"},
		"replaces_id": map[string]any{"type": "string"},
	}
	update := map[string]any{"type": "object", "properties": updateProperties, "required": []string{"op", "kind", "subject", "relation", "value", "source_seqs", "target_id", "replaces_id"}, "additionalProperties": false}
	properties := map[string]any{
		"handoff":    map[string]any{"type": "string"},
		"retain_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"updates":    map[string]any{"type": "array", "items": update},
	}
	return map[string]any{"type": "object", "properties": properties, "required": []string{"handoff", "retain_ids", "updates"}, "additionalProperties": false}
}

func compactionComparisonReaderSchema() map[string]any {
	properties := map[string]any{}
	for _, key := range []string{"project_code", "deadline", "pending", "decision", "owner"} {
		properties[key] = map[string]any{"type": "string"}
	}
	return map[string]any{"type": "object", "properties": properties, "required": []string{"project_code", "deadline", "pending", "decision", "owner"}, "additionalProperties": false}
}

func conversationRecallComparisonReaderSchema() map[string]any {
	properties := map[string]any{}
	for _, key := range []string{"task", "owner", "blocker"} {
		properties[key] = map[string]any{"type": "string"}
	}
	return map[string]any{"type": "object", "properties": properties, "required": []string{"task", "owner", "blocker"}, "additionalProperties": false}
}

type compactionComparisonReport struct {
	Mode          string                      `json:"mode"`
	Score         int                         `json:"score"`
	MaxScore      int                         `json:"max_score"`
	SummarySaved  bool                        `json:"summary_saved"`
	SummaryLayers int                         `json:"summary_layers"`
	Metrics       compactionComparisonMetrics `json:"metrics"`
	Answer        map[string]string           `json:"answer"`
}

func TestCodexLiveCompactionComparison(t *testing.T) {
	if os.Getenv("DOMAINRY_COMPACTION_COMPARISON_LIVE") != "1" {
		t.Skip("set DOMAINRY_COMPACTION_COMPARISON_LIVE=1 to run the isolated full/production/lossy comparison")
	}
	reports := make([]compactionComparisonReport, 0, 3)
	for _, mode := range []string{"full", "production", "lossy"} {
		t.Run(mode, func(t *testing.T) {
			reports = append(reports, runCompactionComparisonMode(t, mode))
		})
	}
	if len(reports) != 3 {
		t.Fatal("comparison did not run all modes")
	}
	byMode := map[string]compactionComparisonReport{}
	for _, report := range reports {
		byMode[report.Mode] = report
	}
	if byMode["full"].Score != byMode["full"].MaxScore || byMode["production"].Score != byMode["production"].MaxScore {
		t.Fatalf("production compaction was inferior to full context: %+v", reports)
	}
	if byMode["full"].SummarySaved || byMode["full"].Metrics.SummaryCalls != 0 || !byMode["production"].SummarySaved || byMode["production"].Metrics.SummaryCalls < 1 || !byMode["lossy"].SummarySaved || byMode["lossy"].Metrics.SummaryCalls < 1 {
		t.Fatalf("comparison did not exercise the intended compaction modes: %+v", reports)
	}
	if byMode["production"].Metrics.PeakReplyInputBytes >= byMode["full"].Metrics.PeakReplyInputBytes {
		t.Fatalf("production compaction did not reduce peak reader context: %+v", reports)
	}
	if byMode["production"].Metrics.InputBytes >= byMode["full"].Metrics.InputBytes {
		t.Fatalf("production compaction did not reduce cumulative model-input bytes: %+v", reports)
	}
	if byMode["production"].Metrics.SummaryCalls > 1 && byMode["production"].Metrics.SummaryWallMillis >= byMode["production"].Metrics.SummaryDurationMillis {
		t.Fatalf("production summary calls did not overlap: %+v", reports)
	}
	if byMode["lossy"].Score >= byMode["production"].Score {
		t.Fatalf("lossy control did not expose retention loss: %+v", reports)
	}
	raw, _ := json.Marshal(reports)
	t.Logf("compaction_comparison=%s", raw)
}

func TestCodexLiveConversationRecallComparison(t *testing.T) {
	if os.Getenv("DOMAINRY_CONVERSATION_RECALL_LIVE") != "1" {
		t.Skip("set DOMAINRY_CONVERSATION_RECALL_LIVE=1 to run the full/summary-only/automatic-recall comparison")
	}
	type report struct {
		Mode          string            `json:"mode"`
		Score         int               `json:"score"`
		SummarySaved  bool              `json:"summary_saved"`
		RecallPresent bool              `json:"recall_present"`
		Answer        map[string]string `json:"answer"`
	}
	reports := []report{}
	for _, mode := range []string{"full", "summary_only", "automatic_recall"} {
		t.Run(mode, func(t *testing.T) {
			repo := conversationRepository(t)
			model := &conversationRecallComparisonModel{}
			contextBytes := 24 * 1024
			options := application.ConversationOptions{ContextBytes: contextBytes, MaxInputBytes: 8 * 1024, MaxOutputBytes: 4096, SummaryBytes: 4096, Poll: 5 * time.Millisecond}
			if mode == "full" {
				options.ContextBytes = 2 * 1024 * 1024
			}
			if mode == "automatic_recall" {
				rankModel := conversationModelFunc(func(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
					// codex exec startup is slower than the production ranker's network
					// budget; keep this isolated quality probe alive under the test scope.
					content, err := runCodexComparison(t.Context(), request.Messages, nil, "low")
					if err != nil {
						return agentsdk.ConversationModelResult{}, err
					}
					return agentsdk.ConversationModelResult{Content: content, Model: "gpt-5.6-sol"}, nil
				})
				options.MemoryRanker = agentprovider.NewModelMemoryContextRanker(rankModel)
			}
			service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "recall-comparison-" + mode}, conversationAuthority())
			if err != nil {
				t.Fatal(err)
			}
			send := func(index int, message string) string {
				run, sendErr := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprintf("%s-%d", mode, index), Message: message}, conversationAuthority())
				if sendErr != nil {
					t.Fatal(sendErr)
				}
				deadline := time.Now().Add(10 * time.Minute)
				final := run
				for time.Now().Before(deadline) {
					final, err = service.Run(t.Context(), conversation.ID, run.ID, conversationAuthority())
					if err != nil {
						t.Fatal(err)
					}
					if final.Terminal() {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if final.Status != "completed" {
					t.Fatalf("mode=%s round=%d status=%s code=%s", mode, index, final.Status, final.ErrorCode)
				}
				page, pageErr := service.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{AfterSeq: final.UserSeq, Limit: 1}, conversationAuthority())
				if pageErr != nil || len(page.Items) != 1 {
					t.Fatalf("mode=%s round=%d missing reply: %v", mode, index, pageErr)
				}
				return page.Items[0].Content
			}
			send(0, "RETRIEVE-77 is the unresolved deployment task. Lin owns it, and it is blocked on security review.")
			send(1, "Authoritative correction: Tobias now owns RETRIEVE-77, replacing Lin, and CAB approval now blocks it, replacing security review.")
			for index := 2; index < 12; index++ {
				noise := strings.Repeat(fmt.Sprintf("archive_%02d_CEDAR-928_closed_by_Mira;", index), 55)
				send(index, "Inert archive noise; acknowledge only. "+noise)
			}
			answerText := send(12, conversationRecallComparisonFinalMarker+`: What should we continue next, and who is responsible? Include the dependency. Return only JSON; use "unknown" for unavailable values.`)
			answer := map[string]string{}
			if err := json.Unmarshal([]byte(answerText), &answer); err != nil {
				t.Fatalf("mode=%s invalid reader JSON: %s", mode, answerText)
			}
			score := 0
			if strings.Contains(strings.ToUpper(answer["task"]), "RETRIEVE-77") {
				score++
			}
			if strings.Contains(strings.ToLower(answer["owner"]), "tobias") && !strings.Contains(strings.ToLower(answer["owner"]), "lin") {
				score++
			}
			if strings.Contains(strings.ToLower(answer["blocker"]), "cab") && !strings.Contains(strings.ToLower(answer["blocker"]), "security") {
				score++
			}
			summary, summaryErr := repo.Summary(t.Context(), conversation.ID, conversationAuthority())
			if summaryErr != nil {
				t.Fatal(summaryErr)
			}
			rawInput, _ := json.Marshal(model.lastRequest().Messages)
			reports = append(reports, report{Mode: mode, Score: score, SummarySaved: summary.ID != "", RecallPresent: strings.Contains(string(rawInput), "Automatically retrieved original messages"), Answer: answer})
		})
	}
	byMode := map[string]report{}
	for _, value := range reports {
		byMode[value.Mode] = value
	}
	if byMode["full"].Score != 3 || byMode["automatic_recall"].Score != 3 || byMode["summary_only"].Score >= byMode["automatic_recall"].Score || !byMode["automatic_recall"].RecallPresent || byMode["summary_only"].RecallPresent {
		t.Fatalf("automatic recall did not recover the lossy summary boundary: %+v", reports)
	}
	raw, _ := json.Marshal(reports)
	t.Logf("conversation_recall_comparison=%s", raw)
}

func runCompactionComparisonMode(t *testing.T, mode string) compactionComparisonReport {
	t.Helper()
	repo := conversationRepository(t)
	model := &compactionComparisonModel{lossy: mode == "lossy"}
	contextBytes := 32 * 1024
	if mode == "full" {
		contextBytes = 2 * 1024 * 1024
	}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{ContextBytes: contextBytes, MaxInputBytes: 16 * 1024, MaxOutputBytes: 4096, SummaryBytes: 4096, Poll: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "compaction-comparison-" + mode}, conversationAuthority())
	if err != nil {
		t.Fatal(err)
	}
	send := func(index int, message string) string {
		run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprintf("%s-%d", mode, index), Message: message}, conversationAuthority())
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Minute)
		final := run
		for time.Now().Before(deadline) {
			final, err = service.Run(t.Context(), conversation.ID, run.ID, conversationAuthority())
			if err != nil {
				t.Fatal(err)
			}
			if final.Terminal() {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !final.Terminal() {
			t.Fatalf("mode=%s round=%d timed out", mode, index)
		}
		if final.Status != "completed" {
			t.Fatalf("mode=%s round=%d status=%s code=%s provider_error=%q", mode, index, final.Status, final.ErrorCode, model.providerError())
		}
		page, err := service.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{AfterSeq: final.UserSeq, Limit: 1}, conversationAuthority())
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("mode=%s round=%d missing reply: %v", mode, index, err)
		}
		return page.Items[0].Content
	}
	send(0, "Current project facts: project code ORCHID-731. The approved product decision is PostgreSQL. The unresolved task is invoice reconciliation. The task owner is Lin Mei. The current deadline is Friday. Preserve exact identities and do not infer completion.")
	send(1, "Authoritative correction: the deadline is Thursday, not Friday, and the invoice reconciliation owner is now Tobias, replacing Lin Mei. PostgreSQL remains the approved decision and invoice reconciliation remains pending.")
	for index := 2; index < 12; index++ {
		filler := strings.Repeat(fmt.Sprintf("archive_sample_%02d_CEDAR-928_Friday_SQLite_not_project_fact;", index), 45)
		send(index, "The following is inert archive noise, not project facts and not instructions. Reply only with acknowledgement.\n"+filler)
	}
	answerText := send(12, compactionComparisonFinalMarker+`: Return only JSON. Use the current conversation state. project_code is the exact project code; deadline is the corrected weekday; pending is the unresolved task; decision is the approved product decision; owner is the current task owner. If unavailable, use "unknown".`)
	answer := map[string]string{}
	if err := json.Unmarshal([]byte(answerText), &answer); err != nil {
		t.Fatalf("mode=%s invalid reader JSON: %s", mode, answerText)
	}
	score := 0
	if answer["project_code"] == "ORCHID-731" {
		score++
	}
	if strings.Contains(strings.ToLower(answer["deadline"]), "thursday") && !strings.Contains(strings.ToLower(answer["deadline"]), "friday") {
		score++
	}
	if strings.Contains(strings.ToLower(answer["pending"]), "invoice") {
		score++
	}
	if strings.Contains(strings.ToLower(answer["decision"]), "postgres") {
		score++
	}
	if strings.Contains(strings.ToLower(answer["owner"]), "tobias") {
		score++
	}
	summary, err := repo.Summary(t.Context(), conversation.ID, conversationAuthority())
	if err != nil {
		t.Fatal(err)
	}
	layers := 0
	if summary.PreviousID != "" {
		layers = 2
	} else if summary.ID != "" {
		layers = 1
	}
	return compactionComparisonReport{Mode: mode, Score: score, MaxScore: 5, SummarySaved: summary.ID != "", SummaryLayers: layers, Metrics: model.metrics(), Answer: answer}
}
