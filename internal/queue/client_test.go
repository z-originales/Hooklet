package queue

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Names over the AMQP limit must be rejected before reaching amqp091-go,
// which would close the connection shared by every publisher and consumer.
func TestRejectsTooLongNames(t *testing.T) {
	c := &Client{} // not connected: the check comes first
	ctx := context.Background()
	long := strings.Repeat("a", maxNameLength)

	if err := c.Publish(ctx, long, nil); !errors.Is(err, errNameTooLong) {
		t.Errorf("Publish(long topic) = %v, want %v", err, errNameTooLong)
	}
	if _, err := c.Subscribe(ctx, "consumer", []string{long}, 0); !errors.Is(err, errNameTooLong) {
		t.Errorf("Subscribe(long topic) = %v, want %v", err, errNameTooLong)
	}
	if _, err := c.Subscribe(ctx, long, []string{"orders"}, 0); !errors.Is(err, errNameTooLong) {
		t.Errorf("Subscribe(long consumer) = %v, want %v", err, errNameTooLong)
	}

	longest := strings.Repeat("a", maxNameLength-len("webhook."))
	if err := c.Publish(ctx, longest, nil); err == nil || errors.Is(err, errNameTooLong) {
		t.Errorf("Publish(longest valid topic) = %v, want a connection error", err)
	}
}
