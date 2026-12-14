package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeyFingerprint(t *testing.T) {
	// A throwaway ed25519 public key; want is what `ssh-keygen -lf` prints for it.
	const key = "AAAAC3NzaC1lZDI1NTE5AAAAIFpd4hoOxQ/zRzu4WgbTSHG9ol1fdyfEh5pjahM6RQ6y"
	const want = "SHA256:uKYnFHs+1o2SsdZDR1ZxqERQWyKA47iBOwod5uOB4KU"
	path := filepath.Join(t.TempDir(), "auth")
	if err := os.WriteFile(path, []byte("password\npublickey ssh-ed25519 "+key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := keyFingerprint(path); got != want {
		t.Fatalf("fingerprint = %q, want %q", got, want)
	}
	if got := keyFingerprint(""); got != "" {
		t.Fatalf("no file: %q", got)
	}
}

func TestClientAddr(t *testing.T) {
	cases := map[string]string{
		"203.0.113.5 51234 10.0.0.2 22": "203.0.113.5:51234",
		"2001:db8::1 51234 ::1 22":      "[2001:db8::1]:51234",
		"not-an-ip 1 2 3":               "",
		"203.0.113.5 99999 x y":         "",
		"":                              "",
	}
	for in, want := range cases {
		if got := clientAddr(in); got != want {
			t.Errorf("clientAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
