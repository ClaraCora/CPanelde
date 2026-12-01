#!/bin/sh
set -eu

# Only extract download/verification helpers. Never execute installation or services.
installer=${1:-./install.sh}
test_root=$(mktemp -d)
trap 'rm -rf -- "$test_root"' EXIT HUP INT TERM
TMP_DIR="${test_root}/staging"
fixture_dir="${test_root}/release"
mkdir -p "$TMP_DIR" "$fixture_dir"
awk '
  /^(component_release_tag|ensure_release_public_key|download_release_file|panel_response_size|verify_download|load_signed_manifest|try_download|download_verified|batch_panel_url|stage_primary_release|stage_artifacts)\(\) \{/ { copying = 1 }
  /^(apply_panel_upgrade|download_panel_archive)\(\) \($/ { copying = 1 }
  copying { print }
  /^[})]$/ { copying = 0 }
' "$installer" >"${test_root}/functions.sh"
. "${test_root}/functions.sh"
ensure_release_public_key
# An environment path must never override the installer's compiled trust anchor.
cp "$RELEASE_PUBLIC_KEY_FILE" "${test_root}/compiled-public.pem"
RELEASE_PUBLIC_KEY_FILE=/invalid/operator-environment-override
ensure_release_public_key
cmp "$RELEASE_PUBLIC_KEY_FILE" "${test_root}/compiled-public.pem"
if download_release_file http://127.0.0.1/forbidden "${test_root}/forbidden" 256 2>/dev/null; then
  echo 'plaintext release transport unexpectedly accepted' >&2; exit 1
fi
if command -v apply_panel_upgrade >/dev/null 2>&1; then
  (
    date() { printf '1000\n'; }
    curl() {
      while [ "$#" -gt 1 ]; do
        case "$1" in
          --max-time) printf '%s\n' "$2" >"$test_root/timeout"; shift ;;
          --dump-header) printf 'HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n' >"$2"; shift ;;
          --output|-o) printf x >"$2"; shift ;;
        esac
        shift
      done
      printf '200'
    }
    panel_cache_download=1 CORADE_DOWNLOAD_DEADLINE=1400
    download_release_file https://panel.test/release-manifest.sha256 "$TMP_DIR/manifest"
    test "$(cat "$test_root/timeout")" = 120
    download_release_file https://panel.test/corade-offline-linux.tar.gz "$TMP_DIR/package"
    test "$(cat "$test_root/timeout")" = 400
    CORADE_DOWNLOAD_DEADLINE=1020
    download_release_file https://panel.test/corade-offline-linux.tar.gz "$TMP_DIR/package"
    test "$(cat "$test_root/timeout")" = 20
  )
fi

# Ephemeral fixture key; no production private key is required by tests or PRs.
openssl genpkey -algorithm ED25519 -out "${test_root}/fixture-private.pem"
openssl pkey -in "${test_root}/fixture-private.pem" -pubout -out "${test_root}/fixture-public.pem"
ensure_release_public_key() { RELEASE_PUBLIC_KEY_FILE="${test_root}/fixture-public.pem"; }
# Replace only network I/O. All production signature, parser, version, hash and
# promotion functions above execute unchanged against these local fixture files.
download_release_file() {
  source_file="${fixture_dir}/${1##*/}"
  [ -f "$source_file" ] || return 1
  [ "$(wc -c <"$source_file")" -le "${3:-536870912}" ] || return 1
  cp "$source_file" "$2"
}
sign_manifest() {
  openssl pkeyutl -sign -inkey "${test_root}/fixture-private.pem" -rawin \
    -in "${fixture_dir}/release-manifest.sha256" -out "${fixture_dir}/release-manifest.sha256.sig"
}
fixture() {
  printf 'v9.8.7+fixture\n' >"${fixture_dir}/agent-version.txt"
  printf 'v9.8.7+fixture\n' >"${fixture_dir}/cpanel-version.txt"
  for name in corade-linux-amd64 coradectl-linux-amd64 cpanel-linux-amd64 corade-install.sh; do
    printf 'non-executable fixture for %s\n' "$name" >"${fixture_dir}/${name}"
  done
  (cd "$fixture_dir" && sha256sum agent-version.txt cpanel-version.txt corade-linux-amd64 coradectl-linux-amd64 cpanel-linux-amd64 corade-install.sh) | sed 's/ \*/  /' >"${fixture_dir}/release-manifest.sha256"
  sign_manifest
}
reject() {
  label="$1"
  version=${2:-v9.8.7}
  target="${test_root}/rejected-$label"
  if load_signed_manifest https://fixture.invalid agent-version.txt "$version" && try_download corade-linux-amd64 "$target" https://fixture.invalid; then
    echo "$label unexpectedly accepted" >&2; exit 1
  fi
  test ! -e "$target"
}
fixture
load_signed_manifest https://fixture.invalid agent-version.txt v9.8.7
for name in corade-linux-amd64 coradectl-linux-amd64 cpanel-linux-amd64 corade-install.sh; do
  try_download "$name" "${test_root}/valid-$name" https://fixture.invalid
  cmp "${fixture_dir}/$name" "${test_root}/valid-$name"
done
load_signed_manifest https://fixture.invalid cpanel-version.txt v9.8.7+fixture
if command -v download_verified >/dev/null 2>&1; then
  REPOSITORY=fixture/fixture
  fail() { echo "$*" >&2; exit 1; }
  download_verified cpanel v9.8.7 cpanel-linux-amd64 "${test_root}/installed-panel"
  cmp "${fixture_dir}/cpanel-linux-amd64" "${test_root}/installed-panel"
fi
reject wrong-version v1.0.0
fixture; printf 'corrupt\n' >>"${fixture_dir}/corade-linux-amd64"; reject corrupt-artifact
fixture; printf 'tampered\n' >>"${fixture_dir}/release-manifest.sha256"; reject corrupt-manifest
fixture; rm "${fixture_dir}/release-manifest.sha256.sig"; reject missing-signature
fixture; dd if=/dev/zero of="${fixture_dir}/release-manifest.sha256.sig" bs=64 count=1 2>/dev/null; reject wrong-signature
fixture; printf 'v9.8.6\n' >"${fixture_dir}/agent-version.txt"; reject corrupt-version
fixture; cat "${fixture_dir}/release-manifest.sha256" >>"${test_root}/duplicate"; cat "${test_root}/duplicate" >>"${fixture_dir}/release-manifest.sha256"; sign_manifest; reject duplicate-entry
fixture; printf '%064d  ../outside\n' 0 >>"${fixture_dir}/release-manifest.sha256"; sign_manifest; reject path-traversal
echo 'Signed installer tests passed: valid assets, transport, trust anchor, version, tampering, missing/wrong signature, duplicate and traversal.'

# Reproduce the v2.0.15 launcher's call into the new, signed installer.
# Replace only the network and service. The real installer selects the source,
# verifies both releases and unpacks the verified archive before applying it.
if command -v stage_artifacts >/dev/null 2>&1; then
  fixture
  VERSION=v9.8.7+fixture
  ACTION=upgrade BINARY_SOURCE='' CONTROL_URL='' REPOSITORY=ClaraCora/CPP
  AGENT_ARTIFACT=corade-linux-amd64 CLI_ARTIFACT=coradectl-linux-amd64
  CORADE_DOWNLOAD_DEADLINE=$(($(date +%s) + 60))
  CLI_PATH="$test_root/installed-cli"
  printf '%s\n' '#!/bin/sh' "echo 'machine device-platform https://panel.test node active ok'" >"$CLI_PATH"
  chmod 755 "$CLI_PATH"
  package="$test_root/bundle/corade-offline"
  mkdir -p "$package/release"
  cp "$fixture_dir/agent-version.txt" "$package/release/"
  export APPLY_MARKER="$test_root/applied"
  printf '%s\n' '#!/bin/sh' '[ "$1" = --apply ] && echo panel >> "$APPLY_MARKER"' >"$package/upgrade.sh"
  for file in "$AGENT_ARTIFACT" "$CLI_ARTIFACT"; do
    printf '%s\n' '#!/bin/sh' "echo '$VERSION'" >"$fixture_dir/$file"
  done
  archive=corade-offline-linux.tar.gz
  tar -czf "$fixture_dir/$archive" -C "$test_root/bundle" corade-offline
  (cd "$fixture_dir" && sha256sum agent-version.txt "$AGENT_ARTIFACT" "$CLI_ARTIFACT" "$archive") >"$fixture_dir/release-manifest.sha256"
  sign_manifest
  fail() { echo "$*" >&2; exit 1; }
  log() { echo "$*"; }
  download_release_file() {
    name=${1##*/}
    printf '%s\n' "$1" >>"$test_root/requests"
    case "$1" in
      https://github.com/*)
        case "$scenario/$name" in
          direct/*) ;;
          invalid-primary/coradectl-linux-amd64) echo altered >"$2"; return 0 ;;
          */coradectl-linux-amd64) printf 'partial' >"$2"; return 75 ;;
        esac ;;
      "https://panel.test/ca/wj/releases/$VERSION/"*)
        if [ "$scenario/$name" = "invalid-panel/$archive" ]; then echo damaged >"$2"; return 0; fi ;;
      *) return 1 ;;
    esac
    cp "$fixture_dir/$name" "$2"
  }
  for scenario in direct mid-transfer invalid-primary invalid-panel; do
    TMP_DIR="$test_root/stage-$scenario"
    mkdir "$TMP_DIR"
    STAGED_BINARY="$TMP_DIR/corade" STAGED_CLI="$TMP_DIR/coradectl"
    : >"$test_root/requests"
    rm -f "$APPLY_MARKER"
    result=0
    (stage_artifacts) || result=$?
    case "$scenario" in
      direct) test "$result" = 0; test -x "$STAGED_CLI"; ! grep -q panel.test "$test_root/requests" || exit 1 ;;
      mid-transfer) test "$result" = 0; test "$(cat "$APPLY_MARKER")" = panel ;;
      invalid-primary) test "$result" != 0; ! grep -q panel.test "$test_root/requests" || exit 1; test ! -e "$APPLY_MARKER" ;;
      invalid-panel) test "$result" != 0; grep -q panel.test "$test_root/requests"; test ! -e "$APPLY_MARKER" ;;
    esac
  done
  echo 'Legacy Agent bootstrap passed: direct, partial download, fallback, primary and panel integrity failures.'
fi
