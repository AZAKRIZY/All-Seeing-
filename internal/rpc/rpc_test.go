package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func serve(t *testing.T, m *Mux, input string) []map[string]any {
	t.Helper()
	var out strings.Builder
	_ = m.Serve(context.Background(), strings.NewReader(input), &out, nil, nil)
	var resps []map[string]any
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		var r map[string]any
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("bad response line %q: %v", sc.Text(), err)
		}
		resps = append(resps, r)
	}
	return resps
}

func errCode(r map[string]any) int {
	e, ok := r["error"].(map[string]any)
	if !ok {
		return 0
	}
	return int(e["code"].(float64))
}

func TestServe(t *testing.T) {
	m := NewMux()
	m.Handle("echo", func(_ context.Context, p json.RawMessage) (any, error) {
		var in struct {
			Msg string `json:"msg"`
		}
		if err := DecodeParams(p, &in); err != nil {
			return nil, err
		}
		return in, nil
	})
	m.Handle("secret", func(context.Context, json.RawMessage) (any, error) {
		return nil, errors.New("dial unix /var/run/docker.sock: permission denied")
	})
	m.Handle("panic", func(context.Context, json.RawMessage) (any, error) { panic("boom") })

	cases := []struct {
		name, line string
		code       int
	}{
		{"ok", `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"msg":"hi"}}`, 0},
		{"unknown param", `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"msg":"hi","x":1}}`, CodeInvalidParams},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"nope"}`, CodeMethodNotFound},
		{"notification", `{"jsonrpc":"2.0","method":"echo"}`, CodeInvalidRequest},
		{"object id", `{"jsonrpc":"2.0","id":{},"method":"echo"}`, CodeInvalidRequest},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"echo"}]`, CodeInvalidRequest},
		{"bad version", `{"jsonrpc":"1.0","id":1,"method":"echo"}`, CodeInvalidRequest},
		{"garbage", `not json`, CodeParseError},
		{"two objects", `{"jsonrpc":"2.0","id":1,"method":"echo"}{"jsonrpc":"2.0","id":2,"method":"echo"}`, CodeParseError},
		{"internal error hidden", `{"jsonrpc":"2.0","id":1,"method":"secret"}`, CodeInternal},
		{"panic recovered", `{"jsonrpc":"2.0","id":1,"method":"panic"}`, CodeInternal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resps := serve(t, m, c.line+"\n")
			if len(resps) != 1 {
				t.Fatalf("got %d responses, want 1", len(resps))
			}
			if got := errCode(resps[0]); got != c.code {
				t.Fatalf("code = %d, want %d (%v)", got, c.code, resps[0])
			}
			if e, ok := resps[0]["error"].(map[string]any); ok && strings.Contains(e["message"].(string), "docker.sock") {
				t.Fatalf("internal error text leaked: %v", e)
			}
		})
	}
}

func TestServeRejectsHugeLine(t *testing.T) {
	m := NewMux()
	big := `{"jsonrpc":"2.0","id":1,"method":"` + strings.Repeat("a", MaxRequestBytes) + `"}` + "\n"
	var out strings.Builder
	err := m.Serve(context.Background(), strings.NewReader(big), &out, nil, nil)
	if !errors.Is(err, errLineTooLong) {
		t.Fatalf("err = %v, want errLineTooLong", err)
	}
	if !strings.Contains(out.String(), `"code":-32600`) {
		t.Fatalf("expected invalid request response, got %q", out.String())
	}
}

func TestServeLastLineWithoutNewline(t *testing.T) {
	m := NewMux()
	m.Handle("ping", func(context.Context, json.RawMessage) (any, error) { return "pong", nil })
	resps := serve(t, m, `{"jsonrpc":"2.0","id":"a","method":"ping"}`)
	if len(resps) != 1 || resps[0]["result"] != "pong" {
		t.Fatalf("got %v", resps)
	}
}
