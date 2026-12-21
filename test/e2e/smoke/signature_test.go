package smoke

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"hooklet/internal/api"
	"hooklet/test/e2e/internal/harness"
)

// TestWebhookSignature verifies that a consumer can check the provider's
// signature: the signature header is forwarded and the body is restored byte
// for byte, whatever its content. Credentials must never reach the consumer.
func TestWebhookSignature(t *testing.T) {
	h := harness.New(t, harness.WithRabbitPort(sharedRabbitPort))

	whOut, err := h.CLI("webhook", "create", "signed-hook", "--with-token")
	if err != nil {
		t.Fatalf("create webhook: %v\noutput: %s", err, whOut)
	}
	hash := harness.ExtractWebhookHash(t, whOut)
	producerToken := harness.ExtractConsumerToken(t, whOut) // same "Token:" pattern

	conOut, err := h.CLI("consumer", "create", "signed-consumer", "--subscriptions", "signed-hook")
	if err != nil {
		t.Fatalf("create consumer: %v\noutput: %s", err, conOut)
	}

	ws := h.ConnectWS("signed-hook")
	if resp := ws.Auth(harness.ExtractConsumerToken(t, conOut)); resp["auth_status"] != "auth_ok" {
		t.Fatalf("ws auth failed: %v", resp)
	}

	sign := func(body []byte) string {
		mac := hmac.New(sha256.New, []byte("provider-secret"))
		mac.Write(body)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	tests := []struct {
		name        string
		contentType string
		body        []byte
		binary      bool
	}{
		{name: "indented json", contentType: "application/json", body: []byte("{\n  \"name\": \"A & B <é>\",\n  \"amount\": 1.0\n}\n")},
		{name: "form", contentType: "application/x-www-form-urlencoded", body: []byte("From=%2B336&Body=Salut")},
		{name: "empty", contentType: "text/plain", body: []byte{}},
		{name: "binary", contentType: "application/octet-stream", body: []byte{0x00, 0xff, 0xfe, '&'}, binary: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.PostWithRetry(api.RoutePublish+hash, tt.body, map[string]string{
				"Content-Type":        tt.contentType,
				"X-Hub-Signature-256": sign(tt.body),
				api.HeaderAuthToken:   producerToken,
				"Authorization":       "Bearer secret",
				"Proxy-Authorization": "Basic secret",
				"Cookie":              "session=secret",
			}, 10, 100*time.Millisecond)
			resp.Body.Close()
			harness.AssertStatus(t, resp, http.StatusAccepted)

			raw := ws.ReadMessage()
			var event struct {
				Headers    map[string]string `json:"headers"`
				Body       *string           `json:"body"`
				BodyBase64 *string           `json:"body_base64"`
			}
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatalf("unmarshal event: %v\nraw: %s", err, raw)
			}

			var body []byte
			switch {
			case !tt.binary && event.Body != nil && event.BodyBase64 == nil:
				body = []byte(*event.Body)
			case tt.binary && event.Body == nil && event.BodyBase64 != nil:
				if body, err = base64.StdEncoding.DecodeString(*event.BodyBase64); err != nil {
					t.Fatalf("decode body_base64: %v", err)
				}
			default:
				t.Fatalf("unexpected body fields: %s", raw)
			}

			if !bytes.Equal(body, tt.body) {
				t.Errorf("body altered: got %q, want %q", body, tt.body)
			}
			if !hmac.Equal([]byte(sign(body)), []byte(event.Headers["x-hub-signature-256"])) {
				t.Errorf("signature mismatch: %s", raw)
			}
			if got := event.Headers["content-type"]; got != tt.contentType {
				t.Errorf("content-type: got %q, want %q", got, tt.contentType)
			}
			for _, name := range []string{"x-hooklet-token", "authorization", "proxy-authorization", "cookie"} {
				if _, ok := event.Headers[name]; ok {
					t.Errorf("sensitive header %q forwarded", name)
				}
			}
			if bytes.Contains(raw, []byte("secret")) || bytes.Contains(raw, []byte(producerToken)) {
				t.Errorf("credential leaked: %s", raw)
			}
		})
	}
}
