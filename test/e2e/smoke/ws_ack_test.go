package smoke

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"hooklet/internal/api"
	"hooklet/test/e2e/internal/harness"
)

// TestWebhookClientAck verifies that with ack=true:
//   - the next message is only sent once the current one is acknowledged
//   - an unacknowledged message is redelivered on reconnection
//   - an acknowledged message is not
func TestWebhookClientAck(t *testing.T) {
	h := harness.New(t, harness.WithRabbitPort(sharedRabbitPort))

	whOut, err := h.CLI("webhook", "create", "ack-hook")
	if err != nil {
		t.Fatalf("create webhook: %v\noutput: %s", err, whOut)
	}
	hash := harness.ExtractWebhookHash(t, whOut)

	conOut, err := h.CLI("consumer", "create", "ack-consumer", "--subscriptions", "ack-hook")
	if err != nil {
		t.Fatalf("create consumer: %v\noutput: %s", err, conOut)
	}
	token := harness.ExtractConsumerToken(t, conOut)

	connect := func() *harness.WSConn {
		t.Helper()
		ws := h.ConnectWSWithAck("ack-hook")
		if resp := ws.Auth(token); resp["auth_status"] != "auth_ok" {
			t.Fatalf("ws auth failed: %v", resp)
		}
		return ws
	}
	disconnect := func(ws *harness.WSConn) {
		ws.Conn.CloseNow()
		time.Sleep(200 * time.Millisecond) // let RabbitMQ requeue the message in flight
	}
	// readEvent checks the payload of the next message and returns its ID.
	readEvent := func(ws *harness.WSConn, want string) string {
		t.Helper()
		var event struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		}
		raw := ws.ReadMessage()
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatalf("unmarshal event: %v\nraw: %s", err, raw)
		}
		if event.Body != want {
			t.Fatalf("expected event %q, got: %s", want, raw)
		}
		return event.ID
	}

	ws := connect()
	for _, payload := range []string{"first", "second"} {
		resp := h.PostWithRetry(api.RoutePublish+hash, []byte(payload), nil, 10, 100*time.Millisecond)
		harness.AssertStatus(t, resp, http.StatusAccepted)
		resp.Body.Close()
	}

	// Disconnect without acknowledging: "first" must come back
	readEvent(ws, "first")
	disconnect(ws)

	ws = connect()
	readEvent(ws, "first")

	// An ack for another message must not release the next one
	ws.Ack("unknown-id")
	if raw, err := ws.ReadMessageRawTimeout(500 * time.Millisecond); err == nil {
		t.Fatalf("received a message before the ack: %s", raw)
	}

	disconnect(ws)

	// "first" is still not acknowledged, so it is delivered again
	ws = connect()
	id := readEvent(ws, "first")
	ws.Ack(id)
	readEvent(ws, "second")
	disconnect(ws)

	// "first" was acknowledged, only "second" remains
	ws = connect()
	ws.Ack(readEvent(ws, "second"))
	if raw, err := ws.ReadMessageRawTimeout(500 * time.Millisecond); err == nil {
		t.Fatalf("unexpected extra message: %s", raw)
	}
}
