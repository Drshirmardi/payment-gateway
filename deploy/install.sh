#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

readonly IMAGE_NAME='ghcr.io/drshirmradi/payment-gateway'
readonly ENV_DIR='/etc/payment-gateway'
readonly ENV_FILE="$ENV_DIR/payment.env"
readonly APP_DIR='/opt/payment-gateway'
readonly COMPOSE_FILE="$APP_DIR/installer.compose.yml"
readonly DATA_DIR='/var/lib/payment-gateway/sqlite'
readonly DEFAULT_BIND_IP='87.248.156.103'
readonly DEFAULT_PRODUCTION_IP='62.3.41.75'
readonly DEFAULT_ORIGIN='https://drshirmardi.com'

die() {
  printf 'خطا: %s\n' "$1" >&2
  exit 1
}

cleanup() {
  if [[ -n "${docker_config:-}" && -d "$docker_config" && "$docker_config" == /tmp/payment-gateway-docker.* ]]; then
    rm -rf -- "$docker_config"
  fi
}
trap cleanup EXIT

[[ ${EUID:-$(id -u)} -eq 0 ]] || die 'این نصب‌کننده را با root اجرا کن.'
[[ -t 0 && -t 1 ]] || die 'این اسکریپت باید در ترمینال تعاملی اجرا شود.'
[[ $(uname -m) == x86_64 ]] || die 'این image برای linux/amd64 ساخته می‌شود.'
command -v docker >/dev/null 2>&1 || die 'Docker نصب نیست.'
command -v curl >/dev/null 2>&1 || die 'curl نصب نیست.'
command -v openssl >/dev/null 2>&1 || die 'openssl نصب نیست.'
docker compose version >/dev/null 2>&1 || die 'Docker Compose در دسترس نیست.'

if [[ -e "$ENV_FILE" || -L "$ENV_FILE" || -e "$COMPOSE_FILE" || -L "$COMPOSE_FILE" ]]; then
  die 'فایل نصب قبلی پیدا شد؛ هیچ فایلی بازنویسی نشد.'
fi
if [[ -e "$APP_DIR" || -L "$APP_DIR" ]]; then
  die "$APP_DIR از قبل وجود دارد؛ برای محافظت از فایل‌های قبلی، نصب متوقف شد."
fi
if [[ -n "$(docker ps -aq --filter label=com.docker.compose.project=payment-gateway)" ]]; then
  die 'پروژهٔ Docker با نام payment-gateway وجود دارد؛ چیزی تغییر نکرد.'
fi
if [[ -e "$DATA_DIR" || -L "$DATA_DIR" ]]; then
  die "$DATA_DIR از قبل وجود دارد؛ برای محافظت از داده‌های قبلی، نصب متوقف شد."
fi
[[ ! -e "$ENV_DIR" || -d "$ENV_DIR" ]] || die "$ENV_DIR مسیر پوشه نیست."

printf 'نصب اولیهٔ Payment Gateway در حالت mock انجام می‌شود؛ کلید سداد وارد نکن.\n'
printf 'اول در فایروال پنل سرور فقط TCP 8080 از IP سرور Production مجاز کن.\n'
read -r -p "IP سرور Production [${DEFAULT_PRODUCTION_IP}]: " production_ip
production_ip=${production_ip:-$DEFAULT_PRODUCTION_IP}
[[ $production_ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die 'IP سرور Production معتبر نیست.'
read -r -p 'قانون فایروال پنل اعمال شده؟ برای ادامه yes بنویس: ' firewall_confirm
[[ $firewall_confirm == yes ]] || die 'فایروال را محدود کن و نصب‌کننده را دوباره اجرا کن.'

read -r -p "IP اتصال Gateway [${DEFAULT_BIND_IP}]: " bind_ip
bind_ip=${bind_ip:-$DEFAULT_BIND_IP}
[[ $bind_ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die 'IP اتصال Gateway معتبر نیست.'
ip -o -4 addr show | awk '{sub(/\/.*/, "", $4); print $4}' | grep -Fxq "$bind_ip" || die 'این IP روی سرور نصب‌شده نیست.'

read -r -p "آدرس اصلی سایت [${DEFAULT_ORIGIN}]: " public_origin
public_origin=${public_origin:-$DEFAULT_ORIGIN}
[[ $public_origin =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || die 'آدرس باید HTTPS و بدون path باشد.'

read -r -p 'Image digest خروجی GitHub Actions (sha256:...): ' image_digest
[[ $image_digest =~ ^sha256:[0-9a-f]{64}$ ]] || die 'digest باید sha256 و 64 رقم هگز باشد.'
image_ref="$IMAGE_NAME@$image_digest"

docker_config=$(mktemp -d /tmp/payment-gateway-docker.XXXXXX)
export DOCKER_CONFIG="$docker_config"
if ! docker pull "$image_ref" >/dev/null 2>&1; then
  printf 'دریافت عمومی image ممکن نشد؛ برای package خصوصی توکن read:packages لازم است.\n'
  read -r -p 'GitHub username: ' gh_user
  [[ -n $gh_user ]] || die 'GitHub username خالی است.'
  read -r -s -p 'GitHub token با دسترسی read:packages: ' gh_token
  printf '\n'
  [[ -n $gh_token ]] || die 'توکن خالی است.'
  if ! printf '%s' "$gh_token" | docker login ghcr.io --username "$gh_user" --password-stdin >/dev/null; then
    unset gh_token
    die 'ورود به GHCR ناموفق بود.'
  fi
  unset gh_token
  docker pull "$image_ref" >/dev/null || die 'دریافت image از GHCR ناموفق بود.'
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
  printf 'GATEWAY_FIRST_ORDER_ID=1\n'
  printf 'GATEWAY_IMAGE=%s\n' "$image_ref"
  printf 'GATEWAY_MODE=mock\n'
  printf 'GATEWAY_PUBLIC_ORIGIN=%s\n' "$public_origin"
  printf 'GATEWAY_CLIENTS_JSON=%s\n' "$clients_json"
  printf 'GATEWAY_SADAD_MERCHANT_ID=\n'
  printf 'GATEWAY_SADAD_TERMINAL_ID=\n'
  printf 'GATEWAY_SADAD_TERMINAL_KEY=\n'
} > "$ENV_FILE"
chmod 0600 "$ENV_FILE"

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
      - "127.0.0.1:8080:8080"
      - "${GATEWAY_BIND_IP:?set the bind IP}:8080:8080"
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
"${compose[@]}" config --quiet || die 'تنظیم Compose معتبر نیست؛ فایل‌ها برای بررسی باقی ماندند.'
"${compose[@]}" up -d --no-build --pull never || die 'اجرای کانتینر ناموفق بود؛ فایل‌ها برای بررسی باقی ماندند.'

healthy=false
for _ in $(seq 1 30); do
  if curl --fail --silent --show-error http://127.0.0.1:8080/healthz >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 2
done

if [[ $healthy != true ]]; then
  "${compose[@]}" logs --tail=50 gateway >&2 || true
  die 'سرویس بالا نیامد؛ لاگ بالا را بررسی کن. داده یا فایل تنظیمات حذف نشد.'
fi

printf '\nGateway در حالت mock نصب شد.\n'
printf 'سلامت محلی: http://127.0.0.1:8080/healthz\n'
printf 'آدرس برای بررسی از Production: http://%s:8080/healthz\n' "$bind_ip"
printf 'Image ثابت استفاده‌شده: %s\n' "$image_ref"
printf 'Pilot API key (فقط یک بار نمایش داده می‌شود): %s\n' "$api_key"
printf 'کلید واقعی سداد وارد نشده و پرداخت واقعی فعال نیست.\n'
printf 'فایل env: %s (مجوز 0600)\n' "$ENV_FILE"
