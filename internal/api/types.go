// Package api defines shared types between service and CLI.
package api

import "time"

// StatusResponse is returned by the status endpoint.
type StatusResponse struct {
	Status    string    `json:"status"`
	Uptime    string    `json:"uptime"`
	StartedAt time.Time `json:"started_at"`
	RabbitMQ  string    `json:"rabbitmq"` // "connected" or "disconnected"
}

// ErrorResponse is returned on API errors.
type ErrorResponse struct {
	Error string `json:"error"`
}

// WebhookSource identifies the webhook configuration that produced an event.
type WebhookSource struct {
	WebhookID   int64  `json:"webhook_id"`
	WebhookName string `json:"webhook_name"`
}

// WebhookEvent is the message format streamed to WebSocket consumers.
// It wraps the original webhook request with routing and tracing metadata.
//
// Exactly one of Body and BodyBase64 is set. Both restore the received bytes
// exactly, so consumers can verify the provider's signature.
type WebhookEvent struct {
	Type       string            `json:"type"`
	ID         string            `json:"id"`
	Topic      string            `json:"topic"`
	ReceivedAt time.Time         `json:"received_at"`
	Source     WebhookSource     `json:"source"`
	Headers    map[string]string `json:"headers"`               // lowercase names, credentials removed
	Body       *string           `json:"body,omitempty"`        // pointer: an empty body is still sent
	BodyBase64 string            `json:"body_base64,omitempty"` // only when the body is not valid UTF-8
}
