//go:build !windows

package eventlog

import "context"

// Supported reports whether this platform has a Windows Event Log.
const Supported = false

func (c *Collector) run(ctx context.Context) error {
	c.log.Debug("windows event log is not available on this platform")
	<-ctx.Done()
	return nil
}
