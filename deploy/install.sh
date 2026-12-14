#!/usr/bin/env bash
# Installs or upgrades the All-Seeing agent on an Ubuntu VPS. Run as root from
# a directory holding the `allseeing` Linux binary and the deploy/ files:
#
#   sudo ./install.sh
#
# Safe to run again: existing config, keys and password are never overwritten.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
bin="$here/allseeing"

die() { echo "error: $*" >&2; exit 1; }

[[ $EUID -eq 0 ]] || die "run as root"
[[ -x "$bin" ]] || die "no executable 'allseeing' next to this script"
for f in allseeing.service 10-allseeing.conf config.example.json; do
  [[ -f "$here/$f" ]] || die "missing $f"
done
getent group docker >/dev/null || die "no docker group: is Docker installed?"
command -v sshd >/dev/null || die "sshd not found"

echo "==> users and groups"
getent group allseeing-sock >/dev/null || groupadd --system allseeing-sock
if ! id allseeing-agent >/dev/null 2>&1; then
  useradd --system --user-group --no-create-home --home-dir /nonexistent \
    --shell /usr/sbin/nologin allseeing-agent
fi
if ! id allseeing-ssh >/dev/null 2>&1; then
  # A real shell is required for sshd to run the ForceCommand; sshd never
  # gives this account an interactive shell. Home is / (exists, not writable
  # by the account) so sshd doesn't warn on every connection.
  useradd --system --gid allseeing-sock --no-create-home --home-dir / \
    --shell /bin/sh allseeing-ssh
fi
usermod -d / allseeing-ssh
# '*' = no password at all (rather than '!', which some sshd setups treat as locked).
usermod -p '*' allseeing-ssh

echo "==> binary"
install -o root -g root -m 0755 "$bin" /usr/local/bin/allseeing

echo "==> /etc/allseeing"
install -d -o root -g root -m 0755 /etc/allseeing
[[ -f /etc/allseeing/config.json ]] ||
  install -o root -g root -m 0644 "$here/config.example.json" /etc/allseeing/config.json
[[ -f /etc/allseeing/authorized_keys ]] ||
  install -o root -g root -m 0644 /dev/null /etc/allseeing/authorized_keys
[[ -f /etc/allseeing/pg_password ]] ||
  install -o root -g root -m 0600 /dev/null /etc/allseeing/pg_password
chown root:root /etc/allseeing/authorized_keys /etc/allseeing/pg_password
chmod 0644 /etc/allseeing/authorized_keys
chmod 0600 /etc/allseeing/pg_password
/usr/local/bin/allseeing check-config --config /etc/allseeing/config.json

echo "==> systemd service"
install -o root -g root -m 0644 "$here/allseeing.service" /etc/systemd/system/allseeing.service
systemctl daemon-reload
systemctl enable allseeing.service
systemctl restart allseeing.service

echo "==> sshd"
if ! grep -Eq '^\s*Include\s+/etc/ssh/sshd_config\.d/\*\.conf' /etc/ssh/sshd_config; then
  die "/etc/ssh/sshd_config does not include sshd_config.d/*.conf: add the Match block by hand"
fi
dropin=/etc/ssh/sshd_config.d/10-allseeing.conf
backup=""
if [[ -f "$dropin" ]]; then
  backup="$(mktemp)"
  cp -p "$dropin" "$backup"
fi
install -o root -g root -m 0644 "$here/10-allseeing.conf" "$dropin"
if ! sshd -t; then
  # Never leave sshd with a config it can't load.
  if [[ -n "$backup" ]]; then mv "$backup" "$dropin"; else rm -f "$dropin"; fi
  die "sshd rejected the config; nothing was reloaded"
fi
[[ -n "$backup" ]] && rm -f "$backup"
systemctl reload ssh

cat <<'EOF'

Installed. Next steps:

  1. Add your UI's public key (one per line, keep the 'restrict' prefix):
       echo 'restrict ssh-ed25519 AAAA... my-laptop' | sudo tee -a /etc/allseeing/authorized_keys
     Optionally pin it to your IP: restrict,from="203.0.113.5" ssh-ed25519 ...

  2. Create the Postgres monitoring role (see postgres-role.sql), then:
       sudo sh -c 'umask 077; printf %s "<password>" > /etc/allseeing/pg_password'
       sudo systemctl restart allseeing

  3. Opt containers in to start/stop/restart with the label
       allseeing.control=true
     or list them in control.allow_names in /etc/allseeing/config.json.

  4. Test from your machine:
       echo '{"jsonrpc":"2.0","id":1,"method":"agent.info"}' | ssh -T allseeing-ssh@<vps>

Status:  systemctl status allseeing     Logs:  journalctl -u allseeing
Audit:   /var/log/allseeing/audit.log
EOF
