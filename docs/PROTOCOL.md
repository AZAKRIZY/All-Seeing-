# All-Seeing agent protocol (v1)

This is the contract between the agent (this repo) and the UI (separate repo).

## Transport

The UI opens an SSH session to `allseeing-ssh@<vps>` with its key and **no command** (or any command: it is ignored). sshd always runs `allseeing bridge`, which connects the session's stdin/stdout to the agent.

```
ssh -T -i ~/.ssh/allseeing_ed25519 allseeing-ssh@vps.example.com
```

From Go, use `golang.org/x/crypto/ssh`: dial, `NewSession()`, take `StdinPipe()`/`StdoutPipe()`, call `Shell()` (or `Start("")`), then speak the protocol over the pipes. Don't request a PTY: it is refused. Pin the VPS host key (known_hosts); never use `InsecureIgnoreHostKey`.

One session can carry many requests. The agent closes it after 15 minutes without a request, so a long-lived UI should reconnect when the stream ends. A server allows at most 8 sessions at once.

## Framing

[JSON-RPC 2.0](https://www.jsonrpc.org/specification), one JSON object per line (`\n`-terminated), both ways.

```json
{"jsonrpc":"2.0","id":1,"method":"host.stats"}
{"jsonrpc":"2.0","id":1,"result":{...}}
```

- `id` must be a string or number. Notifications (no `id`) and batches are not supported.
- Up to 4 requests run at once per session; **responses can arrive out of order**: match them by `id`.
- A request line may be at most 64 KiB. A longer line ends the session.
- Unknown fields in `params` are rejected with `-32602`.

### Errors

| code | meaning |
|---|---|
| -32700 | parse error |
| -32600 | invalid request |
| -32601 | method not found |
| -32602 | invalid params |
| -32603 | internal error (details only in the agent's own log) |
| -32001 | not found (container or series) |
| -32002 | forbidden: the container isn't controllable |
| -32003 | rate limited: too many actions, retry later |
| -32004 | unavailable: Docker/Postgres unreachable, no sample yet, or the agent is down |
| -32005 | action failed |

If the agent isn't running, the bridge prints one `-32004` error with `"id":null` and the session ends.

## Methods

Timestamps are RFC 3339 strings in UTC unless named `*_at`/`from`/`to`/`since`/`created`, which are unix seconds where noted. Rates are per second. Byte counts are bytes.

### `agent.info`
No params.
```json
{"version":"v0.1.0","hostname":"vps1","started_at":"2026-12-14T08:00:00Z",
 "interval_seconds":15,"retention_hours":72,"postgres_enabled":true,
 "control":{"label":"allseeing.control","allow_all":false,"max_actions_per_minute":10},
 "session":{"id":"9f1c...","key_fingerprint":"SHA256:...","client":"203.0.113.5:51234"}}
```

### `host.stats`
No params. The latest sample (taken every `interval_seconds`).
```json
{"time":"...","hostname":"vps1","uptime_seconds":123456,"cpu_count":4,
 "cpu_percent":12.5,"iowait_percent":0.4,"load1":0.3,"load5":0.4,"load15":0.5,
 "mem_total_bytes":8000000000,"mem_used_bytes":3000000000,"mem_used_percent":37.5,
 "swap_total_bytes":0,"swap_used_bytes":0,
 "disks":[{"mount":"/","total_bytes":0,"used_bytes":0,"avail_bytes":0,"used_percent":41.2}],
 "net_rx_bytes_per_sec":1200,"net_tx_bytes_per_sec":3400}
```
`cpu_percent` is of the whole machine (100 = all cores busy).

### `containers.list`
No params. Every container, running or not, sorted by name.
```json
{"containers":[
  {"id":"<64 hex>","name":"api","image":"myapp:1.2","state":"running",
   "status":"Up 3 hours (healthy)","health":"healthy","created":1734000000,
   "compose_project":"myapp","compose_service":"api","controllable":true,
   "stats":{"time":"...","cpu_percent":3.1,"mem_bytes":1,"mem_limit_bytes":1,"mem_percent":0.1,
            "net_rx_bytes_per_sec":0,"net_tx_bytes_per_sec":0,
            "blk_read_bytes_per_sec":0,"blk_write_bytes_per_sec":0,"pids":12}}]}
```
- `state`: created, running, paused, restarting, removing, exited, dead.
- `health`: healthy, unhealthy, starting, or absent when the container has no healthcheck.
- `stats` is absent for stopped containers and right after start. Container `cpu_percent` follows `docker stats`: 100 = one full core.
- `controllable` says whether start/stop/restart are allowed. Grey out the buttons when false.

Environment variables, mounts, commands and labels are never exposed.

### `container.get`
`{"container":"api"}`. The `container` param, here and below, takes a name, a full ID or an ID prefix of at least 12 hex characters.
```json
{"container":{...same as a list entry...},"restart_count":0,"started_at":"2026-12-14T05:00:00.123Z"}
```

### `container.logs`
`{"container":"api","tail":200,"since":1734160000}`. `tail` is 1–1000 (default 200). `since` (unix seconds) is optional.
```json
{"container":"api","truncated":false,
 "lines":[{"stream":"stdout","time":"2026-12-14T08:00:00.000000000Z","text":"GET / 200"}]}
```
At most 1 MiB of logs is returned. `truncated` is true when it was cut. Each call is written to the audit log.

### `container.start` / `container.stop` / `container.restart`
`{"container":"api","timeout_seconds":10}`. `timeout_seconds` (1–120, default 10) is how long Docker waits for a graceful stop before killing (stop and restart only).
```json
{"container":"api","action":"restart","changed":true,"state":"running"}
```
`changed` is false when nothing needed doing (starting a running container). These calls are audited and rate-limited across all sessions. Ask the user to confirm in the UI before sending stop or restart.

### `db.stats`
No params. The latest Postgres sample.
```json
{"time":"...","up":true,"version":"17.2","max_connections":100,"connections":12,"active":2,
 "idle_in_transaction":0,"waiting_on_locks":0,"long_running":0,"oldest_transaction_seconds":0.4,
 "tps":35.2,"rollbacks_per_sec":0,"cache_hit_percent":99.8,"deadlocks_per_sec":0,
 "temp_bytes_per_sec":0,"total_size_bytes":123456789,
 "databases":[{"name":"app","size_bytes":123000000,"connections":10,"tps":35.0}]}
```
When the database can't be reached: `{"time":"...","up":false,"error":"connection failed", ...zeros}`. `long_running` counts queries active for over a minute.

### `history.list`
No params.
```json
{"series":[{"name":"container/api","fields":["running","cpu_percent",...],"from":1734000000,"to":1734160000,"points":17280}]}
```

### `history.query`
`{"series":"host","from":1734000000,"to":1734160000,"max_points":500}`
- `series`: `host`, `db` or `container/<name>`.
- `from`/`to`: unix seconds. Defaults: the last hour. Data goes back up to 72 h.
- `max_points`: 1–2000 (default 500). Longer ranges are averaged into buckets.
```json
{"series":"host","fields":["cpu_percent","iowait_percent",...],"step":300,
 "points":[[1734000000,12.5,0.4,...],[1734000300,11.0,0.2,...]]}
```
Each point is `[t, value per field...]`. `step` is the bucket width in seconds (0 when the data isn't downsampled).

Series fields:
- `host`: cpu_percent, iowait_percent, load1, mem_used_percent, swap_used_bytes, net_rx_bytes_per_sec, net_tx_bytes_per_sec, then `disk_used_percent:<mount>` per configured disk
- `container/<name>`: running (1/0), cpu_percent, mem_bytes, mem_percent, net_rx_bytes_per_sec, net_tx_bytes_per_sec, blk_read_bytes_per_sec, blk_write_bytes_per_sec
- `db`: up (1/0), connections, active, idle_in_transaction, waiting_on_locks, long_running, tps, rollbacks_per_sec, cache_hit_percent, deadlocks_per_sec, total_size_bytes

Read `fields` from the response rather than hard-coding positions.

## Polling

Samples refresh every `interval_seconds` (15 s by default), so polling `host.stats`, `containers.list` and `db.stats` faster than that only returns the same data.
