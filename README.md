# 🪝 Hooklet

**English** | [Français](README.fr.md)

> A lightweight, self-hosted webhook relay: receive webhooks on a public VPS and stream them to your internal applications over WebSocket.

```text
[Stripe/GitHub] ──POST──▶ [Hooklet VPS] ══WebSocket══▶ [Internal app (NAT)]
```

No need to open inbound ports on your applications or to use ngrok.

- **⚡ Real-time** over WebSocket
- **📡 Multi-topic** on a single connection (`orders.*`, `**`)
- **🐰 Reliable**: RabbitMQ queues (messages are kept while a client is disconnected) and client acks
- **🔒 Secure**: token authentication, hashed webhook URLs

---

## 🚀 Quick start

### 1. Start Hooklet

```bash
git clone https://github.com/z-originales/Hooklet.git && cd Hooklet
docker compose up -d
```

Hooklet listens on port `8080` and stores its data in the `hooklet_data` volume. For other methods, see [Installation without Docker](#-installation-without-docker).

### 2. Create a webhook

```bash
docker compose exec hooklet cli webhook create stripe-payments
```

The command prints the publish URL (`/webhook/a1b2c3...`). Keep it secret: anyone who knows it can publish.

### 3. Create a consumer

```bash
docker compose exec hooklet cli consumer create my-app --subscriptions=stripe-payments
```

The command prints the consumer token, **only once**.

### 4. Try it

First connect a consumer, for example with `wscat`:

```bash
npx wscat -c "ws://localhost:8080/ws?topics=stripe-payments" -H "Authorization: Bearer <token>"
```

Then publish from another terminal:

```bash
curl -i -X POST http://localhost:8080/webhook/<hash> -d '{"event":"payment.succeeded"}'
```

`curl` gets a `202` and the message appears in `wscat`. All that's left is to give the public URL `https://your-domain/webhook/<hash>` to your provider.

---

## 📤 Publishing a webhook

Send a `POST` to `/webhook/<hash>`. The body can be JSON or any other content.

| Response | Meaning |
|----------|---------|
| `202` | Message queued |
| `401` | Missing or invalid producer token |
| `404` | Unknown webhook |
| `413` | Body larger than `HOOKLET_MAX_BODY_BYTES` |
| `503` | No consumer queue, or RabbitMQ unavailable: retry later |

A temporarily disconnected consumer does not cause a `503`: its queue keeps the messages. The error occurs if it has never connected, or not since `HOOKLET_QUEUE_EXPIRY`.

### Producer token (optional)

With `webhook create <name> --with-token`, the producer must also send the `X-Hooklet-Token: <token>` header. Use this only for producers you control: Stripe and GitHub do not let you add this header. For them, keep the URL secret and [verify their signature](#verifying-the-provider-signature) in your application.

---

## 📥 Receiving webhooks

Connect to `/ws?topics=<topics>&ack=true` with the `Authorization: Bearer <token>` header.

If you cannot add a header (browsers), send `{"type":"auth","token":"<token>"}` as the first message.

### Topics

A webhook's topic is its name, made of letters, digits, `_` and `-`, with dots separating levels (`orders.eu.created`).

| Pattern | Matches |
|---------|---------|
| `orders.created` | This topic only |
| `orders.*` | A single level: `orders.created`, but not `orders.eu.created` |
| `orders.**` | `orders` and every level below it |
| `**` | All topics |

Separate multiple topics with commas (50 maximum). Each one must be covered by the consumer's subscriptions, otherwise the connection is refused.

### Received messages

```json
{
  "type": "webhook",
  "id": "K7Q2ZP4M6XWJ3BNRV5TCYHDA2E",
  "topic": "stripe-payments",
  "received_at": "2026-03-27T15:12:01.123456Z",
  "source": {
    "webhook_id": 1,
    "webhook_name": "stripe-payments"
  },
  "headers": {
    "content-type": "application/json",
    "stripe-signature": "t=...,v1=..."
  },
  "body": "{\"event\":\"payment.succeeded\"}"
}
```

Hooklet forwards the provider's request without interpreting it:

- `body` is the received body, as text, byte for byte: decode it yourself according to its format (`JSON.parse(event.body)` for JSON). If it is not valid UTF-8 (binary content), it is replaced by `body_base64`.
- `headers` contains the original headers, with lowercase names. `X-Hooklet-Token`, `Authorization`, `Proxy-Authorization` and `Cookie` are never forwarded.

The body can grow once encoded (escaped quotes and newlines): allow 4 MiB messages on the client side if you keep the default `HOOKLET_MAX_BODY_BYTES`.

| Other types | Meaning |
|-------------|---------|
| `auth_ok` | Connection accepted |
| `auth_failed` | Token or topic refused, details in `reason` |
| `kicked` | Connection closed by the server: replaced by a new one (`replaced_by_new_connection`) or permissions changed (`access_revoked`) |

An invalid token sent by header is refused directly with a `401`.

### Verifying the provider signature

Compute the signature over `body` **before** decoding it. Example for GitHub in Node.js:

```javascript
const expected = 'sha256=' + crypto.createHmac('sha256', secret).update(event.body).digest('hex');
const received = event.headers['x-hub-signature-256'] ?? '';
const valid = received.length === expected.length &&
    crypto.timingSafeEqual(Buffer.from(received), Buffer.from(expected));
```

For Stripe, pass `event.body` and `event.headers['stripe-signature']` to `stripe.webhooks.constructEvent`. Its default tolerance is 5 minutes: increase it if your messages may wait longer in the queue.

### Acknowledging messages (recommended)

With `ack=true`, confirm each message **after processing it**:

```json
{ "type": "ack", "id": "K7Q2ZP4M6XWJ3BNRV5TCYHDA2E" }
```

- Hooklet sends the next message only after the previous one is acked.
- If the connection drops before the ack, the message is sent again on reconnection (within the `HOOKLET_MESSAGE_TTL` limit).
- A message can therefore arrive twice: do not reprocess an `id` you have already seen, but do send its ack again.

> ⚠️ Without `ack=true`, a message counts as delivered as soon as it is sent over the network: it can be lost if the connection drops or your application crashes. Do not send acks in this mode, or the connection will be closed.

### Keeping the connection open

Hooklet sends a ping every `HOOKLET_WS_PING_INTERVAL` seconds and closes the connection if there is no reply. WebSocket libraries reply on their own, but some (such as `coder/websocket` in Go) only do so during a read: if processing can take a while, keep reading in parallel.

Reconnecting is up to your application.

---

## 📖 WebSocket client examples

<details>
<summary><b>Go</b></summary>

```go
headers := http.Header{}
headers.Set("Authorization", "Bearer my-app-xxx")

conn, _, err := websocket.Dial(ctx, "ws://localhost:8080/ws?topics=stripe-payments&ack=true", &websocket.DialOptions{
    HTTPHeader: headers,
})
if err != nil {
    return err
}
defer conn.CloseNow()
conn.SetReadLimit(4 << 20) // 32 KB by default, too small for large webhooks

for {
    var event struct {
        Type    string            `json:"type"`
        ID      string            `json:"id"`
        Headers map[string]string `json:"headers"`
        Body    string            `json:"body"`
    }
    if err := wsjson.Read(ctx, conn, &event); err != nil { // coder/websocket/wsjson
        return err // disconnected: reconnecting is up to you
    }
    if event.Type != "webhook" {
        continue // auth_ok, kicked...
    }
    // ... process event.Body, then ack
    if err := wsjson.Write(ctx, conn, map[string]string{"type": "ack", "id": event.ID}); err != nil {
        return err
    }
}
```
</details>

<details>
<summary><b>Node.js</b></summary>

```javascript
const WebSocket = require('ws');

const ws = new WebSocket('ws://localhost:8080/ws?topics=stripe-payments&ack=true', {
    headers: { 'Authorization': 'Bearer my-app-xxx' }
});

ws.on('message', (data) => {
    const event = JSON.parse(data);
    if (event.type !== 'webhook') return; // auth_ok, kicked...

    console.log('Webhook:', event.body); // process, then ack
    ws.send(JSON.stringify({ type: 'ack', id: event.id }));
});
```
> In browser JS (where custom headers are not allowed), send the auth as the first message:
> `ws.onopen = () => ws.send(JSON.stringify({type: 'auth', token: 'my-app-xxx'}));`
</details>

<details>
<summary><b>Python</b></summary>

```python
import asyncio, json, websockets

async def listen():
    async with websockets.connect(
        "ws://localhost:8080/ws?topics=stripe-payments&ack=true",
        max_size=4 * 1024 * 1024,
        additional_headers={"Authorization": "Bearer my-app-xxx"}
    ) as ws:
        async for message in ws:
            event = json.loads(message)
            if event["type"] != "webhook":
                continue  # auth_ok, kicked...

            print(event["body"])  # process, then ack
            await ws.send(json.dumps({"type": "ack", "id": event["id"]}))

asyncio.run(listen())
```
</details>

---

## 🛠️ CLI commands

The CLI talks to the service over a local Unix socket, without a token. With Docker, replace `hooklet-cli` with `docker compose exec hooklet cli`.

```bash
# Webhooks (sources)
hooklet-cli webhook create <name> [--with-token]
hooklet-cli webhook list
hooklet-cli webhook delete <id>
hooklet-cli webhook set-token <id>    # (Re)generate the publish token
hooklet-cli webhook clear-token <id>  # Remove authentication

# Consumers (clients)
hooklet-cli consumer create <name> [--subscriptions=topic1,topic2]
hooklet-cli consumer list
hooklet-cli consumer delete <id>
hooklet-cli consumer regen-token <id>

# Subscriptions (quote the patterns: --topic='orders.*')
hooklet-cli consumer subscribe <id> --topic=<pattern>
hooklet-cli consumer unsubscribe <id> --topic=<pattern>
hooklet-cli consumer set-subs <id> --subscriptions=<patterns>

# Monitoring
hooklet-cli status
```

---

## 📦 Installation without Docker

You need a RabbitMQ server. For a local trial: `docker compose up -d rabbitmq`.

**Binaries**: each [release](https://github.com/z-originales/Hooklet/releases) contains the service (`service-<os>-<arch>`) and the CLI (`cli-<os>-<arch>`) for Linux, macOS and Windows.

**From source** (Go 1.26+):

```bash
go build -o hooklet ./cmd/service
go build -o hooklet-cli ./cmd/cli
./hooklet
```

Run the CLI from the same directory as the service, or give both the socket path with `HOOKLET_SOCKET`.

---

## ⚙️ Configuration

| Environment variable | Default | Description |
|----------------------|---------|-------------|
| `PORT` | `8080` | HTTP port |
| `HOOKLET_CONSUMER_ADDR` | — | Address dedicated to consumers (e.g. `10.0.2.1:8081`). `/ws` is then no longer served on `PORT` |
| `RABBITMQ_URL` | — | Full URL, overrides the next four variables |
| `RABBITMQ_HOST` | `localhost` | RabbitMQ host |
| `RABBITMQ_PORT` | `5672` | RabbitMQ port |
| `RABBITMQ_USER` | `guest` | RabbitMQ user |
| `RABBITMQ_PASS` | `guest` | RabbitMQ password |
| `HOOKLET_DB_PATH` | `./hooklet.db` | SQLite database path |
| `HOOKLET_SOCKET` | `./hooklet.sock` | Admin Unix socket path |
| `HOOKLET_ADMIN_TOKEN` | — | Token for administration over HTTP (disabled if empty) |
| `HOOKLET_MESSAGE_TTL` | `300000` | Message retention, in ms (5 min) |
| `HOOKLET_QUEUE_EXPIRY` | `3600000` | Expiry of unused queues, in ms (1 h). Must be greater than `HOOKLET_MESSAGE_TTL` |
| `HOOKLET_MAX_BODY_BYTES` | `1048576` | Max size of an incoming webhook (1 MB) |
| `HOOKLET_WS_ORIGINS` | — | Allowed WebSocket origins, comma-separated (e.g. `https://app.com`). All if empty |
| `HOOKLET_WS_PING_INTERVAL` | `30` | Ping interval and max reply delay, in seconds (`0` = disabled) |
| `HOOKLET_LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`) |

<details>
<summary><b>Advanced settings</b></summary>

| Environment variable | Default | Description |
|----------------------|---------|-------------|
| `HOOKLET_HTTP_READ_TIMEOUT` | `15` | Reading an HTTP request, in seconds |
| `HOOKLET_HTTP_READ_HEADER_TIMEOUT` | `10` | Reading HTTP headers, in seconds |
| `HOOKLET_HTTP_WRITE_TIMEOUT` | `15` | Writing an HTTP response, in seconds |
| `HOOKLET_HTTP_IDLE_TIMEOUT` | `60` | Idle HTTP connection, in seconds |
| `HOOKLET_WS_WRITE_TIMEOUT` | `10` | Writing a WebSocket message, in seconds |
| `HOOKLET_WS_AUTH_TIMEOUT` | `10` | Waiting for the authentication message, in seconds |
| `HOOKLET_WS_AUTH_MAX_BYTES` | `8192` | Max size of the authentication message |
| `HOOKLET_ADMIN_DEBUG` | `false` | Opens HTTP administration without a token. Local development only |

</details>

---

## 🏗️ Architecture

```mermaid
flowchart LR
    Stripe -->|POST /webhook/hash| Hooklet
    Hooklet -->|publish| RabbitMQ[("RabbitMQ\n1 queue / consumer")]
    RabbitMQ -->|consume| Hooklet
    Hooklet <--> SQLite[(SQLite)]
    Hooklet <-.->|WebSocket| App1[Internal app 1]
    Hooklet <-.->|WebSocket| App2[Internal app 2]
```

- Each consumer has **a dedicated RabbitMQ queue** per set of topics (`hooklet-ws-<name>-<id>-<topics hash>`).
- If it disconnects, messages accumulate (up to `HOOKLET_MESSAGE_TTL`) and are sent when it reconnects with the same topics. Changing topics starts a new queue. A queue with no connection for `HOOKLET_QUEUE_EXPIRY` is deleted.
- Only one active WebSocket connection per consumer is allowed (a new one replaces the old one).

---

## 🔒 Production

1. **TLS is mandatory**: put Nginx, Traefik or Caddy in front of Hooklet to serve `HTTPS/WSS`.
2. **Do not expose port 8080**: the provided `docker-compose.yml` opens it on all interfaces. If the proxy runs on the same machine, replace it with `"127.0.0.1:8080:8080"`.
3. **Change the RabbitMQ credentials**: set `RABBITMQ_USER` and `RABBITMQ_PASS` in a `.env` file before the first start.
4. **Keep secrets out of the proxy logs**: the `/webhook/...` paths and the `Authorization` and `X-Hooklet-Token` headers.
5. **Monitor the service**: `GET /api/status` reports the state of Hooklet and its RabbitMQ connection (`"rabbitmq": "connected"`).

### Separating webhooks and consumers

To receive webhooks from the Internet while accepting consumers only on a private network (WireGuard for example), set `HOOKLET_CONSUMER_ADDR`:

```bash
HOOKLET_CONSUMER_ADDR=10.0.2.1:8081 ./hooklet
```

- `/ws` is served only on this address; `/webhook/`, `/admin/` and `/api/status` stay on `PORT`, which still listens on all interfaces.
- The address must exist at startup (WireGuard interface up), otherwise Hooklet refuses to start.
- **HTTPS**: the TLS proxy still points to `PORT`. Block `/admin/` there.
- **WSS**: WireGuard already encrypts the traffic, so `ws://10.0.2.1:8081/ws` is enough. For `wss://`, use `HOOKLET_CONSUMER_ADDR=127.0.0.1:8081` and have the proxy listen on the WireGuard IP:

```nginx
server {
    listen 10.0.2.1:443 ssl;
    ssl_certificate     /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;

    location /ws {
        proxy_pass http://127.0.0.1:8081;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

With Docker, the container cannot see the host's interface: use `HOOKLET_CONSUMER_ADDR=:8081` and publish `"10.0.2.1:8081:8081"` (or `"127.0.0.1:8081:8081"` behind a proxy).

### Remote administration

The simplest way is to run the CLI on the server, over SSH. To use it from your own machine, set `HOOKLET_ADMIN_TOKEN` on the service, then go through an SSH tunnel:

```bash
ssh -L 8080:localhost:8080 user@my-vps

# In another terminal
export HOOKLET_HOST=localhost HOOKLET_PORT=8080 HOOKLET_ADMIN_TOKEN=<secret>
hooklet-cli webhook list
```

> ⚠️ The CLI only speaks HTTP. Without a tunnel, the admin token would travel in plaintext.

---

## 🧪 Development

Commands go through [just](https://github.com/casey/just):

```bash
just build       # Build both binaries into bin/
just check       # Format, vet and unit tests
just test-integration  # RabbitMQ client tests (Docker required)
just test-smoke  # Fast e2e tests (Docker required)
just test-heavy  # Long e2e tests (Docker required)
```

See [test/README.md](test/README.md) for details on the e2e tests.

---

## 📝 TODO

- [ ] Create client SDKs that always use acks (with reconnection and duplicates handled), for cleaner exchanges and fewer errors.

---

## 📄 License

[AGPL-3.0](LICENSE)
