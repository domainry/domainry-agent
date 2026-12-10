package application

import (
	"testing"
	"time"
)

func TestConversationInteractionExpiryIntervalRespectsEarliestPossibleExpiry(t *testing.T) {
	tests := []struct {
		name string
		poll time.Duration
		ttl  time.Duration
		want time.Duration
	}{
		{name: "ordinary ttl does not hot poll", poll: 5 * time.Millisecond, ttl: 24 * time.Hour, want: time.Second},
		{name: "short ttl remains responsive", poll: 10 * time.Millisecond, ttl: 50 * time.Millisecond, want: 50 * time.Millisecond},
		{name: "slower configured poll wins", poll: 5 * time.Second, ttl: 50 * time.Millisecond, want: 5 * time.Second},
		{name: "maintenance interval stays bounded", poll: 2 * time.Minute, ttl: 24 * time.Hour, want: time.Minute},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := conversationInteractionExpiryInterval(test.poll, test.ttl); got != test.want {
				t.Fatalf("expiry interval=%s want=%s", got, test.want)
			}
		})
	}
}
