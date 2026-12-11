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
  if [[ -n "${rollback_port:-}" ]]; then
    printf 'Restoring the previous Gateway configuration...\n' >&2
    if cp -- "$env_backup" "$staged_env" && mv -f -- "$staged_env" "$ENV_FILE" &&
        recreate_gateway "$rollback_port"; then
      printf 'Previous configuration restored. Gateway is healthy.\n' >&2
    else
      printf 'Rollback failed. Previous configuration: %s\n' "$env_backup" >&2
    fi
  fi
  if [[ -n "${staged_env:-}" ]]; then
    rm -f -- "$staged_env"
  fi
  if [[ -n "${docker_config:-}" && -d "$docker_config" && "$docker_config" == /tmp/payment-gateway-docker.* ]]; then
    rm -rf -- "$docker_config"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

usage() {
  printf '%s\n' 'Usage: bash install.sh [install|update|add-client]'
}

action=${1:-}
if [[ ${1:-} == -h || ${1:-} == --help ]]; then
  usage
  exit 0
fi
[[ $# -le 1 ]] || { usage >&2; exit 1; }
case "$action" in
  ''|install|update|add-client) ;;
  *) usage >&2; exit 1 ;;
esac

[[ ${EUID:-$(id -u)} -eq 0 ]] || die 'Run this installer as root.'
if [[ $action != update ]]; then
  [[ -t 0 && -t 1 ]] || die 'Use an interactive terminal for this action.'
fi
[[ $(uname -m) == x86_64 ]] || die 'This image is built for linux/amd64.'
command -v docker >/dev/null 2>&1 || die 'Docker is not installed.'
command -v curl >/dev/null 2>&1 || die 'curl is not installed.'
docker compose version >/dev/null 2>&1 || die 'Docker Compose is not available.'

command -v flock >/dev/null || die 'flock is required.'
exec 9>/run/lock/payment-gateway-installer.lock
flock -n 9 || die 'Another Gateway installer operation is running.'

resolve_image() {
  local image_source repo_digests gh_user gh_token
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
      [[ -t 0 && -t 1 ]] || die 'GHCR pull failed. Sign in to GHCR or retry in a terminal.'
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
}

compose=(env -u GATEWAY_IMAGE -u GATEWAY_ENV_FILE -u GATEWAY_PUBLIC_PORT -u GATEWAY_BIND_IP \
  docker compose --env-file "$ENV_FILE" -f "$COMPOSE_FILE")

gateway_healthy() {
  curl --noproxy '*' --fail --silent --max-time 2 "http://127.0.0.1:$1/healthz" >/dev/null
}

wait_for_gateway() {
  local attempt
  for ((attempt=1; attempt<=30; attempt++)); do
    if gateway_healthy "$1"; then
      return 0
    fi
    sleep 2
  done
  return 1
}

env_value() {
  awk -v prefix="$1=" 'index($0, prefix)==1 {count++; value=substr($0, length(prefix)+1)}
    END {if (count!=1 || value=="") exit 1; print value}' "$ENV_FILE"
}

recreate_gateway() {
  "${compose[@]}" config --quiet &&
    "${compose[@]}" up -d --no-deps --force-recreate --no-build --pull never gateway &&
    wait_for_gateway "$1"
}

maintain_gateway() {
  local port old_image client origin webhook credentials timestamp
  port=$(env_value GATEWAY_PUBLIC_PORT) || die 'Missing or duplicate GATEWAY_PUBLIC_PORT.'
  [[ $port =~ ^[1-9][0-9]{3,4}$ ]] && (( port >= 1024 && port <= 65535 )) ||
    die 'Invalid GATEWAY_PUBLIC_PORT.'
  old_image=$(env_value GATEWAY_IMAGE) || die 'Missing or duplicate GATEWAY_IMAGE.'
  [[ $old_image =~ ^(ghcr\.io/drshirmardi/payment-gateway@)?sha256:[0-9a-f]{64}$ ]] ||
    die 'Expected a pinned GATEWAY_IMAGE from the installer.'
  docker image inspect "$old_image" >/dev/null || die 'The current image must be available locally for rollback.'
  "${compose[@]}" config --quiet || die 'The existing Compose configuration is invalid.'
  command -v python3 >/dev/null || die 'Install python3 to run Gateway maintenance.'

  if [[ $action == update ]]; then
    resolve_image
    if [[ $old_image == "$image_ref" ]]; then
      local running_container
      running_container=$("${compose[@]}" ps -q gateway)
      if [[ -n $running_container && $(docker inspect --format '{{.Config.Image}}' "$running_container") == "$image_ref" ]] &&
          gateway_healthy "$port"; then
        printf 'Gateway is already up to date.\n'
        return
      fi
    fi
    timestamp=$(date -u +%Y%m%dT%H%M%SZ)
    printf 'Backing up SQLite...\n'
    "${compose[@]}" exec -T gateway /gateway backup "/data/payments-before-$timestamp.sqlite" ||
      die 'SQLite backup failed. Update stopped.'
    printf 'SQLite backup: %s/payments-before-%s.sqlite\n' "$DATA_DIR" "$timestamp"
  else
    read -r -p 'Client name: ' client
    read -r -p 'Return URL (HTTPS): ' origin
    read -r -p 'Webhook URL (HTTPS, Enter to skip): ' webhook
  fi

  staged_env=$(mktemp "$ENV_DIR/.payment.env.XXXXXX")
  credentials=$(prepare_environment "$action" "$staged_env" "${image_ref:-}" "${client:-}" "${origin:-}" "${webhook:-}") ||
    die 'Could not prepare Gateway configuration.'
  env_backup=$(mktemp "$ENV_DIR/payment.env.before.XXXXXX")
  cp -- "$ENV_FILE" "$env_backup"
  printf 'Applying %s and checking Gateway health...\n' "$action"
  rollback_port=$port
  mv -f -- "$staged_env" "$ENV_FILE"
  recreate_gateway "$port" || die 'Gateway failed to start or pass its health check.'
  unset rollback_port
  printf 'Gateway is healthy. Previous configuration: %s\n' "$env_backup"
  if [[ $action == update ]]; then
    printf 'Pinned image: %s\n' "$image_ref"
  else
    printf 'Client %s added. Copy its credentials from %s to the backend config.\n' "$client" "$credentials"
  fi
}

prepare_environment() {
  python3 - "$ENV_FILE" "$@" 3< <(
    if [[ $1 == add-client ]]; then
      "${compose[@]}" config --format json
    fi
  ) <<'PY'
import json
import os
import re
import secrets
import sys
import tempfile
from pathlib import Path
from urllib.parse import urlsplit

source, action, staged, image, client, origin, webhook = sys.argv[1:]
lines = Path(source).read_text().splitlines(keepends=True)
prefix = "GATEWAY_IMAGE=" if action == "update" else "GATEWAY_CLIENTS_JSON="
matches = [i for i, line in enumerate(lines) if line.startswith(prefix)]
if len(matches) != 1:
    raise SystemExit(f"Expected exactly one {prefix[:-1]} setting.")
index = matches[0]
if action == "update":
    lines[index] = prefix + image + "\n"
    Path(staged).write_text("".join(lines))
    sys.exit(0)

def valid_https(value):
    try:
        url = urlsplit(value)
        return (
            url.scheme == "https"
            and bool(url.hostname)
            and url.username is None
            and url.password is None
            and (url.port is None or url.port > 0)
            and not re.search(r"[\s\x00-\x1f\x7f#\\]", value)
        )
    except ValueError:
        return False

if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:-]{0,127}", client):
    raise SystemExit("Invalid client name.")
if not valid_https(origin) or (webhook and not valid_https(webhook)):
    raise SystemExit("Use absolute HTTPS URLs without credentials or fragments.")

# Read the effective JSON so existing Compose interpolation and quoting are preserved.
try:
    with os.fdopen(3) as resolved:
        environment = json.load(resolved)["services"]["gateway"]["environment"]
    clients = json.loads(environment["GATEWAY_CLIENTS_JSON"])
except (KeyError, TypeError, ValueError):
    raise SystemExit("Could not read the Gateway client map from Compose.") from None
if not isinstance(clients, dict) or not clients:
    raise SystemExit("Expected an existing client map.")
if client in clients:
    raise SystemExit(f"Client {client} already exists. Its credentials were kept.")

api_key = secrets.token_hex(32)
webhook_secret = secrets.token_hex(32) if webhook else ""
clients[client] = {
    "apiKey": api_key,
    "returnUrl": origin,
    "webhookUrl": webhook,
    "webhookSecret": webhook_secret,
}
# Single quotes keep Docker Compose from interpolating URL and key contents.
encoded = json.dumps(clients, separators=(",", ":")).replace("'", "\\u0027")
lines[index] = prefix + "'" + encoded + "'\n"
Path(staged).write_text("".join(lines))

with tempfile.NamedTemporaryFile(mode="w", prefix="payment-gateway-" + client.replace(":", "-") + "-",
                                 suffix=".txt", dir="/root", delete=False) as output:
    output.write(f"gateway_api_key={api_key}\n")
    if webhook_secret:
        output.write(f"webhook_secret={webhook_secret}\n")
    print(output.name)
PY
}

if [[ -f "$ENV_FILE" && ! -L "$ENV_FILE" && -f "$COMPOSE_FILE" && ! -L "$COMPOSE_FILE" ]]; then
  if [[ -z $action ]]; then
    printf 'Gateway is installed.\n1) Update image\n2) Add client\n'
    read -r -p 'Choose [1/2, Enter to exit]: ' choice
    case "$choice" in
      1) action=update ;;
      2) action=add-client ;;
      '') exit 0 ;;
      *) die 'Choose 1 or 2.' ;;
    esac
  fi
  [[ $action != install ]] || die 'Gateway is already installed. Use update or add-client.'
  maintain_gateway
  exit 0
fi
[[ -z $action || $action == install ]] || die 'Could not find both installer configuration files.'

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

command -v openssl >/dev/null || die 'openssl is not installed.'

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
  local persian='Ãƒâ€ºÃ‚Â°Ãƒâ€ºÃ‚Â±Ãƒâ€ºÃ‚Â²Ãƒâ€ºÃ‚Â³Ãƒâ€ºÃ‚Â´Ãƒâ€ºÃ‚ÂµÃƒâ€ºÃ‚Â¶Ãƒâ€ºÃ‚Â·Ãƒâ€ºÃ‚Â¸Ãƒâ€ºÃ‚Â¹' arabic='Ãƒâ„¢Ã‚Â Ãƒâ„¢Ã‚Â¡Ãƒâ„¢Ã‚Â¢Ãƒâ„¢Ã‚Â£Ãƒâ„¢Ã‚Â¤Ãƒâ„¢Ã‚Â¥Ãƒâ„¢Ã‚Â¦Ãƒâ„¢Ã‚Â§Ãƒâ„¢Ã‚Â¨Ãƒâ„¢Ã‚Â©'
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

resolve_image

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

"${compose[@]}" config --quiet || die 'Compose configuration is invalid. Files were kept for inspection.'
"${compose[@]}" up -d --no-build --pull never || die 'Starting the container failed. Files were kept for inspection.'

if ! wait_for_gateway "$public_port"; then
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
