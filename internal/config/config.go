// Package config loads and validates the agent's configuration file.
//
// The file holds no secrets: the Postgres password is read from a separate
// file (by default a systemd credential), so config.json can stay world-readable.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Duration is a time.Duration that reads from JSON as a string such as "15s".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"15s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

type Config struct {
	// Socket is the Unix socket the agent listens on. The agent never opens a TCP port.
	Socket string `json:"socket"`
	// AllowedPeerUsers lists the local users allowed to connect to Socket
	// (checked with SO_PEERCRED on top of the socket's file permissions).
	AllowedPeerUsers []string `json:"allowed_peer_users"`

	DockerSocket string `json:"docker_socket"`
	StateDir     string `json:"state_dir"`
	AuditLog     string `json:"audit_log"`

	Interval  Duration `json:"interval"`
	Retention Duration `json:"retention"`

	// Disks are the mount points whose usage is reported.
	Disks []string `json:"disks"`

	Control  Control  `json:"control"`
	Postgres Postgres `json:"postgres"`
}

// Control decides which containers may be started, stopped or restarted.
// Every container is monitored; only these can be controlled.
type Control struct {
	// AllowAll lets every container be controlled. Off by default.
	AllowAll bool `json:"allow_all"`
	// Label: a container carrying Label=true can be controlled.
	Label string `json:"label"`
	// AllowNames lists container names that can be controlled without the label.
	AllowNames []string `json:"allow_names"`
	// DenyNames can never be controlled, whatever the rules above say.
	DenyNames []string `json:"deny_names"`
	// MaxActionsPerMinute caps start/stop/restart calls across all sessions.
	MaxActionsPerMinute int `json:"max_actions_per_minute"`
}

type Postgres struct {
	Enabled bool `json:"enabled"`
	// Container, if set, is the name of the Postgres container: the agent looks up
	// its IP through Docker, so the port does not need to be published.
	Container string `json:"container"`
	// Host is used when Container is empty.
	Host     string `json:"host"`
	Port     uint16 `json:"port"`
	User     string `json:"user"`
	Database string `json:"database"`
	// PasswordFile may reference $CREDENTIALS_DIRECTORY (systemd LoadCredential).
	PasswordFile string `json:"password_file"`
	// There is no TLS setting: the connection is meant to stay on the host's
	// local Docker network, never across the internet.
}

// Default returns the configuration used for any field the file leaves out.
func Default() Config {
	return Config{
		Socket:           "/run/allseeing/agent.sock",
		AllowedPeerUsers: []string{"allseeing-ssh"},
		DockerSocket:     "/var/run/docker.sock",
		StateDir:         "/var/lib/allseeing",
		AuditLog:         "/var/log/allseeing/audit.log",
		Interval:         Duration(15 * time.Second),
		Retention:        Duration(72 * time.Hour),
		Disks:            []string{"/"},
		Control: Control{
			Label:               "allseeing.control",
			MaxActionsPerMinute: 10,
		},
		Postgres: Postgres{
			Port:         5432,
			User:         "allseeing",
			Database:     "postgres",
			PasswordFile: "$CREDENTIALS_DIRECTORY/pgpassword",
		},
	}
}

// Load reads path, applies defaults and validates the result.
// Unknown fields are rejected so a typo can't silently disable a setting.
func Load(path string) (Config, error) {
	cfg := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, cfg.Validate()
}

var (
	containerNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	labelRe         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./-]{0,127}$`)
	pgIdentRe       = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_$-]{0,62}$`)
	hostRe          = regexp.MustCompile(`^[a-zA-Z0-9.:-]{1,253}$`)
)

func (c Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	for name, p := range map[string]string{
		"socket": c.Socket, "docker_socket": c.DockerSocket,
		"state_dir": c.StateDir, "audit_log": c.AuditLog,
	} {
		if !filepath.IsAbs(p) {
			add("%s must be an absolute path", name)
		}
	}
	if len(c.AllowedPeerUsers) == 0 {
		add("allowed_peer_users must name at least one user")
	}
	if c.Interval.D() < 5*time.Second || c.Interval.D() > 5*time.Minute {
		add("interval must be between 5s and 5m")
	}
	if c.Retention.D() < time.Hour || c.Retention.D() > 30*24*time.Hour {
		add("retention must be between 1h and 720h")
	}
	if c.Retention.D()/c.Interval.D() > 100_000 {
		add("retention/interval is over 100000 samples per series: raise interval")
	}
	if len(c.Disks) == 0 {
		add("disks must list at least one mount point")
	}
	for _, d := range c.Disks {
		if !filepath.IsAbs(d) {
			add("disk %q must be an absolute path", d)
		}
	}
	if !labelRe.MatchString(c.Control.Label) {
		add("control.label is not a valid label key")
	}
	for _, n := range append(append([]string{}, c.Control.AllowNames...), c.Control.DenyNames...) {
		if !containerNameRe.MatchString(n) {
			add("container name %q is not valid", n)
		}
	}
	if c.Control.MaxActionsPerMinute < 1 || c.Control.MaxActionsPerMinute > 120 {
		add("control.max_actions_per_minute must be between 1 and 120")
	}
	if p := c.Postgres; p.Enabled {
		switch {
		case p.Container != "" && !containerNameRe.MatchString(p.Container):
			add("postgres.container is not a valid container name")
		case p.Container == "" && !hostRe.MatchString(p.Host):
			add("postgres needs container or a valid host")
		}
		if p.Port == 0 {
			add("postgres.port must be set")
		}
		if !pgIdentRe.MatchString(p.User) || !pgIdentRe.MatchString(p.Database) {
			add("postgres.user and postgres.database must be plain identifiers")
		}
		if p.PasswordFile == "" {
			add("postgres.password_file must be set")
		}
	}
	return errors.Join(errs...)
}

// ValidContainerName reports whether s is a syntactically valid Docker container name.
func ValidContainerName(s string) bool { return containerNameRe.MatchString(s) }
