# Payment Gateway

A Go service for Sadad payments. Mushroom and Mana own prices, product orders, user identity and fulfillment. The gateway owns bank order numbers, checkout, server-side verification, payment state and delivery of signed notifications.

## Run locally

Copy `.env.example` to `.env` and `clients.example.json` to `clients.json`. Set a different random API key for each client. Use at least 32 characters of unpadded hexadecimal or base64url, for example the output of `openssl rand -hex 32`. If a webhook URL is configured, generate a separate signing secret. For a test with no receiver, leave both webhook settings empty. Make the clients file readable by container UID 65532 on Linux and keep it outside public web directories.

Run `docker compose up --build`. The default binds to loopback and opens a simulated checkout at `http://127.0.0.1:8080`. Mock mode has an explicit simulation button and cannot contact Sadad. A direct Go run needs the same settings exported into its environment, plus `GATEWAY_CLIENTS_FILE=clients.json` and `GATEWAY_DB_PATH=payments.sqlite`. Start it with `go run ./cmd/gateway`. Build and test with Go 1.26 or newer. The container uses Go 1.27.5.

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

1. Rehearse on Linux in `mock` with a dedicated database. Create and confirm a payment, recreate the container, and query the same payment. Restore a backup to a separate data directory and query it again. Record the tested image digest for deployment.
2. Verify that Dev and Staging accounts and jobs have no host root, rootful Docker socket, or gateway secret access. Run one gateway replica under its own Compose project and lifecycle on the original server. Keep the live data in `/var/lib/payment-gateway/sqlite`, writable only by the gateway UID/GID `65532` and administrators. Use a fresh live database. The live Compose override uses a host bind mount, so pruning Docker volumes cannot delete the SQLite directory.
3. Configure WireGuard between the original server and Production. Set `GATEWAY_BIND_IP` to the gateway's WireGuard address and filter access to port 8080 to the Production peer in the host firewall path that handles Docker-published ports. Check access from both sides of that boundary. In the existing `drshirmardi.com` site block, import `deploy/payment-gateway.caddy` and set `PAYMENT_GATEWAY_UPSTREAM` in the Caddy service environment to the gateway WireGuard address and port. Validate the full Caddy config before reload. Only checkout, Callback and result go through the public site. Use the private channel for the authenticated API and `/healthz`.
4. Confirm with Sadad the exact return URL `https://drshirmardi.com/pay/callback/sadad`, the PHP VPG purchase profile and the registered egress IP observed from the container. Stop issuance on any older deployment sharing the terminal and keep its existing Callback route available while it handles outstanding attempts. Compare both old payment-attempt tables, sequence state and available merchant records, including failed and unresolved requests. Set `GATEWAY_FIRST_ORDER_ID` above every previously issued order ID for that terminal. Use a test client with a temporary API key and empty webhook settings until a product receiver exists.
5. Keep the production files outside the checkout. Use `/etc/payment-gateway/clients.json` and the field names from `sadad.example.json` in `/etc/payment-gateway/sadad.json`. On Linux, make both files owned by `root:65532` with mode `0640`. Set `GATEWAY_CLIENTS_SOURCE` to the absolute clients file path, set `GATEWAY_IMAGE` to the tested image digest, and put the non-secret settings in `/etc/payment-gateway/runtime.env`. The live service requires the mounted credentials file. The merchant fields are read from that file, without being passed as container environment variables.
6. Launch with `docker compose --env-file /etc/payment-gateway/runtime.env -f compose.yml -f compose.live.yml up -d --no-build` using the pinned image. Caddy pauses new starts by default. In an owner-approved window, set `PAYMENT_GATEWAY_PAUSE_STARTS=false` in the Caddy service environment, apply the configuration, and create one payment for the approved amount from the private API. Check the merchant referrer when the browser opens Sadad, the Callback POST, `PAID` on the same payment, the matching amount and bank order ID, persistence after restart, and duplicate Callback behavior. Retain only sanitized identifiers and status in the acceptance record.

If the test fails or payment becomes uncertain, set `PAYMENT_GATEWAY_PAUSE_STARTS=true`, apply the Caddy configuration, and pause use of the private creation API. The pause blocks checkout `POST` requests while Callback, results, Verify and the database remain available. Reconcile the original bank order before a replacement charge. Close the pilot to new starts again after recording the acceptance result until the product integration is approved.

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
