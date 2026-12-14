package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"all-seeing/internal/audit"
	"all-seeing/internal/config"
)

var (
	webID = strings.Repeat("a1", 32)
	dbID  = strings.Repeat("b2", 32)
)

type fakeDocker struct {
	mu      sync.Mutex
	actions []string
}

func (f *fakeDocker) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"Id": webID, "Names": []string{"/web"}, "Image": "nginx", "State": "running", "Status": "Up",
				"Labels": map[string]string{"allseeing.control": "true"}},
			{"Id": dbID, "Names": []string{"/postgres"}, "Image": "postgres:17", "State": "running", "Status": "Up",
				"Labels": map[string]string{}},
		})
	})
	mux.HandleFunc("GET /containers/{id}/stats", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"cpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":1000,"online_cpus":2},
			"memory_stats":{"usage":200,"limit":1000,"stats":{"inactive_file":50}}}`)
	})
	mux.HandleFunc("POST /containers/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.actions = append(f.actions, r.PathValue("action")+" "+r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

type client struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
	id   int
}

func (c *client) call(method string, params any) map[string]any {
	c.t.Helper()
	c.id++
	req := map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	if _, err := c.conn.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
	var resp map[string]any
	if err := json.Unmarshal(line, &resp); err != nil {
		c.t.Fatal(err)
	}
	return resp
}

func code(resp map[string]any) int {
	if e, ok := resp["error"].(map[string]any); ok {
		return int(e["code"].(float64))
	}
	return 0
}

func startAgent(t *testing.T, mutate func(*config.Config)) (*fakeDocker, string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "as") // short: Unix socket paths are length-limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	fd := &fakeDocker{}
	dockerSock := filepath.Join(dir, "docker.sock")
	dl, err := net.Listen("unix", dockerSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: fd.handler(), ReadHeaderTimeout: time.Second}
	go srv.Serve(dl)
	t.Cleanup(func() { srv.Close() })

	cfg := config.Default()
	cfg.Socket = filepath.Join(dir, "agent.sock")
	cfg.DockerSocket = dockerSock
	cfg.StateDir = dir
	cfg.AuditLog = filepath.Join(dir, "audit.log")
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg.AllowedPeerUsers = []string{me.Username}
	cfg.Control.MaxActionsPerMinute = 2
	if mutate != nil {
		mutate(&cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	al, err := audit.Open(cfg.AuditLog)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Listen(cfg.Socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), al)
	go a.Serve(ctx, l)
	t.Cleanup(cancel)
	return fd, cfg.Socket, cfg.AuditLog
}

func dial(t *testing.T, sock string, header string) *client {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Write([]byte(header + "\n")); err != nil {
		t.Fatal(err)
	}
	return &client{t: t, conn: conn, r: bufio.NewReader(conn)}
}

const header = `{"allseeing_bridge":1,"key_fingerprint":"SHA256:uKYnFHs+1o2SsdZDR1ZxqERQWyKA47iBOwod5uOB4KU","client":"203.0.113.5:51234"}`

func TestEndToEnd(t *testing.T) {
	fd, sock, auditPath := startAgent(t, nil)
	c := dial(t, sock, header)

	info := c.call("agent.info", nil)
	sess := info["result"].(map[string]any)["session"].(map[string]any)
	if sess["client"] != "203.0.113.5:51234" || !strings.HasPrefix(sess["key_fingerprint"].(string), "SHA256:") {
		t.Fatalf("session = %v", sess)
	}

	list := c.call("containers.list", nil)
	cs := list["result"].(map[string]any)["containers"].([]any)
	if len(cs) != 2 {
		t.Fatalf("containers = %v", cs)
	}
	for _, x := range cs {
		m := x.(map[string]any)
		want := m["name"] == "web"
		if m["controllable"] != want {
			t.Fatalf("%s controllable = %v, want %v", m["name"], m["controllable"], want)
		}
		if _, leaked := m["Labels"]; leaked {
			t.Fatal("labels must not be exposed")
		}
	}

	// Not labelled: refused, and Docker never sees the call.
	if got := code(c.call("container.stop", map[string]any{"container": "postgres"})); got != -32002 {
		t.Fatalf("stop postgres: code %d, want forbidden", got)
	}
	// Labelled: allowed, by name and by id prefix.
	if r := c.call("container.restart", map[string]any{"container": "web"}); code(r) != 0 {
		t.Fatalf("restart web: %v", r)
	}
	if r := c.call("container.stop", map[string]any{"container": webID[:12], "timeout_seconds": 5}); code(r) != 0 {
		t.Fatalf("stop by prefix: %v", r)
	}
	// Bucket of 2 per minute is now empty.
	if got := code(c.call("container.start", map[string]any{"container": "web"})); got != -32003 {
		t.Fatalf("third action: code %d, want rate limited", got)
	}

	bad := []map[string]any{
		{"container": "../../info"},
		{"container": "web", "force": true},
		{"container": "web", "timeout_seconds": 9999},
	}
	for _, p := range bad {
		if got := code(c.call("container.restart", p)); got != -32602 {
			t.Fatalf("params %v: code %d, want invalid params", p, got)
		}
	}
	if got := code(c.call("container.exec", map[string]any{"container": "web", "cmd": "sh"})); got != -32601 {
		t.Fatalf("exec: code %d, want method not found", got)
	}

	fd.mu.Lock()
	actions := strings.Join(fd.actions, ",")
	fd.mu.Unlock()
	if actions != "restart "+webID+",stop "+webID {
		t.Fatalf("docker saw %q", actions)
	}

	b, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	for _, want := range []string{`"event":"session_open"`, `"method":"container.restart","target":"web","result":"ok"`,
		`"method":"container.stop","target":"postgres","result":"error"`, `"method":"container.exec"`, `"key":"SHA256:`} {
		if !strings.Contains(log, want) {
			t.Errorf("audit log lacks %s:\n%s", want, log)
		}
	}
	if strings.Contains(log, `"method":"containers.list"`) {
		t.Error("plain reads should not be audited")
	}
}

func TestRejectsConnectionsWithoutBridgeHeader(t *testing.T) {
	_, sock, _ := startAgent(t, nil)
	c := dial(t, sock, `{"jsonrpc":"2.0","id":1,"method":"agent.info"}`)
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, _ := c.r.ReadString('\n')
	if !strings.Contains(line, "connect through allseeing bridge") {
		t.Fatalf("got %q", line)
	}
	if _, err := c.r.ReadString('\n'); err != io.EOF {
		t.Fatalf("connection should be closed, got %v", err)
	}
}

func TestDenyListBeatsAllowAll(t *testing.T) {
	_, sock, _ := startAgent(t, func(c *config.Config) {
		c.Control.AllowAll = true
		c.Control.DenyNames = []string{"web"}
	})
	c := dial(t, sock, header)
	if got := code(c.call("container.restart", map[string]any{"container": "web"})); got != -32002 {
		t.Fatalf("denied container: code %d", got)
	}
	if got := code(c.call("container.restart", map[string]any{"container": "postgres"})); got != 0 {
		t.Fatalf("allow_all container: code %d", got)
	}
}

func TestListenRefusesNonSocket(t *testing.T) {
	dir, _ := os.MkdirTemp("", "as")
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "agent.sock")
	os.WriteFile(p, []byte("important"), 0o600)
	if _, err := Listen(p); err == nil {
		t.Fatal("Listen replaced a regular file")
	}
	if b, _ := os.ReadFile(p); string(b) != "important" {
		t.Fatal("file was modified")
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(2, time.Minute)
	now := time.Unix(0, 0)
	if !l.allow(now) || !l.allow(now) || l.allow(now) {
		t.Fatal("bucket of 2 should allow exactly 2")
	}
	if !l.allow(now.Add(30 * time.Second)) {
		t.Fatal("one token should refill after 30s")
	}
}
