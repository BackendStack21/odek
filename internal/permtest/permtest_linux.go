package permtest

import (
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// enforce takes the right to ignore permissions from the current thread, and
// gives it back at the end. Capabilities belong to threads, so nothing else
// in the process is affected.
func enforce(t testing.TB) {
	t.Helper()
	runtime.LockOSThread()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var before [2]unix.CapUserData
	if err := unix.Capget(&header, &before[0]); err != nil {
		runtime.UnlockOSThread()
		t.Skipf("permissions do not count for root: %v", err)
	}
	reduced := before
	reduced[0].Effective &^= 1<<unix.CAP_DAC_OVERRIDE | 1<<unix.CAP_DAC_READ_SEARCH
	if err := unix.Capset(&header, &reduced[0]); err != nil {
		runtime.UnlockOSThread()
		t.Skipf("permissions do not count for root: %v", err)
	}
	t.Cleanup(func() {
		if err := unix.Capset(&header, &before[0]); err != nil {
			t.Errorf("cannot restore the capabilities: %v", err)
			return // the thread stays locked, and ends with the test
		}
		runtime.UnlockOSThread()
	})
}
