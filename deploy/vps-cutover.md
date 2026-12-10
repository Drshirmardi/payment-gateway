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

The current host gives `mushroom-deploy` and `mushroom-prod` rootful Docker access. Those accounts can read host files through a separate container, including the live `payment.env`; the installer requires explicit confirmation that they are trusted with the Sadad keys. Rootless Docker would separate the Gateway lifecycle but would not hide host files from those accounts.

The installer pulls the exact GHCR image digest built by CI. Run it on the original host after restricting inbound TCP 38473 to Production IP `62.3.41.75` in both the VPS provider firewall and host firewall:

```bash
scp deploy/install.sh root@87.248.156.103:/root/payment-gateway-install.sh
ssh -t root@87.248.156.103 'bash /root/payment-gateway-install.sh'
```

The installer requires a pinned `sha256` image digest, live Sadad credentials, an order ID above all previous IDs used on the terminal, the firewall restriction, and explicit acceptance of plain HTTP and current Docker access. It writes `/etc/payment-gateway/payment.env` with mode `0600`, creates a fresh database directory, starts the service in `live` mode and prints the generated pilot API key once. It stops rather than overwrite existing app or data paths.

## Production host

```bash
hostname
command -v caddy >/dev/null && caddy version
systemctl show caddy -p LoadState -p ActiveState -p FragmentPath 2>/dev/null
command -v docker >/dev/null && docker ps --format '{{.Names}} {{.Ports}}'
wg show interfaces 2>/dev/null || true
```

Bind external port `38473` to `87.248.156.103` and allow only source `62.3.41.75/32` to reach TCP 38473 in both the VPS provider firewall and host firewall. This temporary route is plain HTTP and exposes API keys, checkout data and callbacks to anyone able to observe that network path. Keep the source restriction in place and use the route only for the approved live test window. Public browser and Sadad traffic still uses the existing HTTPS site at `drshirmardi.com`.

Copy `deploy/payment-gateway.caddy` to a directory readable by Caddy and import it inside the existing `drshirmardi.com` site block. For this temporary setup, set `PAYMENT_GATEWAY_UPSTREAM` to the HTTP Gateway address and keep new payment starts paused until the test window.

```bash
export PAYMENT_GATEWAY_UPSTREAM="http://87.248.156.103:38473"
export PAYMENT_GATEWAY_PAUSE_STARTS=true
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile &&
  caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
test "$(curl -sS -o /dev/null -w '%{http_code}' https://drshirmardi.com/pay/api/v1/payments)" = 404
```

For containerized Caddy, place the snippet on its existing configuration mount and pass both environment values through the Caddy deployment. Run validation and reload in that container against its active config path.

## Verify the live gateway

From Production, check the direct upstream health endpoint:

```bash
curl -fsS http://87.248.156.103:38473/healthz
```

Keep `PAYMENT_GATEWAY_PAUSE_STARTS=true` except during the owner-approved test window. Create one approved payment from the Production host over the restricted HTTP route, then temporarily set the Caddy value to `false` and reload Caddy before opening the checkout URL. The returned checkout URL uses public HTTPS through Production Caddy. Save the reference and resulting payment ID, then verify Sadad's callback, server-side Verify and final status. Set the pause back to `true` immediately after the test.

```bash
set +x
read -rs -p 'Pilot API key: ' gateway_pilot_key
printf '\n'
read -r -p 'Approved amount in rial: ' gateway_pilot_amount
if [[ "$gateway_pilot_amount" =~ ^[1-9][0-9]{0,15}$ ]]; then
  gateway_pilot_reference="${gateway_pilot_reference:-pilot-$(date -u +%Y%m%dT%H%M%SZ)}"
  gateway_pilot_payload=$(printf '{"reference":"%s","amount":%s,"description":"Sadad acceptance payment"}' "$gateway_pilot_reference" "$gateway_pilot_amount")
  curl -fsS --config - --json "$gateway_pilot_payload" "http://87.248.156.103:38473/pay/api/v1/payments" <<EOF
header = "Authorization: Bearer $gateway_pilot_key"
EOF
  printf '\n'
fi
```

Use the same reference for any retry of this API call. After the browser returns from Sadad, use the payment ID to query the stored result.

```bash
read -r -p 'Pilot payment ID: ' gateway_pilot_payment_id
curl -fsS --config - "http://87.248.156.103:38473/pay/api/v1/payments/${gateway_pilot_payment_id:?}" <<EOF
header = "Authorization: Bearer $gateway_pilot_key"
EOF
printf '\n'
unset gateway_pilot_key
```

Pause new starts again after the test and keep the result and Callback reachable for any pending transaction. Move to upstream TLS before widening access or treating this as the stable production setup.
