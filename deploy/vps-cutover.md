# VPS cutover commands

Run the preflight on each host before copying production credentials or starting the live service. The original host is `87.248.156.103`. The Production host is the server that runs Caddy for `drshirmardi.com`.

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

Check whether any Dev or Staging deploy identity has `sudo`, access to the rootful Docker socket through group or ACL membership, or the ability to run privileged containers. Live credentials may be loaded after those paths are restricted. Verify that the running gateway container uses the Sadad-registered egress IP.

On an amd64 host, copy the tested image archive and the release source bundle to the original host. Use the SHA-256 printed for the image archive to check the copy before loading it.

```bash
cd /root
sha256sum payment-gateway-v0.1.0-rc.1-linux-amd64.tar.gz
docker load -i payment-gateway-v0.1.0-rc.1-linux-amd64.tar.gz
docker image inspect payment-gateway:rc-verify --format '{{.Id}}'
```

Use the full image ID from the acceptance report as `GATEWAY_IMAGE`. The live startup uses that exact image and disables builds and pulls. Extract the source bundle into `/opt/payment-gateway` to obtain the Compose files.

## Production host

```bash
hostname
command -v caddy >/dev/null && caddy version
systemctl show caddy -p LoadState -p ActiveState -p FragmentPath 2>/dev/null
command -v docker >/dev/null && docker ps --format '{{.Names}} {{.Ports}}'
wg show interfaces 2>/dev/null || true
```

Set up or verify the WireGuard peer between the two hosts. Allow only the Production peer to reach port 8080 on the original host's WireGuard address. Check the bind and filtering with the active Docker firewall configuration. A request to that WireGuard address from Production should reach `/healthz` after the gateway is started. The same gateway port should be unreachable on the original host's public interface.

Copy `deploy/payment-gateway.caddy` to a directory readable by Caddy and import it inside the existing `drshirmardi.com` site block. Use the same environment values for config validation, reload and subsequent Caddy restarts. On a host installation using the standard Caddyfile, run these from the shell managing Caddy after setting `GATEWAY_WG_IP` to the actual tunnel address.

```bash
export PAYMENT_GATEWAY_UPSTREAM="${GATEWAY_WG_IP:?set the gateway WireGuard IP}:8080"
export PAYMENT_GATEWAY_PAUSE_STARTS=true
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile &&
  caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
test "$(curl -sS -o /dev/null -w '%{http_code}' https://drshirmardi.com/pay/api/v1/payments)" = 404
```

For containerized Caddy, place the snippet on its existing configuration mount and pass both environment values through the Caddy deployment. Run validation and reload in that container against its active config path.

## Start the isolated live service

Complete the [terminal cutover checks](../README.md#production-cutover) first. On the original host, prepare the config and data directories.

```bash
install -d -o root -g root -m 0750 /etc/payment-gateway
install -d -o 65532 -g 65532 -m 0700 /var/lib/payment-gateway/sqlite
for f in sadad.json clients.json; do
  if [ ! -e "/etc/payment-gateway/$f" ]; then
    install -o root -g 65532 -m 0640 /dev/null "/etc/payment-gateway/$f"
  fi
done
```

Fill these files using the [Sadad fields](../sadad.example.json) and [client fields](../clients.example.json). Use a temporary pilot API key with no webhook receiver. Put the following non-secret values in `/etc/payment-gateway/runtime.env`. Replace the capitalized placeholders with the verified values.

```dotenv
GATEWAY_BIND_IP=GATEWAY_WIREGUARD_IP
GATEWAY_FIRST_ORDER_ID=APPROVED_FIRST_BANK_ORDER_ID
GATEWAY_IMAGE=sha256:VERIFIED_IMAGE_ID
GATEWAY_CLIENTS_SOURCE=/etc/payment-gateway/clients.json
```

```bash
cd /opt/payment-gateway
dc=(docker compose --env-file /etc/payment-gateway/runtime.env -f compose.yml -f compose.live.yml)
"${dc[@]}" config --quiet && "${dc[@]}" up -d --no-build --pull never
"${dc[@]}" ps
```

From Production, check the private upstream and public route while new starts are paused.

```bash
curl -fsS "http://${GATEWAY_WG_IP:?set the gateway WireGuard IP}:8080/healthz"
test "$(curl -sS -X POST -o /dev/null -w '%{http_code}' https://drshirmardi.com/pay/checkout/pause-probe)" = 503
```

Enable new starts only for the owner-approved test window. From Production, use the following private API request once with the approved amount in rial. Save the reference and resulting payment ID. Open the returned checkout URL privately to complete the payment.

```bash
set +x
read -rs -p 'Pilot API key: ' gateway_pilot_key
printf '\n'
read -r -p 'Approved amount in rial: ' gateway_pilot_amount
if [[ "$gateway_pilot_amount" =~ ^[1-9][0-9]{0,15}$ ]]; then
  gateway_pilot_reference="${gateway_pilot_reference:-pilot-$(date -u +%Y%m%dT%H%M%SZ)}"
  gateway_pilot_payload=$(printf '{"reference":"%s","amount":%s,"description":"Sadad acceptance payment"}' "$gateway_pilot_reference" "$gateway_pilot_amount")
  curl -fsS --config - --json "$gateway_pilot_payload" "http://${GATEWAY_WG_IP:?}:8080/pay/api/v1/payments" <<EOF
header = "Authorization: Bearer $gateway_pilot_key"
EOF
  printf '\n'
fi
```

Use the same reference for any retry of this API call. After the browser returns from Sadad, use the payment ID to query the stored result.

```bash
read -r -p 'Pilot payment ID: ' gateway_pilot_payment_id
curl -fsS --config - "http://${GATEWAY_WG_IP:?}:8080/pay/api/v1/payments/${gateway_pilot_payment_id:?}" <<EOF
header = "Authorization: Bearer $gateway_pilot_key"
EOF
printf '\n'
unset gateway_pilot_key
```

Pause new starts again after the test and keep the result and Callback reachable for any pending transaction.
