# Payment Gateway

A Go service for Sadad payments. Mushroom and Mana own prices, product orders, user identity and fulfillment. The gateway owns bank order numbers, checkout, server-side verification, payment state and delivery of signed notifications.

## Run locally

Copy `.env.example` to `.env` and replace the pilot API key with a random value of at least 32 characters. `GATEWAY_CLIENTS_JSON` contains the client map as one JSON value; it can contain multiple named clients, each with a separate API key and HTTPS return URL. A create-payment request may select a path and add bounded query parameters on that client's configured origin. When the request omits `returnUrl`, the result page uses the client's configured default. The original installer's `pilot` client falls back to the Gateway public origin if its return URL is empty and the origin uses HTTPS. The installer accepts `GATEWAY_CLIENT_NAME` and `GATEWAY_CLIENT_RETURN_ORIGIN` for fresh installations. If a webhook URL is configured, generate a separate signing secret. For a test with no receiver, leave both webhook settings empty. `.env` is ignored by Git and must stay outside public web directories.

Run `docker compose --env-file .env up --build`. The Compose service also loads `.env` into the container. The default binds to loopback and opens a simulated checkout at `http://127.0.0.1:38473`. The spinner submits the checkout automatically. In mock mode the browser completes the simulated payment without contacting Sadad. For a direct Go run, export the same settings and set `GATEWAY_DB_PATH=payments.sqlite`. Start it with `go run ./cmd/gateway`. Build and test with Go 1.26 or newer. The container uses Go 1.27.5.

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

{"reference":"order-82","amount":2000000,"description":"Ø®Ø±ÛŒØ¯ Ø§Ø±Ø²ÛŒØ§Ø¨ÛŒ Ù…Ø²Ø§Ø¬","returnUrl":"https://app.example.com/payment/complete?order=82"}
```

The status is `201` on creation and `200` on an idempotent retry. Reusing the same client reference with a different amount or description returns `409`. A retry may add the first explicit return URL to an existing payment. A retry that omits the URL reuses the saved destination, while a different explicit URL returns `409` once a destination is saved. Each product assigns a stable, opaque reference before calling the gateway. The product backend supplies a whole amount in **IRR**, from 1 to 9,007,199,254,740,991. Keep personal information out of references and payment descriptions.

The response contains `paymentId`, `reference`, `amount`, `currency`, `status`, `checkoutUrl` and `checkoutReady`. Open the existing checkout URL when `checkoutReady` is true. If `cancellationPending` is true, Sadad's browser return reported cancellation and Verify has yet to confirm a terminal result. If `retryRequiresConfirmation` is true, the matched negative browser return and a server-side Verify `-1` allow a product to offer an **explicit** replacement checkout only after the customer confirms that no money was deducted. This is not a terminal bank outcome. Never retry automatically, never discard the original payment or stop its recovery/webhooks, and record and review any late duplicate payment. Products that have not implemented this workflow must continue to hold the original order. The status response may also include `bankReference`, `providerResultCode`, and for failed payments, `failureReason` (`USER_CANCELLED`, `PAYMENT_EXPIRED` or `PAYMENT_FAILED`). Treat the checkout URL as a bearer link.

| Status | Meaning |
| --- | --- |
| `PENDING` | Created and waiting for the customer to start bank checkout. Expires after 15 minutes if checkout was never started. |
| `STARTING` | The gateway claimed the order and is requesting a bank token. |
| `REDIRECT_READY` | The bank issued a token and checkout can continue with it. |
| `REQUIRES_RECONCILIATION` | The result is uncertain or Verify is in progress. Hold fulfillment and avoid charging again. |
| `PAID` | Server-side Verify confirmed the amount and bank order number. |
| `FAILED` | The bank rejected checkout creation or Verify returned a terminal non-success result. An inconclusive result remains in `REQUIRES_RECONCILIATION`. |

Product backends should grant access or fulfill an order only after they match their own reference and amount to a `PAID` result. Apply fulfillment in a transaction with a uniqueness check on the gateway payment ID. The browser return is for navigation. The status endpoint remains available if the browser closes or a notification is delayed.

### Webhook delivery

Configure a fixed HTTPS endpoint per product. The gateway enqueues `payment.paid` or `payment.failed` in the same SQLite transaction as the final result. Delivery retries with backoff after network errors and non-2xx responses. The stable event `id` is suitable for durable deduplication.

Verify `X-Payment-Signature` as `sha256=<hex HMAC-SHA256>` with the client's signing secret. Sign the ASCII value of `X-Payment-Timestamp`, a literal period, and the original request body bytes. Match signatures in constant time and reject timestamps outside a short clock-skew window, such as five minutes. Persist the verified event ID and acknowledge with a 2xx response only after durable processing. For an already-processed event, return 2xx. Each delivery attempt has a fresh timestamp. The payload includes `id`, `type`, `client`, `paymentId`, `reference`, `amount`, `currency`, `status` and, when available, `bankReference`.

## Production cutover

The [VPS command guide](deploy/vps-cutover.md) lists the separate steps for the original host and Production.

1. Rehearse the code locally in `mock`, then use the installer to deploy the CI image in `live` mode. It asks for the three Sadad credentials and one confirmation of the deployment settings.
2. The original host currently gives `mushroom-deploy` and `mushroom-prod` access to its rootful Docker socket. Rootful Docker access can read host files, including `payment.env`, by mounting them into another container. The live installer requires explicit confirmation that those Docker administrators are trusted with the Sadad credentials. Keep the live data in `/var/lib/payment-gateway/sqlite`, writable only by the Gateway runtime and administrators. Use a fresh live database.
3. For the temporary live rehearsal, bind external TCP port `38473` to the original host's public IP and allow it only from Production `62.3.41.75/32` in both the provider and host firewalls. This carries API keys, checkout data and Sadad callbacks over unencrypted HTTP between the hosts. Keep the restriction in place and use it only for the owner-approved test window. The public browser and Sadad callback URL remain `https://drshirmardi.com/pay/...` at Production Caddy.
4. Confirm with Sadad the exact return URL `https://drshirmardi.com/pay/callback/sadad`, the VPG purchase profile and the registered egress IP observed from the container. Pause new direct Sadad payments on older deployments sharing the terminal and leave their callbacks available for outstanding payments.
5. Import `deploy/payment-gateway.caddy` into the Production Caddy site block, validate and reload Caddy. The route points to `http://87.248.156.103:38473` and checkout POSTs are paused by default. From Production, check `http://87.248.156.103:38473/healthz`. For one approved payment, call the private API from Production over the restricted HTTP route, remove the `respond @payment_start_paused 503` line from the imported snippet and reload Caddy, then open the returned HTTPS checkout URL. Verify Sadad's callback, server-side Verify, amount/order ID, persistence after restart and duplicate callback behavior. Restore the pause line after the test and reload Caddy; retain only sanitized identifiers and status.

If the test fails or payment becomes uncertain, restore the Caddy pause line, reload Caddy, and pause use of the private creation API. The pause blocks checkout `POST` requests while Callback, results, Verify and the database remain available. Reconcile the original bank order before a replacement charge. Close the pilot to new starts again after recording the acceptance result until the product integration is approved.

### Bank order numbers

Mushroom and Mana send their own `reference` under their respective client credentials. Both use the same SQLite sequence for Sadad's numeric `OrderId`. In live mode the sequence starts in the current Unix microsecond range, far above typical legacy sequential IDs. Startup keeps whichever is higher, the saved counter or the time-based floor.

Automatic numbering cannot inspect Sadad's history or coordinate multiple independent issuers. If a previous issuer used the same range, or you are restoring a database with missing transactions, set `GATEWAY_FIRST_ORDER_ID` to a verified unused floor above all issued IDs. The installer accepts it as an environment override for that migration. For older Mushroom databases, this read-only query can help establish their high-water mark. Compare the results across deployments with the Sadad merchant records.

```sql
BEGIN READ ONLY;
SELECT GREATEST(
    COALESCE((SELECT MAX(provider_order_id) FROM billing_gateway_attempts), 0),
    COALESCE((SELECT MAX(provider_order_id) FROM payment_attempts), 0),
    (SELECT last_value FROM payment_provider_order_id_seq)
) AS order_id_high_water;
COMMIT;
```

Status GETs and result page refreshes only read stored state. A matched return closes checkout, queues Verify durably and waits up to three seconds for the first attempt. Identical callbacks do not restart verification. A success hint can supersede a negative return. Only a matching server-side Verify can mark a payment paid.

The worker targets 3, 10 and 30 seconds from callback for transient failures, then two-minute intervals. After a negative return and Verify -1, it skips the fast retries, checks at 30 seconds and spaces later checks four minutes apart. Code 17 is a cancellation hint. A missing switch code is distinct from zero. Neither a browser return nor Verify -1 proves cancellation. After 15 minutes from the later of start and return, probes back off exponentially for up to 24 hours (gateway policy). Unresolved records stay in reconciliation for merchant review. A restart also requeues previously unscheduled known-token orders within that window, except proof mismatches. Resolve pending payments before rotating terminal credentials.

Unstarted checkouts expire after 15 minutes. A timed-out PaymentRequest without a bank token requires merchant review. Compare the bank order with merchant records before authorizing a replacement. Terminal API responses and new webhooks include `outcome` (`PAID`, `CANCELLED`, `EXPIRED`, or `FAILED`). Cancellation and expiry retain `status: FAILED` and the existing failure reasons for compatibility. Webhook consumers must deduplicate by event ID.

## Backup and restore

Run `docker compose exec gateway /gateway backup /data/payments-snapshot.sqlite` with a new filename. Copy it out with `docker compose cp gateway:/data/payments-snapshot.sqlite ./payments-snapshot.sqlite` and keep encrypted off-host copies. The backup uses SQLite's consistent snapshot operation and includes pending webhook events.

For a restore rehearsal, use an isolated copy with gateway traffic and external notifications blocked. Check the snapshot with SQLite's `PRAGMA integrity_check`. For a live restore, pause traffic and stop the gateway, save the existing volume, and load the snapshot into a fresh volume as `/data/payments.sqlite` with gateway UID/GID ownership. Before resuming, reconcile transactions newer than the snapshot against Sadad and the products, account for webhook redelivery, and set the order number floor above all issued IDs. Restore the matching client configuration and merchant credentials from their protected backup.

`go test ./...` covers the local payment flow, verification, persistence and notification retry without live credentials.

## CI image and server installer

`.github/workflows/publish-image.yml` runs tests and `go vet` on pull requests. A push to `main` or a `v*` tag builds the `linux/amd64` image and publishes it to `ghcr.io/drshirmardi/payment-gateway`. The installer pulls `:main` by default and pins the resolved digest in its config. To install a specific CI image on every server, pass its digest with `GATEWAY_IMAGE_DIGEST=sha256:...`.

For a fresh install, run this command as root on the Gateway server:

```bash
curl -fsSLo /root/payment-gateway-install.sh https://raw.githubusercontent.com/Drshirmardi/payment-gateway/main/deploy/install.sh && chmod 700 /root/payment-gateway-install.sh && bash /root/payment-gateway-install.sh
```

Review the displayed settings and confirm with `y`. After the image is available, enter the merchant ID, terminal ID and hidden terminal key. Keep all leading zeros in both IDs. The installer checks `/healthz` and prints the generated client API key once. It saves live credentials in `/etc/payment-gateway/payment.env` with mode `0600` and protects existing files and data from being overwritten by a fresh install.

The default publishes only `127.0.0.1:38473`. On the Gateway server, configure the local Caddy HTTPS site to proxy there, then check `https://gateway-api.drshirmardi.com/healthz` from Production. For the temporary direct HTTP setup in the VPS guide, restrict TCP `38473` to `62.3.41.75/32` in both firewalls and explicitly run `GATEWAY_BIND_IP=87.248.156.103 bash /root/payment-gateway-install.sh`.

### Update or add a client

Download the current installer using the command above. On an existing installation it shows a short menu. You can also choose an action directly:

```bash
sudo bash /root/payment-gateway-install.sh update
sudo bash /root/payment-gateway-install.sh add-client
```

Maintenance uses `python3` on the Gateway server. **Update** pulls the current GHCR image, pins its digest, takes a SQLite backup, and recreates only the Gateway service with the existing Compose file and data. For a specific release, run `sudo GATEWAY_IMAGE_DIGEST=sha256:... bash /root/payment-gateway-install.sh update`. If startup or the health check fails, the installer tries to restore the previous environment and recreate the previous service. It keeps the SQLite backup separately.

**Add client** asks for a unique name, an HTTPS return URL, and an optional HTTPS webhook URL. It keeps the existing clients and saves the generated API key and, when needed, signing secret in a root-only file under `/root`. Copy the values directly into the client's private backend configuration.

For Mana, enter `mana` as the name, `https://www.mana-app.ir/products/teb-soozani/billing/return` as the return URL, and `https://www.mana-app.ir/products/teb-soozani/billing/gateway-webhook` as the webhook URL. If the Gateway API proxy has a source IP allowlist, include the Mana backend's outbound IP.

If GHCR requires authentication, use a GitHub username with access to the package and a classic personal access token with `read:packages`. Repository and package visibility are set separately.

### Install from a preloaded CI image

On a Docker machine that already has the CI image, save and copy it to the original server:

```powershell
docker save -o payment-gateway-image.tar ghcr.io/drshirmardi/payment-gateway:main
scp .\payment-gateway-image.tar root@87.248.156.103:/root/
```

On the original server, load the image and run the downloaded installer with its local image ID:

```bash
docker load -i /root/payment-gateway-image.tar &&
  image_id=$(docker image inspect --format '{{.Id}}' ghcr.io/drshirmardi/payment-gateway:main) &&
  GATEWAY_LOCAL_IMAGE="$image_id" bash /root/payment-gateway-install.sh
```
