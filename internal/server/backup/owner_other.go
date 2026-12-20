//go:build !unix

package backup

// matchOwner is a no-op where files have no Unix owner.
func matchOwner(_, _ string) error { return nil }
