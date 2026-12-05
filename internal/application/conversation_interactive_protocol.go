package application

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// interactiveConversationEnvelope is the typed terminal payload used only by
// the Conversation protocol itself. Interactive admission no longer creates a
// hidden Conversation to obtain this payload.
type interactiveConversationEnvelope struct {
	Message    string                `json:"message,omitempty"`
	Structured map[string]any        `json:"structured,omitempty"`
	Route      *agentsdk.RouteResult `json:"route,omitempty"`
}

func decodeInteractiveConversationEnvelope(content string) (interactiveConversationEnvelope, bool) {
	decoder := json.NewDecoder(bytes.NewBufferString(strings.TrimSpace(content)))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	var envelope interactiveConversationEnvelope
	if err := decoder.Decode(&envelope); err != nil {
		return interactiveConversationEnvelope{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return interactiveConversationEnvelope{}, false
	}
	if envelope.Structured == nil && envelope.Route == nil && strings.TrimSpace(envelope.Message) == "" {
		return interactiveConversationEnvelope{}, false
	}
	return envelope, true
}

func interactiveConversationError(class agentsdk.ErrorClass, code string) error {
	return &agentsdk.Error{Class: class, Code: strings.TrimSpace(code)}
}
