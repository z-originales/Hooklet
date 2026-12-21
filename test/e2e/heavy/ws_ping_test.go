package heavy

import (
	"context"
	"errors"
	"testing"
	"time"

	"hooklet/test/e2e/internal/harness"
)

// TestWSPing verifies that the server keeps clients that answer pings
// and closes the connection of those that do not.
func TestWSPing(t *testing.T) {
	h := harness.New(t,
		harness.WithRabbitPort(sharedRabbitPort),
		harness.WithEnv("HOOKLET_WS_PING_INTERVAL", "1"),
	)

	if out, err := h.CLI("webhook", "create", "ping-hook"); err != nil {
		t.Fatalf("create webhook: %v\noutput: %s", err, out)
	}
	conOut, err := h.CLI("consumer", "create", "ping-consumer", "--subscriptions", "ping-hook")
	if err != nil {
		t.Fatalf("create consumer: %v\noutput: %s", err, conOut)
	}
	token := harness.ExtractConsumerToken(t, conOut)

	modes := map[string]func(...string) *harness.WSConn{
		"without_ack": h.ConnectWS,
		"with_ack":    h.ConnectWSWithAck,
	}
	for name, connect := range modes {
		t.Run(name, func(t *testing.T) {
			// Pongs are only sent while the client is reading.
			ws := connect("ping-hook")
			ws.Auth(token)
			if _, err := ws.ReadMessageRawTimeout(4 * time.Second); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("responsive client should stay connected, got: %v", err)
			}

			ws = connect("ping-hook")
			ws.Auth(token)
			time.Sleep(4 * time.Second) // not reading: pings stay unanswered
			if _, err := ws.ReadMessageRaw(); err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unresponsive client should be disconnected, got: %v", err)
			}
		})
	}
}
