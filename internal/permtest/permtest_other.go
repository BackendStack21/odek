//go:build !linux

package permtest

import "testing"

func enforce(t testing.TB) {
	t.Helper()
	t.Skip("permissions do not count for root")
}
