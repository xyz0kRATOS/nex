//go:build !windows

package docker

import (
	"context"
	"errors"
	"net"
)

const defaultEndpoint = "unix:///var/run/docker.sock"

func dialPipe(context.Context, string) (net.Conn, error) {
	return nil, errors.New("named pipes are only supported on Windows")
}
