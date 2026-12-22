# Hooklet E2E and Integration Tests

| Suite | What it tests | Command |
|---|---|---|
| `test/e2e/smoke` | Core contracts of the service, in seconds | `just test-smoke` |
| `test/e2e/heavy` | Slower scenarios: retention, pings, auth timeout | `just test-heavy` |
| `test/integration` | The RabbitMQ client alone, without the service | `just test-integration` |

All of them need Docker, and CI runs them on every pull request. Unit tests live next to the code and run without Docker (`just test`).

## E2E architecture

The end-to-end tests validate the product as a whole: they build and run the real binaries, drive real infrastructure, and assert real observable behavior. No internal packages are imported except `hooklet/internal/api` for shared constants.

### Black-box approach

Tests operate exclusively through the three external interfaces that real operators and clients use:

- **HTTP** — webhook publishing (`POST /webhook/{hash}`) and status (`GET /api/status`)
- **WebSocket** — consumer connections (`GET /ws?topics=...`) with token auth
- **CLI binary** — admin operations (`webhook create`, `consumer create`, etc.) via TCP or Unix socket

### Harness lifecycle

Each package (`smoke`, `heavy`) starts one RabbitMQ container in its `TestMain` with [Testcontainers](https://golang.testcontainers.org/), and removes it at the end. If the test process is killed, Testcontainers' cleanup container (Ryuk) removes it.

Each test then calls `harness.New(t, harness.WithRabbitURL(sharedRabbitURL))` which does the following, in order:

1. Builds the `service` and `cli` binaries once per test package (cached via `sync.Once`)
2. Picks a free TCP port for the service
3. Creates an isolated temp directory for the DB file and socket path
4. Starts the `service` binary with isolated env vars pointing at the temp DB and the shared RabbitMQ
5. Polls `GET /api/status` until RabbitMQ is reported as connected
6. Registers a `t.Cleanup` that kills the service and removes the temp dir

Every test has its own service instance, database and socket file. Only RabbitMQ is shared within a package.

### Admin transports

The harness exposes four CLI helpers, covering each transport and its failure cases:

| Helper | Transport | Auth |
|---|---|---|
| `h.CLI(args...)` | TCP (`HOOKLET_HOST=127.0.0.1`) | Bearer token |
| `h.CLISocket(args...)` | Unix socket | None — implicitly trusted |
| `h.CLITCPNoToken(args...)` | TCP | None — used to assert rejection |
| `h.CLITCPWrongToken(args...)` | TCP | Wrong token — used to assert rejection |

---

## Directory layout

```
test/
├── integration/
│   └── queue_test.go               RabbitMQ client against a real broker
└── e2e/
    ├── internal/
    │   └── harness/
    │       └── harness.go          Lifecycle, CLI/HTTP/WS helpers, assertion helpers
    ├── smoke/                      Fast tests (seconds)
    │   ├── admin_test.go           Admin transports + /api/status
    │   ├── consumer_addr_test.go   HTTPS/WSS through a TLS proxy, dedicated consumer address
    │   ├── signature_test.go       Exact body and headers, provider signature check
    │   ├── webhook_test.go         Strict registration, 503, producer auth
    │   ├── ws_ack_test.go          Client acks: ordering and redelivery
    │   └── ws_test.go              Happy path delivery + WS auth rejections (quick)
    └── heavy/                      Slower tests
        ├── retention_test.go       Offline queue retention + single active connection
        ├── ws_auth_test.go         Exhaustive WS auth negative cases (includes timeout)
        ├── ws_ping_test.go         Unresponsive clients are disconnected
        ├── tokens_test.go          Webhook set-token/clear-token + consumer regen-token
        └── wildcard_test.go        Wildcard subscription authorization matrix
```

---

## Prerequisites

- Go (any version that builds the module)
- Docker

No local RabbitMQ installation is needed. Testcontainers manages the containers.

---

## How to run

```bash
# Everything, unit tests included
just test-all

# Smoke suite only (fast)
go test -v ./test/e2e/smoke -count=1

# Heavy suite (slower)
go test -v ./test/e2e/heavy -count=1 -timeout 10m

# Single test
go test -v ./test/e2e/smoke -run TestWebhookDeliveryHappyPath -count=1

# Integration tests (RabbitMQ client)
go test -v ./test/integration -count=1

# Full e2e (both suites)
go test -v ./test/e2e/... -count=1 -timeout 15m
```

`-count=1` is required to bypass Go's test result cache.

---

## Smoke tests (`test/e2e/smoke`)

Fast tests that lock in the core product contracts. Every test here must pass before a PR can merge.

### `admin_test.go`

#### `TestStatusEndpoint`
Verifies that `/api/status` returns `200 OK` with `status: ok` and `rabbitmq: connected`.

#### `TestAdminTransports`
Verifies all admin access paths in a single harness instance:

| Sub-test | What is verified |
|---|---|
| `socket_create_and_list` | CLI via Unix socket (no token) creates and lists a webhook |
| `tcp_with_token` | CLI via TCP with valid token creates webhook and consumer |
| `tcp_no_token_rejected` | CLI via TCP without token exits non-zero |
| `tcp_wrong_token_rejected` | CLI via TCP with wrong token exits non-zero |
| `direct_http_no_header_rejected` | Raw `GET /admin/webhooks` without `Authorization` → `401` |

---

### `webhook_test.go`

#### `TestWebhookStrictRegistration`
Publishing to an unknown hash returns `404 Not Found`. Locks the "secure by default" rule.

#### `TestWebhookWithoutConsumerReturns503`
A registered webhook whose topic has no consumer queue returns `503 Service Unavailable`.

#### `TestProtectedWebhookProducerAuth`
Webhooks created with `--with-token` enforce producer authentication:

| Step | Expected |
|---|---|
| POST without token | `401` |
| POST with wrong token | `401` |
| POST with correct token | `202`, message delivered to WS |

---

### `signature_test.go`

#### `TestWebhookSignature`
The consumer recomputes the provider's HMAC from the received body (indented JSON, form, empty, binary) and matches it with the forwarded signature header. Credentials (`X-Hooklet-Token`, `Authorization`, `Proxy-Authorization`, `Cookie`) are never forwarded.

---

### `consumer_addr_test.go`

#### `TestTLSProxy`
HTTPS publishing and WSS delivery through a TLS reverse proxy, with consumers on the main port and on `HOOKLET_CONSUMER_ADDR`. With a dedicated address, `/ws` is not served on the main port and nothing else is served on the consumer one.

---

### `ws_test.go`

#### `TestWebhookDeliveryHappyPath`
Full end-to-end delivery: `webhook create` → `consumer create` → WS connect → auth → `POST /webhook` → WebSocket receives matching payload.

#### `TestWebSocketAuthRejections`
Quick negative auth cases:

| Sub-test | What is verified |
|---|---|
| `invalid_token` | Unknown token → `auth_failed` |
| `malformed_auth_message` | Missing `type` field → `auth_failed` |

---

### `ws_ack_test.go`

#### `TestWebhookClientAck`
With `ack=true`, the next message waits for the ack of the current one. Unacknowledged messages are redelivered on reconnection, acknowledged ones are not.

---

## Heavy tests (`test/e2e/heavy`)

Correct and important tests that take longer to run (auth timeout, pings, reconnections).

### `retention_test.go`

#### `TestOfflineQueueRetention`
Consumer disconnects → message published offline → consumer reconnects → retained message delivered.

#### `TestSingleActiveConnectionPerConsumer`
Reconnecting with the same consumer token kicks the previous connection with a `{"type":"kicked"}` message.

---

### `ws_auth_test.go`

#### `TestWSAuthNegativeCases`
Exhaustive matrix of WebSocket auth failures:

| Sub-test | Scenario |
|---|---|
| `missing_type` | JSON body without `type` field |
| `empty_token` | `type: auth` but `token: ""` |
| `wrong_type_value` | `type: subscribe` instead of `auth` |
| `unknown_token` | Valid structure, token not in DB |
| `auth_timeout` | No auth message sent — server closes after the timeout, set to 1s here |

---

### `ws_ping_test.go`

#### `TestWSPing`
With and without client acks, a client that answers pings stays connected and one that does not is disconnected.

---

### `tokens_test.go`

#### `TestWebhookTokenLifecycle`
`webhook set-token` enables producer auth; `webhook clear-token` removes it. Verifies the before/during/after states with real HTTP calls.

#### `TestConsumerTokenRegeneration`
`consumer regen-token` invalidates the old token and generates a new one. Old token → WS auth rejected; new token → auth OK.

---

### `wildcard_test.go`

#### `TestWildcardSubscriptionRules`
Consumer subscribed to `orders.*`. Table-driven authorization matrix:

| Requested topic | Expected |
|---|---|
| `orders.created` | `auth_ok` (single level match) |
| `orders.eu.created` | `auth_failed` (two levels, no match) |
| `orders.*` | `auth_ok` (exact subscription string) |
| `orders.**` | `auth_failed` (not subscribed to this pattern) |

#### `TestGlobalWildcardSubscriber`
Consumer subscribed to `**` is authorized for any topic including multi-topic connections.

---

## Integration tests (`test/integration`)

These call `internal/queue` directly, without the service, against a RabbitMQ container started by Testcontainers. They cover what is hard to trigger from the outside.

| Test | What is verified |
|---|---|
| `TestNewClient_Unreachable` | Connecting to an unreachable broker returns an error |
| `TestPublish_NoRoute` | Publishing without any bound queue returns `ErrNoRoute` |
| `TestPublish_Concurrent` | Publishers sharing pooled channels each get their own result |
| `TestSubscribe_Patterns` | `*` and `**` are routed as documented |
| `TestSubscribe_OverlappingTopics` | Overlapping subscriptions deliver a message once |
| `TestSubscribe_Prefetch` | The next message waits for the ack of the current one |
| `TestSubscribe_RedeliversUnacked` | Unacknowledged messages come back on the next subscription |
| `TestMessageTTL` | Offline messages are kept before the TTL and dropped after |
| `TestQueueExpiry` | A queue is removed once unused, never while in use |
| `TestReconnect` | The client survives a broker outage without losing stored messages |
| `TestClose` | `Close` ends subscriptions, blocks publishing and can be called twice |
