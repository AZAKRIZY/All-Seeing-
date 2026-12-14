//go:build !linux

package peercred

import (
	"errors"
	"net"
)

// Supported is false off Linux: the agent then relies on socket file
// permissions alone. It is only meant to run there for development.
const Supported = false

func UID(*net.UnixConn) (int, error) {
	return -1, errors.New("peercred: not supported on this platform")
}
