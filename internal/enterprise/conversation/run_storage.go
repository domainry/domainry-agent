package conversation

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const (
	RunNamespace                 = "conversation"
	TerminalProjectionHandlerKey = "enterprise.conversation.terminal"
	TerminalProjectionContract   = "enterprise.conversation.terminal-projection"
)

// RunScopeKey is the stable physical partition shared by Enterprise admission,
// Runtime and the persistence adapter. It contains no raw principal identity.
func RunScopeKey(authority agentsdk.ConversationAuthority, conversationID string) string {
	digest := sha256.Sum256([]byte(strings.Join([]string{authority.RuntimeID, authority.TenantID, authority.UserID, strings.TrimSpace(conversationID)}, "\x00")))
	return hex.EncodeToString(digest[:])
}

func RunLeaseOwner(runID string) string {
	digest := sha256.Sum256([]byte("conversation-run\x00" + strings.TrimSpace(runID)))
	return "conversation:" + hex.EncodeToString(digest[:])
}

func TerminalProjectionIdempotencyKey(runID string) string {
	digest := sha256.Sum256([]byte("conversation-terminal\x00" + strings.TrimSpace(runID)))
	return "conversation-terminal:" + hex.EncodeToString(digest[:])
}

type TerminalProjection struct {
	Authority      agentsdk.ConversationAuthority   `json:"authority"`
	ConversationID string                           `json:"conversation_id"`
	RunID          string                           `json:"run_id"`
	LeaseOwner     string                           `json:"lease_owner"`
	Fence          int64                            `json:"fence"`
	Result         agentsdk.ConversationModelResult `json:"result"`
	ErrorCode      string                           `json:"error_code,omitempty"`
}

func (projection TerminalProjection) Valid() bool {
	return projection.Authority.Known && strings.TrimSpace(projection.Authority.RuntimeID) != "" && strings.TrimSpace(projection.Authority.TenantID) != "" && strings.TrimSpace(projection.Authority.UserID) != "" &&
		stableEnterpriseText(projection.ConversationID, 96) && stableEnterpriseText(projection.RunID, 255) && stableEnterpriseText(projection.LeaseOwner, 255) && projection.Fence > 0 &&
		(projection.ErrorCode == "" || stableEnterpriseText(projection.ErrorCode, 128))
}

func stableEnterpriseText(value string, limit int) bool {
	return value != "" && len(value) <= limit && strings.TrimSpace(value) == value
}
