package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "c.json")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}

	cfg, err := Load(write(`{"interval":"30s","postgres":{"enabled":true,"container":"db"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interval.D().Seconds() != 30 || cfg.Retention.D().Hours() != 72 || cfg.Postgres.Port != 5432 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}

	for in, want := range map[string]string{
		`{"intervall":"30s"}`:                        "unknown field",
		`{"interval":"1s"}`:                          "interval",
		`{"socket":"relative.sock"}`:                 "socket",
		`{"control":{"allow_names":["bad name"]}}`:   "not valid",
		`{"postgres":{"enabled":true,"user":"a;b"}}`: "plain identifiers",
	} {
		if _, err := Load(write(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%s) err = %v, want %q", in, err, want)
		}
	}
}
