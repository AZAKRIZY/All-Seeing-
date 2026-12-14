# Security model

The agent can stop and restart containers on the VPS, so it is a way into the server. This document lists what it protects against, how, and what remains.

## What we protect

- The VPS as a whole (root on the host).
- The containers and the data they hold, Postgres data especially.
- The integrity of the record of who did what.

## Who might attack

1. **Anyone on the internet.** They can reach the VPS's open ports.
2. **Someone who steals the UI's SSH key** (laptop compromise, a leaked backup).
3. **A compromised container** on the same host.
4. **A bug in the agent** turned against it by any of the above.

## Defenses

### Nothing new listens on the network
The agent listens only on a Unix socket (`/run/allseeing/agent.sock`) and opens no TCP port. The only way in from outside is sshd, which already guards the server. There is no HTTP server, token scheme or TLS setup to get wrong.

### An SSH key that can only reach the agent
The `allseeing-ssh` account is set up in `deploy/10-allseeing.conf`:
- `ForceCommand /usr/local/bin/allseeing bridge`: whatever the client asks for, it gets the bridge. No shell, and no other command.
- No TTY, no port/agent/X11/stream forwarding, no tunnels, no `~/.ssh/rc`.
- Public keys only. No password or keyboard-interactive login.
- Its `authorized_keys` lives in `/etc/allseeing/` and is owned by root, so the account can't add keys to itself.

**A stolen key gives the agent's API and nothing else.** That still means it can stop the containers you made controllable and read container logs. Protect the key: give it a passphrase, keep it in the macOS Keychain or on a hardware key (`ed25519-sk`), and pin it to your IP with `from="..."` where you can.

### Two users, least privilege
| user | can | cannot |
|---|---|---|
| `allseeing-ssh` | log in via SSH and run the bridge; connect to the agent socket | get a shell; touch Docker; read the Postgres password |
| `allseeing-agent` | use the Docker socket; read the Postgres credential | log in (`nologin`, no SSH) |

The agent checks the peer of every socket connection with `SO_PEERCRED` (the kernel reports it, the client can't fake it). Only `allowed_peer_users` and root get in, on top of the socket's `0660` permissions inside a `0750` directory.

### A fixed list of operations
The protocol has 11 methods (see `docs/PROTOCOL.md`). There is **no exec, no shell, no file access, no image pull, no container create, no generic Docker proxy**. The Docker client in `internal/docker` only knows list, inspect, stats, logs, start, stop and restart. Only the full 64-hex ID returned by Docker is ever put in a request path.

Input is validated strictly: unknown JSON fields are rejected, names and IDs are matched against patterns, and numbers are range-checked. Requests are capped at 64 KiB.

### Opt-in control
Every container is monitored. Only containers you opt in can be started, stopped or restarted: by label `allseeing.control=true`, by name in `control.allow_names`, or everything with `control.allow_all`. `control.deny_names` overrides all of these. Actions are rate-limited (default 10 per minute in total).

### Read-only database access
The agent connects as a `pg_monitor` role in a read-only session with a 5 s statement timeout. It reads statistics views only, never table data or query text. It refuses to send the password to any address that isn't loopback or private. The password reaches the agent through a systemd credential (`LoadCredential`), which other users can't read.

### Sandboxed service
`deploy/allseeing.service` runs the agent with:
- no capabilities and `NoNewPrivileges`
- a read-only filesystem except its own state, log and runtime directories
- no access to `/home` or devices, and other processes hidden
- a system-call allowlist
- network egress limited to localhost and private ranges. A compromised agent can't send data to the internet.

### Audit trail
`/var/log/allseeing/audit.log` (JSON lines, fsynced) records:
- every session (SSH key fingerprint and client address)
- every start/stop/restart, allowed or refused
- every log read
- every malformed or rejected request

Plain monitoring reads aren't logged. For tamper resistance, run `chattr +a` on the file (append-only, even for root until removed) and/or ship it off the host.

### Small dependency surface
Standard library, plus `pgx` (and its own dependencies) for Postgres. The Docker API is called directly instead of through the Docker SDK.

## Known risks you accept

- **Docker socket = root.** The agent's user is in the `docker` group, which is root-equivalent: a code-execution bug in the agent would mean root on the host. The sandbox narrows this, but a process that can talk to Docker can always start a privileged container. For a stronger boundary, put a filtering proxy (e.g. a docker-socket-proxy allowing only `CONTAINERS` and `POST` to start/stop/restart) in front of the socket and point `docker_socket` at it.
- **Logs can contain secrets.** If your apps log tokens, anyone with the UI key can read them.
- **The UI machine is trusted.** Whoever controls it controls what the key can do.
- **Unencrypted Postgres link.** It stays on the host's Docker bridge network, and the agent refuses public addresses.

## Operating checklist

- [ ] UI key has a passphrase (or is hardware-backed), with `restrict` and ideally `from="<your IP>"` in `authorized_keys`.
- [ ] Only the containers you mean to control carry `allseeing.control=true`.
- [ ] `chattr +a /var/log/allseeing/audit.log`, and review it from time to time.
- [ ] sshd: `PermitRootLogin no` and `PasswordAuthentication no` globally.
- [ ] Rotate the UI key by editing `/etc/allseeing/authorized_keys`. No restart needed.
- [ ] Rebuild and redeploy when Go or `pgx` ship security fixes (`govulncheck ./...`).

## Reporting

Open a private security advisory on the GitHub repository rather than a public issue.
