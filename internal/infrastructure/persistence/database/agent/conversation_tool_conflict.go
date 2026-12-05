package agent

import (
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// conversationToolResultConflict keeps the public error contract stable while
// retaining enough payload-free evidence to diagnose a conflicting receipt.
// Tool content, resource IDs, citations and call IDs are never written to the
// error; only stable hashes and non-sensitive state markers are exposed.
func conversationToolResultConflict(operation string, step int, callID, recordState string, existing *agentsdk.ConversationToolResult, incoming agentsdk.ConversationToolResult) error {
	existingStatus, existingDigest := "missing", "missing"
	if existing != nil {
		existingStatus = existing.Status
		existingDigest = conversationToolResultDigest(*existing)
	}
	return fmt.Errorf(
		"%s receipt conflict at step %d call_hash=%s record_state=%s existing_status=%s existing_digest=%s incoming_status=%s incoming_digest=%s: %w",
		operation,
		step,
		conversationStringHash(callID),
		recordState,
		existingStatus,
		existingDigest,
		incoming.Status,
		conversationToolResultDigest(incoming),
		conversationError("conflict", "tool_result_conflict"),
	)
}

func conversationToolResultDigest(result agentsdk.ConversationToolResult) string {
	payload, err := marshalDurableJSON(result)
	if err != nil {
		return "invalid"
	}
	return conversationStringHash(string(payload))
}
