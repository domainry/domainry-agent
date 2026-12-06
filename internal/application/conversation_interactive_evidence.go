package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
)

func (s *conversationExecutionUseCases) deriveInteractiveAnswerEvidence(ctx context.Context, claim persistence.ConversationClaim, terminalStep int, run agentsdk.ConversationRun, content string) (string, error) {
	if run.Agent == nil {
		return "", errors.New("interactive evidence Agent snapshot is missing")
	}
	bindings, err := execution.InteractiveEvidenceBindings(run.Agent.Profile.Config)
	if err != nil {
		return "", err
	}
	if len(bindings) == 0 {
		return content, nil
	}
	envelope, ok := decodeInteractiveConversationEnvelope(content)
	if !ok || envelope.Route != nil || envelope.Structured == nil {
		return "", errors.New("interactive evidence output is invalid")
	}
	targets := map[string][]execution.InteractiveEvidenceBinding{}
	for _, binding := range bindings {
		if _, present := envelope.Structured[binding.TargetField]; present {
			targets[binding.TargetField] = append(targets[binding.TargetField], binding)
		}
	}
	if len(targets) == 0 {
		return content, nil
	}
	_, historyTools, _, err := s.executionHistory(ctx, claim, terminalStep)
	if err != nil {
		return "", fmt.Errorf("read interactive evidence execution history: %w", err)
	}
	executionCount := 0
	for _, items := range historyTools {
		executionCount += len(items)
	}
	executions := make([]persistence.ConversationToolExecution, 0, executionCount)
	for step := 0; step < terminalStep; step++ {
		executions = append(executions, historyTools[step]...)
	}
	citations := conversationCitations(run, envelope.Message)
	structured := cloneTaskMap(envelope.Structured)
	for target, candidates := range targets {
		values := map[string]bool{}
		for _, binding := range candidates {
			for _, citation := range citations {
				if citation.ObjectKey != binding.ObjectKey {
					continue
				}
				value, found, deriveErr := interactiveEvidenceBindingValue(binding, citation, executions)
				if deriveErr != nil {
					return "", deriveErr
				}
				if found {
					values[value] = true
				}
			}
		}
		if len(values) != 1 {
			return "", fmt.Errorf("interactive evidence field %q requires one cited business record", target)
		}
		for value := range values {
			structured[target] = value
		}
	}
	envelope.Structured = structured
	resolved, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	compiled, _, err := compileInteractiveConversationOutputSchema(run.Agent.Profile.InteractiveOutputSchema)
	if err != nil || validateInteractiveConversationOutput(string(resolved), compiled) != nil {
		return "", errors.New("derived interactive evidence does not match the output contract")
	}
	return string(resolved), nil
}

func interactiveEvidenceBindingValue(binding execution.InteractiveEvidenceBinding, citation agentsdk.ConversationCitation, executions []persistence.ConversationToolExecution) (string, bool, error) {
	for _, record := range executions {
		if record.State != "completed" || record.Result == nil || record.Result.Status != "completed" {
			continue
		}
		matched := false
		for _, source := range record.Result.Citations {
			if source.ID == citation.ID && source.Operation == citation.Operation && source.ObjectKey == citation.ObjectKey && source.RecordID == citation.RecordID {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		data, found, err := interactiveBusinessRecordData(record.Result.Content, citation)
		if err != nil || !found {
			return "", found, err
		}
		parts := make([]string, 0, len(binding.Parts)+1)
		parts = append(parts, binding.ObjectKey)
		for _, part := range binding.Parts {
			if part.Literal != "" {
				parts = append(parts, part.Literal)
				continue
			}
			raw, exists := data[part.Field]
			var value string
			if !exists || json.Unmarshal(raw, &value) != nil || value == "" || strings.TrimSpace(value) != value || strings.ContainsRune(value, 0) || !utf8.ValidString(value) {
				return "", false, fmt.Errorf("interactive evidence source field %q is invalid", part.Field)
			}
			parts = append(parts, value)
		}
		value := strings.Join(parts, ":")
		if len(value) > 4096 {
			return "", false, errors.New("interactive evidence reference exceeds 4096 bytes")
		}
		return value, true, nil
	}
	return "", false, nil
}

func interactiveBusinessRecordData(raw json.RawMessage, citation agentsdk.ConversationCitation) (map[string]json.RawMessage, bool, error) {
	var evidence agentsdk.ConversationBusinessEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence.Operation != citation.Operation {
		return nil, false, nil
	}
	var input struct {
		ObjectKey string `json:"object_key"`
	}
	if err := json.Unmarshal(evidence.Input, &input); err != nil {
		return nil, false, fmt.Errorf("decode interactive business evidence input: %w", err)
	}
	var page agentsdk.ConversationBusinessRecordPage
	pageErr := json.Unmarshal(evidence.Data, &page)
	if pageErr == nil && page.ObjectKey == citation.ObjectKey {
		for _, record := range page.Items {
			if record.ID == citation.RecordID {
				return record.Data, true, nil
			}
		}
	}
	var record agentsdk.ConversationBusinessRecord
	recordErr := json.Unmarshal(evidence.Data, &record)
	if recordErr == nil && input.ObjectKey == citation.ObjectKey && record.ID == citation.RecordID {
		return record.Data, true, nil
	}
	if pageErr != nil && recordErr != nil {
		return nil, false, errors.Join(
			fmt.Errorf("decode interactive business record page: %w", pageErr),
			fmt.Errorf("decode interactive business record: %w", recordErr),
		)
	}
	return nil, false, nil
}
