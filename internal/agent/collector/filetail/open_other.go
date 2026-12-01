//go:build !windows

package filetail

import "os"

func openShared(path string) (*os.File, error) { return os.Open(path) } //nolint:gosec // paths come from the operator's config
