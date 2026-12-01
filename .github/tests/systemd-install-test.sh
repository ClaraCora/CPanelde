#!/bin/sh
set -eu

apk add --no-cache curl openssl >/dev/null
mkdir -p /run/systemd/system

cat >/usr/local/bin/systemctl <<'EOF'
#!/bin/sh
set -eu
printf '%s\n' "$*" >>/tmp/systemctl.commands
case "$1" in
  restart)
    rm -f /tmp/corade-active
    /usr/local/bin/corade -v >>/tmp/corade-restarts
    /usr/local/bin/corade
    /usr/local/bin/corade -v >/tmp/corade-active
    ;;
  is-active) test -s /tmp/corade-active ;;
  enable|daemon-reload) ;;
  *) exit 1 ;;
esac
EOF
cat >/usr/local/bin/journalctl <<'EOF'
#!/bin/sh
exit 0
EOF
cat >/tmp/corade-good <<'EOF'
#!/bin/sh
if [ "${1:-}" = "-v" ]; then
  echo v2.0.0
  exit 0
fi
exit 0
EOF
chmod 755 /usr/local/bin/systemctl /usr/local/bin/journalctl /tmp/corade-good
lock=/run/lock/corade-offline-upgrade.lock

/bin/sh /src/install.sh \
  --control-url https://panel.example.com \
  --communication-key aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
  --panel-public-key AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA \
  --machine-id mch_systemd_test \
  --health-port 0 \
  --binary /tmp/corade-good

test -f /etc/systemd/system/corade.service
grep -q 'EnvironmentFile=/etc/corade/agent.env' /etc/systemd/system/corade.service
grep -q '^enable corade.service$' /tmp/systemctl.commands
grep -q '^restart corade.service$' /tmp/systemctl.commands
test ! -e "$lock"
test "$(cat /tmp/corade-active)" = v2.0.0

# Keep administrator customizations and enrollment state across both outcomes.
unit=/etc/systemd/system/corade.service
mkdir -p "$unit.d"
printf '\n# Local configuration\n' >>/etc/corade/config.yml
printf '\n# Local enrollment environment\n' >>/etc/corade/agent.env
printf '\n# Local unit\n' >>"$unit"
printf '[Service]\nRestartSec=10\n' >"$unit.d/local.conf"
sha256sum /etc/corade/config.yml /etc/corade/agent.env "$unit" "$unit.d/local.conf" >/tmp/corade-files.sha256
sed 's/v2.0.0/v2.0.1/' /tmp/corade-good >/tmp/corade-update
cat >/tmp/corade-bad <<'EOF'
#!/bin/sh
if [ "${1:-}" = "-v" ]; then
  echo v2.0.2
  exit 0
fi
exit 1
EOF
chmod 755 /tmp/corade-update /tmp/corade-bad

mkdir "$lock"
echo "$$" >"$lock/pid"
: >/tmp/systemctl.commands
if /bin/sh /src/install.sh upgrade --binary /tmp/corade-update; then
  echo "upgrade unexpectedly acquired another installer's lock" >&2
  exit 1
fi
test "$(cat "$lock/pid")" = "$$"
test ! -s /tmp/systemctl.commands
cmp /tmp/corade-good /usr/local/bin/corade
sha256sum -c /tmp/corade-files.sha256
rm "$lock/pid"
rmdir "$lock"

/bin/sh /src/install.sh upgrade --binary /tmp/corade-update
cmp /tmp/corade-update /usr/local/bin/corade
test "$(cat /tmp/corade-active)" = v2.0.1
test ! -e "$lock"
sha256sum -c /tmp/corade-files.sha256

: >/tmp/corade-restarts
if /bin/sh /src/install.sh upgrade --binary /tmp/corade-good; then
  echo "implicit downgrade unexpectedly succeeded" >&2
  exit 1
fi
test ! -s /tmp/corade-restarts
cmp /tmp/corade-update /usr/local/bin/corade

if /bin/sh /src/install.sh upgrade --binary /tmp/corade-bad; then
  echo "upgrade unexpectedly succeeded after a failed systemctl restart" >&2
  exit 1
fi
printf 'v2.0.2\nv2.0.1\n' >/tmp/corade-expected-restarts
cmp /tmp/corade-expected-restarts /tmp/corade-restarts
systemctl is-active --quiet corade.service
test "$(cat /tmp/corade-active)" = v2.0.1
cmp /tmp/corade-update /usr/local/bin/corade
sha256sum -c /tmp/corade-files.sha256
test ! -e "$lock"
