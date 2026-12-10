#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

readonly IMAGE_NAME='ghcr.io/drshirmardi/payment-gateway'
readonly ENV_DIR='/etc/payment-gateway'
readonly ENV_FILE="$ENV_DIR/payment.env"
readonly APP_DIR='/opt/payment-gateway'
readonly COMPOSE_FILE="$APP_DIR/installer.compose.yml"
readonly DATA_DIR='/var/lib/payment-gateway/sqlite'
readonly DEFAULT_BIND_IP='87.248.156.103'
readonly DEFAULT_PRODUCTION_IP='62.3.41.75'
readonly DEFAULT_ORIGIN='https://drshirmardi.com'
readonly DEFAULT_PUBLIC_PORT='38473'

die() {
  printf 'Error: %s\n' "$1" >&2
  exit 1
}

cleanup() {
  if [[ -n "${docker_config:-}" && -d "$docker_config" && "$docker_config" == /tmp/payment-gateway-docker.* ]]; then
    rm -rf -- "$docker_config"
  fi
}
trap cleanup EXIT

[[ ${EUID:-$(id -u)} -eq 0 ]] || die 'Run this installer as root.'
[[ -t 0 && -t 1 ]] || die 'This installer must run in an interactive terminal.'
[[ $(uname -m) == x86_64 ]] || die 'This image is built for linux/amd64.'
command -v docker >/dev/null 2>&1 || die 'Docker is not installed.'
command -v curl >/dev/null 2>&1 || die 'curl is not installed.'
command -v openssl >/dev/null 2>&1 || die 'openssl is not installed.'
docker compose version >/dev/null 2>&1 || die 'Docker Compose is not available.'

if [[ -e "$ENV_FILE" || -L "$ENV_FILE" || -e "$COMPOSE_FILE" || -L "$COMPOSE_FILE" ]]; then
  die 'An existing installation file was found. No files were overwritten.'
fi
if [[ -e "$APP_DIR" || -L "$APP_DIR" ]]; then
  die "$APP_DIR already exists. Installation stopped to protect existing files."
fi
if [[ -n "$(docker ps -aq --filter label=com.docker.compose.project=payment-gateway)" ]]; then
  die 'A Docker project named payment-gateway already exists. Nothing was changed.'
fi
if [[ -e "$DATA_DIR" || -L "$DATA_DIR" ]]; then
  die "$DATA_DIR already exists. Installation stopped to protect existing data."
fi
[[ ! -e "$ENV_DIR" || -d "$ENV_DIR" ]] || die "$ENV_DIR exists and is not a directory."

printf 'This installer sets up Payment Gateway in LIVE Sadad mode over plain HTTP.\n'
printf 'Keep TCP %s restricted to the Production server IP in both provider and host firewalls.\n' "$DEFAULT_PUBLIC_PORT"
printf 'HTTP does not encrypt traffic between the two servers. Do not use this setup on an untrusted network.\n'
read -r -p "Production server IP [${DEFAULT_PRODUCTION_IP}]: " production_ip
production_ip=${production_ip:-$DEFAULT_PRODUCTION_IP}
[[ $production_ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die 'The Production server IP is invalid.'
read -r -p 'Are both provider and host firewalls restricted to this source IP and port? Type yes to continue: ' firewall_confirm
[[ $firewall_confirm == yes ]] || die 'Restrict both firewall rules, then run this installer again.'
read -r -p 'Do you trust every rootful Docker administrator on this host with Sadad credentials? Type TRUST to continue: ' docker_trust
[[ $docker_trust == TRUST ]] || die 'Do not install live credentials until Docker administrator access is reviewed.'
read -r -p 'Do you accept unencrypted HTTP between the Gateway and Production? Type ACCEPT_HTTP to continue: ' http_confirm
[[ $http_confirm == ACCEPT_HTTP ]] || die 'HTTP was not accepted. Installation stopped.'

read -r -p "Gateway bind IP [${DEFAULT_BIND_IP}]: " bind_ip
bind_ip=${bind_ip:-$DEFAULT_BIND_IP}
[[ $bind_ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die 'The Gateway bind IP is invalid.'
ip -o -4 addr show | awk '{sub(/\/.*/, "", $4); print $4}' | grep -Fxq "$bind_ip" || die 'This IP is not assigned to this server.'

read -r -p "Public site origin [${DEFAULT_ORIGIN}]: " public_origin
public_origin=${public_origin:-$DEFAULT_ORIGIN}
[[ $public_origin =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || die 'The origin must use HTTPS and must not include a path.'

read -r -p "External Gateway port [${DEFAULT_PUBLIC_PORT}]: " public_port
public_port=${public_port:-$DEFAULT_PUBLIC_PORT}
[[ $public_port =~ ^[0-9]{1,5}$ ]] && (( 10#$public_port >= 1024 && 10#$public_port <= 65535 )) || die 'The external port must be a number from 1024 to 65535.'

read -r -p 'First Sadad order ID (must exceed every ID already used on this terminal): ' first_order_id
[[ $first_order_id =~ ^[1-9][0-9]{0,18}$ ]] || die 'The first order ID must be a positive integer.'
(( ${#first_order_id} < 19 )) || [[ $first_order_id < 9223372036854775807 ]] || die 'The first order ID exceeds the supported range.'
read -r -p 'Are old issuers paused, all old attempts reconciled, and is this ID above every issued ID? Type yes to continue: ' order_confirm
[[ $order_confirm == yes ]] || die 'Reconcile the old terminal records and choose a safe order ID before installation.'

read -r -p 'Sadad merchant ID: ' sadad_merchant_id
[[ $sadad_merchant_id =~ ^[1-9][0-9]{0,31}$ ]] || die 'The Sadad merchant ID is invalid.'
read -r -p 'Sadad terminal ID: ' sadad_terminal_id
[[ $sadad_terminal_id =~ ^[1-9][0-9]{0,31}$ ]] || die 'The Sadad terminal ID is invalid.'
read -r -s -p 'Sadad terminal key (Base64, 24 decoded bytes): ' sadad_terminal_key
printf '\n'
[[ $sadad_terminal_key =~ ^[A-Za-z0-9+/]{32}$ ]] || die 'The Sadad terminal key must be Base64 encoded.'
terminal_key_bytes=$(printf '%s' "$sadad_terminal_key" | openssl base64 -d -A 2>/dev/null | wc -c | tr -d '[:space:]') || die 'The Sadad terminal key is invalid.'
[[ $terminal_key_bytes == 24 ]] || die 'The Sadad terminal key must decode to 24 bytes.'

read -r -p 'GitHub Actions image digest (sha256:...): ' image_digest
[[ $image_digest =~ ^sha256:[0-9a-f]{64}$ ]] || die 'The digest must use sha256 and contain 64 hexadecimal characters.'
image_ref="$IMAGE_NAME@$image_digest"

docker_config=$(mktemp -d /tmp/payment-gateway-docker.XXXXXX)
export DOCKER_CONFIG="$docker_config"
if ! docker pull "$image_ref" >/dev/null 2>&1; then
  printf 'The image could not be pulled anonymously. A read:packages token is required for a private package.\n'
  read -r -p 'GitHub username: ' gh_user
  [[ -n $gh_user ]] || die 'GitHub username cannot be empty.'
  read -r -s -p 'GitHub token with read:packages access: ' gh_token
  printf '\n'
  [[ -n $gh_token ]] || die 'The token cannot be empty.'
  if ! printf '%s' "$gh_token" | docker login ghcr.io --username "$gh_user" --password-stdin >/dev/null; then
    unset gh_token
    die 'GHCR login failed.'
  fi
  unset gh_token
  docker pull "$image_ref" >/dev/null || die 'Pulling the image from GHCR failed.'
fi
docker logout ghcr.io >/dev/null 2>&1 || true

api_key=$(openssl rand -hex 32)
clients_json=$(printf '{"pilot":{"apiKey":"%s","returnUrl":"","webhookUrl":"","webhookSecret":""}}' "$api_key")

if [[ ! -d "$ENV_DIR" ]]; then
  install -d -o root -g root -m 0750 "$ENV_DIR"
fi
install -d -o root -g root -m 0750 "$APP_DIR"
install -d -o 65532 -g 65532 -m 0700 "$DATA_DIR"
{
  printf 'GATEWAY_ENV_FILE=%s\n' "$ENV_FILE"
  printf 'GATEWAY_BIND_IP=%s\n' "$bind_ip"
  printf 'GATEWAY_PUBLIC_PORT=%s\n' "$public_port"
  printf 'GATEWAY_FIRST_ORDER_ID=%s\n' "$first_order_id"
  printf 'GATEWAY_IMAGE=%s\n' "$image_ref"
  printf 'GATEWAY_MODE=live\n'
  printf 'GATEWAY_PUBLIC_ORIGIN=%s\n' "$public_origin"
  printf 'GATEWAY_CLIENTS_JSON=%s\n' "$clients_json"
  printf 'GATEWAY_SADAD_MERCHANT_ID=%s\n' "$sadad_merchant_id"
  printf 'GATEWAY_SADAD_TERMINAL_ID=%s\n' "$sadad_terminal_id"
  printf 'GATEWAY_SADAD_TERMINAL_KEY=%s\n' "$sadad_terminal_key"
} > "$ENV_FILE"
chmod 0600 "$ENV_FILE"
unset sadad_terminal_key

cat > "$COMPOSE_FILE" <<'YAML'
name: payment-gateway
services:
  gateway:
    image: ${GATEWAY_IMAGE:?set the image digest}
    env_file:
      - ${GATEWAY_ENV_FILE:?set the runtime env file}
    environment:
      GATEWAY_LISTEN: ":8080"
      GATEWAY_DB_PATH: /data/payments.sqlite
    ports:
      - "127.0.0.1:${GATEWAY_PUBLIC_PORT:?set the public port}:8080"
      - "${GATEWAY_BIND_IP:?set the bind IP}:${GATEWAY_PUBLIC_PORT:?set the public port}:8080"
    volumes:
      - type: bind
        source: /var/lib/payment-gateway/sqlite
        target: /data
        bind:
          create_host_path: false
    init: true
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    cpus: 1
    mem_limit: 256m
    restart: unless-stopped
    stop_grace_period: 25s
YAML
chmod 0644 "$COMPOSE_FILE"

compose=(docker compose --env-file "$ENV_FILE" -f "$COMPOSE_FILE")
"${compose[@]}" config --quiet || die 'Compose configuration is invalid. Files were kept for inspection.'
"${compose[@]}" up -d --no-build --pull never || die 'Starting the container failed. Files were kept for inspection.'

healthy=false
for _ in $(seq 1 30); do
  if curl --fail --silent --show-error "http://127.0.0.1:${public_port}/healthz" >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 2
done

if [[ $healthy != true ]]; then
  "${compose[@]}" logs --tail=50 gateway >&2 || true
  die 'The service did not become healthy. Review the logs above. No data or configuration was removed.'
fi

printf '\nGateway installed in LIVE Sadad mode over plain HTTP.\n'
printf 'Local health check: http://127.0.0.1:%s/healthz\n' "$public_port"
printf 'Production health check: http://%s:%s/healthz\n' "$bind_ip" "$public_port"
printf 'Pinned image: %s\n' "$image_ref"
printf 'Pilot API key (shown only once): %s\n' "$api_key"
printf 'Sadad credentials were written to the protected environment file.\n'
printf 'Payment starts only after the Production Caddy route is configured and the owner sends a payment request.\n'
printf 'The HTTP connection is not encrypted. Keep the source IP firewall restriction in place.\n'
printf 'Environment file: %s (mode 0600)\n' "$ENV_FILE"
