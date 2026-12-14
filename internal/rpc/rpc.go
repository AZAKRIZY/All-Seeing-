// Package rpc implements the agent's wire protocol: JSON-RPC 2.0 over a stream,
// one JSON object per line.
//
// Deliberate restrictions: no batch requests, no notifications (every request
// needs an id), unknown params fields are rejected, and request lines are capped
// in size.
package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	// MaxRequestBytes caps one request line. Every legitimate request is tiny.
	MaxRequestBytes = 64 << 10
	// maxInFlight caps concurrent requests per connection.
	maxInFlight = 4
)

// Standard JSON-RPC error codes, plus the agent's own (-32000 and below).
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603

	CodeNotFound     = -32001 // the container (or series) doesn't exist
	CodeForbidden    = -32002 // the policy doesn't allow this action
	CodeRateLimited  = -32003
	CodeUnavailable  = -32004 // Docker or Postgres can't be reached
	CodeActionFailed = -32005
)

// Error is a JSON-RPC error object. Handlers return it to choose the code;
// any other error is reported as CodeInternal without its text.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// Errorf builds an *Error.
func Errorf(code int, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Handler serves one method. params is the raw "params" value (may be empty).
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// Hook is called after every request with the method, the raw params and the
// error returned (nil on success). Used for auditing.
type Hook func(method string, params json.RawMessage, err error)

// Mux maps method names to handlers.
type Mux struct {
	handlers map[string]Handler
}

func NewMux() *Mux { return &Mux{handlers: map[string]Handler{}} }

func (m *Mux) Handle(method string, h Handler) {
	if _, dup := m.handlers[method]; dup {
		panic("rpc: duplicate method " + method)
	}
	m.handlers[method] = h
}

// DecodeParams strictly decodes params into dst. Missing params decode as {}.
func DecodeParams(params json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(params)) == 0 || bytes.Equal(bytes.TrimSpace(params), []byte("null")) {
		params = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return Errorf(CodeInvalidParams, "invalid params: %v", err)
	}
	if dec.More() {
		return Errorf(CodeInvalidParams, "invalid params: trailing data")
	}
	return nil
}

// Serve reads requests from r and writes responses to w until r ends, ctx is
// cancelled, or a line exceeds MaxRequestBytes. Requests run concurrently (up
// to maxInFlight); responses may come back out of order, matched by id.
// beforeRead is called before each line is read (used to reset idle deadlines).
func (m *Mux) Serve(ctx context.Context, r io.Reader, w io.Writer, hook Hook, beforeRead func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wmu  sync.Mutex
		wg   sync.WaitGroup
		sem  = make(chan struct{}, maxInFlight)
		werr error
	)
	defer wg.Wait()

	write := func(resp response) {
		resp.JSONRPC = "2.0"
		b, err := json.Marshal(resp)
		if err != nil {
			b, _ = json.Marshal(response{JSONRPC: "2.0", ID: resp.ID, Error: Errorf(CodeInternal, "internal error")})
		}
		b = append(b, '\n')
		wmu.Lock()
		defer wmu.Unlock()
		if werr == nil {
			if _, werr = w.Write(b); werr != nil {
				cancel()
			}
		}
	}

	br := bufio.NewReaderSize(r, 4096)
	for {
		if beforeRead != nil {
			beforeRead()
		}
		line, err := readLine(br, MaxRequestBytes)
		if errors.Is(err, errLineTooLong) {
			write(response{ID: json.RawMessage("null"), Error: Errorf(CodeInvalidRequest, "request larger than %d bytes", MaxRequestBytes)})
			return err
		}
		if len(bytes.TrimSpace(line)) > 0 {
			req, rerr := parseRequest(line)
			if rerr != nil {
				id := json.RawMessage("null")
				if req.ID != nil && validID(req.ID) {
					id = req.ID
				}
				if hook != nil {
					hook(req.Method, nil, rerr)
				}
				write(response{ID: id, Error: rerr})
			} else {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return ctx.Err()
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					result, herr := m.call(ctx, req)
					if hook != nil {
						hook(req.Method, req.Params, herr)
					}
					if herr != nil {
						write(response{ID: req.ID, Error: toRPCError(herr)})
					} else {
						write(response{ID: req.ID, Result: result})
					}
				}()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (m *Mux) call(ctx context.Context, req request) (result any, err error) {
	h, ok := m.handlers[req.Method]
	if !ok {
		return nil, Errorf(CodeMethodNotFound, "method not found")
	}
	defer func() {
		if p := recover(); p != nil {
			result, err = nil, Errorf(CodeInternal, "internal error")
		}
	}()
	result, err = h(ctx, req.Params)
	if err == nil && result == nil {
		result = struct{}{} // "result" must be present on success
	}
	return result, err
}

// toRPCError keeps *Error as is and hides the text of any other error, which
// may carry internal details (paths, addresses).
func toRPCError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Errorf(CodeInternal, "internal error")
}

func parseRequest(line []byte) (request, *Error) {
	var req request
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return req, Errorf(CodeInvalidRequest, "batch requests are not supported")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return request{}, Errorf(CodeParseError, "parse error")
	}
	if dec.More() {
		return request{}, Errorf(CodeParseError, "parse error: one request per line")
	}
	switch {
	case req.JSONRPC != "2.0":
		return req, Errorf(CodeInvalidRequest, "jsonrpc must be \"2.0\"")
	case req.ID == nil || !validID(req.ID):
		return req, Errorf(CodeInvalidRequest, "id must be a string or number (notifications are not supported)")
	case req.Method == "" || len(req.Method) > 64:
		return req, Errorf(CodeInvalidRequest, "invalid method")
	}
	return req, nil
}

func validID(id json.RawMessage) bool {
	if len(id) == 0 || len(id) > 66 {
		return false
	}
	var v any
	if json.Unmarshal(id, &v) != nil {
		return false
	}
	switch v.(type) {
	case string, float64:
		return true
	}
	return false
}

var errLineTooLong = errors.New("rpc: request line too long")

// readLine returns the next line without its newline. At EOF it returns the
// remaining bytes with io.EOF.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > max+1 {
			return nil, errLineTooLong
		}
		buf = append(buf, chunk...)
		switch {
		case err == nil:
			return bytes.TrimSuffix(buf, []byte("\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return buf, err
		}
	}
}
