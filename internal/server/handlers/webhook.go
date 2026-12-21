package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"hooklet/internal/api"
	"hooklet/internal/queue"
	"hooklet/internal/server/httpresponse"
	"hooklet/internal/store"

	"github.com/charmbracelet/log"
)

// WebhookHandler receives POST requests and publishes to RabbitMQ.
type WebhookHandler struct {
	mq           *queue.Client
	db           *store.Store
	maxBodyBytes int64
}

// NewWebhookHandler creates a handler for webhook ingestion.
func NewWebhookHandler(mq *queue.Client, db *store.Store, maxBodyBytes int64) *WebhookHandler {
	return &WebhookHandler{mq: mq, db: db, maxBodyBytes: maxBodyBytes}
}

// forwardedHeaders returns the request headers passed on to consumers, with
// lowercase names and without the credentials meant for Hooklet or its proxy.
func forwardedHeaders(h http.Header) map[string]string {
	headers := make(map[string]string, len(h))
	for name, values := range h {
		switch name {
		case api.HeaderAuthToken, api.HeaderAuthorization, "Proxy-Authorization", "Cookie":
			continue
		}
		headers[strings.ToLower(name)] = strings.Join(values, ", ")
	}
	return headers
}

// Publish handles POST /webhook/{topic}.
func (h *WebhookHandler) Publish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		httpresponse.WriteError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.maxBodyBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	}

	// Extract webhook hash from path: /webhook/{hash}
	hookHash := strings.TrimPrefix(r.URL.Path, api.RoutePublish)
	if hookHash == "" {
		httpresponse.WriteError(w, "Webhook hash required", http.StatusBadRequest)
		return
	}

	// Validate webhook exists in DB
	// Strict Mode: The URL contains the topic_hash directly (e.g., /webhook/a1b2c3...).
	// The hash is keyed with a random secret, so only those given the URL can publish.
	wh, err := h.db.GetWebhookByHash(hookHash)
	if err != nil {
		log.Error("Failed to check webhook existence", "error", err)
		httpresponse.WriteError(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if wh == nil {
		log.Warn("Attempt to publish to non-existent webhook", "remote_addr", r.RemoteAddr)
		httpresponse.WriteError(w, "Webhook not found", http.StatusNotFound)
		return
	}

	// Verify producer authentication if webhook has a token configured
	if wh.HasToken && wh.TokenHash != nil {
		token := r.Header.Get(api.HeaderAuthToken)
		if token == "" {
			log.Warn("Missing auth token for protected webhook", "webhook", wh.Name)
			httpresponse.WriteError(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		// Constant-time comparison to prevent timing attacks
		tokenHash := store.HashString(token)
		if subtle.ConstantTimeCompare([]byte(tokenHash), []byte(*wh.TokenHash)) != 1 {
			log.Warn("Invalid auth token for webhook", "webhook", wh.Name)
			httpresponse.WriteError(w, "Invalid token", http.StatusUnauthorized)
			return
		}
	}

	// Read body
	defer func() {
		if err := r.Body.Close(); err != nil {
			log.Debug("Failed to close request body", "error", err)
		}
	}()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpresponse.WriteError(w, "Payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		log.Error("Failed to read body", "error", err)
		httpresponse.WriteError(w, "Failed to read body", http.StatusInternalServerError)
		return
	}

	// Build envelope with transport metadata
	receivedAt := time.Now().UTC()
	env := api.WebhookEvent{
		Type:       "webhook",
		ID:         rand.Text(),
		Topic:      wh.Name,
		ReceivedAt: receivedAt,
		Source: api.WebhookSource{
			WebhookID:   wh.ID,
			WebhookName: wh.Name,
		},
		Headers: forwardedHeaders(r.Header),
	}
	// A JSON string can only carry valid UTF-8 without altering it
	if utf8.Valid(body) {
		text := string(body)
		env.Body = &text
	} else {
		env.BodyBase64 = base64.StdEncoding.EncodeToString(body)
	}

	var envelope bytes.Buffer
	enc := json.NewEncoder(&envelope)
	enc.SetEscapeHTML(false) // would turn each &, < and > into 6 bytes
	if err := enc.Encode(env); err != nil {
		log.Error("Failed to build webhook envelope", "topic", wh.Name, "error", err)
		httpresponse.WriteError(w, "Failed to process payload", http.StatusInternalServerError)
		return
	}

	// Publish to queue
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	// Publish to queue using the webhook's original name as routing key
	if err := h.mq.Publish(ctx, wh.Name, envelope.Bytes()); err != nil {
		if errors.Is(err, queue.ErrNoRoute) {
			log.Warn("No consumer bound for webhook", "topic", wh.Name)
			httpresponse.WriteError(w, "No active consumer", http.StatusServiceUnavailable)
			return
		}
		log.Error("Failed to publish", "topic", wh.Name, "error", err)
		httpresponse.WriteError(w, "Message broker unavailable", http.StatusServiceUnavailable)
		return
	}

	log.Info("Webhook received", "topic", wh.Name, "size", len(body))
	log.Debug("Webhook hit: message routed", "topic", wh.Name)
	w.WriteHeader(http.StatusAccepted)
}
