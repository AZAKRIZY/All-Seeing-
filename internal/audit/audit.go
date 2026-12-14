// Package audit writes an append-only JSON-lines record of sessions and of
// every action that changes or exposes something: container lifecycle actions,
// log reads, and rejected or malformed requests.
package audit

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

type Entry struct {
	Time    time.Time `json:"time"`
	Event   string    `json:"event"` // session_open, session_close, request
	Session string    `json:"session"`
	Key     string    `json:"key,omitempty"`    // SSH key fingerprint
	Client  string    `json:"client,omitempty"` // SSH client address
	PeerUID int       `json:"peer_uid,omitempty"`
	Method  string    `json:"method,omitempty"`
	Target  string    `json:"target,omitempty"`
	Result  string    `json:"result,omitempty"` // ok or error
	Error   string    `json:"error,omitempty"`
}

type Logger struct {
	mu sync.Mutex
	f  *os.File
}

// Open opens path for appending, creating it with mode 0640.
// On Linux, `chattr +a` on the file makes it impossible to rewrite, even for
// the agent's own user.
func Open(path string) (*Logger, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return nil, err
	}
	return &Logger{f: f}, nil
}

// Log writes e and syncs it to disk before returning, so a recorded action
// survives a crash right after it.
func (l *Logger) Log(e Entry) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.f.Write(b); err != nil {
		return err
	}
	return l.f.Sync()
}

func (l *Logger) Close() error { return l.f.Close() }
