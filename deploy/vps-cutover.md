# VPS cutover commands

Run the preflight on each host before copying production credentials or starting the live service. The original host is `87.248.156.103`. Production runs Caddy at `62.3.41.75`.

## Original host

```bash
hostname
uname -m
docker version --format '{{.Server.Version}}'
docker compose version
docker info --format '{{json .SecurityOptions}}'
getent group docker
id deploy 2>/dev/null || true
docker ps --format '{{.Names}} {{.Ports}}'
wg show interfaces 2>/dev/null || true
```

The current host gives `mushroom-deploy` and `mushroom-prod` rootful Docker access. Those accounts can read host files through a separate container, so treat the `.env` credentials as visible to them unless they are trusted with the Sadad keys or their rootful host access is removed. Rootless Docker separates the Gateway lifecycle but does not hide host files from those accounts. Verify the gateway egress IP from the running container before using live mode.

On an amd64 host, copy the tested image archive and the release source bundle to the original host. Use the SHA-256 printed for the image archive to check the copy before loading it.

```bash
cd /root
sha256sum payment-gateway-v0.1.0-rc.1-linux-amd64.tar.gz
docker load -i payment-gateway-v0.1.0-rc.1-linux-amd64.tar.gz
docker image inspect payment-gateway:rc-verify --format '{{.Id}}'
```

Use the tested local image tag `payment-gateway:rc-verify` as `GATEWAY_IMAGE`, and verify it resolves to the recorded image ID before launch. The startup disables builds and pulls. Extract the source bundle into `/opt/payment-gateway` to obtain the Compose files.

## Production host

```bash
hostname
command -v caddy >/dev/null && caddy version
systemctl show caddy -p LoadState -p ActiveState -p FragmentPath 2>/dev/null
command -v docker >/dev/null && docker ps --format '{{.Names}} {{.Ports}}'
wg show interfaces 2>/dev/null || true
```

For the first connectivity rehearsal, bind external port `38473` to `87.248.156.103` and allow only source `62.3.41.75/32` to reach TCP 38473 in both the VPS provider firewall and host firewall. Keep the test to `GET /healthz`; do not send payment requests or bank callbacks over this plain HTTP link. Do not import the payment Caddy routes for live use until upstream TLS is enabled and verified.

After upstream TLS is configured, copy `deploy/payment-gateway.caddy` to a directory readable by Caddy and import it inside the existing `drshirmardi.com` site block. Use the same environment values for config validation, reload and subsequent Caddy restarts. On a host installation using the standard Caddyfile, set `PAYMENT_GATEWAY_UPSTREAM` to the verified HTTPS upstream and keep new payment starts paused.

```bash
export PAYMENT_GATEWAY_UPSTREAM="${PAYMENT_GATEWAY_TLS_UPSTREAM:?set the verified HTTPS upstream}"
export PAYMENT_GATEWAY_PAUSE_STARTS=true
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile &&
  caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
test "$(curl -sS -o /dev/null -w '%{http_code}' https://drshirmardi.com/pay/api/v1/payments)" = 404
```

For containerized Caddy, place the snippet on its existing configuration mount and pass both environment values through the Caddy deployment. Run validation and reload in that container against its active config path.

## Start the gateway in mock mode first

Complete the [terminal cutover checks](../README.md#production-cutover) first. On the original host, prepare the config and data directories.

```bash
install -d -o root -g root -m 0750 /etc/payment-gateway
install -d -o 65532 -g 65532 -m 0700 /var/lib/payment-gateway/sqlite
install -o root -g root -m 0600 /dev/null /etc/payment-gateway/payment.env
```

Fill `/etc/payment-gateway/payment.env` with the values from `.env.example`. Use a temporary pilot API key with no webhook receiver. Keep the Sadad fields empty during the mock connectivity rehearsal. Add them only after upstream TLS and the account-access decision are complete.

```dotenv
GATEWAY_ENV_FILE=/etc/payment-gateway/payment.env
GATEWAY_BIND_IP=87.248.156.103
GATEWAY_PUBLIC_PORT=38473
GATEWAY_FIRST_ORDER_ID=1
GATEWAY_IMAGE=payment-gateway:rc-verify
GATEWAY_MODE=mock
GATEWAY_PUBLIC_ORIGIN=https://drshirmardi.com
GATEWAY_CLIENTS_JSON={"pilot":{"apiKey":"REPLACE_WITH_RANDOM_32_PLUS_CHAR_KEY","returnUrl":"","webhookUrl":"","webhookSecret":""}}
GATEWAY_SADAD_MERCHANT_ID=
GATEWAY_SADAD_TERMINAL_ID=
GATEWAY_SADAD_TERMINAL_KEY=
```

```bash
cd /opt/payment-gateway
dc=(docker compose --env-file /etc/payment-gateway/payment.env -f compose.yml -f compose.live.yml)
"${dc[@]}" config --quiet && "${dc[@]}" up -d --no-build --pull never
"${dc[@]}" ps
```

From Production, check the direct upstream health endpoint. This is a health-only HTTP check; payment traffic remains disabled until TLS is set up.

```bash
curl -fsS http://87.248.156.103:38473/healthz
```

Do not enable payments over plain HTTP. After upstream TLS, Sadad approval and the order floor are verified, set `GATEWAY_MODE=live`, add the Sadad values to `payment.env`, re-create the container, then enable new starts only for the owner-approved test window. Use the private API request below with the approved amount in rial. Save the reference and resulting payment ID. Open the returned checkout URL privately to complete the payment.

```bash
set +x
read -rs -p 'Pilot API key: ' gateway_pilot_key
printf '\n'
read -r -p 'Approved amount in rial: ' gateway_pilot_amount
if [[ "$gateway_pilot_amount" =~ ^[1-9][0-9]{0,15}$ ]]; then
  gateway_pilot_reference="${gateway_pilot_reference:-pilot-$(date -u +%Y%m%dT%H%M%SZ)}"
  gateway_pilot_payload=$(printf '{"reference":"%s","amount":%s,"description":"Sadad acceptance payment"}' "$gateway_pilot_reference" "$gateway_pilot_amount")
  curl -fsS --config - --json "$gateway_pilot_payload" "${PAYMENT_GATEWAY_TLS_UPSTREAM:?set the verified HTTPS upstream}/pay/api/v1/payments" <<EOF
header = "Authorization: Bearer $gateway_pilot_key"
EOF
  printf '\n'
fi
```

Use the same reference for any retry of this API call. After the browser returns from Sadad, use the payment ID to query the stored result.

```bash
read -r -p 'Pilot payment ID: ' gateway_pilot_payment_id
curl -fsS --config - "${PAYMENT_GATEWAY_TLS_UPSTREAM:?set the verified HTTPS upstream}/pay/api/v1/payments/${gateway_pilot_payment_id:?}" <<EOF
header = "Authorization: Bearer $gateway_pilot_key"
EOF
printf '\n'
unset gateway_pilot_key
```

Pause new starts again after the test and keep the result and Callback reachable for any pending transaction.
