package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hooklet/internal/api"
	"hooklet/internal/config"
	"hooklet/internal/queue"
	"hooklet/internal/store"

	"github.com/charmbracelet/log"
	"github.com/coder/websocket"
)

// maxTopicsPerSubscription limits the number of topics a single WS connection can request.
const maxTopicsPerSubscription = 50

// connID is an atomically incrementing counter for unique connection IDs.
var connIDCounter atomic.Int64

// activeConn tracks an active WebSocket connection for a consumer.
type activeConn struct {
	id     int64
	cancel context.CancelFunc
	conn   *websocket.Conn
}

// WSHandler upgrades to WebSocket and streams messages from RabbitMQ.
// Only one active WebSocket connection per consumer is allowed. If a consumer
// reconnects, the previous connection is kicked with a close message.
type WSHandler struct {
	mq    *queue.Client
	db    *store.Store
	track func(string)
	cfg   config.Config

	mu     sync.Mutex
	active map[int64]*activeConn // consumer ID -> active connection
}

// NewWSHandler creates a handler for WebSocket streaming.
func NewWSHandler(mq *queue.Client, db *store.Store, trackTopic func(string), cfg config.Config) *WSHandler {
	return &WSHandler{
		mq:     mq,
		db:     db,
		track:  trackTopic,
		cfg:    cfg,
		active: make(map[int64]*activeConn),
	}
}

// extractBearerToken extracts the token from "Authorization: Bearer <token>" header.
func extractBearerToken(r *http.Request) string {
	header := r.Header.Get(api.HeaderAuthorization)
	if strings.HasPrefix(header, api.BearerPrefix) {
		return strings.TrimPrefix(header, api.BearerPrefix)
	}
	return ""
}

// sendAuthFailed writes an auth_failed JSON message to the WebSocket before closing.
func sendAuthFailed(conn *websocket.Conn, writeTimeout time.Duration, reason string) {
	msg, err := json.Marshal(map[string]string{"type": "auth_failed", "auth_status": "auth_failed", "reason": reason})
	if err != nil {
		log.Error("Failed to marshal auth failure message", "reason", reason, "error", err)
		msg = []byte(`{"type":"auth_failed","auth_status":"auth_failed"}`)
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
		log.Debug("Failed to send auth failure message", "reason", reason, "error", err)
	}
	cancel()
}

// registerConn registers a consumer's connection, kicking any existing one.
// If an old connection exists, it sends a kicked notification and close frame
// before cancelling the context, ensuring the client receives a proper close.
// Returns the connection context, cancel function, and a unique connection ID.
func (h *WSHandler) registerConn(consumerID int64, conn *websocket.Conn) (context.Context, context.CancelFunc, int64) {
	ctx, cancel := context.WithCancel(context.Background())
	id := connIDCounter.Add(1)

	h.mu.Lock()
	old, exists := h.active[consumerID]
	h.active[consumerID] = &activeConn{id: id, cancel: cancel, conn: conn}
	h.mu.Unlock()

	if exists {
		h.kick(consumerID, old, "replaced_by_new_connection", websocket.StatusNormalClosure)
	}

	return ctx, cancel, id
}

// Disconnect closes the active connection of a consumer, if any.
// Called after its access is revoked so the client must reconnect and be
// authorized again with its current rights.
func (h *WSHandler) Disconnect(consumerID int64) {
	h.mu.Lock()
	old, exists := h.active[consumerID]
	delete(h.active, consumerID)
	h.mu.Unlock()

	if exists {
		h.kick(consumerID, old, "access_revoked", websocket.StatusPolicyViolation)
	}
}

// kick sends a kicked notification and a close frame to a connection,
// then cancels its Subscribe loop.
func (h *WSHandler) kick(consumerID int64, old *activeConn, reason string, status websocket.StatusCode) {
	writeTimeout := time.Duration(h.cfg.WSWriteTimeoutSeconds) * time.Second

	// Notify old client before closing (best-effort)
	kicked, err := json.Marshal(map[string]string{"type": "kicked", "reason": reason})
	if err != nil {
		log.Error("Failed to marshal kicked message", "consumer_id", consumerID, "error", err)
		kicked = []byte(`{"type":"kicked"}`)
	}
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), writeTimeout)
	if err := old.conn.Write(notifyCtx, websocket.MessageText, kicked); err != nil {
		log.Debug("Failed to notify kicked websocket client", "consumer_id", consumerID, "error", err)
	}
	notifyCancel()

	// Close the old WebSocket with a proper close frame
	if err := old.conn.Close(status, reason); err != nil {
		log.Debug("Failed to close kicked websocket client", "consumer_id", consumerID, "error", err)
	}

	// Cancel the old Subscribe goroutine
	old.cancel()

	log.Info("Kicked connection", "consumer_id", consumerID, "reason", reason)
}

// unregisterConn removes the consumer from the active map.
// Only removes if the connection ID matches (avoids race with a newer connection).
func (h *WSHandler) unregisterConn(consumerID int64, id int64) {
	h.mu.Lock()
	if current, exists := h.active[consumerID]; exists && current.id == id {
		delete(h.active, consumerID)
	}
	h.mu.Unlock()
}

// pingLoop closes the connection when the client stops answering pings.
// Without it, messages written to a dead connection would be considered delivered.
func pingLoop(ctx context.Context, conn *websocket.Conn, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, interval)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				log.Debug("WebSocket ping failed, closing connection", "error", err)
				conn.CloseNow()
				return
			}
		}
	}
}

// readAcks reads {"type":"ack","id":"..."} messages and forwards their IDs.
// The returned context is cancelled when the client disconnects.
func readAcks(ctx context.Context, conn *websocket.Conn) (context.Context, <-chan string) {
	ctx, cancel := context.WithCancel(ctx)
	acks := make(chan string)

	go func() {
		defer cancel()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var msg struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != "ack" {
				log.Warn("Ignoring unexpected WebSocket message, expected an ack")
				continue
			}
			select {
			case acks <- msg.ID:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ctx, acks
}

// waitForAck blocks until the client acknowledges the given message ID.
// It returns false if the client disconnects first.
func waitForAck(ctx context.Context, acks <-chan string, id string) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case ackID := <-acks:
			if ackID == id {
				return true
			}
			log.Warn("Ignoring ack for another message", "expected", id, "got", ackID)
		}
	}
}

// Subscribe handles GET /ws?topics=t1,t2 and /ws/{topic}.
// With ack=true, each message must be acknowledged by the client before the next one is sent.
func (h *WSHandler) Subscribe(w http.ResponseWriter, r *http.Request) {
	writeTimeout := time.Duration(h.cfg.WSWriteTimeoutSeconds) * time.Second
	authTimeout := time.Duration(h.cfg.WSAuthTimeoutSeconds) * time.Second

	// Parse topics from URL query params
	requested := make([]string, 0)
	if queryTopics := r.URL.Query().Get(api.QueryParamTopics); queryTopics != "" {
		for _, name := range strings.Split(queryTopics, ",") {
			name = strings.TrimSpace(name)
			if name != "" {
				requested = append(requested, name)
			}
		}
	}

	// Also support topic from path for backward compatibility / convenience
	// /ws/{topic}
	pathTopic, ok := strings.CutPrefix(r.URL.Path, api.RouteSubscribeN)
	if ok && pathTopic != "" && pathTopic != "/" {
		requested = append(requested, pathTopic)
	}

	if len(requested) == 0 {
		http.Error(w, "No topics specified", http.StatusBadRequest)
		return
	}

	// Deduplicate topics
	topicSet := make(map[string]struct{}, len(requested))
	var topics []string
	for _, topic := range requested {
		if !store.ValidTopicName(topic) {
			http.Error(w, "Invalid topic name", http.StatusBadRequest)
			return
		}
		if _, exists := topicSet[topic]; exists {
			continue
		}
		topicSet[topic] = struct{}{}
		topics = append(topics, topic)
	}

	// Enforce topic count limit
	if len(topics) > maxTopicsPerSubscription {
		http.Error(w, fmt.Sprintf("Too many topics (max %d)", maxTopicsPerSubscription), http.StatusBadRequest)
		return
	}

	var consumer *store.Consumer

	// 1. Header-based auth: validate BEFORE upgrading WebSocket
	if token := extractBearerToken(r); token != "" {
		var err error
		consumer, err = h.db.GetConsumerByToken(token)
		if err != nil {
			log.Error("Failed to validate bearer token", "error", err)
			http.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if consumer == nil {
			log.Warn("WebSocket rejected: invalid bearer token", "remote", r.RemoteAddr)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		log.Debug("WebSocket pre-authenticated via header", "consumer", consumer.Name)
	}

	// Accept WebSocket connection
	acceptOpts := &websocket.AcceptOptions{InsecureSkipVerify: true}
	if len(h.cfg.WSAllowedOrigins) > 0 {
		acceptOpts.OriginPatterns = h.cfg.WSAllowedOrigins
		acceptOpts.InsecureSkipVerify = false
	}

	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		log.Error("Failed to accept websocket", "error", err)
		return
	}
	defer conn.CloseNow()

	// 2. If not yet authenticated, wait for auth message (fallback for browser clients)
	if consumer == nil {
		authCtx, authCancel := context.WithTimeout(context.Background(), authTimeout)
		defer authCancel()

		// Limit auth message size to prevent OOM DOS
		if h.cfg.WSAuthMaxBytes > 0 {
			conn.SetReadLimit(h.cfg.WSAuthMaxBytes)
		}

		_, authMsg, err := conn.Read(authCtx)
		if err != nil {
			log.Warn("WebSocket auth timeout or read error", "remote", r.RemoteAddr, "error", err)
			sendAuthFailed(conn, writeTimeout, "authentication timeout")
			conn.Close(websocket.StatusPolicyViolation, "Authentication timeout")
			return
		}

		var authReq struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(authMsg, &authReq); err != nil || authReq.Type != "auth" || authReq.Token == "" {
			log.Warn("WebSocket invalid auth message", "remote", r.RemoteAddr)
			sendAuthFailed(conn, writeTimeout, "invalid auth message")
			conn.Close(websocket.StatusPolicyViolation, "Invalid auth message")
			return
		}

		consumer, err = h.db.GetConsumerByToken(authReq.Token)
		if err != nil {
			log.Error("Failed to validate token", "error", err)
			sendAuthFailed(conn, writeTimeout, "internal error")
			conn.Close(websocket.StatusInternalError, "Internal error")
			return
		}
		if consumer == nil {
			log.Warn("WebSocket connection with invalid token", "remote", r.RemoteAddr)
			sendAuthFailed(conn, writeTimeout, "invalid token")
			conn.Close(websocket.StatusPolicyViolation, "Invalid token")
			return
		}
	}

	// Authorization Check (Subscriptions)
	subs, err := h.db.GetConsumerSubscriptions(consumer.ID)
	if err != nil {
		log.Error("Failed to load consumer subscriptions", "error", err)
		conn.Close(websocket.StatusInternalError, "Internal error")
		return
	}
	for _, topic := range topics {
		allowed := false
		for _, sub := range subs {
			if store.TopicIsAllowed(topic, sub.Name) {
				allowed = true
				break
			}
		}
		if !allowed {
			log.Warn("Consumer tried to subscribe to unauthorized topic", "consumer", consumer.Name, "topic", topic)
			sendAuthFailed(conn, writeTimeout, "unauthorized topic: "+topic)
			conn.Close(websocket.StatusPolicyViolation, "Unauthorized topic")
			return
		}
	}

	// Send auth success acknowledgement
	ack := map[string]interface{}{
		"type":                 "auth_ok",
		"consumer_name":        consumer.Name,
		"auth_status":          "auth_ok",
		"queue_lifetime_ms":    h.cfg.QueueExpiry,
		"message_retention_ms": h.cfg.MessageTTL,
	}
	ackBytes, err := json.Marshal(ack)
	if err != nil {
		log.Error("Failed to marshal auth ack", "consumer", consumer.Name, "error", err)
		conn.Close(websocket.StatusInternalError, "Internal error")
		return
	}
	ackCtx, ackCancel := context.WithTimeout(context.Background(), writeTimeout)
	if err := conn.Write(ackCtx, websocket.MessageText, ackBytes); err != nil {
		ackCancel()
		log.Error("Failed to send auth ack", "error", err)
		conn.Close(websocket.StatusInternalError, "Failed to send ack")
		return
	}
	ackCancel()

	// Register this connection, kicking any previous one for the same consumer
	connCtx, connCancel, connID := h.registerConn(consumer.ID, conn)
	defer h.unregisterConn(consumer.ID, connID)
	defer connCancel()

	// One queue per consumer and topic set. Reconnecting with the same topics
	// resumes the buffered queue; a different set gets a fresh queue, so no
	// binding to a dropped topic survives. Unused queues expire on their own.
	sorted := slices.Clone(topics)
	slices.Sort(sorted)
	topicsHash := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	consumerTag := fmt.Sprintf("%s-%d-%s", consumer.Name, consumer.ID, hex.EncodeToString(topicsHash[:6]))

	log.Info("WebSocket client connected", "consumer", consumer.Name, "consumer_id", consumer.ID, "topics", topics, "remote", r.RemoteAddr)

	// Track topics
	if h.track != nil {
		for _, t := range topics {
			h.track(t)
		}
	}

	// With client acks, only one message is in flight at a time
	ackEnabled := r.URL.Query().Get(api.QueryParamAck) == "true"
	prefetch := 0
	if ackEnabled {
		prefetch = 1
	}

	// Subscribe to queue with specific topics
	msgs, err := h.mq.Subscribe(connCtx, consumerTag, topics, prefetch)
	if err != nil {
		log.Error("Failed to subscribe", "consumer", consumer.Name, "error", err)
		conn.Close(websocket.StatusInternalError, "Failed to subscribe")
		return
	}

	// Both modes read in the background, which also handles close/ping/pong frames.
	// closeCtx is cancelled when the client disconnects.
	var closeCtx context.Context
	var acks <-chan string // stays nil (never ready) without client acks
	if ackEnabled {
		closeCtx, acks = readAcks(connCtx, conn)
	} else {
		closeCtx = conn.CloseRead(connCtx)
	}

	if h.cfg.WSPingIntervalSeconds > 0 {
		go pingLoop(closeCtx, conn, time.Duration(h.cfg.WSPingIntervalSeconds)*time.Second)
	}

	// Stream messages directly from RabbitMQ to WebSocket
	for {
		select {
		case <-connCtx.Done():
			// Connection was kicked by registerConn or Disconnect
			log.Info("Connection closed by server", "consumer", consumer.Name)
			return
		case <-closeCtx.Done():
			log.Info("WebSocket client disconnected", "consumer", consumer.Name)
			return
		case ackID := <-acks:
			log.Warn("Ignoring ack, no message in flight", "consumer", consumer.Name, "id", ackID)
		case msg, ok := <-msgs:
			if !ok {
				log.Info("Queue channel closed", "consumer", consumer.Name)
				if err := conn.Close(websocket.StatusNormalClosure, "Queue closed"); err != nil {
					log.Debug("Failed to close websocket after queue closed", "consumer", consumer.Name, "error", err)
				}
				return
			}
			writeCtx, writeCancel := context.WithTimeout(connCtx, writeTimeout)
			if err := conn.Write(writeCtx, websocket.MessageText, msg.Body); err != nil {
				writeCancel()
				log.Error("Failed to write to websocket", "consumer", consumer.Name, "error", err)
				return
			}
			writeCancel()
			if ackEnabled {
				var event api.WebhookEvent
				if err := json.Unmarshal(msg.Body, &event); err != nil {
					log.Error("Failed to read message ID", "consumer", consumer.Name, "error", err)
					return
				}
				if !waitForAck(closeCtx, acks, event.ID) {
					// Not acknowledged: RabbitMQ requeues the message for the next connection
					log.Info("WebSocket client disconnected before ack", "consumer", consumer.Name, "id", event.ID)
					return
				}
			}
			// Acknowledge after the client ack, or after a successful write without client acks
			if err := msg.Ack(false); err != nil {
				log.Error("Failed to ack message", "error", err)
			}
			log.Debug("Message sent to client", "consumer", consumer.Name, "size", len(msg.Body))
		}
	}
}
