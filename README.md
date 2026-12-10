# Payment Gateway

A Go service for Sadad payments. Mushroom and Mana own prices, product orders, user identity and fulfillment. The gateway owns bank order numbers, checkout, server-side verification, payment state and delivery of signed notifications.

## Run locally

Copy `.env.example` to `.env` and replace the pilot API key with a random value of at least 32 characters. `GATEWAY_CLIENTS_JSON` contains the client map as one JSON value; it can contain multiple named clients. If a webhook URL is configured, generate a separate signing secret. For a test with no receiver, leave both webhook settings empty. `.env` is ignored by Git and must stay outside public web directories.

Run `docker compose --env-file .env up --build`. The Compose service also loads `.env` into the container. The default binds to loopback and opens a simulated checkout at `http://127.0.0.1:38473`. Mock mode has an explicit simulation button and cannot contact Sadad. For a direct Go run, export the same settings and set `GATEWAY_DB_PATH=payments.sqlite`. Start it with `go run ./cmd/gateway`. Build and test with Go 1.26 or newer. The container uses Go 1.27.5.

## Client API

Send `Authorization: Bearer <client API key>` from the backend.

| Method and path | Behavior |
| --- | --- |
| `POST /pay/api/v1/payments` | Create or retrieve a payment for the client's stable reference. |
| `GET /pay/api/v1/payments/{paymentId}` | Read a payment belonging to the authenticated client. |
| `GET /pay/checkout/{token}`, then `POST` | Review the order and start or resume bank checkout in the browser. |
| `POST /pay/callback/sadad` | Accept Sadad's form POST and verify the corresponding bank token. |
| `GET /pay/result/{token}` | Show the recorded result and the configured return link. |
| `GET /healthz` | Check application and database connectivity over the private network. |

A product backend sends the following request.

```http
POST /pay/api/v1/payments
Authorization: Bearer <client API key>
Content-Type: application/json

{"reference":"order-82","amount":2000000,"description":"خرید ارزیابی مزاج"}
```

The status is `201` on creation and `200` on an exact retry. Reusing the same client reference with a different amount or description returns `409`. Each product assigns a stable, opaque reference before calling the gateway. The product backend supplies a whole amount in **IRR**, from 1 to 9,007,199,254,740,991. Keep personal information out of references and payment descriptions.

The response contains `paymentId`, `reference`, `amount`, `currency`, `status` and `checkoutUrl`. The status response may also include `bankReference` and `providerResultCode`. Use the checkout URL to navigate the user and treat it as a bearer link. Keep it out of analytics, log exports and messages to third parties.

| Status | Meaning |
| --- | --- |
| `PENDING` | Created and waiting for the customer to start bank checkout. |
| `STARTING` | The gateway claimed the order and is requesting a bank token. |
| `REDIRECT_READY` | The bank issued a token and checkout can continue with it. |
| `REQUIRES_RECONCILIATION` | The result is uncertain or Verify is in progress. Hold fulfillment and avoid charging again. |
| `PAID` | Server-side Verify confirmed the amount and bank order number. |
| `FAILED` | The bank rejected creation or explicitly returned Verify expiry. |

Product backends should grant access or fulfill an order only after they match their own reference and amount to a `PAID` result. Apply fulfillment in a transaction with a uniqueness check on the gateway payment ID. The browser return is for navigation. The status endpoint remains available if the browser closes or a notification is delayed.

### Webhook delivery

Configure a fixed HTTPS endpoint per product. The gateway enqueues `payment.paid` or `payment.failed` in the same SQLite transaction as the final result. Delivery retries with backoff after network errors and non-2xx responses. The stable event `id` is suitable for durable deduplication.

Verify `X-Payment-Signature` as `sha256=<hex HMAC-SHA256>` with the client's signing secret. Sign the ASCII value of `X-Payment-Timestamp`, a literal period, and the original request body bytes. Match signatures in constant time and reject timestamps outside a short clock-skew window, such as five minutes. Persist the verified event ID and acknowledge with a 2xx response only after durable processing. For an already-processed event, return 2xx. Each delivery attempt has a fresh timestamp. The payload includes `id`, `type`, `client`, `paymentId`, `reference`, `amount`, `currency`, `status` and, when available, `bankReference`.

## Production cutover

The [VPS command guide](deploy/vps-cutover.md) lists the separate steps for the original host and Production.

1. Rehearse the code locally in `mock`, then deploy a pinned CI image in `live` mode with the installer. The installer asks for the Sadad credentials and a first order ID above every ID already issued on that terminal. It stops unless you confirm those values and the firewall/access conditions.
2. The original host currently gives `mushroom-deploy` and `mushroom-prod` access to its rootful Docker socket. Rootful Docker access can read host files, including `payment.env`, by mounting them into another container. The live installer requires explicit confirmation that those Docker administrators are trusted with the Sadad credentials. Keep the live data in `/var/lib/payment-gateway/sqlite`, writable only by the Gateway runtime and administrators. Use a fresh live database.
3. For the temporary live rehearsal, bind external TCP port `38473` to the original host's public IP and allow it only from Production `62.3.41.75/32` in both the provider and host firewalls. This carries API keys, checkout data and Sadad callbacks over unencrypted HTTP between the hosts. Keep the restriction in place and use it only for the owner-approved test window. The public browser and Sadad callback URL remain `https://drshirmardi.com/pay/...` at Production Caddy.
4. Confirm with Sadad the exact return URL `https://drshirmardi.com/pay/callback/sadad`, the VPG purchase profile and the registered egress IP observed from the container. Stop issuance on any older deployment sharing the terminal and keep its existing Callback route available while it handles outstanding attempts. Compare old payment attempts, sequence state and available merchant records, including failed and unresolved requests. Select `GATEWAY_FIRST_ORDER_ID` above every previously issued order ID for that terminal.
5. Import `deploy/payment-gateway.caddy` into the Production Caddy site block, validate and reload Caddy. The route points to `http://87.248.156.103:38473` and checkout POSTs are paused by default. From Production, check `http://87.248.156.103:38473/healthz`. For one approved payment, call the private API from Production over the restricted HTTP route, remove the `respond @payment_start_paused 503` line from the imported snippet and reload Caddy, then open the returned HTTPS checkout URL. Verify Sadad's callback, server-side Verify, amount/order ID, persistence after restart and duplicate callback behavior. Restore the pause line after the test and reload Caddy; retain only sanitized identifiers and status.

If the test fails or payment becomes uncertain, restore the Caddy pause line, reload Caddy, and pause use of the private creation API. The pause blocks checkout `POST` requests while Callback, results, Verify and the database remain available. Reconcile the original bank order before a replacement charge. Close the pilot to new starts again after recording the acceptance result until the product integration is approved.

After disabling new issuance, use a read-only query against each previous Mushroom database that used the terminal. The current schema uses the following tables and sequence. Compare the highest result across databases with the merchant records before selecting the new order ID floor.

```sql
BEGIN READ ONLY;
SELECT GREATEST(
    COALESCE((SELECT MAX(provider_order_id) FROM billing_gateway_attempts), 0),
    COALESCE((SELECT MAX(provider_order_id) FROM payment_attempts), 0),
    (SELECT last_value FROM payment_provider_order_id_seq)
) AS order_id_high_water;
COMMIT;
```

The worker retries uncertain Verify calls for payments with a known bank token. Automatic retries stop after the 30-minute reconciliation window or a proof mismatch. A timed-out PaymentRequest without a bank token remains in `REQUIRES_RECONCILIATION`; compare its stored bank order ID with the merchant records before authorizing a replacement. A valid callback for a known token can resume verification. Investigate failed or ambiguous payments via SQLite and the Sadad merchant records. Before changing the terminal credentials, resolve pending payments under the old credentials.

## Backup and restore

Run `docker compose exec gateway /gateway backup /data/payments-snapshot.sqlite` with a new filename. Copy it out with `docker compose cp gateway:/data/payments-snapshot.sqlite ./payments-snapshot.sqlite` and keep encrypted off-host copies. The backup uses SQLite's consistent snapshot operation and includes pending webhook events.

For a restore rehearsal, use an isolated copy with gateway traffic and external notifications blocked. Check the snapshot with SQLite's `PRAGMA integrity_check`. For a live restore, pause traffic and stop the gateway, save the existing volume, and load the snapshot into a fresh volume as `/data/payments.sqlite` with gateway UID/GID ownership. Before resuming, reconcile transactions newer than the snapshot against Sadad and the products, account for webhook redelivery, and set the order number floor above all issued IDs. Restore the matching client configuration and merchant credentials from their protected backup.

`go test ./...` covers the local payment flow, verification, persistence and notification retry without live credentials.

## CI image and first server install

`.github/workflows/publish-image.yml` runs tests and `go vet` on pull requests. A push to `main` or a `v*` tag builds the `linux/amd64` image and publishes it to `ghcr.io/drshirmardi/payment-gateway`. The Actions run summary prints the image digest. Use the full `ghcr.io/drshirmardi/payment-gateway@sha256:...` reference on every server so they pull the same immutable image. The moving `main` tag is for convenience only.

Before installing on the original server, restrict TCP `38473` to Production `62.3.41.75/32` in both the provider and host firewalls. From PowerShell, run this command to download the installer from the public `main` branch and start it interactively:

```powershell
ssh -t root@87.248.156.103 'curl -fsSLo /root/payment-gateway-install.sh https://raw.githubusercontent.com/Drshirmardi/payment-gateway/main/deploy/install.sh && chmod 700 /root/payment-gateway-install.sh && bash /root/payment-gateway-install.sh'
```

It asks for the image digest, bind IP, public site origin, firewall confirmation, Sadad credentials and a safe initial order ID. It requires explicit acceptance of plain HTTP between the hosts and confirmation that rootful Docker administrators are trusted with the credentials. For a private GHCR package it asks for a username and hidden `read:packages` token; for a public package it pulls without a token. It creates a random pilot API key, installs in live mode, checks `/healthz`, and prints that key once. It creates its own `installer.compose.yml` and stops if its config or data paths already exist; it does not overwrite or delete an existing installation. The direct host route is restricted to Production by the firewall.
