package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"sync"
	"time"

	"all-seeing/internal/audit"
	"all-seeing/internal/bridge"
	"all-seeing/internal/peercred"
	"all-seeing/internal/rpc"
)

const (
	maxSessions   = 8
	headerTimeout = 5 * time.Second
	idleTimeout   = 15 * time.Minute
	writeTimeout  = 30 * time.Second
)

type Session struct {
	ID      string
	Key     string
	Client  string
	PeerUID int
}

type sessionKey struct{}

func sessionFrom(ctx context.Context) Session {
	s, _ := ctx.Value(sessionKey{}).(Session)
	return s
}

// Listen creates the agent socket with mode 0660. It refuses to start if the
// socket's directory is writable by everyone, and removes a stale socket left
// by a previous run (never any other kind of file).
func Listen(path string) (*net.UnixListener, error) {
	dir, err := os.Stat(dirOf(path))
	if err != nil {
		return nil, err
	}
	if dir.Mode().Perm()&0o002 != 0 {
		return nil, fmt.Errorf("socket directory %s is world-writable", dirOf(path))
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(true)
	if err := os.Chmod(path, 0o660); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			if i == 0 {
				return "/"
			}
			return path[:i]
		}
	}
	return "."
}

// allowedUIDs resolves the configured user names. Root is always allowed
// (it can reach Docker directly anyway), which makes `sudo allseeing bridge`
// usable for local debugging.
func allowedUIDs(names []string) (map[int]bool, error) {
	uids := map[int]bool{0: true}
	for _, n := range names {
		u, err := user.Lookup(n)
		if err != nil {
			return nil, fmt.Errorf("allowed peer user %q: %w", n, err)
		}
		uid, err := strconv.Atoi(u.Uid)
		if err != nil {
			return nil, err
		}
		uids[uid] = true
	}
	return uids, nil
}

// Serve accepts connections until ctx is cancelled.
func (a *Agent) Serve(ctx context.Context, l *net.UnixListener) error {
	var uids map[int]bool
	if peercred.Supported {
		var err error
		if uids, err = allowedUIDs(a.cfg.AllowedPeerUsers); err != nil {
			return err
		}
	} else {
		a.log.Warn("peer credential checks are unavailable on this platform: development use only")
	}

	go func() {
		<-ctx.Done()
		l.Close()
	}()

	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, maxSessions)
	)
	defer wg.Wait()
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			a.log.Warn("accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		uid := -1
		if peercred.Supported {
			uid, err = peercred.UID(conn)
			if err != nil || !uids[uid] {
				a.log.Warn("rejected connection from unauthorized peer", "uid", uid)
				a.audit.Log(audit.Entry{Event: "session_rejected", PeerUID: uid, Error: "peer not allowed"})
				conn.Close()
				continue
			}
		}
		select {
		case sem <- struct{}{}:
		default:
			conn.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32004,"message":"too many sessions"}}` + "\n"))
			conn.Close()
			continue
		}
		wg.Go(func() {
			defer func() { <-sem }()
			defer conn.Close()
			a.handleConn(ctx, conn, uid)
		})
	}
}

var (
	fingerprintRe = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
	clientRe      = regexp.MustCompile(`^[0-9A-Fa-f.:\[\]]{1,64}$`)
)

func (a *Agent) handleConn(ctx context.Context, conn *net.UnixConn, uid int) {
	br := bufio.NewReaderSize(conn, 4096)

	// The bridge always sends a header line first.
	conn.SetReadDeadline(time.Now().Add(headerTimeout))
	line, err := br.ReadSlice('\n')
	if err != nil {
		return
	}
	var h bridge.Header
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if dec.Decode(&h) != nil || h.Bridge != 1 {
		conn.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"connect through allseeing bridge"}}` + "\n"))
		return
	}
	if !fingerprintRe.MatchString(h.KeyFingerprint) {
		h.KeyFingerprint = ""
	}
	if !clientRe.MatchString(h.Client) {
		h.Client = ""
	}

	s := Session{ID: newSessionID(), Key: h.KeyFingerprint, Client: h.Client, PeerUID: uid}
	if s.Key == "" {
		s.Key = "local"
	}
	base := audit.Entry{Session: s.ID, Key: s.Key, Client: s.Client, PeerUID: s.PeerUID}
	logEntry := func(e audit.Entry) {
		e.Session, e.Key, e.Client, e.PeerUID = base.Session, base.Key, base.Client, base.PeerUID
		if err := a.audit.Log(e); err != nil {
			a.log.Error("audit log write failed", "err", err)
		}
	}
	logEntry(audit.Entry{Event: "session_open"})
	a.log.Info("session opened", "session", s.ID, "key", s.Key, "client", s.Client)
	defer func() {
		logEntry(audit.Entry{Event: "session_close"})
		a.log.Info("session closed", "session", s.ID)
	}()

	hook := func(method string, params json.RawMessage, err error) {
		_, isAction := actionMethods[method]
		if !isAction && !sensitiveMethods[method] && !auditableError(err) {
			return
		}
		e := audit.Entry{Event: "request", Method: truncate(method, 64), Target: targetOf(params), Result: "ok"}
		if err != nil {
			e.Result = "error"
			e.Error = truncate(publicMessage(err), 200)
		}
		logEntry(e)
	}

	ctx = context.WithValue(ctx, sessionKey{}, s)
	w := &deadlineWriter{conn: conn}
	resetIdle := func() { conn.SetReadDeadline(time.Now().Add(idleTimeout)) }
	if err := a.mux.Serve(ctx, br, w, hook, resetIdle); err != nil && !isTimeout(err) && !errors.Is(err, io.EOF) {
		a.log.Info("session ended with error", "session", s.ID, "err", err)
	}
}

// auditableError reports errors worth recording even on read-only methods:
// they suggest probing or a misbehaving client.
func auditableError(err error) bool {
	var e *rpc.Error
	if !errors.As(err, &e) {
		return err != nil
	}
	switch e.Code {
	case rpc.CodeParseError, rpc.CodeInvalidRequest, rpc.CodeMethodNotFound, rpc.CodeInvalidParams,
		rpc.CodeForbidden, rpc.CodeRateLimited:
		return true
	}
	return false
}

func publicMessage(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error() // internal errors are recorded locally in full
}

func targetOf(params json.RawMessage) string {
	var p struct {
		Container string `json:"container"`
		Series    string `json:"series"`
	}
	if json.Unmarshal(params, &p) != nil {
		return ""
	}
	if p.Container != "" {
		return truncate(p.Container, 128)
	}
	return truncate(p.Series, 140)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func newSessionID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// deadlineWriter bounds each write, so a client that stops reading can't pin
// a session (and its goroutines) forever.
type deadlineWriter struct{ conn *net.UnixConn }

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return w.conn.Write(p)
}
