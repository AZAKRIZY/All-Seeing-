# All-Seeing agent

A small Go agent that runs on your VPS and reports:

- **Host health:** CPU, memory, swap, load, disk, network
- **Every Docker container** as an app: state, health, CPU, memory, network and disk I/O, logs
- **Postgres load:** connections, active queries, locks, TPS, cache hit ratio, sizes

It can start, stop and restart the containers you opt in, and it keeps 72 hours of history for charts.

The UI lives in a separate repository. It reaches the agent over SSH with a key that can do nothing else on the server. The agent opens no network port. See [SECURITY.md](SECURITY.md) for the security model and [docs/PROTOCOL.md](docs/PROTOCOL.md) for the API.

```text
 your machine                          VPS
┌────────────┐   ssh (key only)   ┌──────────────────────────────────────────┐
│     UI     │ ─────────────────> │ sshd ─ForceCommand─> allseeing bridge     │
└────────────┘                    │                            │ unix socket │
                                  │                            v             │
                                  │                 allseeing serve (agent)  │
                                  │                   │           │          │
                                  │            docker.sock    Postgres (ro)  │
                                  └──────────────────────────────────────────┘
```

## Install on the VPS (Ubuntu)

On your machine:

```sh
make dist ARCH=amd64        # or ARCH=arm64; check with `uname -m` on the VPS
scp -r dist/allseeing-amd64 you@vps:/tmp/
```

On the VPS:

```sh
cd /tmp/allseeing-amd64 && sudo ./install.sh
```

The installer creates the `allseeing-agent` and `allseeing-ssh` users and installs the binary and the hardened systemd service. It adds an sshd drop-in, which it validates with `sshd -t` before reloading. Running it again upgrades the binary and keeps your config, keys and password.

Then follow the steps it prints:

1. **Add the UI key.** Create it on your machine:

   ```sh
   ssh-keygen -t ed25519 -f ~/.ssh/allseeing_ed25519 -C allseeing-ui
   ```

   On the VPS, append it with the `restrict` prefix:

   ```sh
   echo 'restrict ssh-ed25519 AAAA... allseeing-ui' | sudo tee -a /etc/allseeing/authorized_keys
   ```

2. **Create the Postgres monitoring role** with [deploy/postgres-role.sql](deploy/postgres-role.sql), then write its password to `/etc/allseeing/pg_password` (mode 0600). Set `postgres.container` in `/etc/allseeing/config.json` to your Postgres container's name.
3. **Opt containers in to control** with the label `allseeing.control=true`. In docker compose:

   ```yaml
   services:
     api:
       labels:
         allseeing.control: "true"
   ```

   You can also list names under `control.allow_names` in the config.
4. `sudo systemctl restart allseeing`

## Try it

```sh
echo '{"jsonrpc":"2.0","id":1,"method":"containers.list"}' \
  | ssh -T -i ~/.ssh/allseeing_ed25519 allseeing-ssh@vps
```

## Configuration

`/etc/allseeing/config.json`. Every field is optional; see [deploy/config.example.json](deploy/config.example.json). Unknown fields are rejected. Check a file with `allseeing check-config --config <file>`.

| field | default | |
| --- | --- | --- |
| `interval` | `15s` | sampling period (5s–5m) |
| `retention` | `72h` | history kept in memory, snapshotted to `/var/lib/allseeing` every 5 min |
| `disks` | `["/"]` | mount points to report |
| `control.label` | `allseeing.control` | label that opts a container in to control |
| `control.allow_names` / `deny_names` | `[]` | per-name allow / deny (deny wins) |
| `control.allow_all` | `false` | make every container controllable |
| `control.max_actions_per_minute` | `10` | across all sessions |
| `postgres.enabled` | `false` | |
| `postgres.container` | | container name; its IP is looked up through Docker |
| `postgres.host` | | used instead of `container`; must be loopback or private |

## Development

```sh
make test     # unit and end-to-end tests (fake Docker engine), race detector on
make vet      # vet for macOS and Linux
test/integration/run.sh   # end-to-end, needs Docker
```

The integration test builds an Ubuntu box with real sshd, installs the agent with `deploy/install.sh`, and runs it against real Docker and Postgres 16. It checks the protocol, the SSH lockdown (no shell, no PTY, no forwarding, keys only), socket access control and the audit log. It creates only `as-test-*` containers, the `as-test-net` network and the `allseeing-test` image, and removes them at the end (`KEEP=1` leaves them up for debugging).

Host metrics are only collected on Linux. Elsewhere, the rest of the agent builds and runs for development.

```text
cmd/allseeing      entry point: serve, bridge, check-config, version
internal/agent     collection loop, RPC methods, socket server, policy, rate limit
internal/rpc       JSON-RPC 2.0 framing
internal/docker    minimal Docker Engine API client
internal/host      /proc and statfs readers
internal/pgstats   Postgres statistics
internal/history   72 h in-memory store, downsampling, snapshots
internal/audit     append-only audit log
internal/bridge    SSH ForceCommand relay
internal/peercred  SO_PEERCRED check
deploy/            systemd unit, sshd drop-in, installer, example config, Postgres role
```
