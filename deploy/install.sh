#!/usr/bin/env bash
set -Eeuo pipefail
set +x
umask 077

readonly IMAGE_NAME='ghcr.io/drshirmardi/payment-gateway'
readonly ENV_DIR='/etc/payment-gateway'
readonly ENV_FILE="$ENV_DIR/payment.env"
readonly APP_DIR='/opt/payment-gateway'
readonly COMPOSE_FILE="$APP_DIR/installer.compose.yml"
readonly DATA_DIR='/var/lib/payment-gateway/sqlite'
readonly bind_ip=${GATEWAY_BIND_IP:-127.0.0.1}
readonly production_ip=${GATEWAY_PRODUCTION_IP:-62.3.41.75}
readonly public_origin=${GATEWAY_PUBLIC_ORIGIN:-https://drshirmardi.com}
readonly public_port=${GATEWAY_PUBLIC_PORT:-38473}
readonly client_name=${GATEWAY_CLIENT_NAME:-pilot}
readonly client_return_origin=${GATEWAY_CLIENT_RETURN_ORIGIN:-$public_origin}
readonly first_order_id=${GATEWAY_FIRST_ORDER_ID:-}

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

[[ $bind_ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die 'The Gateway bind IP is invalid.'
if [[ $bind_ip != 127.0.0.1 ]]; then
  ip -o -4 addr show | awk -v ip="$bind_ip" '{sub(/\/.*/, "", $4); if ($4 == ip) found=1} END {exit !found}' || die 'The Gateway bind IP is not assigned to this server.'
  [[ $production_ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die 'The Production server IP is invalid.'
fi
[[ $public_origin =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || die 'The origin must use HTTPS and must not include a path.'
[[ $public_port =~ ^[1-9][0-9]{3,4}$ ]] && (( public_port >= 1024 && public_port <= 65535 )) || die 'The external port must be a number from 1024 to 65535.'
[[ $client_name =~ ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ ]] || die 'GATEWAY_CLIENT_NAME is invalid.'
[[ $client_return_origin =~ ^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?$ ]] || die 'GATEWAY_CLIENT_RETURN_ORIGIN must be an HTTPS origin without a path, query or fragment.'
if [[ -n $first_order_id ]]; then
  [[ $first_order_id =~ ^[1-9][0-9]{0,18}$ ]] || die 'GATEWAY_FIRST_ORDER_ID must be a positive integer.'
  (( ${#first_order_id} < 19 )) || [[ $first_order_id < 9223372036854775807 ]] || die 'GATEWAY_FIRST_ORDER_ID exceeds the supported range.'
fi

printf 'Live Sadad Gateway: http://%s:%s\n' "$bind_ip" "$public_port"
printf 'Public checkout: %s\n' "$public_origin"
printf 'Client return origin: %s\n' "$client_return_origin"
printf 'Rootful Docker administrators can read live credentials.\n'
if [[ $bind_ip == 127.0.0.1 ]]; then
  printf 'Configure the local Caddy HTTPS reverse proxy to use this loopback address.\n'
  read -r -p 'Continue with a loopback-only Gateway? [y/N]: ' confirm
else
  printf 'Direct upstream uses plain HTTP. Allow TCP %s only from %s in the provider and host firewalls.\n' "$public_port" "$production_ip"
  read -r -p 'Is the firewall restriction in place and do you accept this setup? [y/N]: ' confirm
fi
[[ $confirm == y || $confirm == yes ]] || die 'Installation stopped.'

read_sadad_id() {
  local LC_ALL=C.UTF-8 label=$1 value digit
  local persian='۰۱۲۳۴۵۶۷۸۹' arabic='٠١٢٣٤٥٦٧٨٩'
  while true; do
    read -r -p "Sadad $label ID: " value || return 1
    # Strip invisible direction and paste marks while preserving all digits.
    value=${value//[$'\u061c\u200b\u200c\u200d\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069\ufeff']/}
    value=${value//$'\u00a0'/ }
    value=${value#"${value%%[![:space:]]*}"}
    value=${value%"${value##*[![:space:]]}"}
    for digit in {0..9}; do
      value=${value//"${persian:digit:1}"/$digit}
      value=${value//"${arabic:digit:1}"/$digit}
    done
    if [[ $value =~ ^[0-9]{1,32}$ && $value =~ [1-9] ]]; then
      printf '%s' "$value"
      return
    fi
    printf 'Enter 1 to 32 digits, with at least one nonzero digit. Keep any leading zeros.\n' >&2
  done
}

image_source=${GATEWAY_LOCAL_IMAGE:-"$IMAGE_NAME:main"}
if [[ -n ${GATEWAY_LOCAL_IMAGE:-} && -n ${GATEWAY_IMAGE_DIGEST:-} ]]; then
  die 'Set either GATEWAY_LOCAL_IMAGE or GATEWAY_IMAGE_DIGEST.'
fi
if [[ -n ${GATEWAY_IMAGE_DIGEST:-} ]]; then
  [[ $GATEWAY_IMAGE_DIGEST =~ ^sha256:[0-9a-f]{64}$ ]] || die 'GATEWAY_IMAGE_DIGEST must be a sha256 digest.'
  image_source="$IMAGE_NAME@$GATEWAY_IMAGE_DIGEST"
fi

if [[ -n ${GATEWAY_LOCAL_IMAGE:-} ]]; then
  [[ $image_source =~ ^sha256:[0-9a-f]{64}$ ]] || die 'GATEWAY_LOCAL_IMAGE must be a Docker image ID (sha256:...).'
  docker image inspect "$image_source" >/dev/null || die 'Load the CI image with docker load before running the installer.'
  image_ref=$image_source
else
  printf 'Pulling %s\n' "$image_source"
  if ! docker pull "$image_source"; then
    printf 'GHCR pull failed. For a private package, enter a GitHub account with package access and a classic token with read:packages.\n'
    read -r -p 'GitHub username (Enter to stop): ' gh_user
    [[ -n $gh_user ]] || die 'Installation stopped. See the README for installation from a preloaded image.'
    read -r -s -p 'GitHub classic token (hidden): ' gh_token
    printf '\n'
    [[ -n $gh_token ]] || die 'The token cannot be empty.'

    docker_config=$(mktemp -d /tmp/payment-gateway-docker.XXXXXX)
    if ! printf '%s' "$gh_token" | docker --config "$docker_config" login ghcr.io --username "$gh_user" --password-stdin >/dev/null; then
      unset gh_token
      die 'GHCR login failed.'
    fi
    unset gh_token
    docker --config "$docker_config" pull "$image_source" || die 'GHCR pull failed. Check package access or use a preloaded image.'
  fi
  image_ref=$image_source
  if [[ $image_source == "$IMAGE_NAME:main" ]]; then
    repo_digests=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image_source") || die 'Could not inspect the downloaded image.'
    image_ref=$(printf '%s\n' "$repo_digests" | awk -v prefix="$IMAGE_NAME@sha256:" 'index($0, prefix)==1 {print; exit}')
    [[ ${image_ref#"$IMAGE_NAME@"} =~ ^sha256:[0-9a-f]{64}$ ]] || die 'Could not resolve the downloaded image digest.'
  fi
fi

sadad_merchant_id=$(read_sadad_id merchant) || die 'Merchant ID is required.'
sadad_terminal_id=$(read_sadad_id terminal) || die 'Terminal ID is required.'
while true; do
  read -r -s -p 'Sadad terminal key (hidden): ' sadad_terminal_key || die 'Terminal key is required.'
  printf '\n'
  [[ $sadad_terminal_key =~ ^[A-Za-z0-9+/]{32}$ ]] && break
  printf 'Enter the 32-character Base64 key provided by Sadad.\n' >&2
done

api_key=$(openssl rand -hex 32)
clients_json=$(printf '{"%s":{"apiKey":"%s","returnUrl":"%s","webhookUrl":"","webhookSecret":""}}' "$client_name" "$api_key" "$client_return_origin")

if [[ ! -d "$ENV_DIR" ]]; then
  install -d -o root -g root -m 0750 "$ENV_DIR"
fi
install -d -o root -g root -m 0750 "$APP_DIR"
install -d -o 65532 -g 65532 -m 0700 "$DATA_DIR"
{
  printf 'GATEWAY_ENV_FILE=%s\n' "$ENV_FILE"
  printf 'GATEWAY_BIND_IP=%s\n' "$bind_ip"
  printf 'GATEWAY_PUBLIC_PORT=%s\n' "$public_port"
  if [[ -n $first_order_id ]]; then
    printf 'GATEWAY_FIRST_ORDER_ID=%s\n' "$first_order_id"
  fi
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

{
  cat <<'YAML'
name: payment-gateway
services:
  gateway:
    image: ${GATEWAY_IMAGE:?set the image reference}
    env_file:
      - ${GATEWAY_ENV_FILE:?set the runtime env file}
    environment:
      GATEWAY_LISTEN: ":8080"
      GATEWAY_DB_PATH: /data/payments.sqlite
    ports:
      - "127.0.0.1:${GATEWAY_PUBLIC_PORT:?set the public port}:8080"
YAML
  if [[ $bind_ip != 127.0.0.1 ]]; then
    printf '%s\n' '      - "${GATEWAY_BIND_IP:?set the bind IP}:${GATEWAY_PUBLIC_PORT:?set the public port}:8080"'
  fi
  cat <<'YAML'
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
} > "$COMPOSE_FILE"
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

printf '\nGateway installed in LIVE Sadad mode.\n'
printf 'Local health check: http://127.0.0.1:%s/healthz\n' "$public_port"
if [[ $bind_ip == 127.0.0.1 ]]; then
  printf 'Check /healthz from Production over HTTPS using the Gateway Caddy hostname.\n'
else
  printf 'Production health check: http://%s:%s/healthz\n' "$bind_ip" "$public_port"
  printf 'Keep the source IP firewall restriction in place for the direct HTTP connection.\n'
fi
printf 'Pinned image: %s\n' "$image_ref"
printf 'API key for %s (shown only once): %s\n' "$client_name" "$api_key"
printf 'Sadad credentials were written to the protected environment file.\n'
printf 'Payment starts only after the Production Caddy route is configured and the owner sends a payment request.\n'
printf 'Environment file: %s (mode 0600)\n' "$ENV_FILE"
