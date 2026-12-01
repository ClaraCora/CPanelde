#!/bin/sh
# Executed by the detached upgrade worker, after the Agent validates its task.
set -eu
umask 077
version=$1
panel=$2
case "$version" in *+*) ;; *) panel= ;; esac
upgrade_dir=$(mktemp -d)
trap 'rm -rf -- "$upgrade_dir"' EXIT
trap 'exit 130' HUP INT TERM
cd "$upgrade_dir"
case "${CORADE_DOWNLOAD_DEADLINE:-}" in ''|*[!0-9]*) echo "invalid upgrade deadline" >&2; exit 1 ;; esac
source_deadline=$CORADE_DOWNLOAD_DEADLINE
now=$(date +%s)
if [ -n "$panel" ]; then
  # Keep most of the download window for the much larger payload.
  bootstrap_limit=$((now + 75))
  [ "$source_deadline" -le "$bootstrap_limit" ] || source_deadline=$bootstrap_limit
fi

# Return 75 only for transport or temporary upstream availability failures.
# A local error, refused redirect or certificate rejection is terminal.
download() {
  asset=$1
  limit=$2
  attempts=0
  while :; do
    remaining=$((source_deadline - $(date +%s)))
    if [ "$remaining" -le 0 ]; then
      echo "$source download deadline exceeded for $asset" >&2
      return 75
    fi
    set -- -q --globoff --proto '=https' --proto-redir '=https' --fail --silent --show-error \
      --connect-timeout 10 --max-time "$remaining" --max-filesize "$limit" --write-out '%{http_code}' -o "$asset"
    if [ "$source" = GitHub ]; then
      set -- "$@" --location --max-redirs 5
    fi
    status=0
    http=$(curl "$@" "$base/$asset") || status=$?
    if [ "$status" = 0 ] && [ "$http" = 200 ]; then
      [ "$(wc -c <"$asset")" -le "$limit" ] || { echo "$asset exceeds size limit" >&2; return 1; }
      return 0
    fi
    echo "$source download failed for $asset (curl $status, HTTP $http)" >&2
    case "$status" in
      5|6|7|16|18|28|35|52|55|56|92) ;;
      22) case "$http" in 403|404|408|429|5??) ;; *) return 1 ;; esac ;;
      *) return 1 ;;
    esac
    [ "$source" = panel ] || return 75
    # Cache warmup uses Retry-After: 3. Other transient errors get one retry.
    if [ "$http" != 503 ]; then
      attempts=$((attempts + 1))
      [ "$attempts" -lt 2 ] || return 75
    fi
    [ $((source_deadline - $(date +%s))) -gt 3 ] || return 75
    sleep 3
  done
}

verify() {
  /usr/local/bin/coradectl verify-release --directory . --artifact "$1" --file "$1" --version "$version"
}

metadata() {
  download release-manifest.sha256 65536 || return $?
  download release-manifest.sha256.sig 64 || return $?
  download agent-version.txt 256 || return $?
  verify agent-version.txt || return 1
}

source=GitHub
base="https://github.com/ClaraCora/CPP/releases/download/corade-${version%%+*}"
mkdir github
cd github
status=0
metadata && download corade-install.sh 1048576 || status=$?
if [ "$status" = 0 ]; then
  verify corade-install.sh
  [ "$(date +%s)" -lt "$CORADE_DOWNLOAD_DEADLINE" ] || { echo "upgrade download deadline exceeded" >&2; exit 124; }
  export CORADE_CONTROL_URL="$panel"
  /bin/sh ./corade-install.sh upgrade --version "$version"
  exit $?
fi
[ "$status" = 75 ] && [ -n "$panel" ] || exit "$status"
echo "GitHub download unavailable; switching to the panel's signed CPP package for $version" >&2

source=panel
source_deadline=$CORADE_DOWNLOAD_DEADLINE
base="$panel/ca/wj/releases/$version"
cd "$upgrade_dir"
rm -rf github
# /tmp is often a small tmpfs on OpenRC hosts. Use a disk-backed private
# directory for the bundle and its extracted binaries whenever available.
if bundle_dir=$(mktemp -d /var/tmp/corade-upgrade.XXXXXXXX 2>/dev/null); then
  trap 'rm -rf -- "$upgrade_dir" "$bundle_dir"' EXIT
else
  bundle_dir="$upgrade_dir/panel"
  mkdir "$bundle_dir"
fi
cd "$bundle_dir"
metadata
archive=corade-offline-linux.tar.gz
download_panel_archive "$base/$archive" "$archive" "$CORADE_DOWNLOAD_DEADLINE"
verify "$archive"
tar -xzf "$archive"
cmp agent-version.txt corade-offline/release/agent-version.txt
[ "$(date +%s)" -lt "$CORADE_DOWNLOAD_DEADLINE" ] || { echo "upgrade download deadline exceeded" >&2; exit 124; }
/bin/sh corade-offline/upgrade.sh --apply
