//go:build !unix

package spool

import "os"

// lockFile is a no-op where flock(2) is unavailable; run one relay per spool.
func lockFile(*os.File) error { return nil }
