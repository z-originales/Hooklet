package store

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure go sqlite driver
)

// Sentinel errors
var (
	ErrConsumerNotFound     = errors.New("consumer not found")
	ErrWebhookNotFound      = errors.New("webhook not found")
	ErrSubscriptionNotFound = errors.New("subscription not found")
	ErrTopicNotFound        = errors.New("topic not found")
	ErrInvalidTopic         = errors.New("invalid topic name")
)

// Topic represents a subscription target. Can be an exact topic name or a pattern.
// Patterns use glob syntax: "*" matches one level, "**" matches all levels.
type Topic struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"` // e.g., "orders.created" or "orders.*"
	CreatedAt time.Time `json:"created_at"`
}

// Webhook represents a registered webhook endpoint configuration.
// Each webhook is linked to exactly one exact topic.
type Webhook struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	TopicID   int64     `json:"topic_id"`   // FK to topics (exact topic only)
	TopicHash string    `json:"topic_hash"` // Secret URL path (keyed hash of Name)
	TokenHash *string   `json:"-"`          // Optional: SHA256 of producer auth token (never exposed)
	HasToken  bool      `json:"has_token"`  // Indicates if authentication is required
	CreatedAt time.Time `json:"created_at"`
}

// Consumer represents a WebSocket client that consumes webhooks.
// Consumers authenticate with tokens and subscribe to topics via topic_subscriptions.
type Consumer struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	TokenHash string    `json:"-"`
	CreatedAt time.Time `json:"created_at"`
}

type Store struct {
	db *sql.DB
}

type rowScanner interface {
	Scan(dest ...any) error
}

func New(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// SQLite concurrency: single connection avoids "database is locked" errors
	// and ensures PRAGMAs apply consistently.
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	// Set busy timeout to avoid immediate "database is locked" errors
	if _, err := db.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to set busy timeout: %w", err)
	}

	// Enable foreign keys
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to enable foreign keys: %w", err)
	}

	s := &Store{db: db}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}

	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) init() error {
	queries := []string{
		// Topics table: central entity for subscriptions
		`CREATE TABLE IF NOT EXISTS topics (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,

		// Webhooks table: each webhook links to exactly one exact topic
		`CREATE TABLE IF NOT EXISTS webhooks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			topic_id INTEGER NOT NULL UNIQUE,
			topic_hash TEXT NOT NULL,
			token_hash TEXT DEFAULT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (topic_id) REFERENCES topics(id) ON DELETE RESTRICT
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_webhooks_topic_hash ON webhooks(topic_hash);`,

		// Consumers table: WebSocket clients
		`CREATE TABLE IF NOT EXISTS consumers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			token_hash TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,

		// Topic subscriptions: N-N relationship between consumers and topics
		`CREATE TABLE IF NOT EXISTS topic_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			consumer_id INTEGER NOT NULL,
			topic_id INTEGER NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (consumer_id) REFERENCES consumers(id) ON DELETE CASCADE,
			FOREIGN KEY (topic_id) REFERENCES topics(id) ON DELETE CASCADE,
			UNIQUE(consumer_id, topic_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_topic_subscriptions_consumer ON topic_subscriptions(consumer_id);`,
		`CREATE INDEX IF NOT EXISTS idx_topic_subscriptions_topic ON topic_subscriptions(topic_id);`,
	}

	for _, q := range queries {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("failed to init schema (query: %s): %w", q, err)
		}
	}

	return nil
}

func scanWebhook(row rowScanner) (*Webhook, error) {
	var w Webhook
	var tokenHash sql.NullString
	if err := row.Scan(&w.ID, &w.Name, &w.TopicID, &w.TopicHash, &tokenHash, &w.CreatedAt); err != nil {
		return nil, err
	}
	if tokenHash.Valid {
		w.TokenHash = &tokenHash.String
		w.HasToken = true
	}
	return &w, nil
}

// HashString returns SHA256 hex string
func HashString(input string) string {
	hash := sha256.Sum256([]byte(input))
	return hex.EncodeToString(hash[:])
}

// newWebhookHash returns HMAC-SHA256(name) keyed with 32 random bytes,
// so the webhook URL cannot be derived from its name.
func newWebhookHash(name string) (string, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", fmt.Errorf("failed to generate webhook key: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(name))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// isPattern checks if a topic name contains wildcard characters
func isPattern(name string) bool {
	return strings.Contains(name, "*")
}

var topicSegment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidTopicName reports whether name is made of dot-separated segments that
// are either "*", "**" or letters, digits, "_" and "-". This rejects empty
// segments and AMQP wildcards like "#" that Hooklet does not understand.
func ValidTopicName(name string) bool {
	for _, seg := range strings.Split(name, ".") {
		if seg != "*" && seg != "**" && !topicSegment.MatchString(seg) {
			return false
		}
	}
	return true
}

// Topic Methods

// CreateTopic creates a new topic (exact or pattern).
func (s *Store) CreateTopic(name string) (*Topic, error) {
	query := `INSERT INTO topics (name, created_at) VALUES (?, ?)`
	now := time.Now()
	res, err := s.db.Exec(query, name, now)
	if err != nil {
		return nil, fmt.Errorf("failed to create topic: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("failed to get last insert id: %w", err)
	}

	return &Topic{
		ID:        id,
		Name:      name,
		CreatedAt: now,
	}, nil
}

// GetTopicByName retrieves a topic by name.
func (s *Store) GetTopicByName(name string) (*Topic, error) {
	query := `SELECT id, name, created_at FROM topics WHERE name = ?`
	var t Topic
	err := s.db.QueryRow(query, name).Scan(&t.ID, &t.Name, &t.CreatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

// GetOrCreateTopic gets a topic by name, creating it if it doesn't exist.
func (s *Store) GetOrCreateTopic(name string) (*Topic, error) {
	topic, err := s.GetTopicByName(name)
	if err != nil {
		return nil, err
	}
	if topic != nil {
		return topic, nil
	}
	return s.CreateTopic(name)
}

// Webhook Methods

// CreateWebhook creates a webhook and its associated exact topic (without authentication token).
func (s *Store) CreateWebhook(name string) (*Webhook, error) {
	return s.CreateWebhookWithToken(name, "")
}

// CreateWebhookWithToken creates a webhook with an optional authentication token.
// If token is empty, the webhook will not require authentication.
// The token is hashed before storage and cannot be retrieved later.
func (s *Store) CreateWebhookWithToken(name, token string) (*Webhook, error) {
	// Webhooks cannot be patterns
	if isPattern(name) || !ValidTopicName(name) {
		return nil, ErrInvalidTopic
	}

	hash, err := newWebhookHash(name)
	if err != nil {
		return nil, err
	}
	now := time.Now()

	var tokenHash *string
	if token != "" {
		h := HashString(token)
		tokenHash = &h
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("failed to rollback webhook creation: %w", rollbackErr))
		}
	}()

	var topicID int64
	err = tx.QueryRow(`SELECT id FROM topics WHERE name = ?`, name).Scan(&topicID)
	if err != nil {
		if err != sql.ErrNoRows {
			return nil, fmt.Errorf("failed to check topic: %w", err)
		}
		// Topic does not exist, create it
		res, err := tx.Exec(`INSERT INTO topics (name, created_at) VALUES (?, ?)`, name, now)
		if err != nil {
			return nil, fmt.Errorf("failed to create topic: %w", err)
		}
		topicID, err = res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("failed to get topic last insert id: %w", err)
		}
	}

	query := `INSERT INTO webhooks (topic_id, topic_hash, token_hash, created_at) VALUES (?, ?, ?, ?)`
	res, err := tx.Exec(query, topicID, hash, tokenHash, now)
	if err != nil {
		return nil, fmt.Errorf("failed to create webhook: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("failed to get webhook last insert id: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit webhook creation: %w", err)
	}

	return &Webhook{
		ID:        id,
		Name:      name,
		TopicID:   topicID,
		TopicHash: hash,
		TokenHash: tokenHash,
		HasToken:  tokenHash != nil,
		CreatedAt: now,
	}, nil
}

// GetWebhookByHash retrieves a webhook by its topic hash (for ingestion).
func (s *Store) GetWebhookByHash(hash string) (*Webhook, error) {
	query := `
		SELECT w.id, t.name, w.topic_id, w.topic_hash, w.token_hash, w.created_at 
		FROM webhooks w
		JOIN topics t ON w.topic_id = t.id
		WHERE w.topic_hash = ?`
	w, err := scanWebhook(s.db.QueryRow(query, hash))
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return w, nil
}

// ListWebhooks returns all webhooks.
func (s *Store) ListWebhooks() (webhooks []Webhook, err error) {
	query := `
		SELECT w.id, t.name, w.topic_id, w.topic_hash, w.token_hash, w.created_at 
		FROM webhooks w
		JOIN topics t ON w.topic_id = t.id
		ORDER BY w.created_at DESC`
	rows, err := s.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to list webhooks: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close webhooks rows: %w", closeErr))
		}
	}()

	for rows.Next() {
		w, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		webhooks = append(webhooks, *w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate webhooks: %w", err)
	}
	return webhooks, nil
}

// DeleteWebhook removes a webhook by ID.
// Note: It also deletes the exact topic associated with the webhook.
func (s *Store) DeleteWebhook(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("failed to rollback webhook deletion: %w", rollbackErr))
		}
	}()

	var topicID int64
	err = tx.QueryRow(`SELECT topic_id FROM webhooks WHERE id = ?`, id).Scan(&topicID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil // Already deleted
		}
		return fmt.Errorf("failed to get topic id: %w", err)
	}

	_, err = tx.Exec(`DELETE FROM webhooks WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("failed to delete webhook: %w", err)
	}

	// Delete the topic. If subscriptions reference it, they will cascade delete.
	_, err = tx.Exec(`DELETE FROM topics WHERE id = ?`, topicID)
	if err != nil {
		return fmt.Errorf("failed to delete topic: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit webhook deletion: %w", err)
	}
	return nil
}

// SetWebhookToken sets or updates the authentication token for a webhook.
// The token is hashed before storage and cannot be retrieved later.
func (s *Store) SetWebhookToken(id int64, tokenHash string) error {
	query := `UPDATE webhooks SET token_hash = ? WHERE id = ?`
	res, err := s.db.Exec(query, tokenHash, id)
	if err != nil {
		return fmt.Errorf("failed to set webhook token: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to inspect updated webhook rows: %w", err)
	}
	if rows == 0 {
		return ErrWebhookNotFound
	}
	return nil
}

// ClearWebhookToken removes the authentication token from a webhook.
// After this, the webhook will no longer require authentication.
func (s *Store) ClearWebhookToken(id int64) error {
	query := `UPDATE webhooks SET token_hash = NULL WHERE id = ?`
	res, err := s.db.Exec(query, id)
	if err != nil {
		return fmt.Errorf("failed to clear webhook token: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to inspect cleared webhook rows: %w", err)
	}
	if rows == 0 {
		return ErrWebhookNotFound
	}
	return nil
}

// GetWebhookByID retrieves a webhook by its ID.
func (s *Store) GetWebhookByID(id int64) (*Webhook, error) {
	query := `
		SELECT w.id, t.name, w.topic_id, w.topic_hash, w.token_hash, w.created_at 
		FROM webhooks w
		JOIN topics t ON w.topic_id = t.id
		WHERE w.id = ?`
	w, err := scanWebhook(s.db.QueryRow(query, id))
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return w, nil
}

// Consumer Methods

// CreateConsumerWithSubscriptions creates a new consumer and its subscriptions atomically.
func (s *Store) CreateConsumerWithSubscriptions(name, token, subscriptions string) (*Consumer, error) {
	tokenHash := HashString(token)
	now := time.Now()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("failed to rollback consumer creation: %w", rollbackErr))
		}
	}()

	res, err := tx.Exec(`INSERT INTO consumers (name, token_hash, created_at) VALUES (?, ?, ?)`, name, tokenHash, now)
	if err != nil {
		return nil, fmt.Errorf("failed to create consumer: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("failed to get last insert id: %w", err)
	}

	if subscriptions != "" {
		for _, topicName := range strings.Split(subscriptions, ",") {
			topicName = strings.TrimSpace(topicName)
			if topicName == "" {
				continue
			}
			if !ValidTopicName(topicName) {
				return nil, ErrInvalidTopic
			}

			// Get or create topic inside transaction
			var tID int64
			err := tx.QueryRow(`SELECT id FROM topics WHERE name = ?`, topicName).Scan(&tID)
			if err != nil {
				if err != sql.ErrNoRows {
					return nil, fmt.Errorf("failed to check topic: %w", err)
				}

				if !isPattern(topicName) {
					return nil, ErrTopicNotFound
				}

				res, err := tx.Exec(`INSERT INTO topics (name, created_at) VALUES (?, ?)`, topicName, now)
				if err != nil {
					return nil, fmt.Errorf("failed to create topic %s: %w", topicName, err)
				}
				tID, err = res.LastInsertId()
				if err != nil {
					return nil, fmt.Errorf("failed to get topic id for %s: %w", topicName, err)
				}
			}

			// Create subscription
			if _, err := tx.Exec(`INSERT OR IGNORE INTO topic_subscriptions (consumer_id, topic_id, created_at) VALUES (?, ?, ?)`,
				id, tID, now); err != nil {
				return nil, fmt.Errorf("failed to add subscription: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit consumer creation: %w", err)
	}

	return &Consumer{
		ID:        id,
		Name:      name,
		TokenHash: tokenHash,
		CreatedAt: now,
	}, nil
}

// GetConsumerByToken validates a token by hashing it and checking the DB.
func (s *Store) GetConsumerByToken(token string) (*Consumer, error) {
	hash := HashString(token)
	return s.GetConsumerByTokenHash(hash)
}

// GetConsumerByTokenHash retrieves a consumer by their hashed token.
func (s *Store) GetConsumerByTokenHash(hash string) (*Consumer, error) {
	query := `SELECT id, name, token_hash, created_at FROM consumers WHERE token_hash = ?`
	var c Consumer
	err := s.db.QueryRow(query, hash).Scan(&c.ID, &c.Name, &c.TokenHash, &c.CreatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

// ListConsumers returns all consumers.
func (s *Store) ListConsumers() (consumers []Consumer, err error) {
	query := `SELECT id, name, created_at FROM consumers ORDER BY created_at DESC`
	rows, err := s.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to list consumers: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close consumers rows: %w", closeErr))
		}
	}()

	for rows.Next() {
		var c Consumer
		if err := rows.Scan(&c.ID, &c.Name, &c.CreatedAt); err != nil {
			return nil, err
		}
		consumers = append(consumers, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate consumers: %w", err)
	}
	return consumers, nil
}

// DeleteConsumer removes a consumer by ID.
// Associated subscriptions are automatically deleted via CASCADE.
func (s *Store) DeleteConsumer(id int64) error {
	query := `DELETE FROM consumers WHERE id = ?`
	res, err := s.db.Exec(query, id)
	if err != nil {
		return fmt.Errorf("failed to delete consumer: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to inspect deleted consumer rows: %w", err)
	}
	if rows == 0 {
		return ErrConsumerNotFound
	}
	return nil
}

// RegenerateConsumerToken updates a consumer's token hash.
func (s *Store) RegenerateConsumerToken(id int64, newTokenHash string) error {
	query := `UPDATE consumers SET token_hash = ? WHERE id = ?`
	res, err := s.db.Exec(query, newTokenHash, id)
	if err != nil {
		return fmt.Errorf("failed to regenerate token: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to inspect regenerated consumer rows: %w", err)
	}
	if rows == 0 {
		return ErrConsumerNotFound
	}
	return nil
}

// Subscription Methods

// Subscribe adds a subscription for a consumer to a topic.
// If the topic doesn't exist:
// - If it's a pattern (e.g. "orders.*"), it will be created implicitly.
// - If it's an exact topic (e.g. "orders.created"), it MUST exist (created via webhook) or an error is returned.
func (s *Store) Subscribe(consumerID int64, topicName string) error {
	if !ValidTopicName(topicName) {
		return ErrInvalidTopic
	}

	var exists bool
	err := s.db.QueryRow(`SELECT 1 FROM consumers WHERE id = ?`, consumerID).Scan(&exists)
	if err == sql.ErrNoRows {
		return ErrConsumerNotFound
	} else if err != nil {
		return fmt.Errorf("failed to check consumer: %w", err)
	}

	var topic *Topic

	if isPattern(topicName) {
		// Patterns can be created on the fly
		topic, err = s.GetOrCreateTopic(topicName)
	} else {
		// Exact topics must already exist (registered webhooks)
		topic, err = s.GetTopicByName(topicName)
		if err == nil && topic == nil {
			return ErrTopicNotFound
		}
	}

	if err != nil {
		return fmt.Errorf("failed to get/create topic: %w", err)
	}

	query := `INSERT OR IGNORE INTO topic_subscriptions (consumer_id, topic_id, created_at) VALUES (?, ?, ?)`
	_, err = s.db.Exec(query, consumerID, topic.ID, time.Now())
	if err != nil {
		return fmt.Errorf("failed to subscribe: %w", err)
	}
	return nil
}

// Unsubscribe removes a subscription for a consumer from a topic.
func (s *Store) Unsubscribe(consumerID int64, topicName string) error {
	var exists bool
	err := s.db.QueryRow(`SELECT 1 FROM consumers WHERE id = ?`, consumerID).Scan(&exists)
	if err == sql.ErrNoRows {
		return ErrConsumerNotFound
	} else if err != nil {
		return fmt.Errorf("failed to check consumer: %w", err)
	}

	topic, err := s.GetTopicByName(topicName)
	if err != nil {
		return err
	}
	if topic == nil {
		return ErrTopicNotFound
	}

	query := `DELETE FROM topic_subscriptions WHERE consumer_id = ? AND topic_id = ?`
	res, err := s.db.Exec(query, consumerID, topic.ID)
	if err != nil {
		return fmt.Errorf("failed to unsubscribe: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to inspect removed subscription rows: %w", err)
	}
	if rows == 0 {
		return ErrSubscriptionNotFound
	}
	return nil
}

// GetConsumerSubscriptions returns all topics a consumer is subscribed to.
func (s *Store) GetConsumerSubscriptions(consumerID int64) (topics []Topic, err error) {
	query := `
		SELECT t.id, t.name, t.created_at 
		FROM topics t
		JOIN topic_subscriptions ts ON t.id = ts.topic_id
		WHERE ts.consumer_id = ?
		ORDER BY t.name
	`
	rows, err := s.db.Query(query, consumerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get subscriptions: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close subscriptions rows: %w", closeErr))
		}
	}()

	for rows.Next() {
		var t Topic
		if err := rows.Scan(&t.ID, &t.Name, &t.CreatedAt); err != nil {
			return nil, err
		}
		topics = append(topics, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate subscriptions: %w", err)
	}
	return topics, nil
}

// SetConsumerSubscriptions replaces all subscriptions for a consumer.
// topicNames is a comma-separated list of topic names (can include patterns like "orders.*" or "**").
func (s *Store) SetConsumerSubscriptions(consumerID int64, topicNames string) (err error) {
	var exists bool
	err = s.db.QueryRow(`SELECT 1 FROM consumers WHERE id = ?`, consumerID).Scan(&exists)
	if err == sql.ErrNoRows {
		return ErrConsumerNotFound
	} else if err != nil {
		return fmt.Errorf("failed to check consumer: %w", err)
	}

	// Start transaction
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("failed to rollback subscription transaction: %w", rollbackErr))
		}
	}()

	getTopic := func(name string) (*Topic, error) {
		var t Topic
		row := tx.QueryRow(`SELECT id, name, created_at FROM topics WHERE name = ?`, name)
		err := row.Scan(&t.ID, &t.Name, &t.CreatedAt)
		switch {
		case err == nil:
			return &t, nil
		case err != sql.ErrNoRows:
			return nil, err
		}

		// Topic not found
		if !isPattern(name) {
			return nil, ErrTopicNotFound
		}

		// Create pattern topic
		res, err := tx.Exec(`INSERT INTO topics (name, created_at) VALUES (?, ?)`,
			name, time.Now())
		if err != nil {
			return nil, fmt.Errorf("failed to create topic %s: %w", name, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("failed to get topic id for %s: %w", name, err)
		}
		return &Topic{ID: id, Name: name}, nil
	}

	// Clear existing subscriptions
	if _, err := tx.Exec(`DELETE FROM topic_subscriptions WHERE consumer_id = ?`, consumerID); err != nil {
		return fmt.Errorf("failed to clear subscriptions: %w", err)
	}

	// Add new subscriptions
	if topicNames != "" {
		for _, name := range strings.Split(topicNames, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if !ValidTopicName(name) {
				return ErrInvalidTopic
			}

			topic, err := getTopic(name)
			if err != nil {
				return err
			}

			// Create subscription
			if _, err := tx.Exec(`INSERT OR IGNORE INTO topic_subscriptions (consumer_id, topic_id, created_at) VALUES (?, ?, ?)`,
				consumerID, topic.ID, time.Now()); err != nil {
				return fmt.Errorf("failed to add subscription: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit subscription transaction: %w", err)
	}
	return nil
}

// Pattern Matching

// MatchTopic checks if a webhook topic name matches a subscription pattern.
// Patterns:
//   - "**" matches everything (subscribe to all)
//   - "orders.*" matches "orders.created" but not "orders.eu.created"
//   - "orders.**" matches "orders.created", "orders.eu.created", "orders.eu.paris.created"
//   - "*.created" matches "orders.created", "payments.created"
//   - Exact match: "orders.created" matches "orders.created" only
func MatchTopic(pattern, topicName string) bool {
	// Special case: "**" matches everything
	if pattern == "**" {
		return true
	}

	// Exact match
	if pattern == topicName {
		return true
	}

	// No wildcards = must be exact match (already checked above)
	if !strings.Contains(pattern, "*") {
		return false
	}

	return matchGlob(pattern, topicName)
}

// matchGlob performs glob-style pattern matching.
// "*" matches any sequence of non-dot characters (single level)
// "**" matches any sequence of characters including dots (multi-level)
func matchGlob(pattern, name string) bool {
	// Convert glob pattern to segments for matching
	patternParts := strings.Split(pattern, ".")
	nameParts := strings.Split(name, ".")

	return matchParts(patternParts, nameParts)
}

// matchParts recursively matches pattern parts against name parts.
func matchParts(pattern, name []string) bool {
	pi, ni := 0, 0

	for pi < len(pattern) {
		if pattern[pi] == "**" {
			// "**" can match zero or more segments
			// Try matching the rest of the pattern against remaining name parts
			for ni <= len(name) {
				if matchParts(pattern[pi+1:], name[ni:]) {
					return true
				}
				ni++
			}
			return false
		}

		if ni >= len(name) {
			// Name exhausted but pattern remains
			return false
		}

		if pattern[pi] == "*" {
			// "*" matches exactly one segment (any value)
			pi++
			ni++
		} else if pattern[pi] == name[ni] {
			// Exact segment match
			pi++
			ni++
		} else {
			// No match
			return false
		}
	}

	// Both must be exhausted for a full match
	return pi == len(pattern) && ni == len(name)
}

// TopicIsAllowed checks if a requested topic is covered by an allowed subscription pattern.
func TopicIsAllowed(requested, allowed string) bool {
	if allowed == "**" {
		return true
	}
	if requested == allowed {
		return true
	}

	// If requested is an exact topic, we just use MatchTopic
	if !strings.Contains(requested, "*") {
		return MatchTopic(allowed, requested)
	}

	// Complex case: both contain wildcards, and they aren't identical.
	// For simplicity, handle the common 'prefix.**' case.
	// E.g., allowed="orders.**", requested="orders.*" or requested="orders.eu.*"
	if strings.HasSuffix(allowed, ".**") {
		prefix := strings.TrimSuffix(allowed, ".**")
		// if requested starts with "prefix.", it's a subset
		if strings.HasPrefix(requested, prefix+".") {
			return true
		}
	}

	return false
}
