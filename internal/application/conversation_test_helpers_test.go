package application

import "encoding/json"

// conversationJSONText is test-only fixture construction. Production callers
// use marshalConversationJSONText and propagate encoding failures.
func conversationJSONText(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
