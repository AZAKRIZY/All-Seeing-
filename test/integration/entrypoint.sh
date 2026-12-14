#!/bin/sh
# Starts the agent as systemd would (see deploy/allseeing.service), then sshd.
set -eu

printf '%s\n' "$AUTHORIZED_KEY" > /etc/allseeing/authorized_keys
printf '%s' "$PG_PASSWORD" > /etc/allseeing/pg_password

# RuntimeDirectory / StateDirectory / LogsDirectory
install -d -o allseeing-agent -g allseeing-sock -m 0750 /run/allseeing /var/log/allseeing
install -d -o allseeing-agent -g allseeing-sock -m 0700 /var/lib/allseeing
# LoadCredential
install -d -o allseeing-agent -m 0500 /run/credentials
install -o allseeing-agent -m 0400 /etc/allseeing/pg_password /run/credentials/pgpassword

# SupplementaryGroups=docker: use whatever group owns the mounted socket.
dgid=$(stat -c %g /var/run/docker.sock)
setpriv --reuid=allseeing-agent --regid=allseeing-sock --groups="$dgid" --no-new-privs -- \
  env -i CREDENTIALS_DIRECTORY=/run/credentials \
  /usr/local/bin/allseeing serve --config /etc/allseeing/config.json \
  > /var/log/allseeing/agent.log 2>&1 &

exec /usr/sbin/sshd -D -e
