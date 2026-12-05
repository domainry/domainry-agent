package application

import "testing"

func TestConversationReplayProjectionDeltaPersistsOnlyUnseenSuffix(t *testing.T) {
	tests := []struct {
		name      string
		committed string
		observed  string
		delta     string
		offset    int
		suffix    string
		persist   bool
		wantErr   bool
	}{
		{name: "new stream", delta: "answer", offset: 0, suffix: "answer", persist: true},
		{name: "complete replay", committed: "answer", delta: "answer"},
		{name: "different chunk boundary", committed: "recovered ", delta: "recovered exactly", offset: 10, suffix: "exactly", persist: true},
		{name: "new suffix after replay", committed: "recovered ", observed: "recovered ", delta: "exactly", offset: 10, suffix: "exactly", persist: true},
		{name: "new suffix after prior append", committed: "a", observed: "ab", delta: "c", offset: 2, suffix: "c", persist: true},
		{name: "provider divergence", committed: "durable", observed: "dur", delta: "ty", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			offset, suffix, persist, err := conversationReplayProjectionDelta(test.committed, test.observed, test.delta)
			if (err != nil) != test.wantErr {
				t.Fatalf("error=%v want_error=%t", err, test.wantErr)
			}
			if err == nil && (offset != test.offset || suffix != test.suffix || persist != test.persist) {
				t.Fatalf("offset=%d suffix=%q persist=%t", offset, suffix, persist)
			}
		})
	}
}
