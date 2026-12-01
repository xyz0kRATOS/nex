package health

import (
	"context"
	"fmt"
	"os"
)

// DirWritable returns a check that creates and removes a probe file in dir.
func DirWritable(dir string) Check {
	return func(context.Context) error {
		f, err := os.CreateTemp(dir, ".nex-probe-*")
		if err != nil {
			return fmt.Errorf("data dir not writable: %w", err)
		}
		name := f.Name()
		_ = f.Close()
		return os.Remove(name)
	}
}
