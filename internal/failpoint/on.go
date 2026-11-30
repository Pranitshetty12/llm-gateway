//go:build failpoint

// Package failpoint injects crashes in builds tagged "failpoint".
package failpoint

import (
	"os"
	"strconv"
	"strings"
	"sync/atomic"
)

var (
	name  string
	after int64 = 1
	hits  atomic.Int64
)

// FAILPOINT=name or FAILPOINT=name:N makes the Nth hit of that point kill the
// process without running any deferred cleanup.
func init() {
	n, c, ok := strings.Cut(os.Getenv("FAILPOINT"), ":")
	name = n
	if ok {
		if v, err := strconv.ParseInt(c, 10, 64); err == nil {
			after = v
		}
	}
}

// Hit exits the process when the configured point is reached.
func Hit(p string) {
	if p == name && name != "" && hits.Add(1) == after {
		os.Exit(137)
	}
}
