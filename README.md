# 🪝 Hooklet

> Un relais de webhooks léger : recevez des webhooks sur un VPS public et streamez-les vers vos applications internes via WebSocket.

```text
[Stripe/GitHub] ──POST──▶ [Hooklet VPS] ══WebSocket══▶ [App interne (NAT)]
```

Pas besoin d'ouvrir de ports entrants sur vos applications ni d'utiliser ngrok.

- **⚡ Temps réel** via WebSocket
- **📡 Multi-topics** sur une seule connexion (`orders.*`, `**`)
- **🐰 Fiable** : file d'attente RabbitMQ (rétention des messages en cas de déconnexion) et acks client
- **🔒 Sécurisé** : authentification par token, URLs de webhooks hashées

---

## 🚀 Démarrage rapide

### 1. Lancement

```bash
# Lancer RabbitMQ
docker compose up -d rabbitmq

# Compiler (Go 1.26+)
go build -o hooklet ./cmd/service
go build -o hooklet-cli ./cmd/cli

# Démarrer le serveur
./hooklet
```

Ou tout en Docker (port `8080`, données dans le volume `hooklet_data`) :

```bash
docker compose up -d
docker compose exec hooklet cli webhook list  # remplace ./hooklet-cli
```

### 2. Créer un Webhook (Producteur)

```bash
# L'option --with-token sécurise la réception (optionnel)
./hooklet-cli webhook create stripe-payments --with-token
```
L'API retournera une URL hashée (`/webhook/a1b2c3...`) et un token secret.  
Pour publier un événement, le fournisseur (Stripe, etc.) devra faire un POST sur cette URL (avec le header `X-Hooklet-Token: <token>` si activé).

Hooklet répond `202` si le message est mis en file, et `503` si aucune file de consommateur n'existe pour ce webhook (aucun consommateur abonné ne s'est connecté, ou pas depuis `HOOKLET_QUEUE_EXPIRY`) ou si RabbitMQ est indisponible : le fournisseur réessaiera plus tard. Un consommateur momentanément déconnecté ne provoque pas de `503` : sa file garde les messages pour lui.

### 3. Créer un Consommateur (Client WebSocket)

```bash
./hooklet-cli consumer create my-app --subscriptions=stripe-payments
```
Un token vous sera retourné pour l'authentification WebSocket.

### 4. Écouter les Webhooks

Connectez-vous en WebSocket avec le header `Authorization: Bearer <token>` :
`ws://localhost:8080/ws?topics=stripe-payments&ack=true`

Les messages reçus auront ce format :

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

Hooklet transmet la requête du fournisseur sans l'interpréter :

- `body` est le corps reçu, en texte, à l'octet près : à vous de le décoder selon son format (`JSON.parse(event.body)` pour du JSON). S'il n'est pas de l'UTF-8 valide (contenu binaire), il est remplacé par `body_base64`.
- `headers` contient les headers d'origine, avec des noms en minuscules. `X-Hooklet-Token`, `Authorization`, `Proxy-Authorization` et `Cookie` ne sont jamais transmis.

Une fois encodé, le corps peut grossir (guillemets et retours à la ligne échappés) : autorisez des messages de 4 Mio côté client si vous gardez `HOOKLET_MAX_BODY_BYTES` par défaut.

#### Vérifier la signature du fournisseur

Calculez la signature sur `body` **avant** de le décoder. Exemple pour GitHub en Node.js :

```javascript
const expected = 'sha256=' + crypto.createHmac('sha256', secret).update(event.body).digest('hex');
const received = event.headers['x-hub-signature-256'] ?? '';
const valid = received.length === expected.length &&
    crypto.timingSafeEqual(Buffer.from(received), Buffer.from(expected));
```

Pour Stripe, passez `event.body` et `event.headers['stripe-signature']` à `stripe.webhooks.constructEvent`. Sa tolérance est de 5 minutes par défaut : augmentez-la si vos messages peuvent attendre plus longtemps en file.

### 5. Confirmer la réception (recommandé)

Avec `ack=true`, confirmez chaque message **après l'avoir traité** :

```json
{ "type": "ack", "id": "K7Q2ZP4M6XWJ3BNRV5TCYHDA2E" }
```

- Hooklet envoie le message suivant seulement après l'ack du précédent.
- Sans ack avant la déconnexion, le message est renvoyé à la reconnexion (dans la limite de `HOOKLET_MESSAGE_TTL`).
- Un message peut donc arriver deux fois : ne retraitez pas un `id` déjà vu, mais renvoyez quand même son ack.

> ⚠️ Sans `ack=true`, un message est considéré comme livré dès qu'il est envoyé sur le réseau : il peut être perdu si la connexion coupe ou si votre application plante. N'envoyez pas d'ack dans ce mode, la connexion serait fermée.

Hooklet envoie aussi un ping régulier et ferme la connexion si le client ne répond pas. Les bibliothèques WebSocket répondent toutes seules, mais certaines (comme `coder/websocket` en Go) seulement pendant une lecture : si un traitement peut dépasser `HOOKLET_WS_PING_INTERVAL`, continuez à lire en parallèle.

---

## 📖 Exemples de Clients WebSocket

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
conn.SetReadLimit(4 << 20) // 32 Ko par défaut, trop peu pour les gros webhooks

for {
    var event struct {
        Type    string            `json:"type"`
        ID      string            `json:"id"`
        Headers map[string]string `json:"headers"`
        Body    string            `json:"body"`
    }
    if err := wsjson.Read(ctx, conn, &event); err != nil { // coder/websocket/wsjson
        return err // déconnecté : à vous de vous reconnecter
    }
    if event.Type != "webhook" {
        continue // auth_ok, kicked...
    }
    // ... traiter event.Body, puis confirmer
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

    console.log('Webhook:', event.body); // traiter, puis confirmer
    ws.send(JSON.stringify({ type: 'ack', id: event.id }));
});
```
> En JS côté navigateur (où les headers custom sont interdits), envoyez l'auth au premier message :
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

            print(event["body"])  # traiter, puis confirmer
            await ws.send(json.dumps({"type": "ack", "id": event["id"]}))

asyncio.run(listen())
```
</details>

---

## 🛠️ Commandes CLI

Le CLI communique avec le service via un socket Unix local.

```bash
# Webhooks (Sources)
hooklet-cli webhook create <name> [--with-token]
hooklet-cli webhook list
hooklet-cli webhook delete <id>
hooklet-cli webhook set-token <id>    # (Re)Génère le token de publication
hooklet-cli webhook clear-token <id>  # Supprime l'authentification

# Consommateurs (Clients)
hooklet-cli consumer create <name> [--subscriptions=topic1,topic2]
hooklet-cli consumer list
hooklet-cli consumer delete <id>
hooklet-cli consumer regen-token <id>

# Abonnements (Patterns acceptés : exact, 'topic.*', '**')
hooklet-cli consumer subscribe <id> --topic=<pattern>
hooklet-cli consumer unsubscribe <id> --topic=<pattern>
hooklet-cli consumer set-subs <id> --subscriptions=<patterns>

# Supervision
hooklet-cli status
```

---

## ⚙️ Configuration

| Variable d'environnement | Défaut | Description |
|-------------------------|---------|-------------|
| `PORT` | `8080` | Port HTTP |
| `HOOKLET_CONSUMER_ADDR` | — | Adresse réservée aux consommateurs (ex : `10.0.2.1:8081`). `/ws` n'est alors plus servi sur `PORT` |
| `RABBITMQ_URL` | | URL complète (écrase les variables HOST/PORT/USER/PASS) |
| `RABBITMQ_HOST` / `PORT` | `localhost` / `5672` | Identifiants RabbitMQ |
| `RABBITMQ_USER` / `PASS` | `guest` / `guest` | Identifiants RabbitMQ |
| `HOOKLET_DB_PATH` | `./hooklet.db` | Chemin base SQLite |
| `HOOKLET_ADMIN_TOKEN` | — | Requis pour l'admin distante |
| `HOOKLET_MESSAGE_TTL` | `300000` | Rétention des messages en ms (5 min) |
| `HOOKLET_QUEUE_EXPIRY` | `3600000` | Expiration des files inactives (1h) |
| `HOOKLET_MAX_BODY_BYTES`| `1048576` | Taille max d'un webhook entrant (1 MB) |
| `HOOKLET_WS_ORIGINS` | — | Liste d'origines autorisées (CORS) (ex: `https://app.com`) |
| `HOOKLET_WS_PING_INTERVAL` | `30` | Intervalle des pings et délai de réponse max, en secondes (`0` = désactivé) |
| `HOOKLET_LOG_LEVEL` | `info` | Niveau de log (`debug`, `info`, `warn`, `error`) |

---

## 🏗️ Architecture

```mermaid
flowchart LR
    Stripe -->|POST /webhook/hash| Hooklet
    Hooklet -->|publish| RabbitMQ[("RabbitMQ\n1 file / consommateur")]
    RabbitMQ -->|consume| Hooklet
    Hooklet <--> SQLite[(SQLite)]
    Hooklet <-.->|WebSocket| App1[App Interne 1]
    Hooklet <-.->|WebSocket| App2[App Interne 2]
```

- Chaque consommateur possède **une file RabbitMQ dédiée** par ensemble de topics (`hooklet-ws-<nom>-<id>-<hash des topics>`).
- S'il se déconnecte, les messages s'accumulent (jusqu'à `HOOKLET_MESSAGE_TTL`) et lui sont envoyés à sa reconnexion avec les mêmes topics. Changer de topics démarre une nouvelle file. Une file sans connexion pendant `HOOKLET_QUEUE_EXPIRY` est supprimée.
- Une seule connexion WebSocket active par consommateur est autorisée (la nouvelle remplace l'ancienne).

---

## 🔒 Production

1. **Proxy Inversé & TLS obligatoire** : Placez Nginx, Traefik ou Caddy devant Hooklet pour chiffrer le trafic en `HTTPS/WSS`.
2. **Ne logguez pas les tokens** : Configurez votre proxy pour exclure l'entête HTTP `Authorization` de vos logs d'accès.
3. **Administration à distance** : Protégez vos appels CLI distants avec `export HOOKLET_ADMIN_TOKEN=secret`.

### Séparer webhooks et consommateurs

Pour recevoir les webhooks depuis Internet et n'accepter les consommateurs que sur un réseau privé (WireGuard par exemple), définissez `HOOKLET_CONSUMER_ADDR` :

```bash
HOOKLET_CONSUMER_ADDR=10.0.2.1:8081 ./hooklet
```

- `/ws` est servi uniquement sur cette adresse ; `/webhook/`, `/admin/` et `/api/status` restent sur `PORT`, qui écoute toujours sur toutes les interfaces.
- L'adresse doit exister au démarrage (interface WireGuard montée), sinon Hooklet refuse de démarrer.
- **HTTPS** : le proxy TLS continue de pointer vers `PORT`. Bloquez-y `/admin/`.
- **WSS** : WireGuard chiffre déjà le trafic, `ws://10.0.2.1:8081/ws` suffit donc. Pour du `wss://`, utilisez `HOOKLET_CONSUMER_ADDR=127.0.0.1:8081` et faites écouter le proxy sur l'IP WireGuard :

```nginx
server {
    listen 10.0.2.1:443 ssl;
    ssl_certificate     /chemin/fullchain.pem;
    ssl_certificate_key /chemin/privkey.pem;

    location /ws {
        proxy_pass http://127.0.0.1:8081;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

Avec Docker, le conteneur ne voit pas l'interface de l'hôte : utilisez `HOOKLET_CONSUMER_ADDR=:8081` et publiez `"10.0.2.1:8081:8081"` (ou `"127.0.0.1:8081:8081"` derrière un proxy).

---

## 📝 TODO

- [ ] Créer des SDK clients qui utilisent systématiquement les acks (reconnexion et doublons gérés), pour des échanges plus propres et moins d'erreurs.
