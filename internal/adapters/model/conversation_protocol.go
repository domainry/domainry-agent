package model

import (
	"encoding/json"
	"fmt"
	agentsdk "github.com/domainry/domainry-agent-sdk"
	"strings"
)

// Refusals are displayable in a conversation but cannot supply application data.
// Preserve the protocol signal even when the text is empty or mixed with an answer.
type conversationReply struct {
	agentsdk.ConversationModelResult
	refused bool
}

type chatText struct {
	Role             string            `json:"role"`
	Content          string            `json:"content"`
	Refusal          string            `json:"refusal"`
	ReasoningContent string            `json:"reasoning_content"`
	Reasoning        string            `json:"reasoning"`
	ToolCalls        []json.RawMessage `json:"tool_calls"`
	FunctionCall     json.RawMessage   `json:"function_call"`
}

func (v chatText) text() (string, error) {
	if (v.Role != "" && v.Role != "assistant") || len(v.ToolCalls) > 0 || presentJSON(v.FunctionCall) {
		return "", fmt.Errorf("conversation requires an assistant text reply")
	}
	return v.Content + v.Refusal, nil
}

type chatEnvelope struct {
	Model   string          `json:"model"`
	Usage   map[string]any  `json:"usage"`
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Index        int      `json:"index"`
		FinishReason string   `json:"finish_reason"`
		Message      chatText `json:"message"`
		Delta        chatText `json:"delta"`
	} `json:"choices"`
}

func decodeChat(raw []byte) (conversationReply, error) {
	var v chatEnvelope
	if json.Unmarshal(raw, &v) != nil || presentJSON(v.Error) || len(v.Choices) != 1 || v.Choices[0].Message.Role != "assistant" {
		return conversationReply{}, fmt.Errorf("incomplete conversation chat response")
	}
	if v.Choices[0].FinishReason == "length" {
		return conversationReply{}, conversationOutputTruncated(v.Usage)
	}
	if v.Choices[0].FinishReason != "stop" {
		return conversationReply{}, fmt.Errorf("incomplete conversation chat response")
	}
	message := v.Choices[0].Message
	text, err := message.text()
	return conversationReply{
		ConversationModelResult: agentsdk.ConversationModelResult{Content: text, Model: v.Model, Usage: v.Usage},
		refused:                 message.Refusal != "",
	}, err
}

type contentBlock struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}
type messagesEnvelope struct {
	Type       string         `json:"type"`
	Role       string         `json:"role"`
	Model      string         `json:"model"`
	StopReason string         `json:"stop_reason"`
	Content    []contentBlock `json:"content"`
	Usage      map[string]any `json:"usage"`
}

func decodeMessages(raw []byte) (conversationReply, error) {
	var v messagesEnvelope
	if json.Unmarshal(raw, &v) != nil || v.Type != "message" || v.Role != "assistant" {
		return conversationReply{}, fmt.Errorf("incomplete conversation Messages response")
	}
	if v.StopReason == "max_tokens" {
		return conversationReply{}, conversationOutputTruncated(v.Usage)
	}
	if v.StopReason == "refusal" {
		return conversationReply{}, conversationModelRefusal(v.Usage)
	}
	if v.StopReason != "end_turn" {
		return conversationReply{}, fmt.Errorf("incomplete conversation Messages response")
	}
	var text strings.Builder
	for _, block := range v.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "thinking", "redacted_thinking":
		default:
			return conversationReply{}, fmt.Errorf("unsupported conversation content block")
		}
	}
	return conversationReply{
		ConversationModelResult: agentsdk.ConversationModelResult{Content: text.String(), Model: v.Model, Usage: v.Usage},
	}, nil
}

type responseItem struct {
	Type    string         `json:"type"`
	Role    string         `json:"role"`
	Status  string         `json:"status"`
	Content []contentBlock `json:"content"`
}
type responseEnvelope struct {
	Status     string          `json:"status"`
	Model      string          `json:"model"`
	Error      json.RawMessage `json:"error"`
	Incomplete json.RawMessage `json:"incomplete_details"`
	Output     []responseItem  `json:"output"`
	Usage      map[string]any  `json:"usage"`
}

func decodeResponse(raw []byte) (conversationReply, error) {
	var v responseEnvelope
	if json.Unmarshal(raw, &v) != nil || v.Status != "completed" || presentJSON(v.Error) || presentJSON(v.Incomplete) {
		return conversationReply{}, fmt.Errorf("incomplete conversation Responses response")
	}
	var text strings.Builder
	var refused bool
	for _, item := range v.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" || (item.Status != "" && item.Status != "completed") {
			return conversationReply{}, fmt.Errorf("unsupported conversation output item")
		}
		for _, block := range item.Content {
			switch block.Type {
			case "output_text":
				text.WriteString(block.Text)
			case "refusal":
				refused = true
				text.WriteString(block.Refusal)
			default:
				return conversationReply{}, fmt.Errorf("unsupported conversation output content")
			}
		}
	}
	return conversationReply{
		ConversationModelResult: agentsdk.ConversationModelResult{Content: text.String(), Model: v.Model, Usage: v.Usage},
		refused:                 refused,
	}, nil
}
