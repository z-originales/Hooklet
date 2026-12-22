// Package integration tests internal packages against real infrastructure.
//
// It lives outside internal/ so that `just test` keeps working without Docker.
//
// Run it:
//
//	go test -v ./test/integration -count=1
package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"hooklet/internal/queue"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

const (
	// rabbitImage matches the RabbitMQ image of the root docker-compose.yml.
	rabbitImage = "rabbitmq:4-alpine"

	waitTimeout = 15 * time.Second
	// silence is how long we wait before concluding that no message is coming.
	silence = 500 * time.Millisecond
)

// longLived keeps messages and queues around for longer than any test.
var longLived = queue.Config{MessageTTL: 60_000, QueueExpiry: 120_000}

var (
	rabbit    *rabbitmq.RabbitMQContainer
	rabbitURL string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()

	container, err := rabbitmq.Run(ctx, rabbitImage)
	defer func() {
		if err := testcontainers.TerminateContainer(container); err != nil {
			fmt.Fprintf(os.Stderr, "terminate RabbitMQ: %v\n", err)
		}
	}()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start RabbitMQ: %v\n", err)
		return 1
	}

	rabbit = container
	rabbitURL, err = container.AmqpURL(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "RabbitMQ URL: %v\n", err)
		return 1
	}
	return m.Run()
}

func TestNewClient_Unreachable(t *testing.T) {
	client, err := queue.NewClient("amqp://guest:guest@127.0.0.1:1", longLived)
	if err == nil {
		client.Close()
		t.Fatal("expected an error when RabbitMQ is unreachable")
	}
}

func TestPublish_NoRoute(t *testing.T) {
	client := newClient(t, longLived)

	if err := publish(client, "noroute.topic", "x"); !errors.Is(err, queue.ErrNoRoute) {
		t.Fatalf("expected ErrNoRoute, got %v", err)
	}
}

func TestSubscribe_Patterns(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		topic   string
		want    bool
	}{
		{"exact match", "pat.created", "pat.created", true},
		{"exact mismatch", "pat.created", "pat.updated", false},
		{"star matches one level", "pat.*", "pat.created", true},
		{"star rejects two levels", "pat.*", "pat.eu.created", false},
		{"double star matches one level", "pat.**", "pat.created", true},
		{"double star matches two levels", "pat.**", "pat.eu.created", true},
		{"double star matches parent", "pat.**", "pat", true},
		{"double star rejects other root", "pat.**", "other.created", false},
		{"global matches everything", "**", "other.eu.created", true},
	}

	client := newClient(t, longLived)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			consumer := fmt.Sprintf("patterns-%d", i)
			deleteQueueAfter(t, consumer)
			msgs, _ := subscribe(t, client, consumer, 0, tt.pattern)

			err := publish(client, tt.topic, tt.name)
			if !tt.want {
				if !errors.Is(err, queue.ErrNoRoute) {
					t.Fatalf("expected ErrNoRoute, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("publish: %v", err)
			}
			expectMessage(t, msgs, tt.name)
		})
	}
}

// Overlapping subscriptions must not deliver the same message twice.
func TestSubscribe_OverlappingTopics(t *testing.T) {
	client := newClient(t, longLived)
	deleteQueueAfter(t, "overlap")
	msgs, _ := subscribe(t, client, "overlap", 0, "overlap.created", "overlap.*", "overlap.**")

	if err := publish(client, "overlap.created", "once"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	expectMessage(t, msgs, "once")
	expectSilence(t, msgs)
}

func TestSubscribe_Prefetch(t *testing.T) {
	client := newClient(t, longLived)
	deleteQueueAfter(t, "prefetch")
	msgs, _ := subscribe(t, client, "prefetch", 1, "prefetch.topic")

	for _, body := range []string{"first", "second"} {
		if err := publish(client, "prefetch.topic", body); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	first := receive(t, msgs)
	if string(first.Body) != "first" {
		t.Fatalf("expected first, got %q", first.Body)
	}
	expectSilence(t, msgs)

	if err := first.Ack(false); err != nil {
		t.Fatalf("ack: %v", err)
	}
	expectMessage(t, msgs, "second")
}

func TestSubscribe_RedeliversUnacked(t *testing.T) {
	client := newClient(t, longLived)
	deleteQueueAfter(t, "redelivery")

	msgs, cancel := subscribe(t, client, "redelivery", 1, "redelivery.topic")
	if err := publish(client, "redelivery.topic", "again"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	receive(t, msgs) // never acknowledged
	cancel()

	msgs, _ = subscribe(t, client, "redelivery", 1, "redelivery.topic")
	msg := receive(t, msgs)
	if string(msg.Body) != "again" || !msg.Redelivered {
		t.Fatalf("expected a redelivery of %q, got %q (redelivered=%v)", "again", msg.Body, msg.Redelivered)
	}
}

func TestMessageTTL(t *testing.T) {
	tests := []struct {
		name string
		ttl  int
		want bool
	}{
		{"kept before the TTL", 60_000, true},
		{"dropped after the TTL", 300, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newClient(t, queue.Config{MessageTTL: tt.ttl, QueueExpiry: 120_000})
			consumer := fmt.Sprintf("ttl-%d", i)
			deleteQueueAfter(t, consumer)

			msgs, cancel := subscribe(t, client, consumer, 0, consumer)
			cancel()
			waitClosed(t, msgs)

			if err := publish(client, consumer, "offline"); err != nil {
				t.Fatalf("publish: %v", err)
			}
			time.Sleep(time.Second)

			msgs, _ = subscribe(t, client, consumer, 0, consumer)
			if tt.want {
				expectMessage(t, msgs, "offline")
			} else {
				expectSilence(t, msgs)
			}
		})
	}
}

func TestQueueExpiry(t *testing.T) {
	client := newClient(t, queue.Config{MessageTTL: 500, QueueExpiry: 1000})
	_, cancel := subscribe(t, client, "expiry", 0, "expiry.topic")

	// A queue in use must outlive its expiry.
	time.Sleep(2 * time.Second)
	if err := publish(client, "expiry.topic", "x"); err != nil {
		t.Fatalf("publish while subscribed: %v", err)
	}

	cancel()
	eventually(t, "the unused queue to expire", func() bool {
		return errors.Is(publish(client, "expiry.topic", "x"), queue.ErrNoRoute)
	})
}

// Channels are pooled and shared by publishers: an unroutable message must
// only be reported to the publisher that sent it.
func TestPublish_Concurrent(t *testing.T) {
	client := newClient(t, longLived)
	deleteQueueAfter(t, "concurrent")
	msgs, _ := subscribe(t, client, "concurrent", 0, "concurrent.routed")

	const publishers = 200 // well above the pool size
	errs := make([]error, publishers)
	var wg sync.WaitGroup
	for i := range publishers {
		wg.Go(func() {
			topic := "concurrent.routed"
			if i%2 == 1 {
				topic = "concurrent.unrouted"
			}
			errs[i] = publish(client, topic, fmt.Sprint(i))
		})
	}

	received := map[string]bool{}
	for range publishers / 2 {
		received[string(receive(t, msgs).Body)] = true
	}
	wg.Wait()

	for i, err := range errs {
		if i%2 == 1 {
			if !errors.Is(err, queue.ErrNoRoute) {
				t.Errorf("publisher %d: expected ErrNoRoute, got %v", i, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("publisher %d: %v", i, err)
		}
		if !received[fmt.Sprint(i)] {
			t.Errorf("message %d was not delivered", i)
		}
	}
}

// Stops the broker and starts it again: the client must report the outage,
// reconnect on its own, and find the messages stored before the outage.
func TestReconnect(t *testing.T) {
	client := newClient(t, longLived)
	deleteQueueAfter(t, "reconnect")
	msgs, _ := subscribe(t, client, "reconnect", 1, "reconnect.topic")

	if err := publish(client, "reconnect.topic", "before"); err != nil {
		t.Fatalf("publish before the outage: %v", err)
	}
	receive(t, msgs) // never acknowledged

	// Unlike a container restart, stop_app keeps the mapped port unchanged.
	rabbitmqctl(t, "stop_app")
	t.Cleanup(func() { rabbitmqctl(t, "start_app") }) // no-op when already started

	waitClosed(t, msgs)
	eventually(t, "the client to notice the outage", func() bool { return !client.IsConnected() })
	if err := publish(client, "reconnect.topic", "lost"); err == nil {
		t.Fatal("expected publish to fail during the outage")
	}
	if _, err := client.Subscribe(t.Context(), "reconnect", []string{"reconnect.topic"}, 1); err == nil {
		t.Fatal("expected subscribe to fail during the outage")
	}

	rabbitmqctl(t, "start_app")
	eventually(t, "the client to reconnect", client.IsConnected)

	msgs, _ = subscribe(t, client, "reconnect", 0, "reconnect.topic")
	expectMessage(t, msgs, "before")
	if err := publish(client, "reconnect.topic", "after"); err != nil {
		t.Fatalf("publish after the outage: %v", err)
	}
	expectMessage(t, msgs, "after")
}

func TestClose(t *testing.T) {
	client := newClient(t, longLived)
	deleteQueueAfter(t, "close")
	msgs, _ := subscribe(t, client, "close", 0, "close.topic")

	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	waitClosed(t, msgs)
	if client.IsConnected() {
		t.Error("client still connected after Close")
	}
	if err := publish(client, "close.topic", "x"); err == nil {
		t.Error("expected publish to fail after Close")
	}
}

// ─────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────

func newClient(t *testing.T, cfg queue.Config) *queue.Client {
	t.Helper()
	client, err := queue.NewClient(rabbitURL, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func publish(client *queue.Client, topic, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	return client.Publish(ctx, topic, []byte(body))
}

func subscribe(t *testing.T, client *queue.Client, consumer string, prefetch int, topics ...string) (<-chan amqp.Delivery, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	msgs, err := client.Subscribe(ctx, consumer, topics, prefetch)
	if err != nil {
		t.Fatalf("subscribe %s: %v", consumer, err)
	}
	return msgs, cancel
}

func receive(t *testing.T, msgs <-chan amqp.Delivery) amqp.Delivery {
	t.Helper()
	select {
	case msg, ok := <-msgs:
		if !ok {
			t.Fatal("subscription closed while waiting for a message")
		}
		return msg
	case <-time.After(waitTimeout):
		t.Fatal("timed out waiting for a message")
	}
	return amqp.Delivery{}
}

// expectMessage receives one message, checks its body and acknowledges it.
func expectMessage(t *testing.T, msgs <-chan amqp.Delivery, body string) {
	t.Helper()
	msg := receive(t, msgs)
	if string(msg.Body) != body {
		t.Fatalf("expected %q, got %q", body, msg.Body)
	}
	if err := msg.Ack(false); err != nil {
		t.Fatalf("ack: %v", err)
	}
}

func expectSilence(t *testing.T, msgs <-chan amqp.Delivery) {
	t.Helper()
	select {
	case msg, ok := <-msgs:
		if !ok {
			t.Fatal("subscription closed unexpectedly")
		}
		t.Fatalf("unexpected message %q", msg.Body)
	case <-time.After(silence):
	}
}

func waitClosed(t *testing.T, msgs <-chan amqp.Delivery) {
	t.Helper()
	timeout := time.After(waitTimeout)
	for {
		select {
		case _, ok := <-msgs:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for the subscription to close")
		}
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// deleteQueueAfter removes the durable queue of a consumer once the test is
// over, so that its bindings cannot affect other tests.
func deleteQueueAfter(t *testing.T, consumer string) {
	t.Helper()
	t.Cleanup(func() {
		conn, err := amqp.Dial(rabbitURL)
		if err != nil {
			t.Errorf("cleanup: connect: %v", err)
			return
		}
		defer conn.Close()
		ch, err := conn.Channel()
		if err != nil {
			t.Errorf("cleanup: open channel: %v", err)
			return
		}
		if _, err := ch.QueueDelete("hooklet-ws-"+consumer, false, false, false); err != nil {
			t.Errorf("cleanup: delete queue: %v", err)
		}
	})
}

func rabbitmqctl(t *testing.T, args ...string) {
	t.Helper()
	code, out, err := rabbit.Exec(context.Background(), append([]string{"rabbitmqctl"}, args...))
	if err != nil {
		t.Fatalf("rabbitmqctl %v: %v", args, err)
	}
	if code != 0 {
		output, _ := io.ReadAll(out)
		t.Fatalf("rabbitmqctl %v: exit code %d: %s", args, code, output)
	}
}
