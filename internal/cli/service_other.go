//go:build !windows

package cli

import (
	"context"
	"errors"
)

func isWindowsService() bool { return false }

func runService(string, func(context.Context) error) error {
	return errors.New("windows services are not supported on this platform")
}
