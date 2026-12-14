// Package bridge is what an SSH session runs: sshd's ForceCommand starts
// `allseeing bridge`, which relays stdin/stdout to the agent's Unix socket.
//
// The bridge holds no privileges and makes no decisions. Its one job besides
// relaying is to tell the agent which SSH key opened the session, so the audit
// log can say who did what.
package bridge

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Header is the first line the bridge sends on the socket.
type Header struct {
	Bridge         int    `json:"allseeing_bridge"`
	KeyFingerprint string `json:"key_fingerprint,omitempty"`
	Client         string `json:"client,omitempty"`
}

// Run relays stdin/stdout to the agent socket and returns the exit code.
func Run(socket string, stdin io.Reader, stdout io.Writer, getenv func(string) string) int {
	h := Header{
		Bridge:         1,
		KeyFingerprint: keyFingerprint(getenv("SSH_USER_AUTH")),
		Client:         clientAddr(getenv("SSH_CONNECTION")),
	}
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		fmt.Fprintln(stdout, `{"jsonrpc":"2.0","id":null,"error":{"code":-32004,"message":"agent unavailable"}}`)
		return 1
	}
	uc := conn.(*net.UnixConn)
	defer uc.Close()

	b, _ := json.Marshal(h)
	if _, err := uc.Write(append(b, '\n')); err != nil {
		return 1
	}
	go func() {
		_, _ = io.Copy(uc, stdin)
		_ = uc.CloseWrite() // the agent sees EOF, finishes in-flight requests, closes
	}()
	if _, err := io.Copy(stdout, uc); err != nil {
		return 1
	}
	return 0
}

// keyFingerprint reads the file sshd names in SSH_USER_AUTH (ExposeAuthInfo)
// and returns the SHA256 fingerprint of the public key used, in the same
// format as `ssh-keygen -lf`. It returns "" if unavailable.
func keyFingerprint(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 || fields[0] != "publickey" {
			continue
		}
		blob, err := base64.StdEncoding.DecodeString(fields[2])
		if err != nil {
			continue
		}
		sum := sha256.Sum256(blob)
		return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
	}
	return ""
}

// clientAddr turns SSH_CONNECTION ("client_ip client_port server_ip server_port")
// into "ip:port", or "" if it doesn't parse.
func clientAddr(s string) string {
	f := strings.Fields(s)
	if len(f) < 2 || net.ParseIP(f[0]) == nil {
		return ""
	}
	if _, err := strconv.ParseUint(f[1], 10, 16); err != nil {
		return ""
	}
	return net.JoinHostPort(f[0], f[1])
}
