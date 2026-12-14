package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"all-seeing/internal/config"
	"all-seeing/internal/docker"
	"all-seeing/internal/history"
	"all-seeing/internal/rpc"
)

// Methods that change something. They are always audited and rate-limited.
var actionMethods = map[string]docker.Action{
	"container.start":   docker.Start,
	"container.stop":    docker.Stop,
	"container.restart": docker.Restart,
}

// Methods that expose sensitive data; always audited.
var sensitiveMethods = map[string]bool{"container.logs": true}

func (a *Agent) routes() *rpc.Mux {
	m := rpc.NewMux()
	m.Handle("agent.info", a.agentInfo)
	m.Handle("host.stats", a.hostStats)
	m.Handle("containers.list", a.containersList)
	m.Handle("container.get", a.containerGet)
	m.Handle("container.logs", a.containerLogs)
	for name, act := range actionMethods {
		m.Handle(name, a.containerAction(act))
	}
	m.Handle("db.stats", a.dbStats)
	m.Handle("history.list", a.historyList)
	m.Handle("history.query", a.historyQuery)
	return m
}

func (a *Agent) agentInfo(ctx context.Context, p json.RawMessage) (any, error) {
	if err := rpc.DecodeParams(p, &struct{}{}); err != nil {
		return nil, err
	}
	hostname, _ := os.Hostname()
	s := sessionFrom(ctx)
	return map[string]any{
		"version":          a.version,
		"hostname":         hostname,
		"started_at":       a.started,
		"interval_seconds": a.cfg.Interval.D().Seconds(),
		"retention_hours":  a.cfg.Retention.D().Hours(),
		"postgres_enabled": a.pgC != nil,
		"control": map[string]any{
			"label":                  a.cfg.Control.Label,
			"allow_all":              a.cfg.Control.AllowAll,
			"max_actions_per_minute": a.cfg.Control.MaxActionsPerMinute,
		},
		"session": map[string]any{"id": s.ID, "key_fingerprint": s.Key, "client": s.Client},
	}, nil
}

func (a *Agent) hostStats(_ context.Context, p json.RawMessage) (any, error) {
	if err := rpc.DecodeParams(p, &struct{}{}); err != nil {
		return nil, err
	}
	a.mu.RLock()
	s := a.lastHost
	a.mu.RUnlock()
	if s == nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "no host sample yet")
	}
	return s, nil
}

func (a *Agent) dbStats(_ context.Context, p json.RawMessage) (any, error) {
	if err := rpc.DecodeParams(p, &struct{}{}); err != nil {
		return nil, err
	}
	if a.pgC == nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "postgres monitoring is disabled")
	}
	a.mu.RLock()
	s := a.lastDB
	a.mu.RUnlock()
	if s == nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "no postgres sample yet")
	}
	return s, nil
}

type containerView struct {
	docker.Container
	Controllable bool            `json:"controllable"`
	Stats        *ContainerStats `json:"stats,omitempty"`
}

func (a *Agent) view(c docker.Container) containerView {
	v := containerView{Container: c, Controllable: a.controllable(c)}
	a.mu.RLock()
	if st, ok := a.stats[c.ID]; ok && c.State == "running" {
		v.Stats = &st
	}
	a.mu.RUnlock()
	return v
}

func (a *Agent) containersList(ctx context.Context, p json.RawMessage) (any, error) {
	if err := rpc.DecodeParams(p, &struct{}{}); err != nil {
		return nil, err
	}
	list, err := a.docker.List(ctx)
	if err != nil {
		return nil, dockerErr(err)
	}
	out := make([]containerView, 0, len(list))
	for _, c := range list {
		out = append(out, a.view(c))
	}
	return map[string]any{"containers": out}, nil
}

type containerParams struct {
	Container string `json:"container"`
}

func (a *Agent) containerGet(ctx context.Context, p json.RawMessage) (any, error) {
	var in containerParams
	if err := rpc.DecodeParams(p, &in); err != nil {
		return nil, err
	}
	c, err := a.findContainer(ctx, in.Container)
	if err != nil {
		return nil, err
	}
	insp, err := a.docker.Inspect(ctx, c.ID)
	if err != nil {
		return nil, dockerErr(err)
	}
	return map[string]any{
		"container":     a.view(c),
		"restart_count": insp.RestartCount,
		"started_at":    insp.StartedAt,
	}, nil
}

const (
	defaultLogTail = 200
	maxLogTail     = 1000
	maxLogBytes    = 1 << 20
)

func (a *Agent) containerLogs(ctx context.Context, p json.RawMessage) (any, error) {
	var in struct {
		Container string `json:"container"`
		Tail      int    `json:"tail"`
		Since     int64  `json:"since"`
	}
	if err := rpc.DecodeParams(p, &in); err != nil {
		return nil, err
	}
	switch {
	case in.Tail == 0:
		in.Tail = defaultLogTail
	case in.Tail < 0 || in.Tail > maxLogTail:
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "tail must be between 1 and %d", maxLogTail)
	}
	if in.Since < 0 {
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "since must be a unix timestamp")
	}
	c, err := a.findContainer(ctx, in.Container)
	if err != nil {
		return nil, err
	}
	insp, err := a.docker.Inspect(ctx, c.ID)
	if err != nil {
		return nil, dockerErr(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lines, truncated, err := a.docker.Logs(ctx, c.ID, insp.Tty, in.Tail, in.Since, maxLogBytes)
	if err != nil {
		return nil, dockerErr(err)
	}
	if lines == nil {
		lines = []docker.LogLine{}
	}
	return map[string]any{"container": c.Name, "lines": lines, "truncated": truncated}, nil
}

const (
	defaultStopTimeout = 10
	maxStopTimeout     = 120
)

func (a *Agent) containerAction(act docker.Action) rpc.Handler {
	return func(ctx context.Context, p json.RawMessage) (any, error) {
		var in struct {
			Container      string `json:"container"`
			TimeoutSeconds int    `json:"timeout_seconds"`
		}
		if err := rpc.DecodeParams(p, &in); err != nil {
			return nil, err
		}
		switch {
		case in.TimeoutSeconds == 0:
			in.TimeoutSeconds = defaultStopTimeout
		case in.TimeoutSeconds < 0 || in.TimeoutSeconds > maxStopTimeout:
			return nil, rpc.Errorf(rpc.CodeInvalidParams, "timeout_seconds must be between 1 and %d", maxStopTimeout)
		}
		c, err := a.findContainer(ctx, in.Container)
		if err != nil {
			return nil, err
		}
		if !a.controllable(c) {
			return nil, rpc.Errorf(rpc.CodeForbidden,
				"container %q is not controllable: add the label %s=true or list it in control.allow_names",
				c.Name, a.cfg.Control.Label)
		}
		if !a.limiter.allow(time.Now()) {
			return nil, rpc.Errorf(rpc.CodeRateLimited, "too many actions, try again shortly")
		}
		timeout := time.Duration(in.TimeoutSeconds) * time.Second
		actx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
		defer cancel()
		changed, err := a.docker.Do(actx, c.ID, act, timeout)
		if err != nil {
			if errors.Is(err, docker.ErrNotFound) || errors.Is(err, docker.ErrUnavailable) {
				return nil, dockerErr(err)
			}
			a.log.Warn("container action failed", "action", act, "container", c.Name, "err", err)
			return nil, rpc.Errorf(rpc.CodeActionFailed, "%s failed", act)
		}
		state := ""
		if after, err := a.findContainer(ctx, c.ID); err == nil {
			state = after.State
		}
		return map[string]any{"container": c.Name, "action": act, "changed": changed, "state": state}, nil
	}
}

func (a *Agent) historyList(_ context.Context, p json.RawMessage) (any, error) {
	if err := rpc.DecodeParams(p, &struct{}{}); err != nil {
		return nil, err
	}
	return map[string]any{"series": a.hist.List()}, nil
}

const (
	defaultHistoryPoints = 500
	maxHistoryPoints     = 2000
)

var seriesRe = regexp.MustCompile(`^(host|db|container/[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127})$`)

func (a *Agent) historyQuery(_ context.Context, p json.RawMessage) (any, error) {
	var in struct {
		Series    string `json:"series"`
		From      int64  `json:"from"`
		To        int64  `json:"to"`
		MaxPoints int    `json:"max_points"`
	}
	if err := rpc.DecodeParams(p, &in); err != nil {
		return nil, err
	}
	if !seriesRe.MatchString(in.Series) {
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "series must be host, db or container/<name>")
	}
	now := time.Now().Unix()
	if in.To == 0 {
		in.To = now
	}
	if in.From == 0 {
		in.From = in.To - 3600
	}
	if in.From < 0 || in.To < in.From {
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "need 0 <= from <= to (unix seconds)")
	}
	switch {
	case in.MaxPoints == 0:
		in.MaxPoints = defaultHistoryPoints
	case in.MaxPoints < 1 || in.MaxPoints > maxHistoryPoints:
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "max_points must be between 1 and %d", maxHistoryPoints)
	}
	res, err := a.hist.Query(in.Series, in.From, in.To, in.MaxPoints)
	if errors.Is(err, history.ErrNoSeries) {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no such series")
	}
	return res, err
}

var hexRe = regexp.MustCompile(`^[a-f0-9]{12,64}$`)

// findContainer resolves a name, a full ID or an ID prefix of at least 12 hex
// characters to a single container, from a live list. Docker only ever
// receives the full canonical ID that comes back from the engine.
func (a *Agent) findContainer(ctx context.Context, ref string) (docker.Container, error) {
	ref = strings.TrimPrefix(ref, "/")
	if !config.ValidContainerName(ref) && !hexRe.MatchString(ref) {
		return docker.Container{}, rpc.Errorf(rpc.CodeInvalidParams, "container must be a name or an id")
	}
	list, err := a.docker.List(ctx)
	if err != nil {
		return docker.Container{}, dockerErr(err)
	}
	for _, c := range list {
		if c.Name == ref || c.ID == ref {
			return c, nil
		}
	}
	if hexRe.MatchString(ref) {
		var match []docker.Container
		for _, c := range list {
			if strings.HasPrefix(c.ID, ref) {
				match = append(match, c)
			}
		}
		if len(match) == 1 {
			return match[0], nil
		}
		if len(match) > 1 {
			return docker.Container{}, rpc.Errorf(rpc.CodeInvalidParams, "id prefix is ambiguous")
		}
	}
	return docker.Container{}, rpc.Errorf(rpc.CodeNotFound, "no such container")
}

// controllable applies the control policy: deny list first, then allow_all,
// the opt-in label, and the allow list.
func (a *Agent) controllable(c docker.Container) bool {
	pol := a.cfg.Control
	switch {
	case slices.Contains(pol.DenyNames, c.Name):
		return false
	case pol.AllowAll:
		return true
	case c.Labels[pol.Label] == "true":
		return true
	}
	return slices.Contains(pol.AllowNames, c.Name)
}

func dockerErr(err error) error {
	var rerr *rpc.Error
	switch {
	case errors.As(err, &rerr):
		return err
	case errors.Is(err, docker.ErrNotFound):
		return rpc.Errorf(rpc.CodeNotFound, "no such container")
	case errors.Is(err, docker.ErrUnavailable):
		return rpc.Errorf(rpc.CodeUnavailable, "docker is unavailable")
	case errors.Is(err, context.DeadlineExceeded):
		return rpc.Errorf(rpc.CodeUnavailable, "docker timed out")
	}
	return err
}
