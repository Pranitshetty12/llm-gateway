//go:build !failpoint

// Package failpoint injects crashes in builds tagged "failpoint".
// In normal builds Hit is an empty function.
package failpoint

// Hit does nothing in production builds.
func Hit(string) {}
