#!/usr/bin/env bash
# End-to-end test against a real Docker engine, Postgres and sshd.
#
#   test/integration/run.sh          (KEEP=1 to leave the containers running)
#
# Creates only as-test-* containers, the as-test-net network and the
# allseeing-test image, and removes them at the end. Other containers are
# listed by the agent (read-only) but never controlled: they lack the label.
set -uo pipefail
cd "$(dirname "$0")/../.."

NET=as-test-net PG=as-test-pg WEB=as-test-web BOX=as-test-box PORT=2222
IMAGE=allseeing-test
work="$(mktemp -d)"
fwd=""
cleanup() {
  [[ -n "$fwd" ]] && kill "$fwd" 2>/dev/null
  if [[ "${KEEP:-}" != 1 ]]; then
    docker rm -f "$BOX" "$PG" "$WEB" >/dev/null 2>&1
    docker network rm "$NET" >/dev/null 2>&1
    docker rmi "$IMAGE" >/dev/null 2>&1
  else
    echo "KEEP=1: left $BOX $PG $WEB, $NET and $IMAGE. Remove with:"
    echo "  docker rm -f $BOX $PG $WEB; docker network rm $NET; docker rmi $IMAGE"
  fi
  rm -rf test/integration/bundle
  [[ -d "$work" ]] && rm -rf -- "$work"
}
trap cleanup EXIT

pass=0 fail=0
check() { # check <name> <command...>
  local name=$1; shift
  if "$@" >/dev/null 2>&1; then echo "PASS  $name"; ((pass++)); else echo "FAIL  $name"; ((fail++)); fi
}

echo "==> build"
arch=$(docker version --format '{{.Server.Arch}}')
make -s dist ARCH="$arch" || exit 1
rm -rf test/integration/bundle && cp -r "dist/allseeing-$arch" test/integration/bundle
cat > test/integration/bundle/config.example.json <<EOF
{"interval":"5s","postgres":{"enabled":true,"container":"$PG"}}
EOF
docker build -q -t "$IMAGE" test/integration >/dev/null || exit 1
rm -rf test/integration/bundle

echo "==> start"
docker rm -f "$BOX" "$PG" "$WEB" >/dev/null 2>&1
docker network rm "$NET" >/dev/null 2>&1
docker network create "$NET" >/dev/null
pgpw=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
docker run -d --name "$PG" --network "$NET" -e POSTGRES_PASSWORD="$(head -c 18 /dev/urandom | base64)" postgres:16 >/dev/null
docker run -d --name "$WEB" --label allseeing.control=true caddy:2-alpine >/dev/null
for _ in $(seq 30); do docker exec "$PG" pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done
docker exec -i "$PG" psql -q -U postgres < deploy/postgres-role.sql
docker exec "$PG" psql -q -U postgres -c "ALTER ROLE allseeing PASSWORD '$pgpw'"

ssh-keygen -q -t ed25519 -N '' -C as-test -f "$work/key"
docker run -d --name "$BOX" --network "$NET" -p "127.0.0.1:$PORT:22" \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -e AUTHORIZED_KEY="restrict $(cut -d' ' -f1,2 "$work/key.pub")" -e PG_PASSWORD="$pgpw" \
  "$IMAGE" >/dev/null
sleep 12 # sshd up, agent took two samples

SSH=(ssh -T -i "$work/key" -p "$PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null
     -o LogLevel=ERROR -o BatchMode=yes)
DEST=allseeing-ssh@127.0.0.1
rpc() { printf '%s\n' "$@" | "${SSH[@]}" "$DEST" 2>&1; }
req() { # req <id> <method> [params-json]
  local params='{}'
  [[ $# -ge 3 ]] && params=$3
  printf '{"jsonrpc":"2.0","id":%s,"method":"%s","params":%s}' "$1" "$2" "$params"
}
has() { grep -q -- "$2" <<<"$1"; }
# Params built with printf: JSON with commas inside nested quotes gets brace-expanded by bash.
WEBP=$(printf '{"container":"%s"}' "$WEB")
PGP=$(printf '{"container":"%s"}' "$PG")
LOGP=$(printf '{"container":"%s","tail":5}' "$WEB")

echo "==> protocol"
out=$(rpc "$(req 1 agent.info)" "$(req 2 containers.list)" "$(req 3 host.stats)" "$(req 4 db.stats)" \
          "$(req 5 history.query '{"series":"host"}')" "$(req 6 container.logs "$LOGP")")
echo "$out" > "$work/out1"
check "agent.info reports the SSH key fingerprint"   has "$out" '"key_fingerprint":"SHA256:'
check "containers.list shows the test container"      has "$out" "\"name\":\"$WEB\""
check "labelled container is controllable"            grep -q "\"name\":\"$WEB\"[^}]*\"controllable\":true" "$work/out1"
check "unlabelled container is not controllable"      grep -q "\"name\":\"$PG\"[^}]*\"controllable\":false" "$work/out1"
check "host.stats has real CPU and memory"            has "$out" '"mem_total_bytes":[1-9]'
check "db.stats: postgres is up"                      has "$out" '"up":true'
check "db.stats: version reported"                    has "$out" '"version":"16'
check "history has host points"                       has "$out" '"series":"host"'
check "container.logs returns lines"                  has "$out" '"lines":\['
check "no sshd warnings on the stream"                bash -c "! grep -q 'Could not chdir' $work/out1"
check "no environment exposed"                        bash -c "! grep -q POSTGRES_PASSWORD $work/out1"

out=$(rpc "$(req 1 container.restart "$WEBP")")
check "restart labelled container"                    has "$out" '"changed":true'
check "container running after restart"               has "$out" '"state":"running"'
out=$(rpc "$(req 1 container.stop "$PGP")")
check "stop unlabelled container is forbidden"        has "$out" '"code":-32002'
check "postgres still running"                        test "$(docker inspect -f '{{.State.Running}}' "$PG")" = true
out=$(rpc "$(req 1 container.exec "$WEBP")")
check "no exec method"                                has "$out" '"code":-32601'

echo "==> ssh lockdown"
out=$(printf '' | "${SSH[@]}" "$DEST" 'id; cat /etc/shadow' 2>&1)
check "a requested command is ignored (no shell)"     bash -c "! grep -Eq 'uid=|root:' <<<'$out'"
out=$(ssh -tt -i "$work/key" -p "$PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
      -o BatchMode=yes allseeing-ssh@127.0.0.1 </dev/null 2>&1)
check "PTY refused"                                   has "$out" 'PTY allocation request failed'
# Default LogLevel: the refusal is reported at INFO.
ssh -T -N -i "$work/key" -p "$PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o BatchMode=yes -L 15432:"$PG":5432 "$DEST" >"$work/fwd" 2>&1 & fwd=$!
for _ in $(seq 10); do
  (exec 3<>/dev/tcp/127.0.0.1/15432 && printf 'x' >&3) 2>/dev/null && break
  sleep 0.5
done
sleep 1; kill "$fwd" 2>/dev/null; fwd=""
check "port forwarding refused"                       grep -q 'prohibited' "$work/fwd"
out=$(ssh -p "$PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes \
      -o PubkeyAuthentication=no allseeing-ssh@127.0.0.1 true 2>&1)
check "password/no-key login refused"                 has "$out" 'Permission denied'
out=$(docker exec "$BOX" sshd -T -C user=root,host=x,addr=203.0.113.9)
check "Match block does not leak to other users"      bash -c "! grep -qi '^forcecommand /usr' <<<'$out'"

echo "==> local access"
docker exec "$BOX" useradd -M -g allseeing-sock intruder
out=$(docker exec -u intruder "$BOX" sh -c 'echo "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"agent.info\"}" | allseeing bridge' 2>&1)
check "socket-group member that is not allowed is rejected (SO_PEERCRED)" bash -c "! grep -q '\"result\"' <<<'$out'"
out=$(docker exec -u nobody "$BOX" sh -c 'echo x | allseeing bridge' 2>&1)
check "other users cannot reach the socket"           has "$out" 'agent unavailable'
check "socket mode 0660"                              test "$(docker exec "$BOX" stat -c %a /run/allseeing/agent.sock)" = 660
check "postgres password unreadable by ssh user"      bash -c "! docker exec -u allseeing-ssh $BOX cat /run/credentials/pgpassword"

echo "==> audit"
audit=$(docker exec "$BOX" cat /var/log/allseeing/audit.log)
check "audit: session with key fingerprint"           has "$audit" '"event":"session_open","session":"[0-9a-f]*","key":"SHA256:'
check "audit: restart recorded"                       has "$audit" "\"method\":\"container.restart\",\"target\":\"$WEB\",\"result\":\"ok\""
check "audit: forbidden stop recorded"                has "$audit" "\"method\":\"container.stop\",\"target\":\"$PG\",\"result\":\"error\""
check "audit: log read recorded"                      has "$audit" '"method":"container.logs"'
check "audit: rejected peer recorded"                 has "$audit" '"event":"session_rejected"'

echo
echo "$pass passed, $fail failed"
if ((fail > 0)); then
  echo "--- agent log"; docker exec "$BOX" cat /var/log/allseeing/agent.log | tail -20
fi
((fail == 0))
