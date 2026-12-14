package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestReadLogsMultiplexed(t *testing.T) {
	var body bytes.Buffer
	body.Write(frame(1, "2026-12-14T08:00:00.000000000Z hello\n"))
	body.Write(frame(2, "2026-12-14T08:00:01.000000000Z oops "))
	body.Write(frame(2, "split\n"))
	lines, truncated, err := readLogs(&body, false, 1<<20)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	want := []LogLine{
		{Stream: "stdout", Time: "2026-12-14T08:00:00.000000000Z", Text: "hello"},
		{Stream: "stderr", Time: "2026-12-14T08:00:01.000000000Z", Text: "oops split"},
	}
	if len(lines) != len(want) {
		t.Fatalf("got %+v", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d = %+v, want %+v", i, lines[i], want[i])
		}
	}
}

func TestReadLogsTruncates(t *testing.T) {
	var body bytes.Buffer
	for i := 0; i < 100; i++ {
		body.Write(frame(1, "0123456789\n"))
	}
	lines, truncated, err := readLogs(&body, false, 100)
	if err != nil || !truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	if len(lines) > 6 {
		t.Fatalf("read %d lines past the byte cap", len(lines))
	}
}

func TestReadLogsTTY(t *testing.T) {
	lines, _, err := readLogs(strings.NewReader("a\nb\n"), true, 1<<20)
	if err != nil || len(lines) != 2 || lines[1].Text != "b" {
		t.Fatalf("%+v %v", lines, err)
	}
}

func TestPathForRejectsNonCanonicalIDs(t *testing.T) {
	for _, id := range []string{"", "abc", "../../info", strings.Repeat("A", 64), strings.Repeat("a", 63) + "/"} {
		if _, err := pathFor(id, "/json"); err == nil {
			t.Fatalf("pathFor(%q) accepted", id)
		}
	}
	if _, err := pathFor(strings.Repeat("a", 64), "/json"); err != nil {
		t.Fatal(err)
	}
}

// fakeEngine serves a tiny Docker API on a Unix socket.
func fakeEngine(t *testing.T, h http.Handler) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk") // short path: Unix socket paths are length-limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return New(sock)
}

func TestClientListAndActions(t *testing.T) {
	id := strings.Repeat("ab", 32)
	var gotAction string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"Id": id, "Names": []string{"/web"}, "Image": "nginx", "State": "running",
				"Status": "Up 1 hour (healthy)", "Labels": map[string]string{"com.docker.compose.project": "site"}},
			{"Id": "not-an-id", "Names": []string{"/bad"}},
		})
	})
	mux.HandleFunc("POST /containers/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		gotAction = r.PathValue("action") + "?" + r.URL.RawQuery
		if r.PathValue("action") == "start" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	c := fakeEngine(t, mux)
	ctx := context.Background()

	list, err := c.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "web" || list[0].Health != "healthy" || list[0].ComposeProject != "site" {
		t.Fatalf("list = %+v", list)
	}

	changed, err := c.Do(ctx, id, Restart, 10*time.Second)
	if err != nil || !changed || gotAction != "restart?t=10" {
		t.Fatalf("restart: changed=%v err=%v action=%q", changed, err, gotAction)
	}
	changed, err = c.Do(ctx, id, Start, 0)
	if err != nil || changed {
		t.Fatalf("start of running container: changed=%v err=%v", changed, err)
	}
	if _, err := c.Do(ctx, id, Action("kill"), 0); err == nil {
		t.Fatal("unknown action accepted")
	}
}
