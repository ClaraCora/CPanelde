#!/bin/sh
set -eu

REPOSITORY="ClaraCora/CPP"
SERVICE_NAME="corade"
SYSTEMD_SERVICE_NAME="corade.service"
BINARY_PATH="/usr/local/bin/corade"
CLI_PATH="/usr/local/bin/coradectl"
CONFIG_DIR="/etc/corade"
CONFIG_FILE="${CONFIG_DIR}/config.yml"
ENV_FILE="${CONFIG_DIR}/agent.env"
SYSTEMD_SERVICE_FILE="/etc/systemd/system/${SYSTEMD_SERVICE_NAME}"
OPENRC_SERVICE_FILE="/etc/init.d/${SERVICE_NAME}"
OPENRC_LOG_DIR="/var/log/corade"
OPENRC_LOG_FILE="${OPENRC_LOG_DIR}/corade.log"
ACTION="install"
CONTROL_URL="${CORADE_CONTROL_URL:-}"
COMMUNICATION_KEY="${CORADE_AGENT_TOKEN:-}"
MACHINE_ID=""
PANEL_PUBLIC_KEY=""
KERNEL_TYPE="xray"
HEALTH_PORT="65530"
BINARY_SOURCE=""
VERSION="latest"
INIT_SYSTEM=""
SWITCHING=0
LOCKED=0
SWAP_DIR=""
LOCK_DIR="/run/lock/corade-offline-upgrade.lock"
RELEASE_PUBLIC_KEY_FILE=""

usage() {
  cat <<'HELP'
Corade Agent installer

Usage:
  install.sh [install] --control-url URL --communication-key KEY --machine-id ID [options]
  install.sh upgrade [--version VERSION]

Required for install:
  --control-url URL            CPanel public URL
  --communication-key KEY     One-use machine enrollment credential (expires after 30 minutes)
  --machine-id ID             CPanel server ID
  --panel-public-key KEY      Pinned CPanel Ed25519 public key

Optional:
  --kernel singbox|xray       Default kernel type (default: xray)
  --health-port PORT          Local health endpoint (default: 65530)
  --binary PATH               Install a local Corade binary
  --version VERSION           CPP Corade release version (default: latest)
  --help                      Show this help

CORADE_CONTROL_URL and CORADE_AGENT_TOKEN may be used instead of putting those
values on the command line. Both systemd and Alpine OpenRC are supported.
HELP
}

log() { printf '[corade] %s\n' "$*"; }
fail() { printf '[corade] ERROR: %s\n' "$*" >&2; exit 1; }

if [ "${1:-}" = "install" ] || [ "${1:-}" = "upgrade" ]; then
  ACTION="$1"
  shift
fi

while [ "$#" -gt 0 ]; do
  case "$1" in
    --control-url) CONTROL_URL="${2:-}"; shift 2 ;;
    --communication-key) COMMUNICATION_KEY="${2:-}"; shift 2 ;;
    --machine-id) MACHINE_ID="${2:-}"; shift 2 ;;
    --panel-public-key) PANEL_PUBLIC_KEY="${2:-}"; shift 2 ;;
    --kernel) KERNEL_TYPE="${2:-}"; shift 2 ;;
    --health-port) HEALTH_PORT="${2:-}"; shift 2 ;;
    --binary) BINARY_SOURCE="${2:-}"; shift 2 ;;
    --version) VERSION="${2:-}"; shift 2 ;;
    --help|-h) usage; exit 0 ;;
    *) fail "unknown argument: $1" ;;
  esac
done

[ "$(id -u)" -eq 0 ] || fail "run this installer as root"
command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required"
command -v openssl >/dev/null 2>&1 || fail "OpenSSL 3 with Ed25519 support is required"

detect_init_system() {
  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    INIT_SYSTEM="systemd"
    return
  fi
  if command -v rc-service >/dev/null 2>&1 && command -v rc-update >/dev/null 2>&1; then
    INIT_SYSTEM="openrc"
    return
  fi
  fail "a running systemd or OpenRC installation is required"
}

service_file_exists() {
  case "$INIT_SYSTEM" in
    systemd) [ -f "$SYSTEMD_SERVICE_FILE" ] ;;
    openrc) [ -f "$OPENRC_SERVICE_FILE" ] ;;
  esac
}

service_reload_manager() {
  if [ "$INIT_SYSTEM" = "systemd" ]; then
    systemctl daemon-reload
  fi
}

service_enable() {
  case "$INIT_SYSTEM" in
    systemd) systemctl enable "$SYSTEMD_SERVICE_NAME" ;;
    openrc) rc-update add "$SERVICE_NAME" default ;;
  esac
}

service_restart() {
  case "$INIT_SYSTEM" in
    systemd) systemctl restart "$SYSTEMD_SERVICE_NAME" ;;
    openrc) rc-service "$SERVICE_NAME" restart ;;
  esac
}

service_is_active() {
  case "$INIT_SYSTEM" in
    systemd) systemctl is-active --quiet "$SYSTEMD_SERVICE_NAME" ;;
    openrc) rc-service --quiet "$SERVICE_NAME" status ;;
  esac
}

print_service_logs() {
  case "$INIT_SYSTEM" in
    systemd) journalctl -u "$SYSTEMD_SERVICE_NAME" -n 50 --no-pager >&2 || true ;;
    openrc) tail -n 50 "$OPENRC_LOG_FILE" >&2 2>/dev/null || true ;;
  esac
}

detect_init_system
log "detected init system: ${INIT_SYSTEM}"

case "$(uname -m)" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) fail "unsupported architecture: $(uname -m)" ;;
esac

umask 077
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT
trap 'exit 130' HUP INT TERM
STAGED_BINARY="${TMP_DIR}/corade"
STAGED_CLI="${TMP_DIR}/coradectl"
STAGED_OPENRC_SERVICE="${TMP_DIR}/corade.openrc"
AGENT_ARTIFACT="corade-linux-${ARCH}"
CLI_ARTIFACT="coradectl-linux-${ARCH}"

ensure_release_public_key() {
  RELEASE_PUBLIC_KEY_FILE="${TMP_DIR}/release-public-key.pem"
  cat >"$RELEASE_PUBLIC_KEY_FILE" <<'CORADE_RELEASE_PUBLIC_KEY'
-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAfdTCCGP0bVOLETELjtMHSKW6o7KLwO2A1tzt9xvW2GE=
-----END PUBLIC KEY-----
CORADE_RELEASE_PUBLIC_KEY
}

# BEGIN panel archive downloader
# Return the total representation size (-1 for chunked 200) after checking the
# final response block, including the byte range, before appending any bytes.
panel_response_size() {
  LC_ALL=C awk -v code="$2" -v offset="$3" -v received="$4" -v completed="$5" -v limit="$6" '
    { sub(/\r$/, "") }
    /^HTTP\/[0-9.]+[ \t]+[0-9][0-9][0-9]([ \t]|$)/ {
      status=$2; in_headers=1; invalid=0; length_set=0; range_set=0; size=-1; next
    }
    /^$/ { in_headers=0; next }
    in_headers {
      if (!match($0, /:/)) next
      name=tolower(substr($0, 1, RSTART-1)); value=substr($0,RSTART+1)
      sub(/^[ \t]+/,"",value); sub(/[ \t]+$/,"",value)
      if (name=="content-length") {
        if (length_set++ || value !~ /^[0-9]+$/ || value+0 > limit) invalid=1
        size=value+0
      } else if (name=="content-range") {
        if (range_set++ || tolower(value) !~ /^bytes [0-9]+-[0-9]+\/[0-9]+$/) invalid=1
        split(substr(value,7), r, /[-\/]/)
      } else if (name=="content-encoding" && tolower(value)!="identity") invalid=1
    }
    END {
      if (invalid || status != code || received+0 > limit) exit 1
      if (code == 206) {
        first=r[1]+0; last=r[2]+0; total=r[3]+0
        if (!range_set || !offset || first!=offset || last<first || total<=last || total>limit) exit 1
        expected=last-first+1
        if (length_set && size!=expected) exit 1
      } else {
        if (range_set) exit 1
        expected=size; total=size
      }
      if (expected>=0 && (received+0>expected || (completed==0 && received+0!=expected))) exit 1
      printf "%.0f\n", total
    }
  ' "$1"
}

download_panel_archive() (
  url=$1 destination=$2 deadline=$3
  limit=536870912
  headers="$destination.headers" chunk="$destination.chunk" prefix="$destination.part"
  trap 'rm -f -- "$headers" "$chunk" "$prefix"' EXIT
  trap 'exit 130' HUP INT TERM
  : >"$prefix" || return 1
  offset=0 known_total=-1 attempt=0 delay=1
  while [ "$attempt" -lt 12 ]; do
    attempt=$((attempt + 1))
    remaining=$((deadline - $(date +%s)))
    [ "$remaining" -gt 0 ] || return 75
    # A stalled connection must yield while the task still has time to resume.
    # A healthy slow connection may use all remaining time.
    set -- -q --globoff --proto '=https' --fail --silent --show-error \
      --connect-timeout 10 --max-time "$remaining" --speed-limit 1 --speed-time 25 \
      --max-filesize "$limit" --header 'Accept-Encoding: identity' --dump-header "$headers" \
      --write-out '%{http_code}' -o "$chunk"
    [ "$offset" -eq 0 ] || set -- "$@" --range "$offset-"
    : >"$chunk" && : >"$headers" || return 1
    status=0
    http=$(curl "$@" "$url") || status=$?
    case "$status" in
      0) case "$http" in 200|206) ;; *) return 1 ;; esac ;;
      5|6|7|16|18|28|35|52|55|56|92) ;;
      22) case "$http" in 408|429|5??) ;; *) return 1 ;; esac ;;
      *) return 1 ;;
    esac
    case "$http" in
      200|206)
        received=$(wc -c <"$chunk") || return 1
        total=$(panel_response_size "$headers" "$http" "$offset" "$received" "$status" "$limit") || {
          echo "invalid panel archive response length or range" >&2; return 1
        }
        if [ "$total" -ge 0 ]; then
          [ "$known_total" -lt 0 ] || [ "$known_total" -eq "$total" ] || {
            echo "panel archive size changed during transfer" >&2; return 1
          }
          known_total=$total
        fi
        if [ "$http" = 200 ] && [ "$known_total" -ge 0 ] &&
           { [ "$received" -gt "$known_total" ] || { [ "$status" = 0 ] && [ "$received" -ne "$known_total" ]; }; }; then
          echo "invalid full response size from panel" >&2; return 1
        fi
        if [ "$http" = 206 ]; then
          if [ "$received" -gt 0 ]; then
            cat "$chunk" >>"$prefix" || return 1
            printf 'Panel package resumed at byte %d\n' "$offset" >&2
          fi
          offset=$((offset + received))
        elif [ "$status" -eq 0 ] || [ "$received" -gt "$offset" ]; then
          # A proxy may ignore Range. Its 200 starts at zero, even on retry.
          mv -f -- "$chunk" "$prefix" || return 1
          offset=$((received + 0))
        fi
        if [ "$offset" -gt 0 ] && { [ "$offset" -eq "$known_total" ] ||
             { [ "$known_total" -lt 0 ] && [ "$status" -eq 0 ]; }; }; then
          mv -f -- "$prefix" "$destination" || return 1
          return 0
        fi
        ;;
    esac
    if [ "$status" != 0 ]; then
      printf 'Panel package transfer interrupted (curl %s, HTTP %s, saved %d bytes)\n' "$status" "$http" "$offset" >&2
    fi
    [ "$attempt" -lt 12 ] || break
    [ "$http" != 503 ] || delay=3
    [ $((deadline - $(date +%s))) -gt "$delay" ] || return 75
    sleep "$delay"
    delay=$((delay * 2))
    [ "$delay" -le 8 ] || delay=8
  done
  echo "panel package retry limit reached" >&2
  return 75
)
# END panel archive downloader

download_release_file() {
  if [ "${panel_cache_download:-0}" = 1 ] && [ "${1##*/}" = corade-offline-linux.tar.gz ]; then
    download_panel_archive "$1" "$2" "$CORADE_DOWNLOAD_DEADLINE"
    return $?
  fi
  attempts_left=3
  redirects=8
  [ "${panel_cache_download:-0}" != 1 ] || redirects=0
  while [ "$attempts_left" -gt 0 ]; do
    download_timeout=120
    if [ -n "${CORADE_DOWNLOAD_DEADLINE:-}" ]; then
      case "$CORADE_DOWNLOAD_DEADLINE" in *[!0-9]*) return 1 ;; esac
      remaining=$((CORADE_DOWNLOAD_DEADLINE - $(date +%s)))
      [ "$remaining" -gt 0 ] || return 75
      if [ "$remaining" -lt "$download_timeout" ]; then
        download_timeout=$remaining
      fi
    fi
    if http_status=$(curl -q --globoff --proto '=https' --proto-redir '=https' --fail --location --max-redirs "$redirects" --silent --show-error \
        --connect-timeout 10 --max-time "$download_timeout" --max-filesize "${3:-536870912}" \
        --write-out '%{http_code}' --output "$2" "$1"); then
      [ "$http_status" = 200 ] || return 1
      return 0
    else
      curl_status=$?
    fi
    case "$curl_status" in
      5|6|7|16|18|28|35|52|55|56|92) ;;
      22) case "$http_status" in 403|404|408|429|5??) ;; *) return 1 ;; esac ;;
      *) return 1 ;;
    esac
    # The panel returns 503 while an authorized batch is warming its cache.
    if [ "${panel_cache_download:-0}" = 1 ] && [ "$http_status" = 503 ]; then
      [ "$((CORADE_DOWNLOAD_DEADLINE - $(date +%s)))" -gt 3 ] || return 75
      sleep 3
    else
      attempts_left=$((attempts_left - 1))
      [ "$attempts_left" -le 0 ] || sleep 1
    fi
  done
  return 75
}

verify_download() {
  artifact="$1"
  # Select exactly one signed digest; never feed remote filenames to sha256sum.
  awk -v name="$artifact" '
    NF == 2 && $2 == name { if (length($1) != 64 || $1 !~ /^[[:xdigit:]]+$/) exit 1; print $1 "  " name; count++ }
    END { if (count != 1) exit 1 }
  ' "${TMP_DIR}/release-manifest.sha256" >"${TMP_DIR}/${artifact}.sha256" || return 1
  (cd "$TMP_DIR" && sha256sum -c "${artifact}.sha256" >/dev/null)
}

load_signed_manifest() {
  manifest_url="$1"
  version_file="$2"
  requested_version="$3"
  MANIFEST_BASE_URL=""
  ensure_release_public_key || return 1
  download_release_file "${manifest_url}/release-manifest.sha256" "${TMP_DIR}/release-manifest.sha256" 65536 || return $?
  download_release_file "${manifest_url}/release-manifest.sha256.sig" "${TMP_DIR}/release-manifest.sha256.sig" 64 || return $?
  [ "$(wc -c <"${TMP_DIR}/release-manifest.sha256")" -le 65536 ] || return 1
  [ "$(wc -c <"${TMP_DIR}/release-manifest.sha256.sig")" -eq 64 ] || return 1
  openssl pkeyutl -verify -pubin -inkey "$RELEASE_PUBLIC_KEY_FILE" -rawin \
    -in "${TMP_DIR}/release-manifest.sha256" -sigfile "${TMP_DIR}/release-manifest.sha256.sig" >/dev/null 2>&1 || return 1
  awk '
    NF != 2 || length($1) != 64 || $1 !~ /^[[:xdigit:]]+$/ || length($2) > 128 || $2 !~ /^[A-Za-z0-9][A-Za-z0-9._-]*$/ { exit 1 }
    seen[$2]++ { exit 1 }
    END { if (NR == 0) exit 1 }
  ' "${TMP_DIR}/release-manifest.sha256" || return 1
  download_release_file "${manifest_url}/${version_file}" "${TMP_DIR}/${version_file}" 256 || return $?
  verify_download "$version_file" || return 1
  signed_version=$(tr -d '\r\n' <"${TMP_DIR}/${version_file}")
  printf '%s' "$signed_version" | grep -Eq '^(v[0-9]+\.[0-9]+\.[0-9]+|main)(\+[A-Za-z0-9._-]+)?$' || return 1
  requested_version=${requested_version#corade-}
  requested_version=${requested_version#cpanel-}
  if [ "$requested_version" != latest ] && [ -n "$requested_version" ]; then
    case "$requested_version" in
      *+*) [ "$signed_version" = "$requested_version" ] || return 1 ;;
      *) [ "${signed_version%%+*}" = "$requested_version" ] || return 1 ;;
    esac
  fi
  MANIFEST_BASE_URL="$manifest_url"
}

try_download() {
  artifact="$1"
  download_destination="$2"
  base_url="$3"
  rm -f "${TMP_DIR}/${artifact}" "${TMP_DIR}/${artifact}.sha256"
  download_release_file "${base_url}/${artifact}" "${TMP_DIR}/${artifact}" || return $?
  verify_download "$artifact" || return 1
  mv "${TMP_DIR}/${artifact}" "$download_destination"
}

batch_panel_url() {
  # v2.0.15 can launch this signed installer. Its installed CLI already knows
  # how to parse the local configuration and list the device-platform panel.
  [ "$ACTION" = upgrade ] || return 1
  printf '%s\n' "$VERSION" | grep -Eq '^v[0-9]+[.][0-9]+[.][0-9]+[+][a-zA-Z0-9._-]+$' || return 1
  endpoint=$CONTROL_URL
  if [ -z "$endpoint" ]; then
    rows=$("$CLI_PATH" list) || return 1
    endpoint=$(printf '%s\n' "$rows" | awk '
      $2 == "device-platform" { if (url && url != $3) ambiguous=1; url=$3 }
      END { if (ambiguous || !url) exit 1; print url }') || return 1
  fi
  case "$endpoint" in *[[:space:]]*) return 1 ;; esac
  printf '%s\n' "$endpoint" | grep -Eq '^https://([a-zA-Z0-9.-]+|\[[[:xdigit:]:.]+\])(:[0-9]+)?(/[a-zA-Z0-9._~%/+:-]*)?$' || return 1
  printf '%s' "${endpoint%/}"
}

apply_panel_upgrade() (
  # /tmp is often a small tmpfs on Alpine. Keep the archive and extracted
  # binaries together on disk when /var/tmp is available.
  if package_dir=$(mktemp -d /var/tmp/corade-upgrade.XXXXXXXX 2>/dev/null); then
    TMP_DIR=$package_dir
  else
    TMP_DIR="$TMP_DIR/panel-package"
    mkdir -m 700 "$TMP_DIR" || return 1
  fi
  trap 'rm -rf -- "$TMP_DIR"' EXIT
  trap 'exit 130' HUP INT TERM
  panel_cache_download=1
  mirror="$1/ca/wj/releases/$VERSION"
  archive=corade-offline-linux.tar.gz
  load_signed_manifest "$mirror" agent-version.txt "$VERSION" || return 1
  download_release_file "$mirror/$archive" "$TMP_DIR/$archive" || return 1
  verify_download "$archive" || return 1
  tar -xzf "$TMP_DIR/$archive" -C "$TMP_DIR" || return 1
  cmp "$TMP_DIR/agent-version.txt" "$TMP_DIR/corade-offline/release/agent-version.txt" || return 1
  [ "$(date +%s)" -lt "$CORADE_DOWNLOAD_DEADLINE" ] || return 1
  /bin/sh "$TMP_DIR/corade-offline/upgrade.sh" --apply
)

stage_primary_release() {
  load_signed_manifest "$1" agent-version.txt "$VERSION" || return $?
  try_download "$AGENT_ARTIFACT" "$STAGED_BINARY" "$1" || return $?
  try_download "$CLI_ARTIFACT" "$STAGED_CLI" "$1"
}

stage_artifacts() {
  if [ -n "$BINARY_SOURCE" ]; then
    [ -f "$BINARY_SOURCE" ] || fail "binary not found: $BINARY_SOURCE"
    cp "$BINARY_SOURCE" "$STAGED_BINARY"
  else
    # Build metadata is displayed by the panel but is not part of the GitHub
    # release tag (for example v2.0.5+d9c44b9 -> corade-v2.0.5).
    release_version=${VERSION%%+*}
    case "$VERSION" in
      latest) release_tag="corade-latest" ;;
      corade-*) release_tag="${release_version}" ;;
      *) release_tag="corade-${release_version}" ;;
    esac
    base_url="https://github.com/${REPOSITORY}/releases/download/${release_tag}"
    log "downloading ${REPOSITORY} release ${VERSION}"
    if panel=$(batch_panel_url); then
      # Reserve time for a complete panel transfer if GitHub stalls mid-file.
      now=$(date +%s)
      primary_deadline=$((now + (CORADE_DOWNLOAD_DEADLINE - now) / 2))
      [ "$primary_deadline" -le $((now + 120)) ] || primary_deadline=$((now + 120))
      if (CORADE_DOWNLOAD_DEADLINE=$primary_deadline; stage_primary_release "$base_url"); then
        :
      else
        status=$?
        [ "$status" = 75 ] || fail "GitHub release verification or staging failed"
        log "GitHub download unavailable; switching to the panel's signed CPP package for $VERSION"
        rm -f "$STAGED_BINARY" "$STAGED_CLI" "$TMP_DIR/$AGENT_ARTIFACT" "$TMP_DIR/$CLI_ARTIFACT"
        apply_panel_upgrade "$panel" || fail "panel upgrade failed; see the installer result above"
        exit 0
      fi
    else
      stage_primary_release "$base_url" || fail "could not stage the verified release from GitHub"
    fi
  fi

  chmod 755 "$STAGED_BINARY"
  "$STAGED_BINARY" -v >/dev/null 2>&1 || fail "downloaded binary failed its version check"
  if [ -f "$STAGED_CLI" ]; then
    chmod 755 "$STAGED_CLI"
    "$STAGED_CLI" version >/dev/null 2>&1 || fail "downloaded coradectl failed its version check"
  fi
}

service_is_healthy() {
  service_is_active || return 1
  if [ "$HEALTH_PORT" != "0" ]; then
    curl --noproxy '*' --connect-timeout 1 --max-time 2 --fail --silent "http://127.0.0.1:${HEALTH_PORT}/healthz" >/dev/null 2>&1 || return 1
  fi
}

wait_until_healthy() {
  attempts=0
  while [ "$attempts" -lt 30 ]; do
    if service_is_healthy; then
      return 0
    fi
    attempts=$((attempts + 1))
    sleep 1
  done
  return 1
}

copy_with_mode() {
  source_file="$1"
  destination="$2"
  mode="$3"
  cp "$source_file" "$destination" || return 1
  chmod "$mode" "$destination" || return 1
}

acquire_install_lock() {
  mkdir -p "$(dirname "$LOCK_DIR")"
  mkdir "$LOCK_DIR" 2>/dev/null || fail "another Corade installation or upgrade may be running: $LOCK_DIR"
  LOCKED=1
  printf '%s\n' "$$" >"$LOCK_DIR/pid"
}

finish_install() {
  code=$?
  trap - EXIT
  trap '' HUP INT TERM
  set +e
  if [ "$SWITCHING" = 1 ]; then
    restored=1
    mv -f "$SWAP_DIR/corade.previous" "$BINARY_PATH" || restored=0
    if [ -f "$SWAP_DIR/coradectl.previous" ]; then
      mv -f "$SWAP_DIR/coradectl.previous" "$CLI_PATH" || restored=0
    elif [ -f "$STAGED_CLI" ]; then
      rm -f "$CLI_PATH" || restored=0
    fi
    if [ "$restored" = 1 ] && service_restart && wait_until_healthy; then
      log "restored the previous Agent and verified its health"
    else
      log "automatic recovery incomplete; inspect the service logs and staging directory: $SWAP_DIR" >&2
      SWAP_DIR=""
    fi
    code=1
  fi
  if [ -n "$SWAP_DIR" ]; then rm -rf -- "$SWAP_DIR"; fi
  if [ "$LOCKED" = 1 ]; then rm -f "$LOCK_DIR/pid"; rmdir "$LOCK_DIR"; fi
  rm -rf -- "$TMP_DIR"
  exit "$code"
}

# The target is a signed stable release (or an explicitly selected local binary).
# Compare the executable versions under the shared install lock, including when
# an offline upgrade finished while this installer was downloading its files.
check_upgrade_version() {
  installed_version=$("$BINARY_PATH" -v) || fail "cannot read installed Agent version"
  staged_version=$("$STAGED_BINARY" -v) || fail "cannot read staged Agent version"
  awk -v current="${installed_version%% *}" -v target="${staged_version%% *}" '
    BEGIN {
      sub(/^corade-/, "", current); sub(/^v/, "", current); sub(/[+].*$/, "", current)
      sub(/^corade-/, "", target); sub(/^v/, "", target); sub(/[+].*$/, "", target)
      if (current !~ /^[0-9]+[.][0-9]+[.][0-9]+(-[a-zA-Z0-9.-]+)?$/ || target !~ /^[0-9]+[.][0-9]+[.][0-9]+$/) exit 1
      sub(/-.*/, "", current)
      split(current, a, "[.]"); split(target, b, "[.]")
      for (i=1;i<=3;i++) {
        if (length(a[i]) != length(b[i])) exit (length(a[i]) > length(b[i]))
        if ("x" a[i] != "x" b[i]) exit ("x" a[i] > "x" b[i])
      }
    }' || fail "unknown or newer installed Agent version; refusing implicit downgrade"
}

install_artifacts_and_restart() {
  # Stage on the destination filesystem so a full disk or failed copy cannot
  # truncate a live executable. The running process keeps its original inode.
  SWAP_DIR=$(mktemp -d "$(dirname "$BINARY_PATH")/.corade-install-XXXXXX")
  copy_with_mode "$STAGED_BINARY" "$SWAP_DIR/corade" 755
  if [ -f "$STAGED_CLI" ]; then
    copy_with_mode "$STAGED_CLI" "$SWAP_DIR/coradectl" 755
    if [ -f "$CLI_PATH" ]; then cp -p "$CLI_PATH" "$SWAP_DIR/coradectl.previous"; fi
  fi
  if [ -f "$BINARY_PATH" ]; then
    cp -p "$BINARY_PATH" "$SWAP_DIR/corade.previous"
    SWITCHING=1
  fi
  mv -f "$SWAP_DIR/corade" "$BINARY_PATH"
  if [ -f "$STAGED_CLI" ]; then mv -f "$SWAP_DIR/coradectl" "$CLI_PATH"; fi
  if [ "$ACTION" = install ]; then
    service_reload_manager
    service_enable >/dev/null
  fi
  if service_restart && wait_until_healthy; then
    SWITCHING=0
    return
  fi
  print_service_logs
  fail "new Agent did not become healthy"
}

set_upgrade_deadline() {
  now=$(date +%s)
  : "${CORADE_DOWNLOAD_DEADLINE:=$((now + 1800))}"
  case "$CORADE_DOWNLOAD_DEADLINE" in *[!0-9]*) fail "invalid download deadline" ;; esac
  [ "$CORADE_DOWNLOAD_DEADLINE" -gt "$now" ] || fail "upgrade download deadline expired"
  # The released v2.0.16 worker sets start+540, then invokes this signed
  # installer. Recognize that worker's parent script and installed CLI so an
  # operator's explicit deadline (or the new worker's deadline) stays intact.
  if [ -n "$CONTROL_URL" ] && [ "$CORADE_DOWNLOAD_DEADLINE" -le $((now + 540)) ] &&
     [ -r "/proc/$PPID/cmdline" ] &&
     tr '\000' '\n' <"/proc/$PPID/cmdline" | grep -Fxq 'download "$archive" 536870912'; then
    case "$("$CLI_PATH" version 2>/dev/null)" in
      "coradectl v2.0.16+"*" (built "*) CORADE_DOWNLOAD_DEADLINE=$((CORADE_DOWNLOAD_DEADLINE + 1260)) ;;
    esac
  fi
}

trap finish_install EXIT
if [ "$ACTION" = "upgrade" ]; then
  [ -f "$CONFIG_FILE" ] && [ -f "$ENV_FILE" ] && service_file_exists || fail "Corade is not installed; run install first"
  set_upgrade_deadline
  stage_artifacts
  [ "$(date +%s)" -lt "$CORADE_DOWNLOAD_DEADLINE" ] || fail "download deadline expired before switching binaries"
  acquire_install_lock
  check_upgrade_version
  if [ -x "$STAGED_CLI" ]; then
    HEALTH_PORT=$("$STAGED_CLI" config health-port --config "$CONFIG_FILE") || fail "cannot read the existing health configuration"
  elif [ -x "$CLI_PATH" ] && HEALTH_PORT=$("$CLI_PATH" config health-port --config "$CONFIG_FILE"); then
    :
  else
    # --binary also supports installations without coradectl.
    HEALTH_PORT=$(awk '/^[[:space:]]*health_port:/ {print $2; exit}' "$CONFIG_FILE")
  fi
  HEALTH_PORT=${HEALTH_PORT:-0}
  case "$HEALTH_PORT" in *[!0-9]*) fail "invalid configured health port" ;; esac
  [ "$HEALTH_PORT" -le 65535 ] || fail "invalid configured health port"
  install_artifacts_and_restart
  log "upgrade completed"
  log "service manager: ${INIT_SYSTEM}"
  exit 0
fi

[ -n "$CONTROL_URL" ] || fail "--control-url or CORADE_CONTROL_URL is required"
[ -n "$MACHINE_ID" ] || fail "--machine-id is required"
[ "${#COMMUNICATION_KEY}" -ge 32 ] || fail "--communication-key or CORADE_AGENT_TOKEN must contain at least 32 characters"
case "$CONTROL_URL" in http://*|https://*) ;; *) fail "control URL must start with http:// or https://" ;; esac
case "$CONTROL_URL" in *[[:space:]\"\\]*) fail "control URL contains unsupported characters" ;; esac
case "$MACHINE_ID" in *[!A-Za-z0-9_-]*|'') fail "machine ID contains unsupported characters" ;; esac
[ -n "$PANEL_PUBLIC_KEY" ] || fail "--panel-public-key is required for secure enrollment"
if [ -n "$PANEL_PUBLIC_KEY" ]; then
  [ "${#PANEL_PUBLIC_KEY}" -eq 43 ] || fail "panel public key is invalid"
  case "$PANEL_PUBLIC_KEY" in *[!A-Za-z0-9_-]*) fail "panel public key is invalid" ;; esac
fi
case "$COMMUNICATION_KEY" in *[!A-Za-z0-9_+/=-]*) fail "communication key contains unsupported characters" ;; esac
case "$HEALTH_PORT" in *[!0-9]*|'') fail "health port must be a number" ;; esac
[ "$HEALTH_PORT" -le 65535 ] || fail "health port must be between 0 and 65535"
case "$KERNEL_TYPE" in singbox|xray) ;; *) fail "kernel must be singbox or xray" ;; esac

stage_artifacts
acquire_install_lock
mkdir -p "$CONFIG_DIR"
if [ -f "$CONFIG_FILE" ]; then
  cp "$CONFIG_FILE" "${CONFIG_FILE}.backup.$(date +%Y%m%d%H%M%S)"
fi

cat >"${TMP_DIR}/config.yml" <<EOF
control:
  mode: "device-platform"
  url: "${CONTROL_URL%/}"
  token_env: "CORADE_AGENT_TOKEN"
  machine_id: "${MACHINE_ID}"
EOF

if [ -n "$PANEL_PUBLIC_KEY" ]; then
  printf '  panel_public_key: "%s"\n' "$PANEL_PUBLIC_KEY" >>"${TMP_DIR}/config.yml"
fi

cat >>"${TMP_DIR}/config.yml" <<EOF
kernel:
  type: "${KERNEL_TYPE}"
  log_level: "warn"

log:
  level: "info"
  output: "stdout"

health_port: ${HEALTH_PORT}
EOF

printf 'CORADE_AGENT_TOKEN=%s\n' "$COMMUNICATION_KEY" >"${TMP_DIR}/agent.env"
chmod 600 "${TMP_DIR}/agent.env"

if [ "$INIT_SYSTEM" = "systemd" ]; then
  mkdir -p /etc/systemd/system
  cat >"${TMP_DIR}/${SYSTEMD_SERVICE_NAME}" <<EOF
[Unit]
Description=Corade device platform Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${CONFIG_DIR}
EnvironmentFile=${ENV_FILE}
ExecStart=${BINARY_PATH} -c ${CONFIG_FILE}
Restart=always
RestartSec=5
LimitNOFILE=1048576
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
else
  mkdir -p "$OPENRC_LOG_DIR"
  chmod 750 "$OPENRC_LOG_DIR"
  : >> "$OPENRC_LOG_FILE"
  chmod 640 "$OPENRC_LOG_FILE"
  cat >"$STAGED_OPENRC_SERVICE" <<EOF
#!/sbin/openrc-run

name="Corade device platform Agent"
description="Corade device platform Agent"
supervisor="supervise-daemon"
command="${BINARY_PATH}"
command_args="-c ${CONFIG_FILE}"
directory="${CONFIG_DIR}"
pidfile="/run/\${RC_SVCNAME}.pid"
respawn_delay=5
respawn_max=0
output_log="${OPENRC_LOG_FILE}"
error_log="${OPENRC_LOG_FILE}"
required_files="${CONFIG_FILE} ${ENV_FILE}"

if [ -r "${ENV_FILE}" ]; then
  . "${ENV_FILE}"
  export CORADE_AGENT_TOKEN
fi

depend() {
  need net
  after firewall
}
EOF
fi

copy_with_mode "${TMP_DIR}/config.yml" "$CONFIG_FILE" 600
copy_with_mode "${TMP_DIR}/agent.env" "$ENV_FILE" 600
if [ "$INIT_SYSTEM" = "systemd" ]; then
  copy_with_mode "${TMP_DIR}/${SYSTEMD_SERVICE_NAME}" "$SYSTEMD_SERVICE_FILE" 644
else
  copy_with_mode "$STAGED_OPENRC_SERVICE" "$OPENRC_SERVICE_FILE" 755
fi
install_artifacts_and_restart

log "installation completed"
log "service manager: ${INIT_SYSTEM}"
log "config: ${CONFIG_FILE}"
if [ "$INIT_SYSTEM" = "systemd" ]; then
  log "logs: journalctl -u ${SYSTEMD_SERVICE_NAME} -f"
else
  log "logs: tail -f ${OPENRC_LOG_FILE}"
fi
