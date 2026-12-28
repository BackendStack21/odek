// Package permtest is for tests that make reading or writing fail by file
// permissions, which root is free to ignore.
package permtest

import (
	"os"
	"testing"
)

// Enforce makes file permissions count for the rest of the test, also if it
// runs as root. That holds for what the goroutine of the test does itself,
// not for other goroutines or processes. Where it is not possible, the test
// is skipped. Call it from the test's own goroutine.
func Enforce(t testing.TB) {
	t.Helper()
	if os.Geteuid() != 0 {
		return
	}
	enforce(t)
}
