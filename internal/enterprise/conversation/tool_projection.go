package conversation

import (
	"encoding/json"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

const (
	ToolProjectionHandlerKey     = "enterprise.conversation.tools"
	ToolStartProjectionContract  = "enterprise.conversation.tools-started"
	ToolSettleProjectionContract = "enterprise.conversation.tools-settled"
	maxToolProjectionItems       = 128
)

type ToolProjectionScope struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	LeaseOwner     string                         `json:"lease_owner"`
	Fence          int64                          `json:"fence"`
	Step           int                            `json:"step"`
}

func (scope ToolProjectionScope) Valid() bool {
	return scope.Authority.Known && stableEnterpriseText(scope.Authority.RuntimeID, 255) && stableEnterpriseText(scope.Authority.TenantID, 255) && stableEnterpriseText(scope.Authority.UserID, 255) &&
		stableEnterpriseText(scope.ConversationID, 96) && stableEnterpriseText(scope.RunID, 255) && stableEnterpriseText(scope.LeaseOwner, 255) && scope.Fence > 0 && scope.Step >= 0 && scope.Step < 256
}

type ToolStartProjectionItem struct {
	EffectID       harness.EffectID                       `json:"effect_id"`
	Call           agentsdk.ConversationToolCall          `json:"call"`
	Definition     agentsdk.ConversationToolDefinition    `json:"definition"`
	Authorization  agentsdk.ConversationToolAuthorization `json:"authorization"`
	IdempotencyKey string                                 `json:"idempotency_key"`
	ParentCallID   string                                 `json:"parent_call_id,omitempty"`
	DispatchIndex  int                                    `json:"dispatch_index,omitempty"`
}

type ToolStartProjection struct {
	Scope ToolProjectionScope       `json:"scope"`
	Items []ToolStartProjectionItem `json:"items"`
}

func (projection ToolStartProjection) Valid() bool {
	if !projection.Scope.Valid() || len(projection.Items) == 0 || len(projection.Items) > maxToolProjectionItems {
		return false
	}
	seenEffects, seenCalls := map[harness.EffectID]bool{}, map[string]bool{}
	for _, item := range projection.Items {
		if !stableEnterpriseText(string(item.EffectID), 255) || seenEffects[item.EffectID] || !stableEnterpriseText(item.Call.ID, 256) || seenCalls[item.Call.ID] || item.Call.Name != item.Definition.Key || !stableEnterpriseText(item.Definition.Key, 64) || !stableEnterpriseText(item.Definition.Version, 64) || !stableEnterpriseText(item.IdempotencyKey, 255) ||
			!item.Authorization.Granted || item.Authorization.ConfirmationRequired || len(item.Call.Arguments) == 0 || !json.Valid([]byte(item.Call.Arguments)) ||
			!stableOptionalEnterpriseText(item.ParentCallID, 256) || item.DispatchIndex < 0 || item.DispatchIndex >= 64 || item.ParentCallID == item.Call.ID || item.ParentCallID == "" && item.DispatchIndex != 0 {
			return false
		}
		seenEffects[item.EffectID], seenCalls[item.Call.ID] = true, true
	}
	return true
}

type ToolSettleProjectionItem struct {
	EffectID       harness.EffectID                `json:"effect_id"`
	CallID         string                          `json:"call_id"`
	IdempotencyKey string                          `json:"idempotency_key"`
	Result         agentsdk.ConversationToolResult `json:"result"`
}

type ToolSettleProjection struct {
	Scope ToolProjectionScope        `json:"scope"`
	Items []ToolSettleProjectionItem `json:"items"`
}

func (projection ToolSettleProjection) Valid() bool {
	if !projection.Scope.Valid() || len(projection.Items) == 0 || len(projection.Items) > maxToolProjectionItems {
		return false
	}
	seenEffects, seenCalls := map[harness.EffectID]bool{}, map[string]bool{}
	for _, item := range projection.Items {
		validStatus := item.Result.Status == "completed" || item.Result.Status == "failed" || item.Result.Status == "pending" || item.Result.Status == "uncertain"
		if !stableEnterpriseText(string(item.EffectID), 255) || seenEffects[item.EffectID] || !stableEnterpriseText(item.CallID, 256) || seenCalls[item.CallID] || !stableEnterpriseText(item.IdempotencyKey, 255) || !validStatus || len(item.Result.Content) > 0 && !json.Valid(item.Result.Content) ||
			(item.Result.Status == "failed" || item.Result.Status == "uncertain") && !stableEnterpriseText(item.Result.ErrorCode, 128) {
			return false
		}
		seenEffects[item.EffectID], seenCalls[item.CallID] = true, true
	}
	return true
}

func stableOptionalEnterpriseText(value string, limit int) bool {
	return value == "" || len(value) <= limit && strings.TrimSpace(value) == value
}
