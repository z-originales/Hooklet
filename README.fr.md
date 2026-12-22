# 🪝 Hooklet

[English](README.md) | **Français**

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

### 1. Lancer Hooklet

```bash
git clone https://github.com/z-originales/Hooklet.git && cd Hooklet
docker compose up -d
```

Hooklet écoute sur le port `8080` et garde ses données dans le volume `hooklet_data`. Les autres méthodes sont dans [Installation sans Docker](#-installation-sans-docker).

### 2. Créer un webhook

```bash
docker compose exec hooklet cli webhook create stripe-payments
```

La commande affiche l'URL de publication (`/webhook/a1b2c3...`). Gardez-la secrète : toute personne qui la connaît peut publier.

### 3. Créer un consommateur

```bash
docker compose exec hooklet cli consumer create my-app --subscriptions=stripe-payments
```

La commande affiche le token du consommateur, **une seule fois**.

### 4. Tester

Connectez d'abord un consommateur, par exemple avec `wscat` :

```bash
npx wscat -c "ws://localhost:8080/ws?topics=stripe-payments" -H "Authorization: Bearer <token>"
```

Puis publiez depuis un autre terminal :

```bash
curl -i -X POST http://localhost:8080/webhook/<hash> -d '{"event":"payment.succeeded"}'
```

`curl` reçoit un `202` et le message s'affiche dans `wscat`. Il ne reste qu'à donner l'URL publique `https://votre-domaine/webhook/<hash>` à votre fournisseur.

---

## 📤 Publier un webhook

Envoyez un `POST` sur `/webhook/<hash>`. Le corps peut être du JSON ou n'importe quel autre contenu.

| Réponse | Signification |
|---------|---------------|
| `202` | Message mis en file |
| `401` | Token producteur manquant ou invalide |
| `404` | Webhook inconnu |
| `413` | Corps plus gros que `HOOKLET_MAX_BODY_BYTES` |
| `503` | Aucune file de consommateur, ou RabbitMQ indisponible : à réessayer plus tard |

Un consommateur momentanément déconnecté ne provoque pas de `503` : sa file garde les messages. L'erreur apparaît s'il ne s'est jamais connecté, ou pas depuis `HOOKLET_QUEUE_EXPIRY`.

### Token producteur (optionnel)

Avec `webhook create <name> --with-token`, le producteur doit aussi envoyer le header `X-Hooklet-Token: <token>`. À réserver aux producteurs que vous contrôlez : Stripe et GitHub ne permettent pas d'ajouter ce header. Pour eux, gardez l'URL secrète et [vérifiez leur signature](#vérifier-la-signature-du-fournisseur) dans votre application.

---

## 📥 Recevoir les webhooks

Connectez-vous à `/ws?topics=<topics>&ack=true` avec le header `Authorization: Bearer <token>`.

Sans possibilité d'ajouter un header (navigateur), envoyez `{"type":"auth","token":"<token>"}` comme premier message.

### Topics

Le topic d'un webhook est son nom, composé de lettres, chiffres, `_` et `-`, avec des points pour séparer les niveaux (`orders.eu.created`).

| Pattern | Correspond à |
|---------|--------------|
| `orders.created` | Ce topic uniquement |
| `orders.*` | Un seul niveau : `orders.created`, mais pas `orders.eu.created` |
| `orders.**` | `orders` et tous les niveaux en dessous |
| `**` | Tous les topics |

Séparez plusieurs topics par des virgules (50 maximum). Chacun doit être couvert par les abonnements du consommateur, sinon la connexion est refusée.

### Messages reçus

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

| Autres types | Signification |
|--------------|---------------|
| `auth_ok` | Connexion acceptée |
| `auth_failed` | Token ou topic refusé, détail dans `reason` |
| `kicked` | Connexion fermée par le serveur : remplacée par une nouvelle (`replaced_by_new_connection`) ou droits modifiés (`access_revoked`) |

Un token invalide envoyé par header est refusé directement avec un `401`.

### Vérifier la signature du fournisseur

Calculez la signature sur `body` **avant** de le décoder. Exemple pour GitHub en Node.js :

```javascript
const expected = 'sha256=' + crypto.createHmac('sha256', secret).update(event.body).digest('hex');
const received = event.headers['x-hub-signature-256'] ?? '';
const valid = received.length === expected.length &&
    crypto.timingSafeEqual(Buffer.from(received), Buffer.from(expected));
```

Pour Stripe, passez `event.body` et `event.headers['stripe-signature']` à `stripe.webhooks.constructEvent`. Sa tolérance est de 5 minutes par défaut : augmentez-la si vos messages peuvent attendre plus longtemps en file.

### Confirmer la réception (recommandé)

Avec `ack=true`, confirmez chaque message **après l'avoir traité** :

```json
{ "type": "ack", "id": "K7Q2ZP4M6XWJ3BNRV5TCYHDA2E" }
```

- Hooklet envoie le message suivant seulement après l'ack du précédent.
- Sans ack avant la déconnexion, le message est renvoyé à la reconnexion (dans la limite de `HOOKLET_MESSAGE_TTL`).
- Un message peut donc arriver deux fois : ne retraitez pas un `id` déjà vu, mais renvoyez quand même son ack.

> ⚠️ Sans `ack=true`, un message est considéré comme livré dès qu'il est envoyé sur le réseau : il peut être perdu si la connexion coupe ou si votre application plante. N'envoyez pas d'ack dans ce mode, la connexion serait fermée.

### Garder la connexion ouverte

Hooklet envoie un ping toutes les `HOOKLET_WS_PING_INTERVAL` secondes et ferme la connexion sans réponse. Les bibliothèques WebSocket répondent toutes seules, mais certaines (comme `coder/websocket` en Go) seulement pendant une lecture : si un traitement peut être long, continuez à lire en parallèle.

La reconnexion est à la charge de votre application.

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

Le CLI communique avec le service via un socket Unix local, sans token. Avec Docker, remplacez `hooklet-cli` par `docker compose exec hooklet cli`.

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

# Abonnements (mettre les patterns entre guillemets : --topic='orders.*')
hooklet-cli consumer subscribe <id> --topic=<pattern>
hooklet-cli consumer unsubscribe <id> --topic=<pattern>
hooklet-cli consumer set-subs <id> --subscriptions=<patterns>

# Supervision
hooklet-cli status
```

---

## 📦 Installation sans Docker

Il faut un serveur RabbitMQ. Pour un essai local : `docker compose up -d rabbitmq`.

**Binaires** : chaque [release](https://github.com/z-originales/Hooklet/releases) contient le service (`service-<os>-<arch>`) et le CLI (`cli-<os>-<arch>`) pour Linux, macOS et Windows.

**Depuis les sources** (Go 1.26+) :

```bash
go build -o hooklet ./cmd/service
go build -o hooklet-cli ./cmd/cli
./hooklet
```

Lancez le CLI depuis le même dossier que le service, ou indiquez le chemin du socket aux deux avec `HOOKLET_SOCKET`.

---

## ⚙️ Configuration

| Variable d'environnement | Défaut | Description |
|--------------------------|--------|-------------|
| `PORT` | `8080` | Port HTTP |
| `HOOKLET_CONSUMER_ADDR` | — | Adresse réservée aux consommateurs (ex : `10.0.2.1:8081`). `/ws` n'est alors plus servi sur `PORT` |
| `RABBITMQ_URL` | — | URL complète, remplace les quatre variables suivantes |
| `RABBITMQ_HOST` | `localhost` | Hôte RabbitMQ |
| `RABBITMQ_PORT` | `5672` | Port RabbitMQ |
| `RABBITMQ_USER` | `guest` | Utilisateur RabbitMQ |
| `RABBITMQ_PASS` | `guest` | Mot de passe RabbitMQ |
| `HOOKLET_DB_PATH` | `./hooklet.db` | Chemin de la base SQLite |
| `HOOKLET_SOCKET` | `./hooklet.sock` | Chemin du socket Unix d'administration |
| `HOOKLET_ADMIN_TOKEN` | — | Token de l'administration par HTTP (désactivée si vide) |
| `HOOKLET_MESSAGE_TTL` | `300000` | Rétention des messages, en ms (5 min) |
| `HOOKLET_QUEUE_EXPIRY` | `3600000` | Expiration des files inutilisées, en ms (1 h). Doit dépasser `HOOKLET_MESSAGE_TTL` |
| `HOOKLET_MAX_BODY_BYTES` | `1048576` | Taille max d'un webhook entrant (1 Mo) |
| `HOOKLET_WS_ORIGINS` | — | Origines WebSocket autorisées, séparées par des virgules (ex : `https://app.com`). Toutes si vide |
| `HOOKLET_WS_PING_INTERVAL` | `30` | Intervalle des pings et délai de réponse max, en secondes (`0` = désactivé) |
| `HOOKLET_LOG_LEVEL` | `info` | Niveau de log (`debug`, `info`, `warn`, `error`) |

<details>
<summary><b>Réglages avancés</b></summary>

| Variable d'environnement | Défaut | Description |
|--------------------------|--------|-------------|
| `HOOKLET_HTTP_READ_TIMEOUT` | `15` | Lecture d'une requête HTTP, en secondes |
| `HOOKLET_HTTP_READ_HEADER_TIMEOUT` | `10` | Lecture des headers HTTP, en secondes |
| `HOOKLET_HTTP_WRITE_TIMEOUT` | `15` | Écriture d'une réponse HTTP, en secondes |
| `HOOKLET_HTTP_IDLE_TIMEOUT` | `60` | Connexion HTTP inactive, en secondes |
| `HOOKLET_WS_WRITE_TIMEOUT` | `10` | Écriture d'un message WebSocket, en secondes |
| `HOOKLET_WS_AUTH_TIMEOUT` | `10` | Attente du message d'authentification, en secondes |
| `HOOKLET_WS_AUTH_MAX_BYTES` | `8192` | Taille max du message d'authentification |
| `HOOKLET_ADMIN_DEBUG` | `false` | Ouvre l'administration HTTP sans token. Développement local uniquement |

</details>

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

1. **TLS obligatoire** : placez Nginx, Traefik ou Caddy devant Hooklet pour servir en `HTTPS/WSS`.
2. **N'exposez pas le port 8080** : le `docker-compose.yml` fourni l'ouvre sur toutes les interfaces. Si le proxy tourne sur la même machine, remplacez par `"127.0.0.1:8080:8080"`.
3. **Changez les identifiants RabbitMQ** : définissez `RABBITMQ_USER` et `RABBITMQ_PASS` dans un fichier `.env` avant le premier lancement.
4. **Gardez les secrets hors des logs du proxy** : les chemins `/webhook/...` et les headers `Authorization` et `X-Hooklet-Token`.
5. **Surveillez le service** : `GET /api/status` indique l'état de Hooklet et de sa connexion à RabbitMQ (`"rabbitmq": "connected"`).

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

### Administration à distance

Le plus simple est de lancer le CLI sur le serveur, en SSH. Pour l'utiliser depuis votre machine, définissez `HOOKLET_ADMIN_TOKEN` sur le service, puis passez par un tunnel SSH :

```bash
ssh -L 8080:localhost:8080 user@mon-vps

# Dans un autre terminal
export HOOKLET_HOST=localhost HOOKLET_PORT=8080 HOOKLET_ADMIN_TOKEN=<secret>
hooklet-cli webhook list
```

> ⚠️ Le CLI ne parle que HTTP. Sans tunnel, le token admin circulerait en clair.

---

## 🧪 Développement

Les commandes passent par [just](https://github.com/casey/just) :

```bash
just build       # Compile les deux binaires dans bin/
just check       # Format, vet et tests unitaires
just test-integration  # Tests du client RabbitMQ (Docker requis)
just test-smoke  # Tests e2e rapides (Docker requis)
just test-heavy  # Tests e2e longs (Docker requis)
```

Voir [test/README.md](test/README.md) pour le détail des tests e2e.

---

## 📝 TODO

- [ ] Créer des SDK clients qui utilisent systématiquement les acks (reconnexion et doublons gérés), pour des échanges plus propres et moins d'erreurs.

---

## 📄 Licence

[AGPL-3.0](LICENSE)
